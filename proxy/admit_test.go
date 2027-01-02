package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testAdmission(t *testing.T, slots string) *admission {
	t.Helper()
	a, err := newAdmission("1", slots, new(atomic.Int64))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func isReady(t *ticket) bool {
	select {
	case <-t.ready:
		return true
	default:
		return false
	}
}

// arriveAll lets n calls of a tenant arrive, each for work of its own.
func arriveAll(a *admission, tenant string, n int) []*ticket {
	var out []*ticket
	for i := range n {
		out = append(out, a.arrive(tenant, fmt.Sprint(tenant, " ", i, " ", a.arrived)))
	}
	return out
}

func readyOf(tickets []*ticket) int {
	n := 0
	for _, t := range tickets {
		if isReady(t) {
			n++
		}
	}
	return n
}

// checkEmpty fails if calls that have all left still hold something.
func checkEmpty(t *testing.T, a *admission) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.charged != 0 || a.held.Load() != 0 || len(a.shares) != 0 || len(a.working) != 0 || len(a.names) != 0 || a.stranded != 0 {
		t.Errorf("left behind: %d slots, %d held, %d shares, %d works, %d names, %d stranded",
			a.charged, a.held.Load(), len(a.shares), len(a.working), len(a.names), a.stranded)
	}
}

func TestFairIsOffUnlessSetTo1(t *testing.T) {
	for _, value := range []string{"", "0"} {
		a, err := newAdmission(value, "", nil)
		if a != nil || err != nil {
			t.Errorf("GROTZ_FAIR=%q: %v, %v", value, a, err)
		}
		// All of these must do nothing.
		a.setMachines(3)
		a.close()
		a.serveMetrics(nil, nil)
		next, transport := http.NewServeMux(), &http.Transport{}
		if a.handler(next) != http.Handler(next) || a.transport(transport) != http.RoundTripper(transport) || a.busy() {
			t.Error("the calls don't go straight through")
		}
	}
	for _, value := range []string{"0", "-1", "many"} {
		if _, err := newAdmission("1", value, nil); err == nil {
			t.Errorf("GROTZ_FAIR_SLOTS=%q was accepted", value)
		}
	}
}

func TestATenantAloneGetsEverySlotInOrder(t *testing.T) {
	a := testAdmission(t, "")
	calls := arriveAll(a, "a/a", 60)
	if n := readyOf(calls); n != 24 || a.held.Load() != 36 {
		t.Fatalf("%d forwarded and %d held, want 24 and 36", n, a.held.Load())
	}
	// Whichever ends, the oldest is next.
	a.leave(calls[23])
	a.leave(calls[5])
	if !isReady(calls[24]) || !isReady(calls[25]) || isReady(calls[26]) {
		t.Error("the next calls weren't the oldest")
	}
	// An executor comes up: 24 more. When it goes, nothing new starts until its work has ended.
	a.setMachines(2)
	if n := readyOf(calls); n != 24+24+2 {
		t.Errorf("%d forwarded with two machines", n)
	}
	a.setMachines(0) // unknown is one machine
	a.leave(calls[0])
	if isReady(calls[50]) {
		t.Error("a call was forwarded over the limit")
	}
	for i, c := range calls {
		if i != 23 && i != 5 && i != 0 {
			a.leave(c)
		}
	}
	checkEmpty(t, a)
}

func TestTwoTenantsConvergeOnHalf(t *testing.T) {
	a := testAdmission(t, "")
	first, second := arriveAll(a, "a/a", 100), arriveAll(a, "b/b", 100)
	running := func(tickets []*ticket) (out []*ticket) {
		for _, c := range tickets {
			if isReady(c) && c.charged {
				out = append(out, c)
			}
		}
		return out
	}
	if n := len(running(second)); n != 0 {
		t.Fatalf("%d of the second tenant forwarded before a slot was free", n)
	}
	// Each slot that the first gives up goes to the second, until they have the same.
	for range 12 {
		a.leave(running(first)[0])
	}
	for range 50 {
		if x, y := len(running(first)), len(running(second)); x != 12 || y != 12 {
			t.Fatalf("%d and %d forwarded, want 12 each", x, y)
		}
		// Two actions end, whosever they are.
		a.leave(running(second)[0])
		a.leave(running(first)[0])
	}
	// A third that arrives gets the next slots.
	third := arriveAll(a, "c/c", 3)
	for range 3 {
		a.leave(running(first)[0])
	}
	if n := len(running(third)); n != 3 {
		t.Errorf("the third tenant has %d slots, want 3", n)
	}
	// What one doesn't use, the others get.
	for _, c := range append(first, third...) {
		if !c.forwarded || c.charged {
			a.leave(c)
		}
	}
	if n := len(running(second)); n != 24 {
		t.Errorf("the tenant that is left has %d slots, want 24", n)
	}
}

// endOldest ends the forwarded call of these that came first, and returns the rest.
func endOldest(t *testing.T, a *admission, calls []*ticket) []*ticket {
	t.Helper()
	for i, c := range calls {
		if isReady(c) {
			a.leave(c)
			return append(append([]*ticket{}, calls[:i]...), calls[i+1:]...)
		}
	}
	t.Fatal("none is forwarded")
	return nil
}

