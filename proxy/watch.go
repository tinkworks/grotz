package main

// Records of calls that stand still, so that a stall can be explained afterwards. In #76 all builds stood
// still for 10 minutes with the machine idle, and nothing on it said which calls were stuck, on whom they
// waited, or what Buildfarm's threads were doing. Here every call that moves files or answers a lookup
// notes when its last byte passed and which side it waits for. When one has been quiet for quietAfter,
// what is open is written to the volume, and start.sh adds the threads of Buildfarm's server and worker.
//
// The volume keeps the records over restarts and sleeps. Nothing here may slow down or fail a call.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// recordsDir belongs to this process, dumpsDir to start.sh. start.sh makes both.
	recordsDir = "/data/records"
	dumpsDir   = "/data/dumps"

	wantThreads = "want-threads" // a file in recordsDir

	quietAfter = 30 * time.Second
	watchEvery = 5 * time.Second
	// A call this long is recorded when it ends, however it ended: a slow download, for example.
	slowAfter = time.Minute
	// One that its caller gave up on is worth a line sooner.
	cutAfter = 10 * time.Second

	maxListed      = 100     // calls in one record
	maxRecordsFile = 8 << 20 // then it becomes the older of two files
)

// The sides a call can wait for.
const (
	waitsForUpload    = "the client to send"
	waitsForReader    = "buildfarm to read the upload"
	waitsForAnswer    = "buildfarm to answer"
	waitsForTheClient = "the client to read the answer"
)

// openCall is a call that hasn't ended. The transport reads its body on a goroutine of its own.
type openCall struct {
	watch  *watcher
	method string
	client string
	about  requestMetadata
	start  time.Time

	in, out  atomic.Int64
	last     atomic.Int64 // when a byte last passed, as time.Time.UnixNano
	longest  atomic.Int64 // the longest time without a byte so far, in nanoseconds
	reading  atomic.Bool  // waits in a read of the client's bytes
	bodyDone atomic.Bool
	writing  atomic.Bool // waits in a write to the client

	upload *uploadState // of a Write; nil for other calls

	// The longest silence that look has seen, and the side the call waited for then. Under watcher.mu.
	silence time.Duration
	side    string
}

// moved notes that bytes passed. That is progress if they go to the client, or if the call isn't new: in a
// stall new calls still arrive, and send what fits into their windows.
func (c *openCall) moved(now time.Time, toClient bool) {
	if toClient || now.Sub(c.start) > watchEvery {
		c.watch.progress.Store(now.UnixNano())
	}
	gap := now.UnixNano() - c.last.Swap(now.UnixNano())
	for {
		longest := c.longest.Load()
		if gap <= longest || c.longest.CompareAndSwap(longest, gap) {
			return
		}
	}
}

func (c *openCall) quiet(now time.Time) time.Duration {
	return time.Duration(now.UnixNano() - c.last.Load())
}

func (c *openCall) waitsFor() string {
	switch {
	case c.writing.Load():
		return waitsForTheClient
	case c.bodyDone.Load():
		return waitsForAnswer
	case c.reading.Load():
		return waitsForUpload
	default:
		return waitsForReader
	}
}

type watchedBody struct {
	io.ReadCloser
	call *openCall
}

func (b *watchedBody) Read(p []byte) (int, error) {
	b.call.reading.Store(true)
	n, err := b.ReadCloser.Read(p)
	b.call.reading.Store(false)
	if u := b.call.upload; u != nil {
		u.mu.Lock()
		u.feed(p[:max(n, 0)])
		u.ended = u.ended || err == io.EOF // a reset is another error
		u.mu.Unlock()
	}
	if n > 0 {
		b.call.in.Add(int64(n))
		b.call.moved(time.Now(), false)
	}
	if err != nil {
		b.call.bodyDone.Store(true)
	}
	return n, err
}

// watchedWriter has Unwrap for http.ResponseController, and FlushError because a flush waits for the
// client as a write does.
type watchedWriter struct {
	http.ResponseWriter
	call *openCall
}

