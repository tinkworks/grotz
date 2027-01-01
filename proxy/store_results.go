package main

// Action results in the bucket (#94): the part of `proxy store` that keeps them, for `proxy serve`
// (results_r2.go), which has a socket of its own here. A result is at ac/IMAGE/TENANT/ACTION, so it never
// reaches another image or another tenant.
//
// A result names files, and is worth nothing without them, so:
//
//   - It goes to the bucket only when every file that it names is there, those in its directories too. The
//     journal says so: a file gets into it once the bucket has taken or shown it. Until then the result waits
//     here.
//   - It is stored with the day of its oldest file. With a lifecycle rule, it is a miss from the day on which
//     that file counts as missing.
//
// Most results that Buildfarm lacks aren't here either, and a build would wait for each of them: actions wait for
// one another, so a question of 50 ms to the bucket takes seconds of a build. So the names of what is there are
// listed at the start, and only those are asked for. Until the list is whole, all are.
//
// Somebody can still empty the bucket by hand. Buildfarm looks for the files of each result before it
// gives it out, whatever is said here.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	resultsSocket     = "/run/grotz-results/socket"
	resultsSocketUser = 2003 // keycheck: who runs `proxy serve`
	resultsSocketEnv  = "STORE_RESULTS"
	imageIDFile       = "/etc/image-id" // the Dockerfile writes it

	maxResult     = 4 << 20 // of an object, which is a little more than its result
	maxTree       = 32 << 20
	maxNamedFiles = 200_000

	resultUploaders = 8
	maxWaiting      = 64 << 20 // bytes of results that wait for their files
	maxResultNames  = 1_000_000
)

// resultMark begins an object. Then come the day of the oldest file (2 bytes), a SHA-256 over the object's
// name, that day and the result, and the result.
const (
	resultMark = "grotzAC\x01"
	resultHead = len(resultMark) + 2 + sha256.Size
)

var errBadResult = errors.New("not a result that can be kept")

// resultStore is nil in a store that keeps no results.
type resultStore struct {
	s     *store
	image string

	lookLimit time.Duration // for a lookup, which a build waits for
	sweep     time.Duration // between two looks at what waits
	patience  time.Duration // for a result's files to be copied
	pause     time.Duration // without lookups, after breakerFailures in a row that took too long
	places    chan struct{}

	mu      sync.Mutex
	waiting map[string]*waitingResult // by the object's name
	size    int64
	late    int // lookups in a row
	resume  time.Time

	ready chan *waitingResult

	listLimit, listAgain time.Duration // for a part of the list, and before another try
	names                map[listedName]struct{}
	listed               bool // names has all that were there at the start

	hits, misses, bad, lookErrors, unasked, unlisted atomic.Int64
	uploaded, uploadErrors, dropped, outdated, odd   atomic.Int64
	lookTime                                         timeHistogram
}

// listedName is the start of the SHA-256 of an object's name.
type listedName [12]byte

func listedNameOf(key string) listedName {
	sum := sha256.Sum256([]byte(key))
	return listedName(sum[:12])
}

type waitingResult struct {
	key     string
	result  []byte
	files   []digest
	copied  int // so many of files are in the bucket
	since   time.Time
	tries   int
	sending bool
}

func (w *waitingResult) size() int64 { return int64(len(w.result)) + int64(len(w.files))*40 }

// readImageID is the name of this image in the bucket: a hash of the list of all that can change a result.
func readImageID(name string) (string, error) {
	text, err := os.ReadFile(name)
	if err != nil {
		return "", err
	}
	if len(text) == 0 {
		return "", errors.New(name + " is empty")
	}
	sum := sha256.Sum256(text)
	return hex.EncodeToString(sum[:]), nil
}

func newResultStore(s *store, image string) *resultStore {
	return &resultStore{
		s: s, image: image,
		lookLimit: 300 * time.Millisecond, sweep: 200 * time.Millisecond, patience: 30 * time.Minute, pause: 30 * time.Second,
		places: make(chan struct{}, 128), waiting: map[string]*waitingResult{}, ready: make(chan *waitingResult),
		listLimit: 10 * time.Second, listAgain: 30 * time.Second, names: map[listedName]struct{}{},
	}
}

