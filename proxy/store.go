package main

// A second tier behind the worker's cache, in an S3 bucket such as Cloudflare R2 (#67). `proxy store`
// runs outside the network namespace, where the bucket can be reached, as its own user, and is the only
// process that gets the bucket's key. It does two things:
//
//   - It copies every file that the worker puts into its cache to the bucket, in the background.
//   - It answers `proxy delegate` (delegate.go), which is Buildfarm's read-only storage behind the cache,
//     over a Unix socket: which blobs the bucket has, and their bytes.
//
// It also keeps the results of actions there, for `proxy serve` (store_results.go).
//
// The bucket being slow, wrong or gone costs cache hits and never a build: every wait here has a limit,
// and past it a blob is "missing", so that Bazel uploads it again or runs the action again.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	storeUser     = 2007 // the Dockerfile makes these
	delegateUser  = 2008
	storeSocket   = "/run/grotz-store/socket"
	storeStateDir = "/data/store"
	workerCache   = "/data/worker/cache" // buildfarm.yml
	storePidEnv   = "STORE_PID"

	// Blobs up to this size are checked whole before their first byte is given out, if there is a place to
	// hold them (hold). Of any other only the end is held back until the check.
	wholeBlob = 4 << 20
	// More than a worker's cache takes (maxEntrySizeBytes, 2 GiB), and less than what one PUT may send.
	maxBlob = 4 << 30
)

// Tests set it, so as not to wait for the first scan.
const scanAfterEnv = "R2_SCAN_AFTER"

// The settings. All four of the first must be there; the last two are optional.
var storeSettings = []string{"R2_ENDPOINT", "R2_BUCKET", "R2_ACCESS_KEY_ID", "R2_SECRET_ACCESS_KEY", "R2_EXPIRE_DAYS", scanAfterEnv}

// startStore starts `proxy store` if the bucket is set, as its own user, with the bucket's key and
// nothing else. It returns the command's environment, without any of that, and with the child as
// STORE_PID. If it can't start, grotz runs without the second tier.
func startStore(environment []string) []string {
	var kept, child []string
	settings := map[string]bool{}
	for _, v := range environment {
		name, value, _ := strings.Cut(v, "=")
		if strings.HasPrefix(name, "R2_") {
			settings[name] = value != ""
			child = append(child, v)
			continue
		}
		if name == "PATH" || name == "SSL_CERT_FILE" || name == "SSL_CERT_DIR" {
			child = append(child, v)
		}
		kept = append(kept, v)
	}
	var missing []string
	for _, name := range storeSettings[:4] {
		if !settings[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		if len(missing) < 4 {
			log.Printf("store: no second tier without %s", strings.Join(missing, ", "))
		}
		return kept
	}
	pid, results, err := startStoreProcess(child)
	if err != nil {
		log.Printf("store: %v; no second tier", err)
		return kept
	}
	if results {
		kept = append(kept, resultsSocketEnv+"=yes")
	}
	return append(kept, storePidEnv+"="+strconv.Itoa(pid))
}

// openSocket makes a socket for the child. It is a file, so the other network namespace can reach it, and only
// the group gets into its directory: not the worker, and an action has another /run anyway
// (sandbox/main.go). Only the child keeps the file that is returned: when it is gone, callers are refused at once.
func openSocket(name string, group int) (*os.File, error) {
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0o710); err != nil {
		return nil, err
	}
	if err := errors.Join(os.Chmod(dir, 0o710), os.Chown(dir, 0, group)); err != nil {
		return nil, err
	}
	_ = os.Remove(name) // a container that is started again has the old one
	listener, err := net.Listen("unix", name)
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := errors.Join(os.Chown(name, 0, group), os.Chmod(name, 0o660)); err != nil {
		return nil, err
	}
	return listener.(*net.UnixListener).File()
}

// startStoreProcess returns the child's PID, and whether it keeps results too.
func startStoreProcess(environment []string) (pid int, results bool, err error) {
	self, err := os.Executable()
	if err != nil {
		return 0, false, err
	}
	file, err := openSocket(storeSocket, delegateUser)
	if err != nil {
		return 0, false, err
	}
	defer file.Close()
	files := []*os.File{file} // 3
	// A socket of its own: the delegate can't store a result, and `proxy serve` can't read a file.
	if second, err := openSocket(resultsSocket, resultsSocketUser); err != nil {
		log.Printf("store: %v; no results in the bucket", err)
	} else {
		defer second.Close()
		results = true
		files = append(files, second) // 4
		environment = append(environment, resultsSocketEnv+"=yes")
	}
	// Without this directory it only forgets, over a restart, what it has copied.
	if err := errors.Join(os.MkdirAll(storeStateDir, 0o700), os.Chown(storeStateDir, storeUser, storeUser)); err != nil {
		log.Printf("store: %v", err)
	}
	cmd := exec.Command(self, "store")
	cmd.Env = environment
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = files
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: storeUser, Gid: storeUser, Groups: []uint32{}}}
	if err := cmd.Start(); err != nil {
		return 0, false, err
	}
	return cmd.Process.Pid, results, nil
}

// storeMain is `proxy store`. On TERM it copies what is still waiting, for a while, and ends with 0.
func storeMain() error {
	bucket := &s3Bucket{
		Endpoint: os.Getenv("R2_ENDPOINT"), Bucket: os.Getenv("R2_BUCKET"), Region: "auto",
		KeyID: os.Getenv("R2_ACCESS_KEY_ID"), SecretKey: os.Getenv("R2_SECRET_ACCESS_KEY"),
	}
	if err := bucket.open(); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	s := newStore(bucket, workerCache, filepath.Join(storeStateDir, "uploaded"))
	if v := os.Getenv("R2_EXPIRE_DAYS"); v != "" {
		days, err := strconv.Atoi(v)
		if err != nil || days < 3 {
			return errors.New("store: R2_EXPIRE_DAYS must be a number of days, at least 3")
		}
		s.expireDays = days
	}
	if v := os.Getenv(scanAfterEnv); v != "" {
		after, err := time.ParseDuration(v)
		if err != nil || after < 0 {
			return fmt.Errorf("store: %s must be a duration, such as 5s", scanAfterEnv)
		}
		s.scanDelay = after
	}
	listener, err := net.FileListener(os.NewFile(3, "store"))
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if s.expireDays > 0 {
		log.Printf("store: the cache has a second tier; R2_EXPIRE_DAYS says that the bucket's lifecycle rule deletes objects after %d days, and must be right", s.expireDays)
	} else {
		log.Print("store: the cache has a second tier; without R2_EXPIRE_DAYS the bucket must have no lifecycle rule that deletes objects")
	}
	if os.Getenv(resultsSocketEnv) != "" {
		image, err := readImageID(imageIDFile)
		file := os.NewFile(4, "results")
		var socket net.Listener
		if err == nil {
			socket, err = net.FileListener(file)
		}
		file.Close() // FileListener has its own copy. With none left, `proxy serve` is refused at once.
		if err != nil {
			log.Printf("store: %v; no results in the bucket", err)
		} else {
			s.results = newResultStore(s, image)
			go func() { log.Printf("store: %v", http.Serve(socket, s.results)) }()
		}
	}
	terminated := make(chan os.Signal, 1)
	signal.Notify(terminated, syscall.SIGTERM, syscall.SIGINT)
	signal.Ignore(syscall.SIGHUP)
	s.start()
	go func() { log.Printf("store: %v", http.Serve(listener, s)) }()
	<-terminated
	s.stop(flushLimit)
	return nil
}

// flushLimit is less than the 15 s that start.sh gives it.
const flushLimit = 12 * time.Second

// digest names a blob. Only SHA-256 is stored.
type digest struct {
	hash [sha256.Size]byte
	size int64
}

func (d digest) key() string { return fmt.Sprintf("cas/%x-%d", d.hash, d.size) }

func parseHash(s string) (hash [sha256.Size]byte, ok bool) {
	if len(s) != 2*len(hash) || strings.ToLower(s) != s {
		return hash, false
	}
	_, err := hex.Decode(hash[:], []byte(s))
	return hash, err == nil
}