// As many busy tenants as slots: whenever a call ends, its tenant has as few as the newcomer.
func TestANewTenantIsNotStarved(t *testing.T) {
	a := testAdmission(t, "2")
	first, second := arriveAll(a, "a/a", 200), arriveAll(a, "b/b", 200)
	// The first tenant has both slots. Let each have one.
	first = endOldest(t, a, first)
	if readyOf(first) != 1 || readyOf(second) != 1 {
		t.Fatalf("%d and %d forwarded, want 1 each", readyOf(first), readyOf(second))
	}
	// Again and again, so that it is new only the first time.
	for round := range 5 {
		single := a.arrive("c/c", fmt.Sprint("single ", round))
		for turn := 1; !isReady(single); turn++ {
			if turn > 3 {
				t.Fatalf("round %d: still held after %d turns", round, turn-1)
			}
			if readyOf(first) > 0 {
				first = endOldest(t, a, first)
			} else {
				second = endOldest(t, a, second)
			}
		}
		a.leave(single)
	}
}

// A tenant that comes with one call at a time isn't new each time, or it would keep another waiting.
func TestATenantThatComesBackIsNotNew(t *testing.T) {
	a := testAdmission(t, "1")
	a.leave(a.arrive("a/a", "earlier"))
	running := a.arrive("b/b", "0")
	waits := a.arrive("a/a", "x")
	again := a.arrive("b/b", "1")
	a.leave(running)
	if !isReady(waits) || isReady(again) {
		t.Error("the one served last went first")
	}
	// b/b and then c/c hold nothing for a moment, and a/a waits since before.
	a.leave(waits)
	waits = a.arrive("a/a", "y")
	a.leave(again)
	again = a.arrive("b/b", "2")
	a.leave(waits)
	waits = a.arrive("a/a", "z")
	a.leave(again)
	if !isReady(waits) {
		t.Error("the tenants don't take turns")
	}
	a.leave(waits)
	checkEmpty(t, a)
}

// Without the pipe to proxy wake, the limit still has to follow the machines.
func TestTheLimitFollowsTheMachinesWithoutWaking(t *testing.T) {
	a := testAdmission(t, "2")
	seen := newBuilds()
	seen.held.Store(1)
	s := newScaler(1, seen.idleFor)
	read, write := io.Pipe()
	read.Close()
	at := time.Unix(1000, 0)
	var pipe io.Writer = write
	pipe = scaleOnce(s, at, "execute_worker_pool_size 2.0\n", nil, seen, a, pipe)
	if pipe == nil || a.machines != 2 {
		t.Fatalf("%d machines, pipe %v", a.machines, pipe)
	}
	if pipe = scaleOnce(s, at.Add(wakeAfter), "", io.EOF, seen, a, pipe); pipe != nil {
		t.Fatal("the broken pipe wasn't noticed")
	}
	if a.machines != 2 {
		t.Error("metrics that can't be read changed the limit")
	}
	scaleOnce(s, at.Add(time.Minute), "execute_worker_pool_size 1.0\n", nil, seen, a, nil)
	if a.machines != 1 {
		t.Errorf("%d machines after the pipe broke, want 1", a.machines)
	}
}

func TestAClientThatLeavesHoldsNothing(t *testing.T) {
	a := testAdmission(t, "1")
	calls := arriveAll(a, "a/a", 3)
	a.leave(calls[1])
	if a.held.Load() != 1 {
		t.Errorf("%d held, want 1", a.held.Load())
	}
	a.leave(calls[0])
	if isReady(calls[1]) || !isReady(calls[2]) {
		t.Error("the slot didn't go to the one that still waits")
	}
	a.leave(calls[2])
	checkEmpty(t, a)
}

// Buildfarm runs an action once for all who want it, and then answers from the result.
func TestTheSameActionTakesOneSlot(t *testing.T) {
	a := testAdmission(t, "2")
	slow := a.arrive("a/a", "slow")
	one := a.arrive("a/a", "twin")
	waits := a.arrive("a/a", "other")
	two := a.arrive("b/b", "twin") // its twin is forwarded already
	if !isReady(two) || isReady(waits) || a.charged != 2 {
		t.Fatalf("the twin didn't ride along: %d slots taken", a.charged)
	}
	// The first caller leaves, and the action goes on for the second, in the same slot.
	a.leave(one)
	if a.charged != 2 || isReady(waits) || a.shares["b/b"].charged != 1 {
		t.Errorf("the slot was given away while the action runs")
	}
	a.leave(two)
	if !isReady(waits) {
		t.Error("the slot wasn't given back")
	}
	// Twins that both wait are forwarded together, past slow calls of their tenant.
	x := a.arrive("a/a", "x")
	y := a.arrive("a/a", "y")
	x2 := a.arrive("a/a", "x")
	a.leave(slow)
	if !isReady(x) || !isReady(x2) || isReady(y) || a.charged != 2 || a.held.Load() != 1 {
		t.Errorf("x %v, its twin %v, y %v, %d slots", isReady(x), isReady(x2), isReady(y), a.charged)
	}
	for _, c := range []*ticket{waits, x, x2, y} {
		a.leave(c)
	}
	checkEmpty(t, a)
}