func (r *resultStore) start() {
	go r.list()
	go r.sweeps()
	for range resultUploaders {
		go r.upload()
	}
}

// key names an object. A tenant that could lead out of its own place has none.
func (r *resultStore) key(tenant string, action digest) (string, bool) {
	if tenant != legacyTenant {
		owner, repo, _ := strings.Cut(tenant, "/")
		if !validTenant(tenant) || owner == "." || owner == ".." || repo == "." || repo == ".." {
			return "", false
		}
	}
	return "ac/" + r.image + "/" + tenant + "/" + strings.TrimPrefix(action.key(), "cas/"), true
}

// --- Lookups

// list asks the bucket for the names of this image's results. What another machine stores later isn't in it.
func (r *resultStore) list() {
	prefix := "ac/" + r.image + "/"
	failed := false
	for part, total := "", 0; r.s.breaker.wait(r.s.ctx); {
		ctx, cancel := context.WithTimeout(r.s.ctx, r.listLimit)
		names, next, err := r.s.bucket.List(ctx, prefix, part)
		cancel()
		if err != nil {
			if !failed && r.s.ctx.Err() == nil {
				log.Printf("store: the results in the bucket can't be listed, so it is asked for each: %v", err)
			}
			failed, part = true, "" // the next part may be known only for a while
			select {
			case <-time.After(r.listAgain):
				continue
			case <-r.s.ctx.Done():
				return
			}
		}
		if part == "" {
			total = 0
		}
		if total += len(names); total > maxResultNames {
			log.Print("store: too many results in the bucket to list, so it is asked for each")
			return
		}
		r.mu.Lock()
		for _, name := range names {
			r.names[listedNameOf(name)] = struct{}{}
		}
		r.listed = next == ""
		r.mu.Unlock()
		if part = next; part == "" {
			log.Printf("store: the bucket has %d results for this image", total)
			return
		}
	}
}

// mayBeThere is false for a result that the bucket doesn't have.
func (r *resultStore) mayBeThere(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.names[listedNameOf(key)]
	return ok || !r.listed
}

// setName notes that a result is there, or isn't.
func (r *resultStore) setName(key string, there bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !there {
		delete(r.names, listedNameOf(key))
	} else if len(r.names) < 2*maxResultNames {
		r.names[listedNameOf(key)] = struct{}{}
	} else {
		r.listed = false
	}
}

// look returns a result, or nil. It asks once and never waits for longer than lookLimit.
func (r *resultStore) look(ctx context.Context, key string) []byte {
	s := r.s
	if !r.mayBeThere(key) {
		r.unlisted.Add(1)
		return nil
	}
	if s.breaker.isOpen() || r.paused() {
		r.unasked.Add(1)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, r.lookLimit)
	defer cancel()
	select {
	case r.places <- struct{}{}:
		defer func() { <-r.places }()
	case <-ctx.Done():
		r.unasked.Add(1)
		return nil
	}
	began := time.Now()
	waiting := s.meter.begin(0, 0)
	var object []byte
	body, _, err := s.bucket.Get(ctx, key, 0)
	if err == nil {
		object, err = io.ReadAll(io.LimitReader(body, maxResult+1))
		body.Close()
	}
	waiting.end(len(object))
	took := time.Since(began)
	switch {
	case err == nil || errors.Is(err, errNoObject):
		s.breaker.ok(callResult)
		r.inTime(true)
		r.lookTime.observe(took)
	case ctx.Err() != nil:
		// Too late for a build is not yet trouble for reading files, so it doesn't open the breaker: lookups
		// alone pause. If the caller left, or this had to wait for a place, it says nothing of the bucket.
		r.lookErrors.Add(1)
		if took >= r.lookLimit*9/10 {
			r.inTime(false)
		}
		return nil
	default:
		r.lookErrors.Add(1)
		s.breaker.fail(callResult, err)
		return nil
	}
	if err != nil {
		r.misses.Add(1)
		r.setName(key, false)
		return nil
	}
	day, result, err := openResult(key, object)
	if err != nil {
		r.bad.Add(1)
		log.Printf("store: %s is no proper result, so it is a miss", key)
		return nil
	}
	if r.s.expireDays > 0 && !freshDay(day, r.s.expireDays) {
		r.outdated.Add(1)
		return nil
	}
	r.hits.Add(1)
	return result
}

