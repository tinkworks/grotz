package main

// Build results, the receiving half: Bazel's --bes_backend. `proxy serve` takes the events of a build,
// keeps what is on the list in besBuild.event, and hands a page's contents to `proxy results` (results.go),
// which alone can reach the bucket.
//
// With Bazel's default --bes_upload_mode, an error here fails a build that passed. So once the key is
// checked, every event is acknowledged, whatever is wrong with it, and past a bound it is acknowledged and
// not kept.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	besService   = "/google.devtools.build.v1.PublishBuildEvent/"
	besLifecycle = besService + "PublishLifecycleEvent"
	besStream    = besService + "PublishBuildToolEventStream"

	maxBesStreams       = 128 // that are kept, of all tenants
	maxBesTenantStreams = 32
	maxBesEvent         = 4 << 20 // a Progress is at most 1 MiB of each output (--bes_outerr_chunk_size)
	maxBesHead          = 4 << 10 // of an event that isn't kept: its sequence number is in here
	maxBesStreamID      = 1 << 10

	// A build that says nothing for so long is gone: an action may take 10 minutes, a test an hour. Until
	// then an open stream keeps the machine awake.
	besSilence = 2 * time.Hour
	// A client that doesn't read its acknowledgements.
	besAckWait = time.Minute
	// Later events of a longer build aren't kept.
	maxBesBuild = 24 * time.Hour
	// How long a build is remembered after its stream broke, for Bazel to come back.
	besComeBack = 10 * time.Minute
	// How often an unfinished build's page is written, after the first failure.
	besEvery = 30 * time.Second
	// A stream that another has replaced may still deliver what was on its way.
	besLate = 10 * time.Second
)

// besIngest takes the event streams of all builds.
type besIngest struct {
	secrets []string // never on a page; each caller's own key is added to them
	send    func(line []byte, final bool)
	now     func() time.Time

	mu      sync.Mutex
	builds  map[string]*besBuild // by page key
	streams map[string]int       // open and kept, by tenant
	open    int
	stop    chan struct{}
	stopped sync.Once
}

func newBesIngest(secrets []string, send func(line []byte, final bool)) *besIngest {
	return &besIngest{
		secrets: secrets, send: send, now: time.Now,
		builds: map[string]*besBuild{}, streams: map[string]int{}, stop: make(chan struct{}),
	}
}

func isBes(path string) bool { return path == besLifecycle || path == besStream }

func (g *besIngest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/grpc")
	if r.URL.Path == besLifecycle {
		// It says that a build is queued, has started or has ended. The stream says it better.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(besAckWait))
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxBesEvent))
		_, _ = w.Write(make([]byte, 5)) // an empty message
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
		return
	}
	g.stream(w, r)
	w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
}

// besConn is one stream of events.
type besConn struct {
	tenant  string
	secrets []string
	kept    bool // it is within the bounds
	last    int64
	build   *besBuild
}

func (g *besIngest) stream(w http.ResponseWriter, r *http.Request) {
	conn := &besConn{tenant: tenantOf(r.Context()), secrets: append(slices.Clone(g.secrets), r.Header.Values(keyHeader)...)}
	conn.kept = g.enter(conn.tenant)
	defer g.leave(conn)

	control := http.NewResponseController(w)
	w.WriteHeader(http.StatusOK)
	_ = control.Flush()
	frames := &besFrames{in: bufio.NewReaderSize(r.Body, 64<<10)}
	var deadline time.Time
	for {
		if now := time.Now(); deadline.Sub(now) < besSilence-time.Minute {
			deadline = now.Add(besSilence)
			_ = control.SetReadDeadline(deadline)
		}
		limit := maxBesHead
		if conn.kept {
			limit = maxBesEvent
		}
		message, whole, err := frames.next(limit)
		if err != nil {
			return // the end, or the client is gone
		}
		id, sequence, event, complete := orderedEvent(message)
		if sequence <= 0 {
			sequence = conn.last + 1
		}
		conn.last = sequence
		if conn.kept && whole && complete {
			g.keep(conn, id, sequence, event)
		}
		if _, err := w.Write(besAck(id, sequence)); err != nil {
			return
		}
		if !frames.another() {
			_ = control.SetWriteDeadline(time.Now().Add(besAckWait))
			if control.Flush() != nil {
				return
			}
		}
	}
}

// enter counts a stream, and says whether it may be kept.
func (g *besIngest) enter(tenant string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.open >= maxBesStreams || g.streams[tenant] >= maxBesTenantStreams {
		log.Print("results: too many builds at once; one gets no page")
		return false
	}
	g.open++
	g.streams[tenant]++
	return true
}

