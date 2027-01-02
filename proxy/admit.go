package main

// Fair shares of the machine (#91). Buildfarm's queue is first in, first out, and nothing can be moved in
// it, so a tenant with a thousand compiles would have them all done before another's first. With
// GROTZ_FAIR=1 the proxy forwards only as many Execute calls as the machines awake can work on and holds
// the rest. When one ends, the next comes from the tenant with the fewest forwarded, between equals
// from the one whose last turn is longest ago, and of one tenant the oldest goes first. A tenant alone gets
// every slot.
//
// A slot says that Buildfarm has a call, not that there is work behind it: an action that no machine can run
// waits there for ever. So a tenant's even share doesn't depend on others giving theirs back. Once one of its
// calls has waited for turnPatience, every tenant gets its share at once, above the limit, until a slot is
// free again. Those calls wait in Buildfarm's queue behind all that it has, so they take nothing from it.
//
// Buildfarm goes on with an action whose caller has gone, so the action keeps its slot, and the proxy stays on
// the line for it, until it ends (admit_stream.go, #106).
//
// To Bazel a held call looks like one in Buildfarm's queue: it gets an Operation in the stage QUEUED now
// and then. Bazel takes the name of the last Operation it saw for the call's, so the name may change once
// Buildfarm answers. If the call breaks off before that, Bazel asks for the made-up name with
// WaitExecution, gets NOT_FOUND and calls Execute again (its GrpcRemoteExecutor, 9.3.3).
//
// Known limits:
//   - Nothing stops the actions of a cancelled build, so its tenant waits for them like for any others.
//   - What the proxy knows is gone when it starts again. Actions that Buildfarm still has then are counted once
//     somebody asks for them, and a WaitExecution, which is never held, can go above the limit.
//   - A call that breaks off while it is held has lost its place, and goes to the back of its tenant's line.
//   - A tenant whose own calls keep all of its share without working waits for them like before.

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	fairEnv      = "GROTZ_FAIR"       // 1: on
	fairSlotsEnv = "GROTZ_FAIR_SLOTS" // instead of slotsPerMachine, for tests and other machines

	// What a machine works on at once: 16 actions run and 8 fetch their inputs (buildfarm.yml,
	// start-executor.sh). Any more would wait in Buildfarm's queue, in the order they came.
	slotsPerMachine = 24

	// The pace of Buildfarm's own keepalives (executeKeepaliveAfterSeconds in buildfarm.yml), which Fly's
	// idle_timeout allows for. The first comes only after this time too: a call held for less is passed on
	// untouched, and one that fails before Bazel has a name costs it one retry instead of two.
	heldKeepalive = 20 * time.Second
	heldName      = "grotz-held/"

	waitPathSuffix = "Execution/WaitExecution"
	// Requests of Execute and WaitExecution are a digest or a name. A larger one isn't looked into.
	maxPeek = 4 << 10
	// A client that takes none of its answer for this long loses the call, which would keep its slot.
	answerPatience = 30 * time.Second
	// A call that has waited this long for its turn, with its tenant below its even share, waits no more. On a
	// machine with enough to do, slots come free all the time, and the line keeps its order.
	turnPatience = 30 * time.Second
	// An action without a caller keeps its slot, and the machine awake, no longer than this. None runs for more
	// than an hour (maximumActionTimeout in buildfarm.yml), but one that no machine can run waits for ever.
	strandedPatience = 65 * time.Minute
)

// ticket is an Execute or WaitExecution call, from its arrival to its end.
type ticket struct {
	tenant string
	// work names what Buildfarm does for the call, never "". Calls for the same work take one slot together.
	work      string
	number    uint64        // in order of arrival
	since     time.Time     // its arrival
	ready     chan struct{} // closed when the call may be forwarded
	forwarded bool
	charged   bool // it takes a slot

	hangUp    context.CancelFunc // ends its stream from Buildfarm; nil while there is none
	operation string             // the name that Buildfarm gave the action, once it has
	stranded  bool               // the caller has gone, and the stream goes on
	limit     *time.Timer        // of a stranded one
}

// share is what one tenant has.
type share struct {
	charged int
	waiting []*ticket // oldest first
}

