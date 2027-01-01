package main

// One machine takes over from another while builds run (#95; docs/verification/BlueGreen.tla). `grotz pool
// deploy --blue-green` decides what happens when. This is what the machines themselves do for it. A machine is in one
// of three modes:
//
//   - free: as always.
//   - hold: it gives a result only once all its files are in the bucket, so that a build whose next call goes to
//     the other machine finds them there.
//   - drain: hold, and it takes no new calls. Once its open calls are over, or the time for
//     that is, it stops.
//
// The mode is kept on the volume, because a machine that forgot it over a restart would give out results whose files
// the other machine can't find. A drain is kept as hold: a machine that is started again is wanted again.
//
// The command reaches this with `proxy machine ...`, run on the machine as root, through a socket in a directory that
// only this process and root can enter. So there is nothing here to call from outside.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	modeFree  = "free"
	modeHold  = "hold"
	modeDrain = "drain"

	modeFileName   = "mode"    // in recordsDir
	controlSocket  = "control" // there too
	startHeldEnv   = "GROTZ_START_HELD"
	getResultPath  = "ActionCache/GetActionResult"
	maxResultFrame = 64 << 20 // more than Bazel takes in one message

	// How long a result waits for its files. Past it, a build goes on without the promise, and the machine isn't
	// "saved" until they are there after all. A lookup has less, as Bazel gives it a minute; then it is a miss.
	resultPatience = 30 * time.Second
	lookupPatience = 10 * time.Second
	// A file that still waits is offered for copying again this often.
	offerAgain = 10 * time.Second
	// When the time for a drain is over, files that aren't in the bucket yet get this much more.
	flushPatience = 10 * time.Minute
	maxDrain      = 2 * time.Hour
)

// handover is the mode of this machine and what follows from it.
type handover struct {
	file   string
	boot   string // another one after each start, so that the command sees a restart
	image  string
	files  *savedFiles // nil without a bucket: then it can't hold
	test   func(context.Context) error
	now    func() time.Time
	result time.Duration // resultPatience
	lookup time.Duration // lookupPatience
	poll   time.Duration // between two questions about the same files

	mu    sync.Mutex
	mode  string
	calls int
	// The files that were there when it began to hold. Results given before that name them.
	round    int // of looking through them: a later one makes an earlier one void
	flushed  bool
	unsaved  int // of them, as far as known
	drainEnd time.Time
	ending   bool // it stops now, and takes no other mode
	touched  time.Time
	testing  string // "", "running", "pass" or "fail"
	testSays string
}

// startHandover is serve's.
func startHandover(transport http.RoundTripper) *handover {
	image, err := imageID(imageFile)
	if err != nil {
		log.Printf("handover: %v", err)
	}
	var files *savedFiles
	if os.Getenv(delegateFdEnv) != "" {
		files = newSavedFiles(delegateAddress)
	}
	h := newHandover(recordsDir, image, files)
	h.test = func(ctx context.Context) error {
		return selfTest(ctx, transport, "http://"+buildfarmServer, "http://"+delegateAddress, files)
	}
	if err := h.listen(filepath.Join(recordsDir, controlSocket)); err != nil {
		log.Printf("handover: %v; this machine can't be replaced while builds run", err)
	}
	return h
}

func newHandover(dir, image string, files *savedFiles) *handover {
	h := &handover{
		file: filepath.Join(dir, modeFileName), image: image, files: files, now: time.Now,
		result: resultPatience, lookup: lookupPatience, poll: 100 * time.Millisecond,
	}
	var boot [8]byte
	_, _ = rand.Read(boot[:])
	h.boot = hex.EncodeToString(boot[:])
	h.mode = readMode(h.file, os.Getenv(startHeldEnv) != "")
	if h.mode == modeHold {
		if files == nil {
			log.Print("handover: this machine is to hold results back until their files are in the bucket, but has no bucket")
		} else {
			log.Print("handover: results wait until their files are in the bucket")
		}
		h.look()
	}
	return h
}