// store is the whole of `proxy store`. Its limits are fields so that tests can shorten them.
type store struct {
	bucket     *s3Bucket
	dir        string // the worker's cache
	expireDays int    // the bucket's lifecycle rule deletes objects this old; 0: it has none

	headLimit  time.Duration // for one HEAD
	batchLimit time.Duration // for a whole question, plus 1 ms for each blob in it, up to batchMost
	batchMost  time.Duration
	idleLimit  time.Duration // for a PUT to move on, four times this
	readIdle   time.Duration // for a GET to move on
	readLimit  time.Duration // for a whole read: the worker has a minute for all inputs of an action
	tries      int           // for a read
	slack      time.Duration // how far a read may be behind minRate
	patience   time.Duration // a caller that leaves a read after waiting so long for the bucket gave up on it
	holdLimit  time.Duration // for a place to hold a blob whole
	scanDelay  time.Duration // after the start: builds first
	scanEvery  time.Duration // at least this between two scans

	breaker *breaker
	meter   *meter
	suspect atomic.Pointer[digest] // the last blob that couldn't be read, which shows when that has changed
	untrue  atomic.Bool            // the breaker opened because of broken promises: an answer alone shows nothing
	journal *journal
	checked chan struct{} // closed when the journal is known to fit the bucket, or nothing is known of it
	results *resultStore  // nil: it keeps none
	present *memory       // a HEAD or a PUT has just said that it is there
	told    *promises     // what missing said is there, for as long as an action can wait for its reads
	bad     *memory       // it couldn't be read, whatever a HEAD says
	heads   chan struct{}
	small   chan struct{} // a place for each blob of up to smallRead that is held whole
	large   chan struct{} // and of up to wholeBlob

	queue   chan file // new files
	repair  chan file // what a scan found
	scan    chan struct{}
	pace    pacer
	mu      sync.Mutex
	copying map[[sha256.Size]byte]bool
	active  atomic.Int64
	ctx     context.Context
	cancel  context.CancelFunc
	noScan  context.Context
	endScan context.CancelFunc

	count storeCounters
}

const (
	smallRead  = 256 << 10
	uploaders  = 16
	queueSize  = 1 << 16
	uploadRate = 64 << 20 // bytes a second, so that a build keeps the disk and the network
	// Bytes a second that each read must bring, or any byte now and then would keep it going for hours.
	minRate = 1 << 20
)

func newStore(bucket *s3Bucket, dir, journalPath string) *store {
	s := &store{
		bucket: bucket, dir: dir,
		headLimit: 500 * time.Millisecond, batchLimit: 500 * time.Millisecond, batchMost: 3 * time.Second,
		idleLimit: 4 * time.Second, readIdle: 2 * time.Second, readLimit: 25 * time.Second, tries: 3,
		slack: 5 * time.Second, patience: 10 * time.Second, holdLimit: 250 * time.Millisecond,
		scanDelay: 30 * time.Second, scanEvery: 5 * time.Minute,
		journal: openJournal(journalPath, bucket.Endpoint+"/"+bucket.Bucket),
		// Short, so that an object that is deleted is not called present for long.
		present: newMemory(30*time.Second, 200_000),
		told:    newPromises(promiseLife, 200_000),
		bad:     newMemory(time.Minute, 50_000),
		heads:   make(chan struct{}, 128),
		small:   make(chan struct{}, 128), // at most 32 MiB
		large:   make(chan struct{}, 32),  // at most 128 MiB
		queue:   make(chan file, queueSize),
		repair:  make(chan file),
		scan:    make(chan struct{}, 1),
		pace:    pacer{rate: uploadRate},
		copying: map[[sha256.Size]byte]bool{},
		checked: make(chan struct{}),
	}
	s.breaker = newBreaker(s.probe)
	s.meter = newMeter(s.breaker)
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.noScan, s.endScan = context.WithCancel(s.ctx)
	return s
}

func (s *store) start() {
	go s.breaker.run(s.ctx)
	go s.watch()
	go s.scans()
	for range uploaders {
		go s.copyFiles()
	}
	if s.results != nil {
		s.results.start()
	}
}

// stop copies what is waiting for at most limit.
func (s *store) stop(limit time.Duration) {
	s.endScan()
	deadline := time.Now().Add(limit)
	quiet := 0
	for time.Now().Before(deadline) && !s.breaker.isOpen() && quiet < 4 {
		// Twice in a row, because the kernel may still be telling about the last files.
		if len(s.queue) == 0 && s.active.Load() == 0 && s.results.idle() {
			quiet++
		} else {
			quiet = 0
		}
		time.Sleep(50 * time.Millisecond)
	}
	left := len(s.queue) + int(s.active.Load())
	s.cancel()
	s.journal.close()
	log.Printf("store: stopped, %d files copied, %d left for the next start", s.count.uploaded.Load(), left)
}

// --- Questions and reads

// missing says for each blob whether it can't be read from the bucket. "Present" needs a HEAD that said
// so just now; whatever isn't known in time is missing.
func (s *store) missing(ctx context.Context, digests []digest) []bool {
	missing := make([]bool, len(digests))
	var ask []int
	for i, d := range digests {
		switch {
		case d.size == 0:
		case d.size < 0 || d.size > maxBlob || s.bad.has(d) || !s.meter.fits(d.size):
			missing[i] = true
		default:
			missing[i] = true
			ask = append(ask, i)
		}
	}
	defer func() {
		for _, m := range missing {
			if m {
				s.count.missing.Add(1)
			} else {
				s.count.present.Add(1)
			}
		}
	}()
	if s.breaker.isOpen() {
		s.count.unasked.Add(int64(len(ask)))
		return missing
	}
	var rest []int
	for _, i := range ask {
		if s.present.has(digests[i]) {
			missing[i] = false
		} else {
			rest = append(rest, i)
		}
	}
	budget := min(s.batchLimit+time.Duration(len(rest))*time.Millisecond, max(s.batchMost, s.batchLimit))
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var next, asked atomic.Int64
	var wait sync.WaitGroup
	for range min(len(rest), cap(s.heads)) {
		wait.Go(func() {
			for {
				n := int(next.Add(1)) - 1
				if n >= len(rest) || s.breaker.isOpen() {
					return
				}
				select {
				case s.heads <- struct{}{}:
				case <-ctx.Done():
					return
				}
				d := digests[rest[n]]
				found, known := s.head(ctx, d)
				<-s.heads
				if known {
					asked.Add(1)
				}
				if found && !s.meter.promise(d.size) {
					s.present.drop(d) // or the next question would call it present
					found = false
				}
				missing[rest[n]] = !found
			}
		})
	}
	wait.Wait()
	s.count.unasked.Add(int64(len(rest)) - asked.Load())
	if s.breaker.isOpen() { // by now: no read would be let through
		for _, i := range ask {
			missing[i] = true
		}
		return missing
	}
	broken := s.breaker.brokenSoFar()
	for _, i := range ask {
		if !missing[i] {
			s.told.add(digests[i], broken)
		}
	}
	return missing
}

// head asks for one blob. known is false if there was no answer.
func (s *store) head(ctx context.Context, d digest) (found, known bool) {
	began := time.Now()
	ctx, cancel := context.WithTimeout(ctx, s.headLimit)
	defer cancel()
	waiting := s.meter.begin(0, 0)
	object, err := s.bucket.Head(ctx, d.key())
	waiting.end(0)
	took := time.Since(began)
	switch {
	case err == nil:
	case errors.Is(err, errNoObject):
		s.breaker.ok(callHead)
		s.count.headTime.observe(took)
		s.forgetCopy(d)
		return false, true
	case ctx.Err() != nil && took < s.headLimit*9/10:
		return false, false // the whole question ran out of time, or the caller left: says nothing of R2
	default:
		s.breaker.fail(callHead, err)
		return false, false
	}
	s.breaker.ok(callHead)
	s.count.headTime.observe(took)
	if object.Size >= 0 && object.Size != d.size {
		s.journal.forget(d.hash) // so that its file replaces it
		return false, true
	}
	// Not for long enough to be read.
	if s.expireDays > 0 && !object.Modified.IsZero() && time.Since(object.Modified) > time.Duration(s.expireDays-1)*24*time.Hour {
		return false, true
	}
	s.present.add(d)
	s.journal.add(d.hash, object.Modified)
	return true, true
}

// forgetCopy is for a blob that the bucket doesn't have: if it was copied once, its file is copied again.
// The journal knows no sizes. If the file has another size, it's the question that was wrong.
func (s *store) forgetCopy(d digest) {
	if !s.journal.has(d.hash, 0) {
		return
	}
	for _, exec := range []bool{false, true} {
		info, err := os.Lstat(filepath.Join(s.dir, file{d.hash, exec}.name()))
		if err == nil && info.Size() != d.size {
			return
		}
	}
	s.journal.forget(d.hash)
}

var errCorrupt = errors.New("the bytes don't have the hash they are stored under")
var errSlow = errors.New("the bucket sends too slowly")
var errLeft = errors.New("the caller left")