// After a broken connection the action runs on, and its slot isn't free.
func TestWaitExecutionTakesItsSlotAgain(t *testing.T) {
	a := testAdmission(t, "1")
	one, two := a.resume("a/a", "operation 1"), a.resume("a/a", "operation 2")
	again := a.resume("a/a", "operation 2")
	held := a.arrive("a/a", "x")
	if !isReady(one) || !isReady(two) || !isReady(again) || a.charged != 2 || isReady(held) {
		t.Fatalf("%d slots taken, want 2", a.charged)
	}
	a.leave(one)
	if isReady(held) {
		t.Error("forwarded over the limit")
	}
	a.leave(two)
	a.leave(again)
	if !isReady(held) {
		t.Error("the slot wasn't given back")
	}
	a.leave(held)
	checkEmpty(t, a)
}

// clocked is an admission whose clock the test moves.
func clocked(t *testing.T, slots string) (*admission, func(time.Duration)) {
	a := testAdmission(t, slots)
	now := time.Unix(1000, 0)
	a.now = func() time.Time { return now }
	return a, func(d time.Duration) {
		now = now.Add(d)
		a.overdue() // as the calls' own timers do
	}
}

// getsItsShare checks that the tenant b/b gets its even share though a/a never gives a slot back: after
// one wait, and from then on at once.
func getsItsShare(t *testing.T, a *admission, pass func(time.Duration), even int) {
	t.Helper()
	calls := arriveAll(a, "b/b", even+5)
	pass(turnPatience - time.Second)
	if n := readyOf(calls); n != 0 {
		t.Fatalf("%d forwarded above the limit before their time", n)
	}
	pass(time.Second)
	if n := readyOf(calls); n != even {
		t.Fatalf("%d forwarded, want the even share, %d", n, even)
	}
	for i, c := range calls { // the oldest first, and the next as soon as one ends
		if !isReady(c) {
			t.Fatalf("call %d has to wait again", i)
		}
		a.leave(c)
	}
	for range 3 { // one at a time, with nothing in between
		c := a.arrive("b/b", "single")
		if !isReady(c) {
			t.Fatal("a single call has to wait again")
		}
		a.leave(c)
	}
}

func TestActionsThatNoMachineCanRun(t *testing.T) {
	a, pass := clocked(t, "")
	stuck := arriveAll(a, "a/a", 24)
	getsItsShare(t, a, pass, 12)
	// Once a slot is free, the line has its order again.
	c := a.arrive("b/b", "x")
	a.leave(stuck[0])
	a.leave(c)
	last := a.arrive("a/a", "y")
	if held := a.arrive("b/b", "z"); isReady(held) || !isReady(last) || a.jammed {
		t.Error("a call passes the line though slots come free")
	}
}

func TestWaitExecutionThatIsSentAgainAndAgain(t *testing.T) {
	a, pass := clocked(t, "2")
	var waits []*ticket
	for i := range 6 {
		waits = append(waits, a.resume("a/a", fmt.Sprint("operation ", i)))
	}
	again := func() {
		for i := range waits {
			a.leave(waits[i])
			waits[i] = a.resume("a/a", waits[i].work)
		}
	}
	held := a.arrive("b/b", "x")
	for range 3 {
		pass(turnPatience / 3)
		again()
	}
	if !isReady(held) {
		t.Fatal("still held")
	}
	again()
	a.leave(held)
	again()
	if !isReady(a.arrive("b/b", "y")) {
		t.Error("the next call has to wait again")
	}
}

func TestCallsForOneActionThatNeverStop(t *testing.T) {
	a, pass := clocked(t, "2")
	relay := arriveAll(a, "a/a", 2)
	more := func() {
		for i, old := range relay {
			relay[i] = a.arrive("a/a", old.work)
			a.leave(old)
		}
	}
	held := a.arrive("b/b", "x")
	for range 3 {
		pass(turnPatience / 3)
		more()
	}
	if !isReady(held) {
		t.Fatal("still held")
	}
	a.leave(held)
	more()
	if !isReady(a.arrive("b/b", "y")) {
		t.Error("the next call has to wait again")
	}
}

// What goes above the limit is at most each tenant's even share, whoever asks and however often.
func TestNobodyGetsMoreThanItsShareAboveTheLimit(t *testing.T) {
	a, pass := clocked(t, "6")
	arriveAll(a, "a/a", 50)
	b, c := arriveAll(a, "b/b", 50), arriveAll(a, "c/c", 1)
	for range 5 {
		pass(turnPatience)
	}
	if x, y := readyOf(b), readyOf(c); x != 2 || y != 1 || a.charged != 9 {
		t.Errorf("%d and %d forwarded and %d slots taken, want 2, 1 and 9", x, y, a.charged)
	}
	if n := a.shares["a/a"].charged; n != 6 {
		t.Errorf("the tenant with all slots has %d now", n)
	}
	// An executor comes: the limit is 12, and a share 4. The free slots go by turns, and nobody is above it.
	a.setMachines(2)
	pass(turnPatience)
	if x, y := readyOf(b), a.shares["a/a"].charged; x != 5 || y != 6 || a.charged != 12 {
		t.Errorf("with two machines: %d, %d, and %d slots taken", x, y, a.charged)
	}
	// It goes again. Nothing is taken back, and nothing added.
	a.setMachines(1)
	pass(turnPatience)
	if a.charged != 12 {
		t.Errorf("%d slots taken after the executor has gone", a.charged)
	}
}