// admission decides which calls are forwarded. Its methods may be called on nil, which is GROTZ_FAIR unset.
type admission struct {
	slots int           // for each machine
	held  *atomic.Int64 // the calls that wait here; the scaler counts them as queued (scale.go)

	mu       sync.Mutex
	machines int
	charged  int
	jammed   bool // a call waited for turnPatience, and no slot has come free since
	arrived  uint64
	shares   map[string]*share
	turns    uint64
	lastTurn map[string]uint64    // of each tenant ever served; kept when its share goes, or it would count as new
	working  map[string][]*ticket // the forwarded calls for each work
	names    map[string]string    // the work of each operation that one of those calls has the name of
	stranded int

	closed  chan struct{}
	closing sync.Once

	patience         time.Duration // answerPatience
	strandedPatience time.Duration

	now   func() time.Time                       // tests change these two
	after func(d time.Duration) <-chan time.Time // the time between keepalives
}

// newAdmission takes the values of GROTZ_FAIR and GROTZ_FAIR_SLOTS. It returns nil if it is off.
func newAdmission(fair, slots string, held *atomic.Int64) (*admission, error) {
	if fair != "1" {
		return nil, nil
	}
	a := &admission{
		slots: slotsPerMachine, held: held, machines: 1,
		shares: map[string]*share{}, lastTurn: map[string]uint64{}, working: map[string][]*ticket{}, names: map[string]string{},
		closed: make(chan struct{}), patience: answerPatience, strandedPatience: strandedPatience, now: time.Now, after: time.After,
	}
	if slots != "" {
		n, err := strconv.Atoi(slots)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("%s must be a number above 0", fairSlotsEnv)
		}
		a.slots = n
	}
	return a, nil
}

// close ends the calls that wait, when the server shuts down.
func (a *admission) close() {
	if a != nil {
		a.closing.Do(func() { close(a.closed) })
	}
}

// machinesAwake is the number of machines that run actions, this one included, from the server's metrics.
// Buildfarm counts the workers that are registered, every 30 s. So an executor that was woken but never
// came up isn't counted, and one that did is, up to 30 s late. 0 is unknown.
func machinesAwake(metrics string) int {
	n, _ := gauge(metrics, "execute_worker_pool_size")
	return int(n)
}

// setMachines changes how many machines there is work for.
func (a *admission) setMachines(n int) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.machines = max(n, 1)
	a.dispatch()
}

// arrive takes a call in. It may be ready at once; if not, it waits for its turn. Without work it is like no other.
func (a *admission) arrive(tenant, work string) *ticket {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.ticket(tenant, work)
	if len(a.working[t.work]) > 0 {
		a.forward(t, false)
		return t
	}
	s := a.share(tenant)
	s.waiting = append(s.waiting, t)
	a.held.Add(1)
	a.dispatch()
	return t
}

// resume takes in a call for work that Buildfarm already has, whatever is forwarded: after a broken
// connection Bazel waits for its action with WaitExecution, and the action still has its slot. work is
// operationWork of the name it asks for.
func (a *admission) resume(tenant, work string) *ticket {
	a.mu.Lock()
	defer a.mu.Unlock()
	if action, ok := a.names[work]; ok {
		work = action
	}
	t := a.ticket(tenant, work)
	a.forward(t, len(a.working[work]) == 0)
	return t
}

// ticket makes one. The caller has a.mu, as for the methods below.
func (a *admission) ticket(tenant, work string) *ticket {
	a.arrived++
	if work == "" {
		work = fmt.Sprint("call ", a.arrived)
	}
	return &ticket{tenant: tenant, work: work, number: a.arrived, since: a.now(), ready: make(chan struct{})}
}

// leave is for a call whose caller has gone, answered or not. If Buildfarm still works for it and no other call
// is known to be on the line for that, its stream stays.
func (a *admission) leave(t *ticket) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t.hangUp != nil && a.twin(t) == nil {
		t.stranded = true
		a.stranded++
		hangUp := t.hangUp
		t.limit = time.AfterFunc(a.strandedPatience, func() {
			log.Printf("an action without a caller kept its slot for %v; giving it back", a.strandedPatience)
			hangUp()
		})
		return
	}
	a.remove(t)
}

// twin is another call with a stream from the same operation, or nil. The caller has a.mu.
func (a *admission) twin(t *ticket) *ticket {
	if t.operation == "" {
		return nil
	}
	for _, o := range a.working[t.work] {
		if o != t && o.hangUp != nil && o.operation == t.operation {
			return o
		}
	}
	return nil
}