// readMode is the mode to start in. held is for a new machine, which has no file yet. What can't be read holds: that
// costs time, and the other way files.
func readMode(path string, held bool) string {
	text, err := os.ReadFile(path)
	switch mode := strings.TrimSpace(string(text)); {
	case errors.Is(err, fs.ErrNotExist) && !held, err == nil && mode == modeFree:
		return modeFree
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		log.Printf("handover: %v", err)
	}
	return modeHold
}

// writeMode replaces the file whole, and returns once it is on the disk.
func writeMode(path, mode string) error {
	temporary := path + ".new"
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(mode + "\n")
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

var errEnding = errors.New("this machine is stopping; ask again when it has")

// set changes the mode, on the volume first.
func (h *handover) set(ctx context.Context, mode string, limit time.Duration) error {
	if mode != modeFree {
		if h.files == nil {
			return errors.New("there is no bucket (R2_*), so the other machine would have no files")
		}
		if err := h.files.can(ctx); err != nil {
			return fmt.Errorf("the store can't say which files are in the bucket: %w", err)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ending {
		return errEnding
	}
	rested := mode
	if mode == modeDrain {
		rested = modeHold
	}
	if err := writeMode(h.file, rested); err != nil {
		return err
	}
	before := h.mode
	h.mode = mode
	if before != mode {
		log.Printf("handover: %s, before %s", mode, before)
	}
	switch mode {
	case modeFree:
		h.round++
		h.flushed = false
	case modeDrain:
		if before != modeDrain {
			h.drainEnd = h.now().Add(limit)
		}
	}
	if before == modeFree && mode != modeFree {
		// After the mode: whatever was given out without waiting has its files in the cache by now.
		h.look()
	}
	return nil
}

func (h *handover) holds() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.files != nil && h.mode != modeFree
}

// look has all files in the cache looked at again. The caller has h.mu, or is alone.
func (h *handover) look() {
	h.round++
	h.flushed = false
	h.unsaved = 0
	if h.files != nil {
		go h.flush(h.round)
	}
}

// flush waits until every file that is in the cache now is in the bucket.
func (h *handover) flush(round int) {
	ctx := context.Background()
	note := func(unsaved int, flushed bool) bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.round != round {
			return false
		}
		h.unsaved, h.flushed = unsaved, flushed
		return true
	}
	waiting, err := h.files.cached(ctx)
	for ; err != nil; waiting, err = h.files.cached(ctx) {
		if !note(0, false) {
			return
		}
		time.Sleep(10 * h.poll)
	}
	offered := time.Now()
	for note(len(waiting)/digestSize, len(waiting) == 0) && len(waiting) > 0 {
		time.Sleep(10 * h.poll)
		offer := time.Since(offered) > offerAgain
		if offer {
			offered = time.Now()
		}
		if left, err := h.files.waiting(ctx, waiting, offer); err == nil {
			waiting = left
		}
	}
}

// enter takes a call in, unless this machine drains. The call must be given back with leave.
func (h *handover) enter() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mode == modeDrain {
		return false
	}
	h.calls++
	return true
}

func (h *handover) leave() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls--
}

// turnAway refuses a call so that Bazel makes it again, on another connection: a server that says "Connection:
// close" in HTTP/2 tells the client to begin no more calls here (GOAWAY). Those that are open go on.
func turnAway(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Connection", "close")
	refuseUnread(w, r, "14", "this machine is being replaced; call again", http.StatusServiceUnavailable)
}

// over says that the drain has ended and the machine can stop. From then on it takes no other mode.
func (h *handover) over() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mode != modeDrain {
		return false
	}
	late := h.now().Sub(h.drainEnd)
	if h.calls > 0 && late < 0 || !h.flushed && late < flushPatience {
		return false
	}
	if !h.ending {
		log.Printf("handover: drained, with %d calls still open; stopping", h.calls)
	}
	h.ending = true
	return true
}