// Slots that come free, if slowly, go by turns. Nobody is overdue while its tenant has its share.
func TestAFullMachineKeepsItsOrder(t *testing.T) {
	a, pass := clocked(t, "4")
	calls := arriveAll(a, "a/a", 20)
	for range 10 {
		pass(turnPatience)
		if a.charged != 4 {
			t.Fatalf("%d forwarded for a tenant alone, want 4", a.charged)
		}
		calls = endOldest(t, a, calls)
	}
	b := arriveAll(a, "b/b", 2)
	for i := range b {
		pass(turnPatience * 9 / 10 / 2)
		calls = endOldest(t, a, calls)
		if readyOf(b) != i+1 || a.charged != 4 {
			t.Fatalf("%d of the second tenant forwarded, %d in all", readyOf(b), a.charged)
		}
	}
}

func TestHeldOperation(t *testing.T) {
	frame := heldOperation()
	if frame[0] != 0 || int(binary.BigEndian.Uint32(frame[1:])) != len(frame)-5 {
		t.Fatalf("not one gRPC frame: %x", frame)
	}
	operation := frame[5:]
	if name := string(lengthField(operation, 1)); !strings.HasPrefix(name, heldName) || len(name) != len(heldName)+32 {
		t.Errorf("name %q", name)
	}
	if done, _ := varintField(operation, 3); done != 0 {
		t.Error("it is done")
	}
	metadata := lengthField(operation, 2)
	if url := string(lengthField(metadata, 1)); url != "type.googleapis.com/build.bazel.remote.execution.v2.ExecuteOperationMetadata" {
		t.Errorf("type %q", url)
	}
	if stage, _ := varintField(lengthField(metadata, 2), 1); stage != 2 {
		t.Errorf("stage %d, want QUEUED", stage)
	}
	if bytes.Equal(frame, heldOperation()) {
		t.Error("two calls have the same name")
	}
}

func TestPeekLeavesTheBodyAsItWas(t *testing.T) {
	message := appendField(nil, 1, []byte("name"))
	large := appendField(nil, 1, bytes.Repeat([]byte("x"), maxPeek))
	for name, c := range map[string]struct {
		body []byte
		want []byte
	}{
		"a message":     {grpcFrame(message), message},
		"two messages":  {append(grpcFrame(message), grpcFrame(nil)...), message},
		"empty":         {nil, nil},
		"cut off":       {grpcFrame(message)[:7], nil},
		"compressed":    {append([]byte{1}, grpcFrame(message)[1:]...), nil},
		"a large one":   {grpcFrame(large), nil},
		"a broken size": {[]byte{0, 255, 255, 255, 255, 1}, nil},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(c.body))
		if got := peekMessage(r); !bytes.Equal(got, c.want) {
			t.Errorf("%s: %x, want %x", name, got, c.want)
		}
		if rest, err := io.ReadAll(r.Body); !bytes.Equal(rest, c.body) || err != nil {
			t.Errorf("%s: the body has changed: %d bytes, %v", name, len(rest), err)
		}
	}
}

func TestScalerInputs(t *testing.T) {
	if n := machinesAwake("# TYPE x gauge\nexecute_worker_pool_size 3.0\nstorage_worker_pool_size 1.0\nworker_pool_size 4.0\n"); n != 3 {
		t.Errorf("%d machines, want 3", n)
	}
	if n := machinesAwake(""); n != 0 {
		t.Errorf("%d machines without the metric", n)
	}
	const queue = "queue_size{queue_name=\"cpu\",} 2.0\n"
	for _, c := range []struct {
		metrics    string
		held, want int
	}{{queue, 0, 2}, {queue, 3, 5}, {"", 3, 3}, {"", 0, unknown}} {
		if got := queueLength(c.metrics, c.held); got != c.want {
			t.Errorf("%q and %d held: %d queued, want %d", c.metrics, c.held, got, c.want)
		}
	}
	// Buildfarm's queue is empty, and the calls held back wake an executor as queued ones do.
	a := testAdmission(t, "1")
	arriveAll(a, "a/a", 3)
	s := newScaler(1, func([]lease) time.Duration { return time.Minute })
	at := time.Unix(1000, 0)
	s.step(at, queueLength("", int(a.held.Load())), nil)
	if asks := s.step(at.Add(wakeAfter), queueLength("", int(a.held.Load())), nil); len(asks) != 1 {
		t.Error("held calls woke no executor")
	}
}

// fairRig is a client, the proxy's handlers around the admission, and a fake Buildfarm, over real HTTP/2.
type fairRig struct {
	a        *admission
	clock    atomic.Int64       // nanoseconds
	waiting  chan time.Duration // a held call has begun to wait for the next keepalive
	tick     chan time.Time     // ends one such wait
	overdue  chan time.Time     // ends a held call's wait for its turn
	release  chan struct{}      // lets one "slow" action end
	timeout  string             // the calls' grpc-timeout
	timeouts chan string        // what of it reached Buildfarm
	gone     chan string        // the digest of a slow action whose stream was given up
	open     atomic.Int64       // the calls whose handler hasn't ended
	started  chan string        // the digest of an Execute that reached Buildfarm
	encoding chan string        // its grpc-accept-encoding
	watch    *watcher
	server   *http.Server
	url      string
	client   *http.Client
	lines    *bufferCloser
	rec      *recorder
}