// open returns a blob from an offset on. The reader never gives out the last byte of a blob whose hash is
// wrong; of one that is held whole, not even the first. An error is a miss.
func (s *store) open(ctx context.Context, d digest, offset int64) (io.ReadCloser, error) {
	if d.size <= 0 || d.size > maxBlob || offset < 0 || offset > d.size {
		s.count.misses.Add(1)
		return nil, errNoObject
	}
	if s.bad.has(d) {
		s.count.misses.Add(1)
		s.promiseBroken(d, false)
		return nil, errNoObject
	}
	if s.breaker.isOpen() {
		s.promiseBroken(d, false)
		// Remembered like any failed read: the breaker can close before the build asks again.
		return nil, s.unreadable(ctx, d, errors.New("the bucket isn't asked now"), 0)
	}
	if free := s.hold(ctx, d); free != nil {
		whole, err := s.openWhole(ctx, d)
		if err != nil {
			free()
			return nil, err
		}
		return &heldBlob{bytes.NewReader(whole[offset:]), free}, nil
	}
	source := s.source(ctx, d)
	r := &blobReader{s: s, d: d, source: source, checked: source.verified()}
	if _, err := io.CopyN(io.Discard, r, offset); err != nil {
		r.Close()
		return nil, err // r has counted it
	}
	return r, nil
}

// hold takes a place in memory for a blob, until free is called. Without one, because the blob is too large
// or slow callers have all places, the blob goes through as it comes, so no caller waits for another.
func (s *store) hold(ctx context.Context, d digest) (free func()) {
	if d.size > wholeBlob {
		return nil
	}
	places := s.large
	if d.size <= smallRead {
		places = s.small
	}
	limit := time.NewTimer(s.holdLimit)
	defer limit.Stop()
	select {
	case places <- struct{}{}:
		return sync.OnceFunc(func() { <-places })
	case <-limit.C:
	case <-ctx.Done():
	}
	return nil
}

// heldBlob keeps its place until the caller has taken it.
type heldBlob struct {
	io.Reader
	free func()
}

func (h *heldBlob) Close() error {
	h.Reader = nil
	h.free()
	return nil
}

func (s *store) openWhole(ctx context.Context, d digest) ([]byte, error) {
	source := s.source(ctx, d)
	defer source.Close()
	whole := make([]byte, d.size)
	if _, err := io.ReadFull(source.verified(), whole); err != nil {
		return nil, s.unreadable(ctx, d, err, source.waited)
	}
	s.readWhole(d, source.modified)
	return whole, nil
}

// readWhole is for a blob that arrived and has the right hash. The worker will store it, and it needn't
// be copied back. modified is when the object was stored: a lifecycle rule counts from there.
func (s *store) readWhole(d digest, modified time.Time) {
	s.breaker.ok(callGet)
	s.journal.add(d.hash, modified)
	s.count.hits.Add(1)
	s.count.readBytes.Add(d.size)
}

// unreadable counts a failed read, and keeps the blob from being called present for a while. waited is how
// long the bucket took. A caller that leaves says nothing of the bucket, unless it had waited for long: then
// the next one would fare the same.
func (s *store) unreadable(ctx context.Context, d digest, err error, waited time.Duration) error {
	corrupt, gone := errors.Is(err, errCorrupt), errors.Is(err, errNoObject)
	switch {
	case corrupt:
		s.count.corrupt.Add(1)
		// Not deleted: another reader of the same object could come to this later, and would delete the
		// good copy that has replaced it. That copy is what ends it, since the journal forgets this one.
		log.Printf("store: %s is corrupt in the bucket; it is missing until it is copied again", d.key())
	case gone:
		s.count.misses.Add(1)
	case (errors.Is(err, errLeft) || errors.Is(ctx.Err(), context.Canceled)) && waited < s.patience:
		return err
	default:
		s.count.readErrors.Add(1)
		if waited > 0 { // otherwise it wasn't even asked for
			s.suspect.Store(&d)
		}
	}
	first := s.avoid(d)
	switch {
	case (gone || corrupt) && s.promiseBroken(d, first):
	case gone, corrupt && !first: // one damaged object that many read at once is one failure
	default:
		s.meter.failed(waited >= s.readLimit)
	}
	if corrupt {
		s.journal.forget(d.hash)
	} else if gone {
		s.forgetCopy(d)
	}
	return err
}

// promiseBroken is for a read that failed: if a build was told that the blob is there, that is the bucket's
// failure, and else this says false. first is whether the blob has only now been found to be missing or wrong.
func (s *store) promiseBroken(d digest, first bool) bool {
	then, ok := s.told.get(d)
	if ok && s.breaker.broken(then, first) {
		s.untrue.Store(true)
		s.present.forget() // what else it promised is worth no more
	}
	return ok
}

// avoid makes a blob missing for a while, so that the next question about it has Bazel upload it. It says
// whether it wasn't already.
func (s *store) avoid(d digest) bool {
	s.present.drop(d)
	return s.bad.add(d)
}

// blobReader is a blob on its way, of which no more than a part is in memory.
type blobReader struct {
	s       *store
	d       digest
	source  *resumed
	checked *verified
	done    bool
}

func (r *blobReader) Read(p []byte) (int, error) {
	n, err := r.checked.Read(p)
	if !r.done && err != nil && err != io.EOF {
		r.done = true
		_ = r.s.unreadable(r.source.ctx, r.d, err, r.source.waited)
	} else if !r.done && err == nil && r.checked.left == 0 {
		r.done = true
		r.s.readWhole(r.d, r.source.modified)
	}
	return n, err
}

func (r *blobReader) Close() error {
	if !r.done {
		r.done = true
		_ = r.s.unreadable(r.source.ctx, r.d, errLeft, r.source.waited)
	}
	return r.source.Close()
}

// verified passes bytes on and hashes them. The read that brings the last of them fails if the hash is
// wrong, and gives out nothing.
type verified struct {
	src  io.Reader
	hash hash.Hash
	want [sha256.Size]byte
	left int64
	err  error
}

func (v *verified) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	if v.left == 0 {
		return 0, io.EOF
	}
	n, err := v.src.Read(p[:min(int64(len(p)), v.left)])
	v.hash.Write(p[:n])
	v.left -= int64(n)
	if v.left == 0 {
		if [sha256.Size]byte(v.hash.Sum(nil)) != v.want {
			v.err = errCorrupt
			return 0, v.err
		}
		return n, nil
	}
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	v.err = err
	return n, err
}

// resumed reads an object, and goes on from where it was when a connection ends or stands still. It ends
// when the bucket is too slow.
type resumed struct {
	s    *store
	ctx  context.Context
	d    digest
	at   int64
	used int // tries
	body io.ReadCloser
	stop context.CancelFunc
	// When the object was stored.
	modified time.Time
	idle     *time.Timer
	// Time spent waiting for the bucket, and not for the caller: all of it, and how much may still go by.
	// Each byte adds to the second at minRate, up to slack, so a fast start pays for no standstill.
	waited, spare time.Duration
}

func (s *store) source(ctx context.Context, d digest) *resumed {
	return &resumed{s: s, ctx: ctx, d: d, spare: s.slack}
}

func (r *resumed) verified() *verified {
	return &verified{src: r, hash: sha256.New(), want: r.d.hash, left: r.d.size}
}

// limit is for one wait for the bucket, and took notes what came of it.
func (r *resumed) limit() time.Duration {
	return min(r.s.readIdle, r.spare, r.s.readLimit-r.waited)
}

func (r *resumed) tooSlow() bool { return r.limit() <= 0 }

func (r *resumed) took(since time.Time, n int) {
	took := time.Since(since)
	r.waited += took
	r.spare = min(r.s.slack, r.spare-took+time.Duration(n)*time.Second/minRate)
}

func (r *resumed) connect() error {
	for {
		r.used++
		began := time.Now()
		ctx, end := context.WithCancel(r.ctx)
		// When the breaker opens, what is under way ends: the worker would wait for each of them.
		detach := context.AfterFunc(r.s.breaker.round(), end)
		cancel := func() { detach(); end() }
		idle := time.AfterFunc(r.limit(), cancel)
		waiting := r.s.meter.begin(r.waited, r.at)
		body, object, err := r.s.bucket.Get(ctx, r.d.key(), r.at)
		waiting.end(0)
		idle.Stop()
		r.took(began, 0)
		if err == nil && object.Size >= 0 && object.Size != r.d.size-r.at {
			body.Close()
			err = errCorrupt
		}
		if err == nil {
			r.s.count.getTime.observe(time.Since(began))
			r.body, r.stop, r.idle, r.modified = body, cancel, idle, object.Modified
			return nil
		}
		cancel()
		if errors.Is(err, errCorrupt) || errors.Is(err, errNoObject) {
			r.s.breaker.answered(callGet)
			return err
		}
		if r.tooSlow() {
			err = errSlow
		}
		if !r.again(err) {
			return err
		}
	}
}