func (g *besIngest) leave(conn *besConn) {
	if !conn.kept {
		return
	}
	g.mu.Lock()
	g.open--
	if g.streams[conn.tenant]--; g.streams[conn.tenant] == 0 {
		delete(g.streams, conn.tenant)
	}
	g.mu.Unlock()
	if b := conn.build; b != nil {
		b.mu.Lock()
		if b.owner == conn && !b.done {
			b.left = g.now()
			// Bazel always ends with a last event, except when it is killed.
			b.publish(g, b.sawEnd, stateLost)
		}
		b.mu.Unlock()
	}
}

// keep adds an event to its build. Whatever goes wrong in here, the event is acknowledged.
func (g *besIngest) keep(conn *besConn, id []byte, sequence int64, event []byte) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("results: an event was not kept: %v", p)
		}
	}()
	now := g.now()
	if conn.build == nil {
		key, ok := pageKey(conn.tenant, string(lengthField(id, 6)))
		if !ok {
			return
		}
		if conn.build = g.attach(conn, key, string(lengthField(id, 6)), sequence, now); conn.build == nil {
			return
		}
	}
	b := conn.build
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.owner != conn {
		if !b.done && now.Sub(b.taken) > besLate && !b.page.Rival {
			b.page.Rival, b.dirty = true, true
		}
		return
	}
	if b.done || sequence <= b.last || now.Sub(b.began) > maxBesBuild || string(lengthField(id, 6)) != b.page.Invocation {
		return
	}
	b.last = sequence
	b.page.Seen = now.UnixMilli()
	failures := b.failed
	last := b.take(event)
	b.dirty = true
	switch {
	case last:
		b.publish(g, true, stateLost)
	case failures == 0 && b.failed > 0, now.Sub(b.sent) >= besEvery:
		b.publish(g, false, stateRunning)
	}
}

// attach finds the build of a stream that begins, or makes it. Bazel opens a second stream for a build
// when the first one broke, and sends again what wasn't acknowledged. The newest stream counts, since the
// old one may be a dead connection that nobody has noticed, and the page says that there was more than one.
func (g *besIngest) attach(conn *besConn, key, invocation string, sequence int64, now time.Time) *besBuild {
	g.mu.Lock()
	defer g.mu.Unlock()
	if b := g.builds[key]; b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.owner, b.taken, b.left = conn, now, time.Time{}
		b.page.Connections++
		if sequence > b.last+1 {
			b.page.Partial = true
		}
		return b
	}
	if len(g.builds) >= 2*maxBesStreams {
		log.Print("results: too many builds are unfinished; one gets no page")
		return nil
	}
	b := newBesBuild(key, conn, invocation, now)
	// The machine restarted in the middle of the build.
	b.page.Partial = sequence > 1
	g.builds[key] = b
	return b
}

// run writes the pages of long builds now and then, and forgets builds that are over.
func (g *besIngest) run() {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-tick.C:
			g.look(g.now())
		}
	}
}

func (g *besIngest) look(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, b := range g.builds {
		b.mu.Lock()
		if b.done || !b.left.IsZero() && now.Sub(b.left) > besComeBack {
			delete(g.builds, key)
		} else if b.left.IsZero() && b.dirty && now.Sub(b.sent) >= besEvery {
			b.publish(g, false, stateRunning)
		}
		b.mu.Unlock()
	}
}

// close sends what is known of the builds that are still running.
func (g *besIngest) close() {
	g.stopped.Do(func() { close(g.stop) })
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, b := range g.builds {
		b.mu.Lock()
		if !b.done && b.dirty {
			b.publish(g, false, stateLost)
		}
		b.mu.Unlock()
	}
}

// publish hands the page on. The build's lock is held.
func (b *besBuild) publish(g *besIngest, final bool, state string) {
	b.sent, b.dirty = g.now(), false
	if final {
		b.done = true
		b.stdout.flush()
		b.stderr.flush()
		state = stateFinished
	}
	b.page.State = state
	page := b.contents()
	var line bytes.Buffer
	encoder := json.NewEncoder(&line)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(page); err != nil {
		log.Printf("results: %v", err)
		return
	}
	g.send(line.Bytes(), final)
}

// besFrames reads gRPC messages.
type besFrames struct {
	in  *bufio.Reader
	buf bytes.Buffer
}