type bufferCloser struct{ bytes.Buffer }

func (*bufferCloser) Close() error { return nil }

func executeRequest(digest string) []byte { return grpcFrame(appendField(nil, 6, []byte(digest))) }

func waitRequest(digest string) []byte {
	return grpcFrame(appendField(nil, 1, []byte("shard/executions/"+digest)))
}

// realOperation is Buildfarm's, done if result isn't nil.
func realOperation(result []byte) []byte { return operationOf("1", result) }

func operationOf(digest string, result []byte) []byte {
	operation := appendField(nil, 1, []byte("shard/executions/"+digest))
	if result != nil {
		operation = append(operation, 3<<3, 1)
		operation = appendField(operation, 5, appendField(nil, 2, result))
	}
	return grpcFrame(operation)
}

func newFairRig(t *testing.T) *fairRig { return rigWith(t, testAdmission(t, "1")) }

// rigWith makes one with this admission, or none.
func rigWith(t *testing.T, a *admission) *fairRig {
	t.Helper()
	rig := &fairRig{
		a: a, gone: make(chan string, 100), timeouts: make(chan string, 1), waiting: make(chan time.Duration, 100), tick: make(chan time.Time),
		overdue: make(chan time.Time),
		release: make(chan struct{}), started: make(chan string, 100), encoding: make(chan string, 100),
		watch: newWatcher(t.TempDir(), t.TempDir()), lines: &bufferCloser{},
	}
	if a != nil {
		a.now = func() time.Time { return time.Unix(1000, rig.clock.Load()) }
		a.after = func(d time.Duration) <-chan time.Time {
			if d == turnPatience {
				return rig.overdue
			}
			rig.waiting <- d
			return rig.tick
		}
	}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	over := make(chan struct{}) // the test: a stream without a caller would keep the server
	buildfarm := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		digest := string(lengthField(body[5:], 6))
		if digest == "" { // WaitExecution
			digest = strings.TrimPrefix(string(lengthField(body[5:], 1)), "shard/executions/")
		}
		rig.encoding <- r.Header.Get("Grpc-Accept-Encoding")
		select {
		case rig.timeouts <- r.Header.Get("Grpc-Timeout"):
		default:
		}
		rig.started <- digest
		w.Header().Set("Content-Type", "application/grpc")
		switch digest {
		case "missing": // gRPC's Trailers-Only
			w.Header().Set("Grpc-Status", "9")
			w.Header().Set("Grpc-Message", "an input is missing")
			w.Header().Set("Grpc-Status-Details-Bin", "CAkSAWE")
			return
		case "empty": // headers, no message, and trailers
			_ = http.NewResponseController(w).Flush()
			w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
			w.Header().Set(http.TrailerPrefix+"Grpc-Message", "nothing to say")
			return
		case "page":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "<html>")
			return
		}
		if digest != "slow and silent" {
			_, _ = w.Write(operationOf(digest, nil))
			_ = http.NewResponseController(w).Flush()
		}
		if strings.HasPrefix(digest, "slow") {
			select {
			case <-rig.release:
			case <-r.Context().Done():
				rig.gone <- digest
				return
			case <-over:
				return
			}
		}
		switch digest {
		case "cut", "slow and cut":
			panic(http.ErrAbortHandler)
		case "large":
			_, _ = w.Write(grpcFrame(make([]byte, 16<<20))) // more than all the buffers on the way
		}
		_, _ = w.Write(operationOf(digest, []byte("result of "+digest)))
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
	}))
	buildfarm.Config.Protocols = protocols
	buildfarm.Start()
	t.Cleanup(func() { close(over); buildfarm.Close() })
	target, err := url.Parse(buildfarm.URL)
	if err != nil {
		t.Fatal(err)
	}
	forward := &httputil.ReverseProxy{ // as in serve
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(target) },
		Transport: a.transport(&http.Transport{Protocols: protocols, DisableCompression: true}),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			refuse(w, r, "14", "buildfarm did not answer", http.StatusBadGateway)
		},
	}
	rig.rec = newRecorder(rig.lines)
	limits, _ := newTestUsage(t, "*=35:140")
	calls := limits.wrap(rig.a.handler(forward)) // as in serve
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { rig.rec.serve(calls, w, r) })
	rig.server = newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.open.Add(1)
		defer rig.open.Add(-1)
		r = r.WithContext(withTenant(r.Context(), r.Header.Get("tenant")))
		rig.watch.serve(next, w, r)
	}))
	rig.server.RegisterOnShutdown(a.close)
	front := httptest.NewUnstartedServer(nil)
	rig.url = "http://" + front.Listener.Addr().String()
	go func() { _ = rig.server.Serve(front.Listener) }()
	t.Cleanup(func() { rig.server.Close() })
	rig.client = &http.Client{Transport: &http.Transport{Protocols: protocols, DisableCompression: true}}
	return rig
}

// answer is what the client gets: every message, then the status.
type answer struct {
	headers  http.Header
	messages [][]byte
	trailers http.Header
	err      error
}

// status is where gRPC looks for it: in the trailers, or in the headers if there was nothing else.
func (a answer) status(name string) string {
	if v := a.trailers.Get(name); v != "" {
		return v
	}
	return a.headers.Get(name)
}