// again notes a failure and says whether to try once more.
func (r *resumed) again(err error) bool {
	if errors.Is(r.ctx.Err(), context.Canceled) {
		return false
	}
	r.s.breaker.fail(callGet, err)
	return r.ctx.Err() == nil && !r.tooSlow() && r.used < r.s.tries && !r.s.breaker.isOpen()
}

func (r *resumed) Read(p []byte) (int, error) {
	for {
		if r.body == nil {
			if err := r.connect(); err != nil {
				return 0, err
			}
		}
		err := errSlow
		if !r.tooSlow() {
			began := time.Now()
			r.idle.Reset(r.limit())
			var n int
			waiting := r.s.meter.begin(r.waited, r.at)
			n, err = r.body.Read(p)
			waiting.end(n)
			r.idle.Stop()
			r.took(began, n)
			r.at += int64(n)
			if n > 0 || err == nil {
				return n, nil // an error comes again with the next read
			}
			if r.at == r.d.size {
				return 0, io.EOF
			}
			if r.tooSlow() {
				err = errSlow
			}
		}
		r.Close()
		if !r.again(err) {
			return 0, err
		}
	}
}

func (r *resumed) Close() error {
	if r.body != nil {
		r.stop()
		r.body.Close()
		r.body = nil
	}
	return nil
}

// ServeHTTP answers the delegate:
//
//	POST /missing             32 bytes of hash and 8 of size for each blob; a byte for each, 1: missing
//	GET /blob/HASH/SIZE?N     the blob from byte N on, or 404
//	POST /avoid               a blob, as above, that the delegate couldn't give out: it is missing for a while
//	POST /avoid?late          the same, because the store took too long
//	GET /metrics              counters, in Prometheus's text format
func (s *store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.serveSaved(w, r) {
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/missing":
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body)%digestSize != 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		digests := parseDigests(body)
		answer := make([]byte, len(digests))
		for i, missing := range s.missing(r.Context(), digests) {
			if missing {
				answer[i] = 1
			}
		}
		_, _ = w.Write(answer)
	case r.Method == http.MethodPost && r.URL.Path == "/avoid":
		body, err := io.ReadAll(io.LimitReader(r.Body, digestSize+1))
		if err != nil || len(body) != digestSize {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.avoid(parseDigests(body)[0])
		if r.URL.RawQuery == "late" {
			s.meter.failed(true)
			s.count.readErrors.Add(1) // the call itself ended as if the caller had left
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/blob/"):
		name, length, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/blob/"), "/")
		hash, ok := parseHash(name)
		size, sizeErr := strconv.ParseInt(length, 10, 64)
		offset, offsetErr := strconv.ParseInt(r.URL.RawQuery, 10, 64)
		if !ok || sizeErr != nil || offsetErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		blob, err := s.open(r.Context(), digest{hash, size}, offset)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		defer blob.Close()
		// What fails at once is a 404, and after that the headers are out: a call that ends without them
		// looks like a store that is gone.
		buffer := make([]byte, min(size, 64<<10))
		n, err := blob.Read(buffer)
		if err != nil && err != io.EOF {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(size-offset, 10))
		w.Header().Set("Content-Type", "application/octet-stream")
		_, err = w.Write(buffer[:n])
		if err == nil && int64(n) < size-offset {
			err = http.NewResponseController(w).Flush()
		}
		if err == nil {
			_, err = io.CopyBuffer(struct{ io.Writer }{w}, struct{ io.Reader }{blob}, buffer)
		}
		if err != nil {
			panic(http.ErrAbortHandler) // so that the delegate sees that it is cut short
		}
	case r.Method == http.MethodGet && r.URL.Path == "/metrics":
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		s.writeMetrics(w)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

const digestSize = sha256.Size + 8

func parseDigests(body []byte) []digest {
	digests := make([]digest, len(body)/digestSize)
	for i := range digests {
		record := body[i*digestSize:]
		copy(digests[i].hash[:], record)
		digests[i].size = int64(binary.BigEndian.Uint64(record[sha256.Size:]))
	}
	return digests
}

// --- Copying

// file is a file of the cache: HASH, or HASH_exec for one that can be run.
type file struct {
	hash [sha256.Size]byte
	exec bool
}

// parseFile knows the cache's finished files from the rest: HASH.UUID is being written, HASH_dir is a
// directory of links, HASH_removed is being deleted, and other hash functions are blake3_HASH and so on.
func parseFile(name string) (file, bool) {
	name, exec := strings.CutSuffix(name, "_exec")
	hash, ok := parseHash(name)
	return file{hash, exec}, ok
}

func (f file) name() string {
	if f.exec {
		return hex.EncodeToString(f.hash[:]) + "_exec"
	}
	return hex.EncodeToString(f.hash[:])
}

// offer queues a new file, or drops it if the queue is full. A scan finds it later.
func (s *store) offer(name string) {
	f, ok := parseFile(name)
	if !ok || s.journal.has(f.hash, s.expireDays) {
		return
	}
	select {
	case s.queue <- f:
	default:
		s.count.dropped.Add(1)
		s.wantScan()
	}
}

func (s *store) wantScan() {
	select {
	case s.scan <- struct{}{}:
	default:
	}
}

// copyFiles copies new files, and what a scan found while there are none.
func (s *store) copyFiles() {
	for {
		if !s.breaker.wait(s.ctx) {
			return
		}
		var f file
		select {
		case f = <-s.queue:
		default:
			select {
			case f = <-s.queue:
			case f = <-s.repair:
			case <-s.ctx.Done():
				return
			}
		}
		s.active.Add(1)
		s.copyOnce(f)
		s.active.Add(-1)
	}
}

// copyOnce copies a file unless its blob is there or on its way: a blob can have two files, HASH and
// HASH_exec.
func (s *store) copyOnce(f file) {
	s.mu.Lock()
	if s.copying[f.hash] || s.journal.has(f.hash, s.expireDays) {
		s.mu.Unlock()
		return
	}
	s.copying[f.hash] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.copying, f.hash)
		s.mu.Unlock()
	}()
	err := s.copyFile(f)
	if errors.Is(err, fs.ErrNotExist) {
		f.exec = !f.exec // the other one may still be there
		err = s.copyFile(f)
	}
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		s.count.gone.Add(1) // evicted
	case errors.Is(err, errCorrupt):
		s.count.corruptFiles.Add(1)
		log.Printf("store: the cache's file %s doesn't have its hash and is not copied", f.name())
	case errors.Is(err, errSkip):
		s.count.skipped.Add(1)
	default:
		s.count.uploadErrors.Add(1)
		s.wantScan()
	}
}

var errSkip = errors.New("not a file to copy")

func (s *store) copyFile(f file) error {
	// Once open, it can be read to its end even if the worker evicts it meanwhile.
	in, err := os.OpenFile(filepath.Join(s.dir, f.name()), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxBlob {
		return errSkip
	}
	d := digest{f.hash, info.Size()}
	for try := 1; ; try++ {
		began := time.Now()
		ctx, cancel := context.WithCancel(s.ctx)
		idle := time.AfterFunc(4*s.idleLimit, cancel) // a PUT also waits for the bucket to store it
		// The last bytes go out only if the hash is right, so a wrong file never becomes an object.
		// A reader of its own for each try: net/http can still be reading the last one.
		body := &pacedReader{s: s, ctx: ctx, idle: idle, r: &verified{
			src: io.NewSectionReader(in, 0, d.size), hash: sha256.New(), want: d.hash, left: d.size}}
		err = s.bucket.Put(ctx, d.key(), body, d.size, d.hash)
		idle.Stop()
		cancel()
		switch {
		case err == nil:
			s.breaker.ok(callPut)
			s.bad.drop(d)
			s.present.add(d)
			s.journal.add(d.hash, time.Time{})
			s.count.uploaded.Add(1)
			s.count.uploadBytes.Add(d.size)
			s.count.sizes.observe(float64(d.size))
			s.count.putTime.observe(time.Since(began))
			return nil
		case body.broken.Load():
			return errCorrupt // or cut short, or unreadable: not a file to keep
		case s.ctx.Err() != nil:
			return err
		}
		s.breaker.fail(callPut, err)
		if try == 2 || s.breaker.isOpen() {
			return err
		}
	}
}

// pacedReader keeps the uploads together below uploadRate, and its timer from ending one that moves on.
type pacedReader struct {
	r      io.Reader
	s      *store
	ctx    context.Context
	idle   *time.Timer
	broken atomic.Bool // the file, not the bucket, is why the PUT failed
}

func (p *pacedReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if err != nil && err != io.EOF {
		p.broken.Store(true)
	}
	p.s.pace.wait(p.ctx, n)
	if p.ctx.Err() == nil {
		p.idle.Reset(4 * p.s.idleLimit)
	}
	return n, err
}

// pacer spreads bytes over time.
type pacer struct {
	rate float64 // bytes a second
	mu   sync.Mutex
	next time.Time
}

func (p *pacer) wait(ctx context.Context, n int) {
	p.mu.Lock()
	now := time.Now()
	if p.next.Before(now) {
		p.next = now
	}
	delay := p.next.Sub(now)
	p.next = p.next.Add(time.Duration(float64(n) / p.rate * float64(time.Second)))
	p.mu.Unlock()
	if delay > time.Millisecond {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
		}
	}
}