// remove takes a call out, with its stream. The caller has a.mu.
func (a *admission) remove(t *ticket) {
	if t.hangUp != nil {
		t.hangUp()
		t.hangUp = nil
	}
	if t.stranded {
		t.stranded = false
		t.limit.Stop()
		a.stranded--
	}
	s := a.share(t.tenant)
	if !t.forwarded {
		for i, w := range s.waiting {
			if w == t {
				s.waiting = append(s.waiting[:i], s.waiting[i+1:]...)
				a.held.Add(-1)
				break
			}
		}
	} else {
		var others []*ticket
		known := false
		for _, o := range a.working[t.work] {
			if o != t {
				others = append(others, o)
				known = known || o.operation == t.operation
			}
		}
		if name := operationWork(t.operation); !known && a.names[name] == t.work {
			delete(a.names, name)
		}
		if len(others) > 0 {
			a.working[t.work] = others
			if t.charged {
				a.charge(others[0]) // Buildfarm still works on it, for them
			}
		} else {
			delete(a.working, t.work)
		}
	}
	if t.charged {
		t.charged = false
		s.charged--
		a.charged--
	}
	a.dispatch()
	if s.charged == 0 && len(s.waiting) == 0 {
		delete(a.shares, t.tenant)
	}
}

// share is the tenant's, made when it has none: leave deletes one that holds nothing.
func (a *admission) share(tenant string) *share {
	s := a.shares[tenant]
	if s == nil {
		s = &share{}
		a.shares[tenant] = s
	}
	return s
}

func (a *admission) charge(t *ticket) {
	t.charged = true
	a.share(t.tenant).charged++
	a.charged++
}

func (a *admission) forward(t *ticket, charged bool) {
	t.forwarded = true
	if charged {
		a.charge(t)
	}
	a.working[t.work] = append(a.working[t.work], t)
	close(t.ready)
}

// dispatch fills the free slots: each goes to the tenant that has the fewest. Between equals it goes to
// the one whose last turn is longest ago, a new tenant first: if the oldest call decided, a single call would
// wait behind all those of as many busy tenants as there are slots. Between new ones the oldest call decides.
// With no slot free, it gives the tenants their even share if they have waited long enough for it.
func (a *admission) dispatch() {
	for {
		limit, tenants := a.slots*a.machines, 0
		for _, s := range a.shares {
			if s.charged > 0 || len(s.waiting) > 0 {
				tenants++
			}
		}
		even := max(1, limit/max(1, tenants))
		free := a.charged < limit
		if free {
			a.jammed = false
		}
		var next *share
		tenant := ""
		for name, s := range a.shares {
			if len(s.waiting) == 0 {
				continue
			}
			if !free && s.charged < even && a.now().Sub(s.waiting[0].since) >= turnPatience {
				a.jammed = true
			}
			if next == nil || cmp.Or(
				cmp.Compare(s.charged, next.charged),
				cmp.Compare(a.lastTurn[name], a.lastTurn[tenant]),
				cmp.Compare(s.waiting[0].number, next.waiting[0].number)) < 0 {
				next, tenant = s, name
			}
		}
		if next == nil || !free && (!a.jammed || next.charged >= even) {
			return
		}
		a.turns++
		a.lastTurn[tenant] = a.turns
		t := next.waiting[0]
		next.waiting = next.waiting[1:]
		a.held.Add(-1)
		a.forward(t, true)
		a.join(t.work)
	}
}

// overdue is for a call that has waited for turnPatience.
func (a *admission) overdue() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dispatch()
}

// join forwards the calls that wait for work that was just forwarded. Buildfarm runs an action that several
// callers want only once (mergeExecutions, on by default), and answers from the result for a minute after,
// so they take nobody's slot, and would only wait behind slow compiles for an answer that is there.
func (a *admission) join(work string) {
	for _, s := range a.shares {
		kept := s.waiting[:0:0]
		for _, t := range s.waiting {
			if t.work == work {
				a.held.Add(-1)
				a.forward(t, false)
			} else {
				kept = append(kept, t)
			}
		}
		s.waiting = kept
	}
}