func (rig *fairRig) call(ctx context.Context, method, tenant string, body []byte) <-chan answer {
	out := make(chan answer, 1)
	go func() {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, rig.url+"/build.bazel.remote.execution.v2.Execution/"+method, bytes.NewReader(body))
		if err != nil {
			out <- answer{err: err}
			return
		}
		r.Header.Set("Content-Type", "application/grpc")
		r.Header.Set("Te", "trailers")
		r.Header.Set("Grpc-Accept-Encoding", "gzip")
		r.Header.Set("tenant", tenant)
		if rig.timeout != "" {
			r.Header.Set("Grpc-Timeout", rig.timeout)
		}
		response, err := rig.client.Do(r)
		if err != nil {
			out <- answer{err: err}
			return
		}
		defer response.Body.Close()
		got := answer{headers: response.Header}
		var data []byte
		data, got.err = io.ReadAll(response.Body)
		got.trailers = response.Trailer
		for len(data) >= 5 {
			size := int(binary.BigEndian.Uint32(data[1:]))
			if data[0] != 0 || len(data) < 5+size {
				break
			}
			got.messages = append(got.messages, data[5:5+size])
			data = data[5+size:]
		}
		if len(data) > 0 && got.err == nil {
			got.err = fmt.Errorf("%d bytes after the last message", len(data))
		}
		out <- got
	}()
	return out
}

func within[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s", what)
		panic("unreachable")
	}
}

// occupy takes the only slot with a slow action.
func (rig *fairRig) occupy(t *testing.T) <-chan answer {
	t.Helper()
	slow := rig.call(context.Background(), "Execute", "a/a", executeRequest("slow"))
	if got := within(t, "slow action", rig.started); got != "slow" {
		t.Fatalf("%q started", got)
	}
	if got := within(t, "encoding", rig.encoding); got != "gzip" {
		t.Errorf("a call that wasn't held lost its encoding: %q", got)
	}
	return slow
}

// keepalives lets the held call send n of them, and returns when it waits again.
func (rig *fairRig) keepalives(t *testing.T, n int) {
	t.Helper()
	if d := within(t, "held call", rig.waiting); d != heldKeepalive {
		t.Errorf("the next keepalive after %v", d)
	}
	for range n {
		rig.clock.Add(int64(heldKeepalive))
		select {
		case rig.tick <- time.Time{}:
		case <-time.After(10 * time.Second):
			t.Fatal("nobody waits for the clock")
		}
		within(t, "further wait", rig.waiting)
	}
}

func checkHeldMessages(t *testing.T, got answer, n int) {
	t.Helper()
	if got.headers.Get("Content-Type") != "application/grpc" || got.headers.Get("Grpc-Status") != "" {
		t.Errorf("headers %v", got.headers)
	}
	if len(got.messages) < n {
		t.Fatalf("%d messages, want at least %d: %v", len(got.messages), n, got.err)
	}
	for i, m := range got.messages {
		if held := strings.HasPrefix(string(lengthField(m, 1)), heldName); held != (i < n) {
			t.Errorf("message %d has the name %q", i, lengthField(m, 1))
		}
	}
	if n > 1 && !bytes.Equal(got.messages[0], got.messages[1]) {
		t.Error("the made-up name changes between keepalives")
	}
}

func TestAHeldCallBecomesOneStream(t *testing.T) {
	rig := newFairRig(t)
	slow := rig.occupy(t)
	held := rig.call(context.Background(), "Execute", "b/b", executeRequest("quick"))
	rig.keepalives(t, 2)
	if progress := rig.watch.progress.Load(); progress != 0 {
		t.Error("the keepalives count as progress, and would hide a stall")
	}
	rig.release <- struct{}{}

	got := within(t, "answer", held)
	checkHeldMessages(t, got, 2)
	if got.err != nil || len(got.messages) != 4 || got.status("Grpc-Status") != "0" {
		t.Fatalf("%d messages, status %q, %v", len(got.messages), got.status("Grpc-Status"), got.err)
	}
	if result := string(lengthField(lengthField(got.messages[3], 5), 2)); result != "result of quick" {
		t.Errorf("result %q", result)
	}
	within(t, "start", rig.started)
	if e := within(t, "encoding", rig.encoding); e != "" {
		t.Errorf("Buildfarm may compress with %q, and no header is left to say so", e)
	}

	// The slow call was never held, and is Buildfarm's answer alone.
	first := within(t, "answer", slow)
	checkHeldMessages(t, first, 0)
	if first.err != nil || len(first.messages) != 2 || first.status("Grpc-Status") != "0" {
		t.Errorf("the slow call: %d messages, status %q, %v", len(first.messages), first.status("Grpc-Status"), first.err)
	}

	// The handlers end after their answers have arrived.
	rig.server.Shutdown(context.Background())
	checkEmpty(t, rig.a)
	rig.rec.close()
	rows := map[string]record{}
	for line := range strings.Lines(rig.lines.String()) {
		var row record
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		rows[row.Tenant] = row
	}
	for tenant, want := range map[string]int64{"a/a": 0, "b/b": 40000} {
		row := rows[tenant]
		if row.HeldMillis == nil || *row.HeldMillis != want || row.Status == nil || *row.Status != 0 {
			t.Errorf("%s: recorded %+v, want %d ms held", tenant, row, want)
		}
	}
}