// watch offers every file that gets its final name. start.sh can empty the cache after this has started,
// and the worker makes the directory, so it waits for the directory, and again when that is deleted.
func (s *store) watch() {
	for s.ctx.Err() == nil {
		if err := s.watchDir(); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("store: watching the cache: %v", err)
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-s.ctx.Done():
		}
	}
}

func (s *store) watchDir() error {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return os.NewSyscallError("inotify_init1", err)
	}
	events := os.NewFile(uintptr(fd), "inotify")
	defer events.Close()
	// The worker renames a file when it is whole, or makes a link where it can't.
	const mask = syscall.IN_MOVED_TO | syscall.IN_CREATE | syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF | syscall.IN_ONLYDIR
	if _, err := syscall.InotifyAddWatch(fd, s.dir, mask); err != nil {
		return &os.PathError{Op: "inotify_add_watch", Path: s.dir, Err: err}
	}
	stop := context.AfterFunc(s.ctx, func() { events.Close() })
	defer stop()
	s.wantScan() // for what was there before
	buffer := make([]byte, 64<<10)
	for {
		n, err := events.Read(buffer)
		if err != nil {
			if s.ctx.Err() != nil {
				return nil
			}
			return err
		}
		for b := buffer[:n]; len(b) >= syscall.SizeofInotifyEvent; {
			mask := binary.NativeEndian.Uint32(b[4:])
			end := syscall.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(b[12:]))
			name := string(bytes.TrimRight(b[syscall.SizeofInotifyEvent:end], "\x00"))
			b = b[end:]
			switch {
			case mask&syscall.IN_Q_OVERFLOW != 0:
				s.count.dropped.Add(1)
				s.wantScan()
			case mask&(syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF|syscall.IN_IGNORED) != 0:
				return nil
			case mask&syscall.IN_ISDIR == 0:
				s.offer(name)
			}
		}
	}
}

// scans looks for files that were never copied: those of before this process, and those that were
// dropped or failed. It reads the names in the cache and nothing of the files, and compares them with
// the journal, so it asks the bucket nothing.
func (s *store) scans() {
	sleep := func(d time.Duration) bool {
		select {
		case <-time.After(d):
			return true
		case <-s.noScan.Done():
			return false
		}
	}
	s.checkJournal()
	close(s.checked)
	if !sleep(s.scanDelay) {
		return
	}
	for {
		select {
		case <-s.scan:
		case <-s.noScan.Done():
			return
		}
		if !s.breaker.wait(s.noScan) {
			return
		}
		found, err := s.scanOnce()
		if err != nil && !errors.Is(err, fs.ErrNotExist) && s.noScan.Err() == nil {
			log.Printf("store: looking for files that were not copied: %v", err)
		}
		if found > 0 {
			log.Printf("store: %d files were not copied before", found)
		}
		if !sleep(s.scanEvery) {
			return
		}
	}
}

func (s *store) scanOnce() (found int, err error) {
	s.count.scans.Add(1)
	dir, err := os.Open(s.dir)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	for {
		names, err := dir.Readdirnames(1024)
		for _, name := range names {
			f, ok := parseFile(name)
			if !ok || s.journal.has(f.hash, s.expireDays) {
				continue
			}
			select {
			case s.repair <- f: // waits until nothing new is waiting
				found++
			case <-s.noScan.Done():
				return found, nil
			}
		}
		if err == io.EOF {
			return found, nil
		}
		if err != nil {
			return found, err
		}
		time.Sleep(5 * time.Millisecond) // a million names in 5 s more, and the worker isn't held up
	}
}

// checkJournal looks for a small object that was stored with this journal. If it is gone, somebody
// emptied the bucket, or its lifecycle rule did while the machine slept, and everything must be copied
// again. It costs a HEAD at each start and a PUT a day, and opens the first connection.
func (s *store) checkJournal() {
	ctx, cancel := context.WithTimeout(s.noScan, s.idleLimit)
	defer cancel()
	object, err := s.bucket.Head(ctx, s.journalObject())
	switch {
	case err == nil && time.Since(object.Modified) < 24*time.Hour:
		return
	case err == nil:
	case !errors.Is(err, errNoObject):
		return // nothing is known, so nothing changes
	case s.journal.len() > 0:
		log.Print("store: the bucket was emptied, so everything is copied again")
		s.journal.reset()
		s.wantScan()
	}
	if err := s.putJournalObject(ctx); err != nil {
		log.Printf("store: %v", err)
	}
}

const journalText = "This tells grotz that the bucket still has what it copied.\n"

func (s *store) journalObject() string { return "cas/journal-" + s.journal.id() }

func (s *store) putJournalObject(ctx context.Context) error {
	return s.bucket.Put(ctx, s.journalObject(), strings.NewReader(journalText), int64(len(journalText)), sha256.Sum256([]byte(journalText)))
}

// --- What is remembered

// memory holds digests for a while, and never more than most of them.
type memory struct {
	life  time.Duration
	most  int
	mu    sync.Mutex
	until map[digest]time.Time
}

func newMemory(life time.Duration, most int) *memory {
	return &memory{life: life, most: most, until: map[digest]time.Time{}}
}

// add says whether the digest is new.
func (m *memory) add(d digest) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	old, ok := m.until[d]
	if len(m.until) >= m.most {
		for d, until := range m.until {
			if now.After(until) {
				delete(m.until, d)
			}
		}
		if len(m.until) >= m.most*3/4 {
			clear(m.until) // forgetting costs a question, and looking through it each time costs more
		}
	}
	m.until[d] = now.Add(m.life)
	return !ok || !now.Before(old)
}

func (m *memory) has(d digest) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	until, ok := m.until[d]
	return ok && time.Now().Before(until)
}

func (m *memory) drop(d digest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.until, d)
}

func (m *memory) forget() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.until)
}

// promises remembers what builds were told is there, and for each how many promises had been broken by then. When
// it is full it forgets, and then it can't say that a blob wasn't promised.
type promises struct {
	life time.Duration
	most int

	mu     sync.Mutex
	told   map[digest]promise
	forgot time.Time
}

type promise struct {
	broken int
	until  time.Time
}

const (
	// Longer than an action waits in the queue.
	promiseLife = 30 * time.Minute
	// For promises.get: it can have been promised at any time.
	promiseUnknown = -1
)

func newPromises(life time.Duration, most int) *promises {
	return &promises{life: life, most: most, told: map[digest]promise{}}
}

func (p *promises) add(d digest, broken int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if len(p.told) >= p.most {
		for d, old := range p.told {
			if now.After(old.until) {
				delete(p.told, d)
			}
		}
		if len(p.told) >= p.most*3/4 {
			clear(p.told)
			p.forgot = now
		}
	}
	p.told[d] = promise{broken, now.Add(p.life)}
}

func (p *promises) get(d digest) (broken int, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if old, ok := p.told[d]; ok && time.Now().Before(old.until) {
		return old.broken, true
	}
	return promiseUnknown, time.Since(p.forgot) < p.life
}

// journal remembers, over restarts, which blobs were copied and on what day, so that a file is copied
// once and a scan needs no question to the bucket. It never makes a blob "present": it may be wrong, and
// then a file is copied twice or a copy is missing. On disk it is a header and records of 14 bytes: the
// start of the hash, and the day, 0 for a blob that is gone. A file cut short by a crash loses its end.
type journal struct {
	mu    sync.Mutex
	path  string
	file  *os.File // nil if there is none: then it forgets at the end of the process
	size  int64
	head  [journalHeader]byte
	known map[journalKey]uint16
}

type journalKey [12]byte

const (
	journalHeader = 24 // a mark, the bucket, and a name of its own
	journalRecord = len(journalKey{}) + 2
	// 2 million take about 28 MB on disk and 60 MB of memory. Beyond it, blobs may be copied again.
	journalMost = 2_000_000
)