func (w *watchedWriter) Write(p []byte) (int, error) {
	w.call.writing.Store(true)
	n, err := w.ResponseWriter.Write(p)
	w.call.writing.Store(false)
	if n > 0 {
		w.call.out.Add(int64(n))
		w.call.moved(time.Now(), true)
	}
	return n, err
}

func (w *watchedWriter) FlushError() error {
	w.call.writing.Store(true)
	err := http.NewResponseController(w.ResponseWriter).Flush()
	w.call.writing.Store(false)
	return err
}

func (w *watchedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// What of a WriteRequest the parser is reading.
const (
	atFrame  = iota // the 5 bytes before a gRPC message
	atTag           // a field's number and wire type
	atVarint        // write_offset or finish_write
	atLength        // of resource_name or data
	atName
	atData
	atSkip // a name that isn't kept
)

const (
	maxName    = 1 << 10 // a longer resource name is not looked into
	maxRequest = 64 << 20
)

// uploadState is what the bytes of a Write have said as they passed. Data is counted and skipped, never
// kept. The transport's goroutine writes it and the records read it, under mu.
type uploadState struct {
	mu    sync.Mutex
	ended bool // the client has ended its stream
	lost  bool // something unexpected came: what follows is not read

	at         int
	field      uint64
	left       uint64 // bytes of the message that are still to come
	need       uint64 // of the name or the data
	value      uint64 // of the varint that is being read
	shift      uint
	frame      [5]byte
	framed     int
	name       []byte
	hasOffset  bool // this message has named one
	seenOffset bool // offset is set

	id                   string // a short hash of the upload id
	size                 int64  // from the resource name; only with id
	named, compressed    bool
	offset, dataReceived uint64
	finished             bool
}

// feed reads the next bytes of the request, cut anywhere.
func (u *uploadState) feed(p []byte) {
	for len(p) > 0 && !u.lost {
		switch u.at {
		case atFrame:
			n := copy(u.frame[u.framed:], p)
			u.framed, p = u.framed+n, p[n:]
			if u.framed < len(u.frame) {
				return
			}
			size := binary.BigEndian.Uint32(u.frame[1:])
			if u.frame[0] != 0 || size > maxRequest { // compressed, or not gRPC at all
				u.lost = true
				return
			}
			u.framed, u.left, u.at, u.hasOffset = 0, uint64(size), atTag, false
			u.next()
		case atTag, atVarint, atLength:
			b := p[0]
			p = p[1:]
			if u.shift > 63 {
				u.lost = true
				return
			}
			u.left--
			u.value |= uint64(b&0x7f) << u.shift
			u.shift += 7
			if b >= 0x80 {
				u.lost = u.left == 0 // a number that goes past its message
				continue
			}
			value := u.value
			u.value, u.shift = 0, 0
			u.take(value)
		case atName, atData, atSkip:
			n := min(u.need, uint64(len(p)))
			switch u.at {
			case atData:
				u.dataReceived += n
			case atName:
				u.name = append(u.name, p[:n]...)
			}
			p, u.need, u.left = p[n:], u.need-n, u.left-n
			if u.need == 0 {
				u.endBytes()
			}
		}
	}
}

// take acts on a whole varint.
func (u *uploadState) take(value uint64) {
	switch u.at {
	case atTag:
		u.field = value >> 3
		switch {
		case (u.field == 2 || u.field == 3) && value&7 == 0:
			u.at = atVarint
		case (u.field == 1 || u.field == 10) && value&7 == 2:
			u.at = atLength
		default:
			u.lost = true
			return
		}
		if u.left == 0 { // a tag without its value
			u.lost = true
		}
	case atVarint:
		if u.field == 2 {
			u.offset, u.hasOffset, u.seenOffset = value, true, true
		} else {
			u.finished = u.finished || value != 0
		}
		u.at = atTag
		u.next()
	case atLength:
		if value > u.left {
			u.lost = true
			return
		}
		u.need = value
		switch {
		case u.field == 10:
			u.at = atData
			if !u.hasOffset { // a message leaves out an offset of 0
				u.offset, u.seenOffset = 0, true
			}
		case !u.named && value <= maxName:
			u.at, u.name = atName, make([]byte, 0, value)
		default: // a later name, or one too long
			u.at, u.named = atSkip, true
		}
		if u.need == 0 {
			u.endBytes()
		}
	}
}

// endBytes is the end of a resource name or of data.
func (u *uploadState) endBytes() {
	if u.at == atName && !u.named && len(u.name) > 0 {
		u.named = true
		u.id, u.size, u.compressed = parseUpload(string(u.name))
		u.name = nil
	}
	u.at = atTag
	u.next()
}

// next goes on to the next message if this one has no more bytes.
func (u *uploadState) next() {
	if u.left > 0 {
		return
	}
	if !u.hasOffset {
		u.offset, u.seenOffset = 0, true
	}
	u.at = atFrame
}

// parseUpload reads INSTANCE/uploads/ID/blobs/HASH/SIZE and INSTANCE/uploads/ID/compressed-blobs/NAME/HASH/SIZE.
// A hash function's name may come before the hash, and more parts after the size. The records get none of the
// client's text: only a hash of the id, and the size as a number. The id is empty if the name isn't one of these.
func parseUpload(name string) (id string, size int64, compressed bool) {
	parts := strings.Split(name, "/")
	i := slices.Index(parts, "uploads")
	if i < 0 || len(parts) < i+5 || parts[i+1] == "" {
		return "", 0, false
	}
	upload, rest := parts[i+1], parts[i+2:]
	switch rest[0] {
	case "blobs":
		rest = rest[1:]
	case "compressed-blobs":
		compressed, rest = true, rest[2:]
	default:
		return "", 0, false
	}
	if len(rest) > 2 && !isHex(rest[0]) {
		rest = rest[1:]
	}
	if len(rest) < 2 || !isHex(rest[0]) {
		return "", 0, false
	}
	size, err := strconv.ParseInt(rest[1], 10, 64)
	if err != nil || size < 0 {
		return "", 0, false
	}
	sum := sha256.Sum256([]byte(upload))
	return hex.EncodeToString(sum[:6]), size, compressed
}

// isHex says whether s can be a hash.
func isHex(s string) bool {
	return len(s) >= 32 && strings.Trim(s, "0123456789abcdef") == ""
}

// writeRecord is what a record has of a Write.
type writeRecord struct {
	Parse       string  `json:"parse,omitempty"`  // "unknown": the messages couldn't be read
	Upload      string  `json:"upload,omitempty"` // a short hash of the upload id
	Size        *int64  `json:"size,omitempty"`   // from the resource name, before compression
	Compressed  bool    `json:"compressed,omitempty"`
	WriteOffset *uint64 `json:"write_offset,omitempty"` // of the last message
	Data        *uint64 `json:"data,omitempty"`         // bytes of data that have passed
	FinishWrite *bool   `json:"finish_write,omitempty"`
	ClientEnded bool    `json:"client_ended"`
	SameUpload  *int    `json:"same_upload,omitempty"` // other open calls with this upload id
}

func (u *uploadState) record() *writeRecord {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	r := &writeRecord{ClientEnded: u.ended, Upload: u.id}
	if u.id != "" {
		size := u.size
		r.Size, r.Compressed = &size, u.compressed
	}
	if u.lost {
		r.Parse = "unknown"
		return r
	}
	data, finished := u.dataReceived, u.finished
	r.Data, r.FinishWrite = &data, &finished
	if u.seenOffset {
		offset := u.offset
		r.WriteOffset = &offset
	}
	return r
}

// countSame says in each Write's record how many other open calls have its upload id. A scan, so
// there is no index of ids that could keep one after its call.
func (w *watcher) countSame(calls []callRecord) {
	if !slices.ContainsFunc(calls, func(c callRecord) bool { return c.Write != nil && c.Write.Upload != "" }) {
		return
	}
	ids := map[string]int{}
	w.mu.Lock()
	for call := range w.open {
		if u := call.upload; u != nil {
			u.mu.Lock()
			ids[u.id]++
			u.mu.Unlock()
		}
	}
	for _, c := range calls {
		if c.Write != nil && c.Write.Upload != "" {
			same := ids[c.Write.Upload]
			if _, open := w.open[c.call]; open { // it may have ended since it was recorded
				same--
			}
			c.Write.SameUpload = &same
		}
	}
	w.mu.Unlock()
}

// callRecord is one call in a record.
type callRecord struct {
	Method         string  `json:"method"`
	Client         string  `json:"client,omitempty"`
	Invocation     string  `json:"invocation,omitempty"`
	Mnemonic       string  `json:"mnemonic,omitempty"`
	Target         string  `json:"target,omitempty"`
	Seconds        float64 `json:"seconds"`
	BytesIn        int64   `json:"bytes_in"`
	BytesOut       int64   `json:"bytes_out"`
	QuietSeconds   float64 `json:"quiet_seconds"`   // since its last byte, while it is open
	LongestSeconds float64 `json:"longest_seconds"` // the longest it ever went without one
	// Which side it waits for. Of a call that has ended: waited for in its longest silence, and
	// missing if look never saw it silent.
	WaitsFor string       `json:"waits_for,omitempty"`
	Write    *writeRecord `json:"write,omitempty"` // only of a ByteStream.Write

	call *openCall
}

func (c *openCall) record(now time.Time) callRecord {
	return callRecord{
		Method: clean(c.method), Client: c.client,
		Invocation: c.about.Invocation, Mnemonic: c.about.Mnemonic, Target: c.about.Target,
		Seconds: seconds(now.Sub(c.start)), BytesIn: c.in.Load(), BytesOut: c.out.Load(),
		QuietSeconds:   seconds(c.quiet(now)),
		LongestSeconds: seconds(max(time.Duration(c.longest.Load()), c.quiet(now))),
		WaitsFor:       c.waitsFor(),
		Write:          c.upload.record(),
		call:           c,
	}
}

func seconds(d time.Duration) float64 { return float64(d.Milliseconds()) / 1000 }

// The kinds of eventRecord.
const (
	eventQuiet = "quiet" // some calls stand still, and others move
	eventStall = "stall" // several calls stand still, and nothing makes progress
	eventOver  = "over"  // no call stands still any more
	eventSlow  = "slow"  // a long call ended
	eventCut   = "cut"   // the caller gave up on a call
)

// eventRecord is one line of the records.
type eventRecord struct {
	At       time.Time      `json:"at"`
	Event    string         `json:"event"`
	Open     int            `json:"open,omitempty"`  // calls that are watched
	Quiet    int            `json:"quiet,omitempty"` // of those, the ones that stand still
	WaitsFor map[string]int `json:"waits_for,omitempty"`
	Seconds  float64        `json:"seconds,omitempty"` // over: since the first record of it
	Calls    []callRecord   `json:"calls,omitempty"`   // the quietest first
}

// watcher knows the open calls and writes the records.
type watcher struct {
	records, dumps string // directories

	mu   sync.Mutex
	open map[*openCall]struct{}

	file sync.Mutex

	// Only look uses these.
	since   time.Time // when calls began to stand still; zero while none does
	stalled bool      // recorded as a stall, and no progress since

	now func() time.Time // when a call ends; tests change it

	progress                  atomic.Int64 // when a call last made any, as time.Time.UnixNano
	quietNow                  atomic.Int64
	quiets, stalls, slow, cut atomic.Int64
}

func newWatcher(records, dumps string) *watcher {
	return &watcher{records: records, dumps: dumps, open: map[*openCall]struct{}{}, now: time.Now}
}

// watched says whether silence on a call means anything. An action may run for an hour without a word.
func watched(path string) bool {
	return !strings.HasSuffix(path, "/Execute") && !strings.HasSuffix(path, "/WaitExecution") &&
		strings.Count(path, "/") == 2 && strings.Contains(path, ".")
}

// serve forwards one call and watches it.
func (w *watcher) serve(next http.Handler, rw http.ResponseWriter, r *http.Request) {
	if !watched(r.URL.Path) {
		next.ServeHTTP(rw, r)
		return
	}
	call := &openCall{
		watch: w, method: r.URL.Path, start: time.Now(),
		client: cleanClient(lastValue(r.Header, clientHeader)),
		about:  decodeMetadata(r.Header.Get(metadataHeader)),
	}
	call.last.Store(call.start.UnixNano())
	if r.URL.Path == writePath {
		call.upload = &uploadState{ended: r.Body == nil || r.Body == http.NoBody}
	}
	if r.Body == nil || r.Body == http.NoBody {
		call.bodyDone.Store(true)
	} else {
		r.Body = &watchedBody{ReadCloser: r.Body, call: call}
	}
	w.mu.Lock()
	w.open[call] = struct{}{}
	w.mu.Unlock()
	// Deferred: ReverseProxy ends a call that was cut off with a panic.
	defer func() {
		w.mu.Lock()
		delete(w.open, call)
		w.mu.Unlock()
		// On its own: the caller gets the end of its answer when this returns.
		go w.ended(call, errors.Is(r.Context().Err(), context.Canceled), w.now())
	}()
	next.ServeHTTP(&watchedWriter{ResponseWriter: rw, call: call}, r)
}

// ended records a call that took long, or that its caller gave up on.
func (w *watcher) ended(call *openCall, cut bool, now time.Time) {
	took := now.Sub(call.start)
	event := eventSlow
	switch {
	case cut && took >= cutAfter:
		event = eventCut
		w.cut.Add(1)
	case took >= slowAfter:
		w.slow.Add(1)
	default:
		return
	}
	r := call.record(now)
	// Its end has changed what it waits for: a cut call's body and writes have all returned.
	w.mu.Lock()
	r.WaitsFor = call.side
	w.mu.Unlock()
	calls := []callRecord{r}
	w.countSame(calls)
	w.write(eventRecord{At: now.UTC(), Event: event, Calls: calls})
}

// run looks at the open calls until ctx ends.
func (w *watcher) run(ctx context.Context) {
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			w.look(now)
		}
	}
}