// inTime counts lookups in a row that took too long.
func (r *resultStore) inTime(ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ok {
		r.late = 0
	} else if r.late++; r.late >= breakerFailures {
		r.late = 0
		r.resume = time.Now().Add(r.pause)
		log.Printf("store: the bucket answers too slowly for results, so it isn't asked for any for %s", r.pause)
	}
}

func (r *resultStore) paused() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().Before(r.resume)
}

// freshDay says whether a file that was stored on that day still counts as there: not in its last day, as
// in head.
func freshDay(day uint16, expireDays int) bool {
	return int(journalDay(time.Time{}))-int(day) < expireDays-1
}

func sealResult(key string, day uint16, result []byte) []byte {
	out := make([]byte, 0, resultHead+len(result))
	out = binary.BigEndian.AppendUint16(append(out, resultMark...), day)
	sum := resultSum(key, day, result)
	return append(append(out, sum[:]...), result...)
}

func resultSum(key string, day uint16, result []byte) [sha256.Size]byte {
	h := sha256.New()
	h.Write(binary.BigEndian.AppendUint16([]byte(key+"\n"), day))
	h.Write(result)
	return [sha256.Size]byte(h.Sum(nil))
}

// openResult takes an object apart, and checks that it is whole, belongs to this name and is a result.
func openResult(key string, object []byte) (day uint16, result []byte, err error) {
	if len(object) > maxResult || len(object) < resultHead || !bytes.HasPrefix(object, []byte(resultMark)) {
		return 0, nil, errBadResult
	}
	day = binary.BigEndian.Uint16(object[len(resultMark):])
	result = object[resultHead:]
	if resultSum(key, day, result) != [sha256.Size]byte(object[len(resultMark)+2:resultHead]) {
		return 0, nil, errBadResult
	}
	_, _, err = resultFiles(result)
	return day, result, err
}

// --- What a result names

// resultFiles returns the files that an ActionResult names, and its directories' Trees: output_files (2),
// output_directories (3), exit_code (4), stdout_digest (6), stderr_digest (8). It is an error if the action
// failed, or if the result says something in a way that this doesn't know.
func resultFiles(result []byte) (files, trees []digest, err error) { return listFiles(result, false) }

// listFiles is resultFiles, and with evenFailed takes the result of an action that failed too.
func listFiles(result []byte, evenFailed bool) (files, trees []digest, err error) {
	once := map[uint64]bool{}
	err = strictFields(result, func(f protoField) error {
		switch f.id {
		case 2, 3, 6, 8:
			if f.wire != 2 {
				return errMalformed
			}
		case 4:
			if f.wire != 0 {
				return errMalformed
			}
			if f.number != 0 && !evenFailed {
				return errBadResult
			}
		}
		switch f.id {
		case 4, 6, 8:
			if once[f.id] {
				return errDuplicate
			}
			once[f.id] = true
		}
		switch f.id {
		case 2: // OutputFile.digest (2)
			return addNamed(&files, f.bytes, 2)
		case 3: // OutputDirectory.tree_digest (3); root_directory_digest (5) is another form, which Buildfarm doesn't make
			other, err := pick(f.bytes, map[uint64]uint64{5: 2})
			if err != nil {
				return err
			}
			if len(other) > 0 {
				return errBadResult
			}
			return addNamed(&trees, f.bytes, 3)
		case 6, 8:
			return addDigest(&files, f.bytes)
		}
		return nil
	})
	return files, trees, err
}

// treeFiles returns the files of a Tree: root (1) and children (2), each a Directory with files (1), each with
// a digest (2).
func treeFiles(tree []byte) (files []digest, err error) {
	err = strictFields(tree, func(f protoField) error {
		if f.id != 1 && f.id != 2 {
			return nil
		}
		if f.wire != 2 {
			return errMalformed
		}
		return strictFields(f.bytes, func(f protoField) error {
			if f.id != 1 {
				return nil
			}
			if f.wire != 2 {
				return errMalformed
			}
			if len(files) > maxNamedFiles {
				return errBadResult
			}
			return addNamed(&files, f.bytes, 2)
		})
	})
	return files, err
}