// askedAt is when the command last asked something. It keeps the machine awake for a little.
func (h *handover) askedAt() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.touched
}

// --- Results

// handler holds results back in front of next, which is Buildfarm.
func (h *handover) handler(next http.Handler) http.Handler {
	if h.files == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, executePathSuffix), strings.HasSuffix(r.URL.Path, waitPathSuffix):
			// Also when it doesn't hold yet: the call can last until it does. A compressed answer couldn't be read.
			r.Header.Del("Grpc-Accept-Encoding")
			next.ServeHTTP(&resultWriter{ResponseWriter: w, h: h, ctx: r.Context()}, r)
		case strings.HasSuffix(r.URL.Path, getResultPath) && h.holds():
			r.Header.Del("Grpc-Accept-Encoding")
			h.lookUp(next, w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// saved waits until the files of an ActionResult are in the bucket, and says whether they are.
func (h *handover) saved(ctx context.Context, result []byte, patience time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	var waiting []byte
	known := false
	offered := time.Now()
	for pause := h.poll / 10; ; pause = min(2*pause, h.poll) {
		var left []byte
		var err error
		if known {
			offer := time.Since(offered) > offerAgain
			if offer {
				offered = time.Now()
			}
			left, err = h.files.waiting(ctx, waiting, offer)
		} else {
			left, err = h.files.ofResult(ctx, result)
		}
		if err == nil {
			waiting, known = left, true
			if len(waiting) == 0 {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(pause):
		}
	}
}

// late notes that a result went out before its files were in the bucket.
func (h *handover) late() {
	log.Printf("handover: the files of a result were not in the bucket after %v, and it was given out all the same", h.result)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mode != modeFree {
		h.look()
	}
}

// resultWriter passes the messages of an Execute or WaitExecution on, each that has a result only when that is saved.
type resultWriter struct {
	http.ResponseWriter
	h     *handover
	ctx   context.Context
	keeps bool   // the message that comes now is kept until it is whole
	kept  []byte // that message; of one that isn't kept, only the 5 bytes before it
	left  int    // bytes of a message that isn't kept
}

func (w *resultWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *resultWriter) Write(p []byte) (int, error) {
	for rest := p; len(rest) > 0; {
		if len(w.kept) == 0 && w.left == 0 {
			// A message that began before this machine held has its files in the cache, and flush waits for them.
			w.keeps = w.h.holds()
		}
		n := w.left
		if n == 0 {
			n = 5 - len(w.kept)
			if n <= 0 {
				n = 5 + int(binary.BigEndian.Uint32(w.kept[1:5])) - len(w.kept)
			}
		}
		n = min(n, len(rest))
		piece := rest[:n]
		rest = rest[n:]
		if w.left > 0 {
			w.left -= n
		} else {
			w.kept = append(w.kept, piece...)
		}
		size := 0
		if len(w.kept) >= 5 {
			size = int(binary.BigEndian.Uint32(w.kept[1:5]))
		}
		if !w.keeps {
			if len(w.kept) >= 5 {
				w.left, w.kept = size, w.kept[:0]
			}
			if _, err := w.ResponseWriter.Write(piece); err != nil {
				return 0, err
			}
			continue
		}
		if size > maxResultFrame {
			return 0, errors.New("a message of Buildfarm is too large to hold back")
		}
		if len(w.kept) < 5+size {
			continue
		}
		if result := executedResult(w.kept[5:]); result != nil && !w.h.saved(w.ctx, result, w.h.result) {
			if err := w.ctx.Err(); err != nil {
				return 0, err
			}
			w.h.late()
		}
		_, err := w.ResponseWriter.Write(w.kept)
		w.kept = nil
		if err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// executedResult is the ActionResult in an Operation, if it has one: response (5) -> Any.value (2) ->
// ExecuteResponse.result (1).
func executedResult(operation []byte) []byte {
	return lengthField(lengthField(lengthField(operation, 5), 2), 1)
}

// lookUp answers GetActionResult. A result whose files aren't saved in time is a miss: then Bazel runs the action.
func (h *handover) lookUp(next http.Handler, w http.ResponseWriter, r *http.Request) {
	answer := &wholeAnswer{header: http.Header{}}
	next.ServeHTTP(answer, r)
	if message, err := oneMessage(answer.body.Bytes()); err == nil && !h.saved(r.Context(), message, h.lookup) {
		refuse(w, r, "5", "the files of this result are not in the bucket yet", http.StatusNotFound)
		return
	}
	answer.send(w)
}

// wholeAnswer keeps an answer until it is complete.
type wholeAnswer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *wholeAnswer) Header() http.Header { return a.header }

func (a *wholeAnswer) WriteHeader(status int) {
	if a.status == 0 && status >= 200 {
		a.status = status
	}
}

func (a *wholeAnswer) Write(p []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	if a.body.Len()+len(p) > maxResultFrame {
		return 0, errors.New("the answer is too large")
	}
	return a.body.Write(p)
}

func (a *wholeAnswer) send(w http.ResponseWriter) {
	trailers := http.Header{}
	announced := map[string]bool{}
	for _, names := range a.header["Trailer"] {
		for name := range strings.SplitSeq(names, ",") {
			announced[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
		}
	}
	for name, values := range a.header {
		switch {
		case name == "Trailer":
		case strings.HasPrefix(name, http.TrailerPrefix):
			trailers[name] = values
		case announced[name]:
			trailers[http.TrailerPrefix+name] = values
		default:
			w.Header()[name] = values
		}
	}
	a.WriteHeader(http.StatusOK)
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body.Bytes())
	for name, values := range trailers {
		w.Header()[name] = values
	}
}

// --- What is in the bucket

// savedFiles asks `proxy store` which files are in the bucket, through the delegate, which alone can reach it. Every
// answer is the digests that still wait, in the form that parseDigests reads.
type savedFiles struct {
	base   string
	client *http.Client
}

func newSavedFiles(address string) *savedFiles {
	return &savedFiles{base: "http://" + address, client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}}
}

// Paths of the store, which the delegate passes on.
const (
	savedPrefix  = "/saved/"
	savedCache   = savedPrefix + "cache"   // POST: of the files in the worker's cache
	savedResult  = savedPrefix + "result"  // POST an ActionResult: of its files
	savedWaiting = savedPrefix + "waiting" // POST digests: of these; with ?offer they are copied, if need be
)

func (f *savedFiles) ask(ctx context.Context, path string, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, f.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	response, err := f.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("it answered %s", response.Status)
	}
	answer, err := io.ReadAll(response.Body)
	if err == nil && len(answer)%digestSize != 0 {
		err = errMalformed
	}
	return answer, err
}

func (f *savedFiles) can(ctx context.Context) error {
	_, err := f.waiting(ctx, nil, false)
	return err
}

func (f *savedFiles) cached(ctx context.Context) ([]byte, error) { return f.ask(ctx, savedCache, nil) }

func (f *savedFiles) ofResult(ctx context.Context, result []byte) ([]byte, error) {
	return f.ask(ctx, savedResult, result)
}

func (f *savedFiles) waiting(ctx context.Context, digests []byte, offer bool) ([]byte, error) {
	path := savedWaiting
	if offer {
		path += "?offer"
	}
	return f.ask(ctx, path, digests)
}

// passSaved is the delegate's part: it passes the questions above on. It says whether the call was one.
func (g *delegate) passSaved(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, savedPrefix) {
		return false
	}
	request, err := http.NewRequestWithContext(r.Context(), r.Method, "http://store"+r.URL.RequestURI(), r.Body)
	if err == nil {
		var response *http.Response
		if response, err = g.store.Do(request); err == nil {
			defer response.Body.Close()
			w.WriteHeader(response.StatusCode)
			if _, err := io.Copy(w, response.Body); err != nil {
				panic(http.ErrAbortHandler) // an answer that is cut short would say that files are saved
			}
			return true
		}
	}
	http.Error(w, "the store doesn't answer", http.StatusBadGateway)
	return true
}