// look records when calls begin to stand still, when that becomes a stall, and when it is over.
func (w *watcher) look(now time.Time) {
	w.mu.Lock()
	open := make([]*openCall, 0, len(w.open))
	for call := range w.open {
		open = append(open, call)
		if quiet := call.quiet(now); quiet >= time.Second && quiet >= call.silence {
			call.silence, call.side = quiet, call.waitsFor()
		}
	}
	w.mu.Unlock()

	var quiet []callRecord
	waits := map[string]int{}
	for _, call := range open {
		if call.quiet(now) >= quietAfter {
			r := call.record(now)
			quiet = append(quiet, r)
			waits[r.WaitsFor]++
		}
	}
	w.quietNow.Store(int64(len(quiet)))
	if len(quiet) == 0 {
		if !w.since.IsZero() {
			w.write(eventRecord{At: now.UTC(), Event: eventOver, Open: len(open), Seconds: seconds(now.Sub(w.since))})
			log.Printf("watch: no call stands still any more, after %.0f s", now.Sub(w.since).Seconds())
		}
		w.since, w.stalled = time.Time{}, false
		_ = os.Remove(filepath.Join(w.records, wantThreads)) // too late now
		return
	}
	progress := now.UnixNano()-w.progress.Load() < int64(quietAfter)
	stall := len(quiet) > 1 && !progress
	if progress {
		w.stalled = false // so the next stall is another one
	}
	if !w.since.IsZero() && (w.stalled || !stall) {
		return // recorded already
	}
	event := eventQuiet
	if stall {
		event = eventStall
		w.stalled = true
		w.stalls.Add(1)
	}
	if w.since.IsZero() {
		w.since = now
		w.quiets.Add(1)
	}
	total := len(quiet)
	slices.SortFunc(quiet, func(a, b callRecord) int { return int(b.QuietSeconds*1000) - int(a.QuietSeconds*1000) })
	quiet = quiet[:min(total, maxListed)]
	w.countSame(quiet)
	w.write(eventRecord{At: now.UTC(), Event: event, Open: len(open), Quiet: total, WaitsFor: waits, Calls: quiet})
	// The log says no more than how many: names of targets stay on the volume.
	log.Printf("watch: %s: %d of %d open calls had no byte for %.0f s; waiting for %v", event, total, len(open), quietAfter.Seconds(), waits)
	w.askForThreads()
}