// openJournal reads the journal of a bucket. Another bucket's is thrown away.
func openJournal(path, bucket string) *journal {
	j := &journal{path: path, known: map[journalKey]uint16{}}
	sum := sha256.Sum256([]byte(bucket))
	copy(j.head[:], "grotzR2\x01")
	copy(j.head[8:], sum[:8])
	data, err := os.ReadFile(path)
	_, _ = rand.Read(j.head[16:])
	if err == nil && len(data) >= journalHeader && bytes.HasPrefix(data, j.head[:16]) {
		copy(j.head[16:], data[16:])
		for data = data[journalHeader:]; len(data) >= journalRecord; data = data[journalRecord:] {
			key := journalKey(data[:len(journalKey{})])
			if day := binary.BigEndian.Uint16(data[len(key):]); day == 0 {
				delete(j.known, key)
			} else if len(j.known) < 2*journalMost {
				j.known[key] = day
			}
		}
	}
	if len(j.known) > journalMost*3/4 {
		j.dropOldest(journalMost / 2)
	}
	j.rewrite()
	return j
}

func (j *journal) dropOldest(keep int) {
	days := map[uint16]int{}
	for _, day := range j.known {
		days[day]++
	}
	for len(j.known) > keep {
		oldest := uint16(0xffff)
		for day := range days {
			oldest = min(oldest, day)
		}
		delete(days, oldest)
		for key, day := range j.known {
			if day == oldest && len(j.known) > keep {
				delete(j.known, key)
			}
		}
	}
}

// rewrite replaces the file by one without what is out of date.
func (j *journal) rewrite() {
	if j.file != nil {
		j.file.Close()
		j.file = nil
	}
	out := bytes.NewBuffer(make([]byte, 0, journalHeader+len(j.known)*journalRecord))
	out.Write(j.head[:])
	for key, day := range j.known {
		out.Write(key[:])
		_ = binary.Write(out, binary.BigEndian, day)
	}
	temporary := j.path + ".new"
	err := os.WriteFile(temporary, out.Bytes(), 0o600)
	if err == nil {
		err = os.Rename(temporary, j.path)
	}
	if err == nil {
		j.file, err = os.OpenFile(j.path, os.O_WRONLY, 0)
	}
	if err != nil {
		log.Printf("store: what is copied isn't remembered over a restart: %v", err)
		return
	}
	j.size = int64(out.Len())
}

func journalDay(at time.Time) uint16 {
	if at.IsZero() {
		at = time.Now()
	}
	return uint16(at.Unix() / 86400)
}

// add notes that a blob is in the bucket since at, or now.
func (j *journal) add(hash [sha256.Size]byte, at time.Time) {
	day := journalDay(at)
	j.mu.Lock()
	defer j.mu.Unlock()
	if old, ok := j.known[journalKey(hash[:12])]; ok && old >= day || !ok && len(j.known) >= journalMost {
		return
	}
	j.known[journalKey(hash[:12])] = day
	j.write(hash, day)
}

// forget notes that a blob isn't there, so that its file is copied again.
func (j *journal) forget(hash [sha256.Size]byte) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.known[journalKey(hash[:12])]; ok {
		delete(j.known, journalKey(hash[:12]))
		j.write(hash, 0)
	}
}

func (j *journal) write(hash [sha256.Size]byte, day uint16) {
	if j.file == nil {
		return
	}
	record := binary.BigEndian.AppendUint16(hash[:len(journalKey{}):len(journalKey{})], day)
	// At a place of its own, so that a write cut short by a full volume is written over by the next.
	if _, err := j.file.WriteAt(record, j.size); err == nil {
		j.size += int64(len(record))
	}
}

// has says whether a blob is in the bucket and will stay a while: with a lifecycle rule, a file that is
// still in the cache after half the time is copied again, which starts the time anew.
func (j *journal) has(hash [sha256.Size]byte, expireDays int) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	day, ok := j.known[journalKey(hash[:12])]
	return ok && (expireDays == 0 || int(journalDay(time.Time{}))-int(day) < (expireDays+1)/2)
}

// oldest is the day of the blob that is in the bucket for longest, today if there are none. It is false if
// any isn't there, or not for long enough, as in has.
func (j *journal) oldest(blobs []digest, expireDays int) (uint16, bool) {
	today := journalDay(time.Time{})
	j.mu.Lock()
	defer j.mu.Unlock()
	oldest := today
	for _, d := range blobs {
		day, ok := j.known[journalKey(d.hash[:12])]
		if !ok || expireDays > 0 && int(today)-int(day) >= (expireDays+1)/2 {
			return 0, false
		}
		oldest = min(oldest, day)
	}
	return oldest, true
}

func (j *journal) len() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.known)
}

// id names this journal in the bucket.
func (j *journal) id() string { return hex.EncodeToString(j.head[16:]) }

// reset forgets everything.
func (j *journal) reset() {
	j.mu.Lock()
	defer j.mu.Unlock()
	clear(j.known)
	j.rewrite()
}

func (j *journal) close() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file != nil {
		_ = j.file.Sync()
		j.file.Close()
		j.file = nil
	}
}

// probe says whether the bucket can be used again. After a read that failed or was slow, an answer alone says
// little: some of that blob must come in good time. After broken promises, a small object must be as it was stored.
func (s *store) probe(ctx context.Context) error {
	if s.untrue.Load() {
		if err := s.probePromise(ctx); err != nil {
			return err
		}
		s.untrue.Store(false)
	}
	d := s.suspect.Load()
	if d == nil {
		ctx, cancel := context.WithTimeout(ctx, s.headLimit)
		defer cancel()
		_, err := s.bucket.Head(ctx, "cas/probe")
		return err
	}
	size := min(d.size, wholeBlob)
	ctx, cancel := context.WithTimeout(ctx, 2*s.headLimit+time.Duration(size)*time.Second/(goodRate/2))
	defer cancel()
	body, _, err := s.bucket.Get(ctx, d.key(), 0)
	if err == nil {
		defer body.Close()
		_, err = io.CopyN(io.Discard, body, size)
		if err == io.EOF { // shorter than it should be, and here it is only about time
			err = nil
		}
	}
	if err == nil || errors.Is(err, errNoObject) {
		s.suspect.CompareAndSwap(d, nil)
	}
	return err
}

// probePromise reads the journal's object. A bucket that promises it and doesn't have it, or has it wrong, gets
// it once more, so that one damaged object doesn't keep a good bucket out. If the bucket says itself that it isn't
// there, that is honest, and it isn't stored: checkJournal must see that the bucket was emptied.
func (s *store) probePromise(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.idleLimit)
	defer cancel()
	read := func() error {
		body, _, err := s.bucket.Get(ctx, s.journalObject(), 0)
		if err != nil {
			return err
		}
		defer body.Close()
		got, err := io.ReadAll(io.LimitReader(body, int64(len(journalText))+1))
		if err == nil && string(got) != journalText {
			err = errBroken
		}
		return err
	}
	err := read()
	if !errors.Is(err, errNoObject) && !errors.Is(err, errBroken) {
		return err
	}
	if _, err := s.bucket.Head(ctx, s.journalObject()); errors.Is(err, errNoObject) {
		return nil
	} else if err != nil {
		return err
	}
	if err := s.putJournalObject(ctx); err != nil {
		return err
	}
	if err := read(); errors.Is(err, errNoObject) {
		return errBroken // run takes "not there" for a good answer
	} else {
		return err
	}
}

// meter adds up how much time builds lose to a slow bucket, over all calls that they wait for. Each call
// alone can be in time, or a little late, and thousands of them still take minutes. Time is lost
//
//   - while any call is stuck: a second late, and with less than a quarter of its share of goodRate. An
//     action can be waiting for just that one, whatever else goes well.
//   - else, in proportion, while calls are older than firstByte, unless goodRate comes in over all of them.
//
// A tenth of the time without loss is taken off again, so that a slow one now and then doesn't add up over
// hours. At budget the breaker opens. Only time that the meter itself got to run counts, so a busy processor
// isn't taken for a slow bucket.
type meter struct {
	breaker *breaker
	budget  time.Duration
	retry   time.Duration // the budget after the breaker has opened, until the bucket has done well for a while

	mu      sync.Mutex
	waiting map[*waiting]bool
	running bool
	last    time.Time
	bytes   int64         // since the last look
	paid    time.Duration // what the bytes that came are worth at goodRate, up to a second
	lost    time.Duration
	total   atomic.Int64 // milliseconds, for ever

	// What comes in a second when the bucket is kept busy, and by when all that was promised could be here.
	speed     float64
	busy      time.Duration
	busyOld   time.Duration
	busyBytes int64
	slowAt    time.Time
	due       time.Time
}