func TestAnErrorAfterTheHold(t *testing.T) {
	for _, c := range []struct {
		digest     string
		keepalives int
		status     string
		message    string
		details    string
	}{
		{"missing", 1, "9", "an input is missing", "CAkSAWE"},
		{"missing", 0, "9", "an input is missing", "CAkSAWE"}, // as Buildfarm sent it, in the headers
		{"page", 1, "14", "buildfarm answered with HTTP 502", ""},
	} {
		t.Run(fmt.Sprint(c.digest, c.keepalives), func(t *testing.T) {
			rig := newFairRig(t)
			rig.occupy(t)
			held := rig.call(context.Background(), "Execute", "b/b", executeRequest(c.digest))
			rig.keepalives(t, c.keepalives)
			rig.release <- struct{}{}
			got := within(t, "answer", held)
			if got.err != nil || len(got.messages) != c.keepalives {
				t.Errorf("%d messages, %v", len(got.messages), got.err)
			}
			if c.keepalives > 0 {
				checkHeldMessages(t, got, c.keepalives)
				if got.trailers.Get("Grpc-Status") == "" {
					t.Error("the status isn't in the trailers")
				}
			}
			if s, m, d := got.status("Grpc-Status"), got.status("Grpc-Message"), got.status("Grpc-Status-Details-Bin"); s != c.status || m != c.message || d != c.details {
				t.Errorf("status %q, message %q, details %q", s, m, d)
			}
		})
	}
}

// The slow action never ends, and the call that waits for its slot goes on without it.
func TestAnOverdueCallIsForwarded(t *testing.T) {
	rig := newFairRig(t)
	rig.occupy(t)
	held := rig.call(context.Background(), "Execute", "b/b", executeRequest("quick"))
	rig.keepalives(t, 1)
	rig.clock.Add(int64(turnPatience - heldKeepalive))
	select {
	case rig.overdue <- time.Time{}:
	case <-time.After(10 * time.Second):
		t.Fatal("the held call has no timer for its turn")
	}
	got := within(t, "answer", held)
	checkHeldMessages(t, got, 1)
	if got.err != nil || got.status("Grpc-Status") != "0" {
		t.Errorf("status %q, %v", got.status("Grpc-Status"), got.err)
	}
}

// A call that breaks off in the middle must not look finished.
func TestACutAfterTheHold(t *testing.T) {
	rig := newFairRig(t)
	rig.occupy(t)
	held := rig.call(context.Background(), "Execute", "b/b", executeRequest("cut"))
	rig.keepalives(t, 1)
	rig.release <- struct{}{}
	if got := within(t, "answer", held); got.err == nil || got.status("Grpc-Status") != "" {
		t.Errorf("status %q, error %v", got.status("Grpc-Status"), got.err)
	}
}

func TestTheHoldEndsWhenTheClientLeaves(t *testing.T) {
	rig := newFairRig(t)
	slow := rig.occupy(t)
	ctx, leave := context.WithCancel(context.Background())
	held := rig.call(ctx, "Execute", "b/b", executeRequest("quick"))
	rig.keepalives(t, 1)
	leave()
	within(t, "end", held)
	for deadline := time.Now().Add(10 * time.Second); rig.a.held.Load() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the call is still held")
		}
	}
	rig.release <- struct{}{}
	within(t, "answer", slow)
	rig.server.Shutdown(context.Background())
	if len(rig.started) != 0 {
		t.Error("the call reached Buildfarm")
	}
	checkEmpty(t, rig.a)
}

func TestTheHoldEndsAtShutdown(t *testing.T) {
	for _, n := range []int{0, 1} {
		rig := newFairRig(t)
		rig.occupy(t)
		held := rig.call(context.Background(), "Execute", "b/b", executeRequest("quick"))
		rig.keepalives(t, n)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_ = rig.server.Shutdown(ctx) // the slow one still runs
		cancel()
		got := within(t, "answer", held)
		checkHeldMessages(t, answer{headers: http.Header{"Content-Type": got.headers["Content-Type"]}, messages: got.messages}, n)
		if got.err != nil || len(got.messages) != n || got.status("Grpc-Status") != "14" {
			t.Errorf("after %d keepalives: %d messages, status %q, %v", n, len(got.messages), got.status("Grpc-Status"), got.err)
		}
	}
}

func TestWaitExecutionForAHeldName(t *testing.T) {
	rig := newFairRig(t)
	name := lengthField(heldOperation()[5:], 1)
	got := within(t, "answer", rig.call(context.Background(), "WaitExecution", "a/a", grpcFrame(appendField(nil, 1, name))))
	if got.status("Grpc-Status") != "5" || len(rig.started) != 0 {
		t.Errorf("status %q, and %d calls reached Buildfarm", got.status("Grpc-Status"), len(rig.started))
	}
	// Another name is Buildfarm's business, and the request arrives there whole.
	got = within(t, "answer", rig.call(context.Background(), "WaitExecution", "a/a", grpcFrame(appendField(nil, 1, []byte("shard/executions/1")))))
	if got.status("Grpc-Status") != "0" || len(rig.started) != 1 {
		t.Errorf("status %q, and %d calls reached Buildfarm", got.status("Grpc-Status"), len(rig.started))
	}
}