// askForThreads makes start.sh write down what Buildfarm's threads are doing: it looks at this file's time.
func (w *watcher) askForThreads() {
	if err := os.WriteFile(filepath.Join(w.records, wantThreads), nil, 0o600); err != nil {
		log.Printf("watch: %v", err)
	}
}

func (w *watcher) write(r eventRecord) {
	line, err := json.Marshal(r)
	if err != nil {
		log.Printf("watch: %v", err)
		return
	}
	w.file.Lock()
	defer w.file.Unlock()
	name := filepath.Join(w.records, "calls.jsonl")
	if info, err := os.Stat(name); err == nil && info.Size() > maxRecordsFile {
		if err := os.Rename(name, name+".1"); err != nil {
			log.Printf("watch: %v", err)
		}
	}
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("watch: %v", err)
		return
	}
	_, err = f.Write(append(line, '\n'))
	if err := errors.Join(err, f.Close()); err != nil {
		log.Printf("watch: %v", err)
	}
}

// serveRecords answers GET /records: every line, oldest first.
func (w *watcher) serveRecords(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rw.Header().Set("Content-Type", "application/x-ndjson")
	name := filepath.Join(w.records, "calls.jsonl")
	copyFiles(rw, []string{name + ".1", name}, false)
}

// serveThreads answers GET /records/threads: what start.sh wrote about Buildfarm's threads, oldest first.
func (w *watcher) serveThreads(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
	names, _ := filepath.Glob(filepath.Join(w.dumps, "*.txt")) // sorted, and their names begin with the time
	copyFiles(rw, names, true)
}