// addNamed adds the digest that is a field of message, which must have it.
func addNamed(to *[]digest, message []byte, field uint64) error {
	found, err := pick(message, map[uint64]uint64{field: 2})
	if err != nil {
		return err
	}
	if _, ok := found[field]; !ok {
		return errBadResult
	}
	return addDigest(to, found[field].bytes)
}

// addDigest adds a Digest: hash (1) and size_bytes (2). An empty file is always there.
func addDigest(to *[]digest, message []byte) error {
	found, err := pick(message, map[uint64]uint64{1: 2, 2: 0})
	if err != nil {
		return err
	}
	size := found[2].number
	if size == 0 {
		return nil
	}
	hash, ok := parseHash(string(found[1].bytes))
	if !ok || size > maxBlob {
		return errBadResult
	}
	*to = append(*to, digest{hash, int64(size)})
	return nil
}

// --- Uploads

// namedFiles returns every file that a result names, those in its directories and their Trees too. files reads a Tree.
// A small result can name one large Tree many times: each is read once, and all of them have one limit.
func namedFiles(result []byte, evenFailed bool, files func(tree digest) ([]digest, error)) ([]digest, error) {
	found, trees, err := listFiles(result, evenFailed)
	read := map[digest]bool{}
	left := int64(maxTree)
	for _, tree := range trees {
		if err != nil || len(found) > maxNamedFiles {
			break
		}
		if read[tree] {
			continue
		}
		read[tree] = true
		if left -= tree.size; left < 0 {
			return nil, errBadResult
		}
		var inside []digest
		if inside, err = files(tree); err == nil {
			found = append(append(found, tree), inside...)
		}
	}
	if err == nil && len(found) > maxNamedFiles {
		err = errBadResult
	}
	return found, err
}

// offer takes a result that should go to the bucket, and says whether it will wait for its files here.
func (r *resultStore) offer(key string, result []byte) bool {
	files, err := namedFiles(result, false, r.readTree)
	if err != nil || len(result) > maxResult-resultHead {
		r.odd.Add(1)
		return false
	}
	w := &waitingResult{key: key, result: result, files: files, since: time.Now()}
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.waiting[key]
	size := r.size + w.size()
	if old != nil {
		size -= old.size()
	}
	if size > maxWaiting {
		r.dropped.Add(1)
		return false
	}
	r.waiting[key] = w // the newest counts
	r.size = size
	return true
}

// readTree reads a Tree from the worker's cache, where the action's end has just put it.
func (r *resultStore) readTree(d digest) ([]digest, error) {
	if d.size > maxTree {
		return nil, errBadResult
	}
	in, err := os.OpenFile(filepath.Join(r.s.dir, file{hash: d.hash}.name()), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	tree, err := io.ReadAll(io.LimitReader(in, d.size+1))
	if err != nil {
		return nil, err
	}
	if sha256.Sum256(tree) != d.hash {
		return nil, errCorrupt
	}
	return treeFiles(tree)
}

// remove ends the wait of a result, unless a newer one has taken its place.
func (r *resultStore) remove(w *waitingResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.waiting[w.key] == w {
		delete(r.waiting, w.key)
		r.size -= w.size()
	}
}

// hasFiles looks on from the first file that wasn't in the bucket the last time. It needs r.mu.
func (r *resultStore) hasFiles(w *waitingResult) bool {
	for w.copied < len(w.files) && r.s.journal.has(w.files[w.copied].hash, r.s.expireDays) {
		w.copied++
	}
	return w.copied == len(w.files)
}

// idle says whether nothing waits but for files.
func (r *resultStore) idle() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.waiting {
		if w.sending || r.hasFiles(w) {
			return false
		}
	}
	return true
}

func (r *resultStore) sweeps() {
	// Until then the journal can be that of a bucket that was emptied.
	select {
	case <-r.s.checked:
	case <-r.s.ctx.Done():
		return
	}
	for {
		var ready, late []*waitingResult
		r.mu.Lock()
		for _, w := range r.waiting {
			switch {
			case w.sending:
			case r.hasFiles(w):
				w.sending = true
				ready = append(ready, w)
			case time.Since(w.since) > r.patience: // a file was evicted before it was copied, for example
				late = append(late, w)
			}
		}
		r.mu.Unlock()
		for _, w := range late {
			r.dropped.Add(1)
			r.remove(w)
		}
		for _, w := range ready {
			select {
			case r.ready <- w:
			case <-r.s.ctx.Done():
				return
			}
		}
		select {
		case <-time.After(r.sweep):
		case <-r.s.ctx.Done():
			return
		}
	}
}