const (
	meterTick = 50 * time.Millisecond
	firstByte = 250 * time.Millisecond
	// Bytes a second, over all reads at once. A client's own upload hardly brings more.
	goodRate   = 10 << 20
	firstSpeed = 2 * goodRate // until it is known
	// At the speed seen lately: for one blob, and for all that is promised at once. The worker tries again
	// with what it has when its minute is over, but not for ever.
	blobTime    = 20 * time.Second
	promiseTime = 30 * time.Second
)

func newMeter(b *breaker) *meter {
	m := &meter{breaker: b, budget: 10 * time.Second, retry: 2 * time.Second, waiting: map[*waiting]bool{}, speed: firstSpeed}
	return m
}

// waiting is a call, or a part of one, that waits for the bucket. before and got are what the same read has
// waited for and got so far.
type waiting struct {
	m      *meter
	since  time.Time
	before time.Duration
	got    int64
}

func (m *meter) begin(before time.Duration, got int64) *waiting {
	w := &waiting{m: m, since: time.Now(), before: before, got: got}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.waiting[w] = true
	if !m.running {
		m.running = true
		m.last = w.since
		time.AfterFunc(meterTick, m.look)
	}
	return w
}

func (w *waiting) end(n int) {
	w.m.mu.Lock()
	defer w.m.mu.Unlock()
	delete(w.m.waiting, w)
	w.m.bytes += int64(n)
}

// look runs every meterTick while there are calls.
func (m *meter) look() {
	m.mu.Lock()
	now := time.Now()
	took := min(now.Sub(m.last), 2*meterTick)
	m.last = now
	calls, old, stuck := len(m.waiting), 0, false
	for w := range m.waiting {
		waited := w.before + now.Sub(w.since)
		if waited > firstByte {
			old++
		}
		if waited > firstByte+time.Second+time.Duration(float64(w.got)*float64(calls)/(goodRate/4)*float64(time.Second)) {
			stuck = true
		}
	}
	m.paid = min(time.Second, m.paid+time.Duration(float64(m.bytes)/goodRate*float64(time.Second)))
	lost := time.Duration(0)
	if stuck {
		lost = took
	} else if old > 0 {
		lost = took * time.Duration(old) / time.Duration(calls)
		pays := min(lost, m.paid)
		m.paid -= pays
		lost -= pays
	}
	if calls > 0 {
		m.measure(took, old*2 > calls)
	}
	m.bytes = 0
	if calls == 0 {
		m.running = false
	} else {
		time.AfterFunc(meterTick, m.look)
	}
	m.mu.Unlock()
	if lost > 0 {
		m.lose(lost)
	} else if calls > 0 {
		m.mu.Lock()
		m.lost = max(0, m.lost-took/10)
		m.mu.Unlock()
	}
}

// measure keeps the speed. Less than before says something only if the calls had to wait for it.
func (m *meter) measure(took time.Duration, old bool) {
	m.busy += took
	m.busyBytes += m.bytes
	if old {
		m.busyOld += took
	}
	if m.busy < 500*time.Millisecond {
		return
	}
	speed := float64(m.busyBytes) / m.busy.Seconds()
	if speed > m.speed {
		m.speed += (speed - m.speed) / 2
	} else if m.busyOld > m.busy*3/4 {
		m.speed = max(goodRate, m.speed+(speed-m.speed)/2)
		m.slowAt = time.Now()
	}
	m.busy, m.busyOld, m.busyBytes = 0, 0, 0
}

// lose notes lost time, and opens the breaker when it is too much.
func (m *meter) lose(lost time.Duration) {
	if m.breaker.isOpen() {
		return
	}
	budget := m.budget
	if !m.breaker.trusted() {
		budget = m.retry
	}
	m.mu.Lock()
	m.lost += lost
	m.total.Add(lost.Milliseconds())
	enough := m.lost >= budget
	if enough {
		m.lost = 0
	}
	m.mu.Unlock()
	if enough {
		m.breaker.open(callGet, errSlow)
	}
}

// failed is for a read that ended badly: the action that needs the blob begins again. slow is for one that
// took all the time there is.
func (m *meter) failed(slow bool) {
	if slow {
		m.lose(m.budget)
	} else {
		m.lose(time.Second)
	}
}

// current is the speed to reckon with. A slow one is believed for five minutes.
func (m *meter) current() float64 {
	if m.speed < firstSpeed && time.Since(m.slowAt) > 5*time.Minute {
		m.speed = firstSpeed
	}
	return m.speed
}

// fits says whether a blob can arrive in time.
func (m *meter) fits(size int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return float64(size) <= m.current()*blobTime.Seconds()
}

// promise says whether a blob can arrive in time together with all others that were promised just now.
func (m *meter) promise(size int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	due := m.due
	if due.Before(now) {
		due = now
	}
	due = due.Add(time.Millisecond + time.Duration(float64(size)/m.current()*float64(time.Second)))
	if due.Sub(now) > promiseTime {
		return false
	}
	m.due = due
	return true
}

// breaker stops all calls to the bucket after a few failures in a row, or when they have cost too much time
// (meter), and lets them go on when a probe does well. Each time that it opens again it stays open for
// longer, until the bucket has done well for a good stretch: every round costs the builds something.
//
// A bucket can also answer well and not have what it promised, or have it wrong (broken). Bazel begins an action
// again 5 times, and each time can find only one file more: an action, its command, and one directory below the
// other. So that no action fails, whatever else is read meanwhile, each try that fails on a promise must count,
// or end with the next question finding the breaker open:
//
//   - A broken promise counts if no other has since it was made. So many bad files that one question promised count
//     once, and a try that isn't counted had another counted while it ran.
//   - The third in promiseMemory opens the breaker, and so does each one after it. Good reads change nothing: they
//     say nothing of the files that an action still has to find.
//   - Then it stays open until no promise was found broken for quiet, which is longer than Bazel's longest pause.
type breaker struct {
	probe     func(context.Context) error
	first     time.Duration // before the first probe, and four times as long with each round
	roundMost time.Duration
	most      time.Duration // between two probes, which are twice as far apart each time
	stretch   time.Duration // the good stretch, which needs some reads too

	mu       sync.Mutex
	failures [4]int        // in a row, by kind of call: a HEAD that works says little about a GET
	closed   chan struct{} // closed while calls may go; made anew when they stop
	opened   chan struct{} // tells run
	opens    atomic.Int64
	rounds   int
	// No build waits for a PUT, so these don't keep it open for longer than most. A bucket that only takes no
	// files still has those that it has.
	putRounds int
	since     time.Time // when calls were let go again
	reads     int       // good ones since then
	// The last broken promises that counted, the oldest first, and how many there were in all. A HEAD that works
	// says nothing here: it is what promised them.
	broke     [3]time.Time
	brokeAll  int
	lastBroke time.Time // a read of something promised that failed, counted or not
	going     context.Context
	stop      context.CancelFunc // ends the reads under way
}

const (
	breakerFailures = 5
	stretchReads    = 20
	// Three tries of an action can each wait in the queue for promiseLife.
	promiseMemory = 3 * promiseLife
	quiet         = 3 * time.Second
)

var errBroken = errors.New("it doesn't have what it says it has")

const (
	callHead = iota
	callGet
	callPut
	callResult
)

func newBreaker(probe func(context.Context) error) *breaker {
	b := &breaker{probe: probe, first: time.Second, roundMost: 10 * time.Minute, most: 30 * time.Second,
		stretch: 10 * time.Minute, closed: make(chan struct{}), opened: make(chan struct{}, 1)}
	b.going, b.stop = context.WithCancel(context.Background())
	close(b.closed)
	return b
}

func (b *breaker) gate() chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// round is a context that ends when the breaker opens.
func (b *breaker) round() context.Context {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.going
}

func (b *breaker) isOpen() bool {
	select {
	case <-b.gate():
		return false
	default:
		return true
	}
}