// A request without an end is no work, so it takes no slot.
func TestWaitExecutionWithoutAnEndTakesNoSlot(t *testing.T) {
	rig := newFairRig(t)
	body, send := io.Pipe()
	request, _ := http.NewRequest(http.MethodPost, rig.url+"/build.bazel.remote.execution.v2.Execution/WaitExecution", body)
	request.Header.Set("Content-Type", "application/grpc")
	request.Header.Set("tenant", "b/b")
	status := make(chan string, 1)
	go func() {
		response, err := rig.client.Do(request)
		if err != nil {
			status <- err.Error()
			return
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, response.Body)
		status <- response.Trailer.Get("Grpc-Status")
	}()
	if _, err := send.Write(grpcFrame(appendField(nil, 1, []byte("shard/executions/1")))); err != nil {
		t.Fatal(err)
	}
	// The one slot is another tenant's to take, for as long as that lasts.
	for range 20 {
		got := within(t, "answer", rig.call(context.Background(), "Execute", "a/a", executeRequest("quick")))
		if got.status("Grpc-Status") != "0" {
			t.Fatalf("status %q", got.status("Grpc-Status"))
		}
		if digest := within(t, "call", rig.started); digest != "quick" {
			t.Fatalf("%q reached Buildfarm", digest)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(rig.waiting) > 0 {
		t.Error("a call was held")
	}
	// Once it has an end it goes on as it came.
	send.Close()
	if got := within(t, "answer", status); got != "0" {
		t.Errorf("status %q", got)
	}
	// One that is too long for a name is refused.
	long := within(t, "answer", rig.call(context.Background(), "WaitExecution", "b/b", grpcFrame(make([]byte, maxPeek))))
	if long.status("Grpc-Status") != "8" {
		t.Errorf("a long request: status %q", long.status("Grpc-Status"))
	}
}

// A client that doesn't read its answer doesn't keep the slot.
func TestAnAnswerThatNobodyTakesGivesItsSlotBack(t *testing.T) {
	for _, method := range []string{"Execute", "WaitExecution"} {
		rig := newFairRig(t)
		rig.a.patience = 50 * time.Millisecond
		message := appendField(nil, 6, []byte("large"))
		if method == "WaitExecution" {
			message = appendField(message, 1, []byte("shard/executions/1"))
		}
		request, _ := http.NewRequest(http.MethodPost, rig.url+"/build.bazel.remote.execution.v2.Execution/"+method,
			bytes.NewReader(grpcFrame(message)))
		request.Header.Set("Content-Type", "application/grpc")
		request.Header.Set("tenant", "b/b")
		response, err := rig.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		if digest := within(t, "call", rig.started); digest != "large" {
			t.Fatalf("%q reached Buildfarm", digest)
		}
		got := within(t, "answer", rig.call(context.Background(), "Execute", "a/a", executeRequest("quick")))
		if got.status("Grpc-Status") != "0" {
			t.Errorf("%s: then another tenant got %q", method, got.status("Grpc-Status"))
		}
		if _, err := io.Copy(io.Discard, response.Body); err == nil {
			t.Errorf("%s: the answer wasn't cut off", method)
		}
		response.Body.Close()
	}
}

// deadlines notes what a promptWriter does, in order.
type deadlines struct {
	http.ResponseWriter
	did  []string
	fail error
}

func (d *deadlines) Write(b []byte) (int, error) {
	d.did = append(d.did, fmt.Sprint(len(b)))
	return len(b), d.fail
}
func (d *deadlines) FlushError() error { d.did = append(d.did, "flush"); return d.fail }
func (d *deadlines) SetWriteDeadline(at time.Time) error {
	if at.IsZero() {
		d.did = append(d.did, "off")
	} else {
		d.did = append(d.did, "on")
	}
	return nil
}

// Each piece has the whole time, and none runs between two messages, however long an action takes.
func TestPromptWriter(t *testing.T) {
	d := &deadlines{}
	p := &promptWriter{d, time.Minute}
	if n, err := p.Write(make([]byte, 40<<10)); n != 40<<10 || err != nil {
		t.Errorf("%d bytes, %v", n, err)
	}
	if err := http.NewResponseController(p).Flush(); err != nil {
		t.Error(err)
	}
	if want := []string{"on", "16384", "off", "on", "16384", "off", "on", "8192", "off", "on", "flush", "off"}; !slices.Equal(d.did, want) {
		t.Errorf("%v, want %v", d.did, want)
	}
	d.fail = io.ErrClosedPipe
	if _, err := p.Write(make([]byte, 40<<10)); err != io.ErrClosedPipe {
		t.Errorf("a failed write: %v", err)
	}
}

func TestFairMetrics(t *testing.T) {
	a := testAdmission(t, "2")
	arriveAll(a, "a/a", 5)
	a.setMachines(2)
	w := httptest.NewRecorder()
	a.serveMetrics(w, httptest.NewRequest(http.MethodGet, "/metrics/proxy", nil))
	for name, want := range map[string]float64{"grotz_execute_slots": 4, "grotz_execute_slots_taken": 4, "grotz_held_calls": 1} {
		if got, ok := gauge(w.Body.String(), name); !ok || got != want {
			t.Errorf("%s is %v, want %v", name, got, want)
		}
	}
	if strings.Contains(w.Body.String(), "a/a") {
		t.Error("the metrics name a tenant")
	}
}