func copyFiles(w io.Writer, names []string, headed bool) {
	for _, name := range names {
		f, err := os.Open(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue // no record yet, or start.sh has just deleted it
		}
		if err != nil {
			log.Printf("watch: %v", err)
			continue
		}
		if headed {
			fmt.Fprintf(w, "==> %s\n", filepath.Base(name))
		}
		_, _ = io.Copy(w, f)
		f.Close()
	}
}

// serveMetrics answers GET /metrics/proxy, in Prometheus's text format.
func (w *watcher) serveMetrics(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.mu.Lock()
	open := len(w.open)
	w.mu.Unlock()
	rw.Header().Set("Content-Type", "text/plain; version=0.0.4")
	for _, m := range []struct {
		name, kind string
		value      int64
	}{
		{"grotz_open_calls", "gauge", int64(open)},
		{"grotz_quiet_calls", "gauge", w.quietNow.Load()},
		{"grotz_quiet_total", "counter", w.quiets.Load()},
		{"grotz_stalls_total", "counter", w.stalls.Load()},
		{"grotz_slow_calls_total", "counter", w.slow.Load()},
		{"grotz_cut_calls_total", "counter", w.cut.Load()},
	} {
		fmt.Fprintf(rw, "# TYPE %s %s\n%s %d\n", m.name, m.kind, m.name, m.value)
	}
}