// wait returns when calls may go, or false if the context ends first.
func (b *breaker) wait(ctx context.Context) bool {
	select {
	case <-b.gate():
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (b *breaker) ok(call int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures[call] = 0
	if call == callGet {
		b.reads++
	}
}

// answered is for a call that got an answer, and not a good one.
func (b *breaker) answered(call int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures[call] = 0
}

// broken is for a promise that wasn't kept, made when then promises had been broken, or promiseUnknown. first is
// whether the blob wasn't known to be bad. It says whether the breaker is open now because of that.
func (b *breaker) broken(then int, first bool) bool {
	b.mu.Lock()
	b.lastBroke = time.Now()
	select {
	case <-b.closed:
	default: // the read wasn't tried, or was ended
		enough := b.distrusted()
		b.mu.Unlock()
		return enough
	}
	if !b.distrusted() && (!first || then != promiseUnknown && then != b.brokeAll) {
		b.mu.Unlock()
		return false
	}
	b.brokeAll++
	b.broke = [3]time.Time{b.broke[1], b.broke[2], b.lastBroke}
	enough := b.distrusted()
	b.mu.Unlock()
	if enough {
		b.open(callGet, errBroken)
	}
	return enough
}

// distrusted says whether any broken promise is now one too many. It needs b.mu.
func (b *breaker) distrusted() bool { return time.Since(b.broke[0]) < promiseMemory }

func (b *breaker) brokenSoFar() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.brokeAll
}

func (b *breaker) fail(call int, err error) {
	b.mu.Lock()
	b.failures[call]++
	enough := b.failures[call] >= breakerFailures
	b.mu.Unlock()
	if enough {
		b.open(call, err)
	}
}

// trusted says whether the bucket has done well for so long that earlier trouble is forgotten.
func (b *breaker) trusted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.forgive()
}

func (b *breaker) forgive() bool {
	if b.reads >= stretchReads && time.Since(b.since) > b.stretch {
		b.rounds, b.putRounds = 0, 0
	}
	return b.rounds == 0
}

func (b *breaker) open(call int, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case <-b.closed:
	default:
		return // open already
	}
	b.forgive()
	if call == callPut {
		b.putRounds++
	} else {
		b.rounds++
	}
	b.closed = make(chan struct{})
	b.lastBroke = time.Now() // the reads that this ends can have been promised too
	b.stop()
	b.opens.Add(1)
	log.Printf("store: the bucket doesn't answer as it should, so builds go on without it: %v", err)
	select {
	case b.opened <- struct{}{}:
	default:
	}
}

func (b *breaker) run(ctx context.Context) {
	for {
		select {
		case <-b.opened:
		case <-ctx.Done():
			return
		}
		b.mu.Lock()
		delay := b.first
		for n := 1; n < b.rounds && delay < b.roundMost; n++ {
			delay = min(4*delay, b.roundMost)
		}
		for n := 1; n < b.putRounds && delay < b.most; n++ {
			delay = min(4*delay, b.most)
		}
		b.mu.Unlock()
		for next := b.first; ; next = min(2*next, b.most) {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
			if err := b.probe(ctx); err == nil || errors.Is(err, errNoObject) {
				break
			}
			delay = min(2*next, b.most)
		}
		b.mu.Lock()
		for b.distrusted() && time.Since(b.lastBroke) < quiet {
			left := quiet - time.Since(b.lastBroke)
			b.mu.Unlock()
			select {
			case <-time.After(left):
			case <-ctx.Done():
				return
			}
			b.mu.Lock()
		}
		clear(b.failures[:])
		b.going, b.stop = context.WithCancel(context.Background())
		b.since, b.reads = time.Now(), 0
		close(b.closed)
		b.mu.Unlock()
		log.Print("store: the bucket answers again")
	}
}

// --- Counters

type storeCounters struct {
	present, missing, unasked                    atomic.Int64
	hits, misses, readErrors, corrupt, readBytes atomic.Int64
	uploaded, uploadErrors, uploadBytes          atomic.Int64
	dropped, gone, skipped, corruptFiles, scans  atomic.Int64
	headTime, getTime, putTime                   timeHistogram
	sizes                                        sizeHistogram
}

var (
	timeBounds = [...]float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 10}
	sizeBounds = [...]float64{2 << 10, 16 << 10, 128 << 10, 1 << 20, 16 << 20, 128 << 20}
)

type timeHistogram struct {
	buckets [len(timeBounds) + 1]atomic.Int64
	micros  atomic.Int64
}

func (h *timeHistogram) observe(d time.Duration) {
	h.micros.Add(d.Microseconds())
	h.buckets[bucketOf(timeBounds[:], d.Seconds())].Add(1)
}

type sizeHistogram struct {
	buckets [len(sizeBounds) + 1]atomic.Int64
	bytes   atomic.Int64
}

func (h *sizeHistogram) observe(size float64) {
	h.bytes.Add(int64(size))
	h.buckets[bucketOf(sizeBounds[:], size)].Add(1)
}

func bucketOf(bounds []float64, v float64) int {
	for i, bound := range bounds {
		if v <= bound {
			return i
		}
	}
	return len(bounds)
}

type storeNumber struct {
	name, labels, kind string
	value              int64
}

func (s *store) writeMetrics(w io.Writer) {
	open := int64(0)
	if s.breaker.isOpen() {
		open = 1
	}
	c := &s.count
	previous := ""
	numbers := []storeNumber{
		{"grotz_store_blobs_asked_total", `{answer="present"}`, "counter", c.present.Load()},
		{"grotz_store_blobs_asked_total", `{answer="missing"}`, "counter", c.missing.Load()},
		{"grotz_store_blobs_unanswered_total", "", "counter", c.unasked.Load()},
		{"grotz_store_reads_total", `{result="hit"}`, "counter", c.hits.Load()},
		{"grotz_store_reads_total", `{result="miss"}`, "counter", c.misses.Load()},
		{"grotz_store_reads_total", `{result="error"}`, "counter", c.readErrors.Load()},
		{"grotz_store_reads_total", `{result="corrupt"}`, "counter", c.corrupt.Load()},
		{"grotz_store_read_bytes_total", "", "counter", c.readBytes.Load()},
		{"grotz_store_uploads_total", `{result="ok"}`, "counter", c.uploaded.Load()},
		{"grotz_store_uploads_total", `{result="error"}`, "counter", c.uploadErrors.Load()},
		{"grotz_store_uploads_total", `{result="evicted"}`, "counter", c.gone.Load()},
		{"grotz_store_uploads_total", `{result="corrupt"}`, "counter", c.corruptFiles.Load()},
		{"grotz_store_uploads_total", `{result="skipped"}`, "counter", c.skipped.Load()},
		{"grotz_store_upload_bytes_total", "", "counter", c.uploadBytes.Load()},
		{"grotz_store_upload_drops_total", "", "counter", c.dropped.Load()},
		{"grotz_store_upload_queue", "", "gauge", int64(len(s.queue)) + s.active.Load()},
		{"grotz_store_scans_total", "", "counter", c.scans.Load()},
		{"grotz_store_breaker_open", "", "gauge", open},
		{"grotz_store_lost_milliseconds_total", "", "counter", s.meter.total.Load()},
		{"grotz_store_breaker_opens_total", "", "counter", s.breaker.opens.Load()},
	}
	for _, m := range append(numbers, s.results.numbers()...) {
		if m.name != previous {
			fmt.Fprintf(w, "# TYPE %s %s\n", m.name, m.kind)
			previous = m.name
		}
		fmt.Fprintf(w, "%s%s %d\n", m.name, m.labels, m.value)
	}
	fmt.Fprintf(w, "# TYPE grotz_store_seconds histogram\n")
	type calls struct {
		call string
		*timeHistogram
	}
	times := []calls{{"head", &c.headTime}, {"get", &c.getTime}, {"put", &c.putTime}}
	if s.results != nil {
		times = append(times, calls{"result", &s.results.lookTime})
	}
	for _, h := range times {
		writeHistogram(w, "grotz_store_seconds", `call="`+h.call+`",`, timeBounds[:], h.buckets[:])
		fmt.Fprintf(w, "grotz_store_seconds_sum{call=%q} %g\n", h.call, float64(h.micros.Load())/1e6)
	}
	fmt.Fprintf(w, "# TYPE grotz_store_upload_size_bytes histogram\n")
	writeHistogram(w, "grotz_store_upload_size_bytes", "", sizeBounds[:], c.sizes.buckets[:])
	fmt.Fprintf(w, "grotz_store_upload_size_bytes_sum %d\n", c.sizes.bytes.Load())
}

func writeHistogram(w io.Writer, name, labels string, bounds []float64, buckets []atomic.Int64) {
	total := int64(0)
	for i := range buckets {
		total += buckets[i].Load()
		bound := "+Inf"
		if i < len(bounds) {
			bound = strconv.FormatFloat(bounds[i], 'f', -1, 64)
		}
		fmt.Fprintf(w, "%s_bucket{%sle=%q} %d\n", name, labels, bound, total)
	}
	if labels != "" {
		labels = "{" + strings.TrimSuffix(labels, ",") + "}"
	}
	fmt.Fprintf(w, "%s_count%s %d\n", name, labels, total)
}