// handler puts the admission in front of next.
func (a *admission) handler(next http.Handler) http.Handler {
	if a == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Buildfarm refuses what isn't gRPC.
		grpc := strings.HasPrefix(r.Header.Get("content-type"), "application/grpc")
		switch {
		case grpc && strings.HasSuffix(r.URL.Path, executePathSuffix):
			a.execute(next, w, r)
		case grpc && strings.HasSuffix(r.URL.Path, waitPathSuffix):
			a.waitExecution(next, w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// wholeRequest reads the request to its end: Buildfarm doesn't answer before that, and a slot is for work. And
// a stream that outlives its caller can't read from it. It returns nil if it has refused the call.
func wholeRequest(w http.ResponseWriter, r *http.Request) *http.Request {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPeek+1))
	if err != nil {
		refuse(w, r, "14", "the request could not be read", http.StatusBadRequest)
		return nil
	}
	if len(body) > maxPeek {
		refuseUnread(w, r, "8", fmt.Sprintf("the request is larger than %d bytes", maxPeek), http.StatusRequestEntityTooLarge)
		return nil
	}
	whole := *r
	whole.Body = io.NopCloser(bytes.NewReader(body))
	return &whole
}

func (a *admission) waitExecution(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if r = wholeRequest(w, r); r == nil {
		return
	}
	name := string(lengthField(peekMessage(r), 1)) // WaitExecutionRequest.name
	if strings.HasPrefix(name, heldName) {
		refuse(w, r, "5", "the call was still waiting for its turn", http.StatusNotFound)
		return
	}
	t := a.resume(tenantOf(r.Context()), operationWork(name))
	defer a.leave(t)
	next.ServeHTTP(&promptWriter{w, a.patience}, withTicket(r, t))
}

func (a *admission) execute(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if r = wholeRequest(w, r); r == nil {
		return
	}
	work := ""
	request := peekMessage(r)
	// ExecuteRequest.action_digest (6), and instance_name (1).
	if digest := lengthField(request, 6); digest != nil {
		work = "action " + string(lengthField(request, 1)) + "\x00" + string(digest)
	}
	start := a.now()
	t := a.arrive(tenantOf(r.Context()), work)
	// Deferred: ReverseProxy ends a call that was cut off with a panic.
	defer a.leave(t)
	recorder, recorded := w.(interface{ setHeld(time.Duration) })
	w = &promptWriter{w, a.patience} // also while it is held: its turn can come during a write
	h, ok := a.hold(t, w, r)
	if recorded {
		recorder.setHeld(a.now().Sub(start))
	}
	if !ok {
		return
	}
	r = withTicket(r, t)
	if h == nil {
		next.ServeHTTP(w, r)
		return
	}
	// The headers are gone, so they can't name a compression that Buildfarm would choose.
	r.Header.Del("Grpc-Accept-Encoding")
	next.ServeHTTP(h, r)
	h.finish()
}

// hold waits until the call may be forwarded, and says whether it may. If it has begun to answer, the rest
// of the answer must go through the heldWriter.
func (a *admission) hold(t *ticket, w http.ResponseWriter, r *http.Request) (*heldWriter, bool) {
	select {
	case <-t.ready: // whatever else is
		return nil, true
	default:
	}
	var h *heldWriter
	var frame []byte
	overdue := a.after(turnPatience)
	for {
		select {
		case <-t.ready:
			return h, true
		case <-r.Context().Done():
			return h, false
		case <-a.closed:
			if h == nil {
				refuse(w, r, "14", "the server is shutting down", http.StatusServiceUnavailable)
			} else {
				refuse(h, r, "14", "the server is shutting down", http.StatusServiceUnavailable)
				h.finish()
			}
			return h, false
		case <-overdue:
			a.overdue()
		case <-a.after(heldKeepalive):
			if h == nil {
				frame = heldOperation()
				h = &heldWriter{to: w, header: http.Header{}}
				w.Header().Set("Content-Type", "application/grpc")
				w.WriteHeader(http.StatusOK)
			}
			if _, err := w.Write(frame); err != nil {
				return h, false
			}
			if err := http.NewResponseController(w).Flush(); err != nil {
				return h, false
			}
		}
	}
}

// serveMetrics adds to the watcher's answer to GET /metrics/proxy. It names no tenant.
func (a *admission) serveMetrics(w http.ResponseWriter, r *http.Request) {
	if a == nil || r.Method != http.MethodGet {
		return
	}
	a.mu.Lock()
	slots, charged, stranded := a.slots*a.machines, a.charged, a.stranded
	a.mu.Unlock()
	for _, m := range []struct {
		name  string
		value int64
	}{
		{"grotz_execute_slots", int64(slots)},
		{"grotz_execute_slots_taken", int64(charged)},
		{"grotz_stranded_calls", int64(stranded)},
		{"grotz_held_calls", a.held.Load()},
	} {
		fmt.Fprintf(w, "# TYPE %s gauge\n%s %d\n", m.name, m.name, m.value)
	}
}

// heldOperation is the gRPC frame of a google.longrunning.Operation with a new name (1) and, as metadata
// (2), an Any with ExecuteOperationMetadata.stage (1) = QUEUED (2). Without metadata Bazel would show the
// action as running.
func heldOperation() []byte {
	var id [16]byte
	_, _ = rand.Read(id[:]) // never fails
	metadata := appendField(nil, 1, []byte("type.googleapis.com/build.bazel.remote.execution.v2.ExecuteOperationMetadata"))
	metadata = appendField(metadata, 2, []byte{1 << 3, 2})
	operation := appendField(nil, 1, []byte(heldName+hex.EncodeToString(id[:])))
	return grpcFrame(appendField(operation, 2, metadata))
}

// appendField appends a length-delimited field of a protocol buffer.
func appendField(to []byte, field uint64, value []byte) []byte {
	to = binary.AppendUvarint(to, field<<3|2)
	to = binary.AppendUvarint(to, uint64(len(value)))
	return append(to, value...)
}

func grpcFrame(message []byte) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)
}