func (r *resultStore) upload() {
	for r.s.breaker.wait(r.s.ctx) {
		select {
		case w := <-r.ready:
			r.uploadOne(w)
		case <-r.s.ctx.Done():
			return
		}
	}
}

func (r *resultStore) uploadOne(w *waitingResult) {
	s := r.s
	// Again, all of them: the journal can have forgotten a file since.
	oldest, ok := s.journal.oldest(w.files, s.expireDays)
	if !ok {
		r.mu.Lock()
		w.copied, w.sending = 0, false
		r.mu.Unlock()
		return
	}
	object := sealResult(w.key, oldest, w.result)
	ctx, cancel := context.WithTimeout(s.ctx, 4*s.idleLimit)
	defer cancel()
	err := s.bucket.Put(ctx, w.key, bytes.NewReader(object), int64(len(object)), sha256.Sum256(object))
	if err == nil {
		s.breaker.ok(callPut)
		r.uploaded.Add(1)
		r.setName(w.key, true)
		r.remove(w)
		return
	}
	if s.ctx.Err() != nil {
		return
	}
	s.breaker.fail(callPut, err)
	r.mu.Lock()
	w.tries++
	w.sending = false
	tries := w.tries
	r.mu.Unlock()
	if tries == 3 {
		r.uploadErrors.Add(1)
		r.remove(w)
	}
}

// ServeHTTP answers `proxy serve`:
//
//	GET /ac/TENANT/HASH-SIZE   the result of that action, or 404
//	PUT /ac/TENANT/HASH-SIZE   a result to keep: 202, or 422 if it won't be
func (r *resultStore) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	name, ok := strings.CutPrefix(request.URL.Path, "/ac/")
	slash := strings.LastIndexByte(name, '/')
	if !ok || slash < 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	action, ok := parseActionName(name[slash+1:])
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	key, ok := r.key(name[:slash], action)
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch request.Method {
	case http.MethodGet:
		result := r.look(request.Context(), key)
		if result == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(result)
	case http.MethodPut:
		result, err := io.ReadAll(http.MaxBytesReader(w, request.Body, maxResult))
		if err != nil || !r.offer(key, result) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func parseActionName(name string) (digest, bool) {
	text, length, _ := strings.Cut(name, "-")
	hash, ok := parseHash(text)
	size, err := strconv.ParseInt(length, 10, 64)
	return digest{hash, size}, ok && err == nil && size > 0 && size <= maxAction
}

// numbers are for writeMetrics.
func (r *resultStore) numbers() []storeNumber {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	waiting := int64(len(r.waiting))
	r.mu.Unlock()
	return []storeNumber{
		{"grotz_store_results_asked_total", `{answer="hit"}`, "counter", r.hits.Load()},
		{"grotz_store_results_asked_total", `{answer="miss"}`, "counter", r.misses.Load()},
		{"grotz_store_results_asked_total", `{answer="unlisted"}`, "counter", r.unlisted.Load()},
		{"grotz_store_results_asked_total", `{answer="expired"}`, "counter", r.outdated.Load()},
		{"grotz_store_results_asked_total", `{answer="bad"}`, "counter", r.bad.Load()},
		{"grotz_store_results_asked_total", `{answer="error"}`, "counter", r.lookErrors.Load()},
		{"grotz_store_results_asked_total", `{answer="unasked"}`, "counter", r.unasked.Load()},
		{"grotz_store_result_uploads_total", `{result="ok"}`, "counter", r.uploaded.Load()},
		{"grotz_store_result_uploads_total", `{result="error"}`, "counter", r.uploadErrors.Load()},
		{"grotz_store_result_uploads_total", `{result="dropped"}`, "counter", r.dropped.Load()},
		{"grotz_store_result_uploads_total", `{result="unfit"}`, "counter", r.odd.Load()},
		{"grotz_store_results_waiting", "", "gauge", waiting},
	}
}