// serveSaved is the store's part. It says whether the call was one of them.
func (s *store) serveSaved(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, savedPrefix) {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxResultFrame+1))
	if err != nil || len(body) > maxResultFrame || r.Method != http.MethodPost {
		w.WriteHeader(http.StatusBadRequest)
		return true
	}
	offer := true
	var digests []digest
	switch r.URL.Path {
	case savedCache:
		digests, err = s.notCopied()
	case savedResult:
		digests, err = s.filesOf(r.Context(), body)
	case savedWaiting:
		offer = r.URL.RawQuery == "offer"
		if len(body)%digestSize != 0 {
			err = errMalformed
		}
		digests = parseDigests(body)
	default:
		err = errMalformed
	}
	if err != nil {
		log.Printf("store: which files are saved can't be told: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	var answer []byte
	for _, d := range digests {
		if s.waits(r.Context(), d, offer) {
			answer = binary.BigEndian.AppendUint64(append(answer, d.hash[:]...), uint64(d.size))
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
	_, _ = w.Write(answer)
	return true
}

// waits says whether a file isn't in the bucket yet and may still get there. One that is nowhere doesn't wait: this
// machine doesn't have it either.
func (s *store) waits(ctx context.Context, d digest, offer bool) bool {
	if d.size <= 0 || d.size > maxBlob { // never copied
		return false
	}
	if s.bad.has(d) {
		return true
	}
	if s.journal.has(d.hash, s.expireDays) {
		return false
	}
	for _, exec := range []bool{false, true} {
		f := file{d.hash, exec}
		if info, err := os.Lstat(filepath.Join(s.dir, f.name())); err == nil && info.Mode().IsRegular() && info.Size() == d.size {
			if offer {
				s.offer(f.name())
			}
			return true
		}
	}
	if s.breaker.isOpen() {
		return true
	}
	found, known := s.head(ctx, d)
	return !found && !known
}

// notCopied lists the files of the worker's cache that the journal doesn't have.
func (s *store) notCopied() ([]digest, error) {
	dir, err := os.Open(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var found []digest
	for {
		names, err := dir.Readdirnames(1024)
		for _, name := range names {
			f, ok := parseFile(name)
			if !ok || s.journal.has(f.hash, s.expireDays) {
				continue
			}
			if info, err := os.Lstat(filepath.Join(s.dir, name)); err == nil && info.Mode().IsRegular() {
				found = append(found, digest{f.hash, info.Size()})
			}
		}
		if err == io.EOF {
			return found, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// filesOf lists what an ActionResult names: output_files (2) with their digest (2), output_directories (3) with their
// tree_digest (3) and what the tree names, stdout_digest (6) and stderr_digest (8).
func (s *store) filesOf(ctx context.Context, result []byte) ([]digest, error) {
	var found []digest
	add := func(message []byte) (digest, bool) {
		hash, ok := parseHash(string(lengthField(message, 1)))
		size, _ := varintField(message, 2)
		// Of another hash function: nothing of it is ever copied.
		if !ok || size == 0 || size > maxBlob {
			return digest{}, false
		}
		d := digest{hash, int64(size)}
		found = append(found, d)
		return d, true
	}
	err := eachField(result, func(field uint64, value []byte) error {
		switch field {
		case 2:
			add(lengthField(value, 2))
		case 3:
			d, ok := add(lengthField(value, 3))
			if !ok {
				return nil
			}
			tree, err := s.readTree(ctx, d)
			if errors.Is(err, errNoObject) {
				return nil // it is nowhere, and so the result is of no use on any machine
			}
			if err != nil {
				return err
			}
			// Tree: root (1) and children (2), each a Directory with files (1), each with a digest (2).
			return eachField(tree, func(field uint64, directory []byte) error {
				if field != 1 && field != 2 {
					return nil
				}
				return eachField(directory, func(field uint64, node []byte) error {
					if field == 1 {
						add(lengthField(node, 2))
					}
					return nil
				})
			})
		case 6, 8:
			add(value)
		}
		return nil
	})
	return found, err
}

func (s *store) readTree(ctx context.Context, d digest) ([]byte, error) {
	if d.size > maxResultFrame {
		return nil, errMalformed
	}
	for _, exec := range []bool{false, true} {
		in, err := os.OpenFile(filepath.Join(s.dir, file{d.hash, exec}.name()), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		tree, err := io.ReadAll(io.LimitReader(in, d.size+1))
		in.Close()
		if err == nil && int64(len(tree)) == d.size {
			return tree, nil
		}
	}
	in, err := s.open(ctx, d, 0)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	return io.ReadAll(in)
}

// --- The command's side

// machineStatus is what `proxy machine ...` prints.
type machineStatus struct {
	Starting  bool   `json:"starting,omitempty"` // it doesn't answer yet
	Mode      string `json:"mode"`
	Boot      string `json:"boot"`
	Image     string `json:"image"` // as MAIN_IMAGE_ID
	Calls     int    `json:"calls"`
	Saved     bool   `json:"saved"`   // the files of every result it gave are in the bucket
	Unsaved   int    `json:"unsaved"` // files that it waits for
	Test      string `json:"test,omitempty"`
	TestError string `json:"test_error,omitempty"`
	Error     string `json:"error,omitempty"` // what was asked wasn't done
}

func (h *handover) status() machineStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	return machineStatus{
		Mode: h.mode, Boot: h.boot, Image: h.image, Calls: h.calls,
		Saved: h.mode != modeFree && h.flushed, Unsaved: h.unsaved, Test: h.testing, TestError: h.testSays,
	}
}

// runTest starts the self-test, unless it runs already.
func (h *handover) runTest() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.testing == "running" {
		return
	}
	h.testing, h.testSays = "running", ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), testLimit)
		defer cancel()
		err := h.test(ctx)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.testing = "pass"
		if err != nil {
			h.testing, h.testSays = "fail", err.Error()
		}
		log.Printf("handover: self-test: %s %s", h.testing, h.testSays)
	}()
}

// ServeHTTP is the control socket's.
func (h *handover) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.touched = h.now()
	h.mu.Unlock()
	var err error
	switch what := strings.TrimPrefix(r.URL.Path, "/"); what {
	case "status":
	case "test":
		h.runTest()
	case modeHold, modeFree:
		err = h.set(r.Context(), what, 0)
	case modeDrain:
		var seconds int
		if seconds, err = strconv.Atoi(r.URL.RawQuery); err == nil && seconds > 0 && seconds <= int(maxDrain/time.Second) {
			err = h.set(r.Context(), what, time.Duration(seconds)*time.Second)
		} else {
			err = errors.New("drain needs a number of seconds, at most two hours")
		}
	default:
		err = errors.New("unknown")
	}
	status := h.status()
	if err != nil {
		status.Error = err.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}

// listen opens the control socket. Without it the machine works, and can't be replaced this way.
func (h *handover) listen(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return err
	}
	go func() { log.Printf("handover: %v", http.Serve(listener, h)) }()
	return nil
}

// machine is `proxy machine status|test|hold|free|drain SECONDS`. It prints a machineStatus, also for a machine that
// has just started and doesn't answer yet.
func machine(socket string, args []string, out io.Writer) error {
	path := "/" + args[0]
	if len(args) > 1 {
		path += "?" + args[1]
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	response, err := client.Post("http://machine"+path, "", nil)
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" {
		return json.NewEncoder(out).Encode(machineStatus{Starting: true})
	}
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, err = io.Copy(out, response.Body)
	return err
}