// peekMessage returns the first message of a gRPC request and leaves it in the body. It returns nil if that
// is compressed, or too large to be looked into.
func peekMessage(r *http.Request) []byte {
	if r.Body == nil {
		return nil
	}
	body := bufio.NewReaderSize(r.Body, maxPeek)
	r.Body = struct {
		io.Reader
		io.Closer
	}{body, r.Body}
	head, err := body.Peek(5)
	if err != nil || head[0] != 0 {
		return nil
	}
	size := binary.BigEndian.Uint32(head[1:])
	if size > maxPeek-5 {
		return nil
	}
	frame, err := body.Peek(5 + int(size))
	if err != nil {
		return nil
	}
	return append([]byte{}, frame[5:]...)
}

// promptWriter ends a call whose client takes nothing for a while. A slow one that takes some goes on.
type promptWriter struct {
	http.ResponseWriter
	patience time.Duration
}

func (p *promptWriter) Unwrap() http.ResponseWriter { return p.ResponseWriter }

func (p *promptWriter) Write(b []byte) (int, error) {
	written := 0
	for {
		// Small pieces, so that the time is for each and not for a large answer.
		piece := b[written:min(len(b), written+16<<10)]
		n, err := 0, p.soon(func(to http.ResponseWriter) (err error) { _, err = to.Write(piece); return err })
		if err == nil {
			n = len(piece)
		}
		written += n
		if err != nil || written == len(b) {
			return written, err
		}
	}
}

// FlushError is what http.ResponseController calls.
func (p *promptWriter) FlushError() error {
	return p.soon(func(to http.ResponseWriter) error { return http.NewResponseController(to).Flush() })
}

func (p *promptWriter) soon(send func(http.ResponseWriter) error) error {
	control := http.NewResponseController(p.ResponseWriter)
	_ = control.SetWriteDeadline(time.Now().Add(p.patience))
	err := send(p.ResponseWriter)
	_ = control.SetWriteDeadline(time.Time{})
	return err
}

// heldWriter takes Buildfarm's answer to a call that has got its headers, and a few Operations, already.
// Headers that come now are dropped. If they have the call's status, because Buildfarm refused it without
// a message (gRPC's "Trailers-Only"), finish sends that as trailers.
type heldWriter struct {
	to     http.ResponseWriter
	header http.Header // what ReverseProxy or refuse sets, before and after the body
	status int
}

func (h *heldWriter) Header() http.Header { return h.header }

// Unwrap lets http.ResponseController flush.
func (h *heldWriter) Unwrap() http.ResponseWriter { return h.to }

func (h *heldWriter) WriteHeader(status int) {
	if h.status == 0 && status >= 200 {
		h.status = status
	}
}

func (h *heldWriter) Write(p []byte) (int, error) {
	h.WriteHeader(http.StatusOK)
	if h.status != http.StatusOK {
		return len(p), nil // a page for people, not messages
	}
	return h.to.Write(p)
}

// finish sends the trailers. ReverseProxy leaves them among the headers, under TrailerPrefix or, if the
// header Trailer announced them, under their own names.
func (h *heldWriter) finish() {
	h.WriteHeader(http.StatusOK)
	announced := map[string]bool{}
	for _, names := range h.header["Trailer"] {
		for name := range strings.SplitSeq(names, ",") {
			announced[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
		}
	}
	// Then all its other headers belong to the status, such as grpc-status-details-bin, which tells Bazel
	// which inputs to upload again.
	only := h.header.Get("Grpc-Status") != ""
	to := h.to.Header()
	for name, values := range h.header {
		switch name {
		case "Trailer", "Content-Type", "Content-Length", "Date", "Grpc-Encoding", "Grpc-Accept-Encoding":
			continue
		}
		if strings.HasPrefix(name, http.TrailerPrefix) {
			to[name] = values
		} else if only || announced[name] {
			to[http.TrailerPrefix+name] = values
		}
	}
	if h.status != http.StatusOK && grpcStatus(to) == nil {
		to.Set(http.TrailerPrefix+"Grpc-Status", "14")
		to.Set(http.TrailerPrefix+"Grpc-Message", fmt.Sprintf("buildfarm answered with HTTP %d", h.status))
	}
}