// next returns the next message, or its first limit bytes and false. It holds no more than has arrived,
// whatever length the client claims. The message is valid until the next call.
func (f *besFrames) next(limit int) (message []byte, whole bool, err error) {
	var header [5]byte
	if _, err := io.ReadFull(f.in, header[:]); err != nil {
		return nil, false, err
	}
	size := int64(binary.BigEndian.Uint32(header[1:]))
	if f.buf.Cap() > 256<<10 {
		f.buf = bytes.Buffer{}
	}
	f.buf.Reset()
	head := min(size, int64(limit))
	if _, err := io.CopyN(&f.buf, f.in, head); err != nil {
		return nil, false, err
	}
	if _, err := io.CopyN(io.Discard, f.in, size-head); err != nil {
		return nil, false, err
	}
	if header[0] != 0 { // compressed, which Bazel doesn't do
		return nil, false, nil
	}
	return f.buf.Bytes(), head == size, nil
}

// another says whether the next message is here already, so that one flush does for many.
func (f *besFrames) another() bool {
	if f.in.Buffered() < 5 {
		return false
	}
	header, err := f.in.Peek(5)
	return err == nil && int64(f.in.Buffered()) >= 5+int64(binary.BigEndian.Uint32(header[1:]))
}

// besAck is a PublishBuildToolEventStreamResponse in its frame: stream_id (1), sequence_number (2).
func besAck(id []byte, sequence int64) []byte {
	message := make([]byte, 5, 32+len(id))
	if id != nil && len(id) <= maxBesStreamID {
		message = append(message, 1<<3|2)
		message = binary.AppendUvarint(message, uint64(len(id)))
		message = append(message, id...)
	}
	message = append(message, 2<<3)
	message = binary.AppendUvarint(message, uint64(sequence))
	binary.BigEndian.PutUint32(message[1:], uint32(len(message)-5))
	return message
}

// orderedEvent reads PublishBuildToolEventStreamRequest.ordered_build_event (4) -> OrderedBuildEvent:
// stream_id (1), sequence_number (2) and event (3). The message may be cut short: then it returns what
// comes before the cut, and false.
func orderedEvent(message []byte) (id []byte, sequence int64, event []byte, complete bool) {
	complete = true
	var ordered []byte
	besFields(message, &complete, func(field uint64, _ uint64, value []byte) {
		if field == 4 && value != nil {
			ordered = value
		}
	})
	besFields(ordered, &complete, func(field uint64, number uint64, value []byte) {
		switch {
		case field == 1 && value != nil:
			id = value
		case field == 2 && value == nil:
			sequence = int64(number)
		case field == 3 && value != nil:
			event = value
		}
	})
	return id, sequence, event, complete
}

// besFields calls f with every varint and length-delimited field: value is nil for a varint. Where the
// data ends too soon or is malformed it stops, and clears complete; a length-delimited field that is cut
// short is still given.
func besFields(data []byte, complete *bool, f func(field uint64, number uint64, value []byte)) {
	for len(data) > 0 {
		tag, n := uvarint(data)
		if n == 0 {
			*complete = false
			return
		}
		data = data[n:]
		skip := 0
		switch tag & 7 {
		case 0:
			number, n := uvarint(data)
			if n == 0 {
				*complete = false
				return
			}
			f(tag>>3, number, nil)
			skip = n
		case 1:
			skip = 8
		case 5:
			skip = 4
		case 2:
			size, n := uvarint(data)
			if n == 0 {
				*complete = false
				return
			}
			data = data[n:]
			if size > uint64(len(data)) {
				*complete = false
				size = uint64(len(data))
			}
			f(tag>>3, 0, data[:size:size])
			skip = int(size)
		default:
			*complete = false
			return
		}
		if skip > len(data) {
			*complete = false
			return
		}
		data = data[skip:]
	}
}

// number is a varint field, or 0.
func number(data []byte, field uint64) int64 {
	v, _ := varintField(data, field)
	return int64(v)
}

// bazelEvent is the build_event_stream.BuildEvent in a google.devtools.build.v1.BuildEvent: bazel_event
// (60), an Any. finished says that it is component_stream_finished (59) instead: nothing comes after it.
func bazelEvent(event []byte) (value []byte, finished bool) {
	if lengthField(event, 59) != nil {
		return nil, true
	}
	wrapped := lengthField(event, 60)
	if !strings.HasSuffix(string(lengthField(wrapped, 1)), "/build_event_stream.BuildEvent") {
		return nil, false
	}
	return lengthField(wrapped, 2), false
}
