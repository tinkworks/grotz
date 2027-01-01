package main

import (
	"crypto/sha256"
	"errors"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"
)

// oneMinute is the wait of every tenant, for tests about other things.
func oneMinute([]lease) time.Duration { return time.Minute }

// numbers are the executors asked.
func numbers(asks []ask) []int {
	var numbers []int
	for _, a := range asks {
		numbers = append(numbers, a.executor)
	}
	return numbers
}

func atSecond(n int) time.Time { return time.Unix(1000+int64(n), 0) }

func TestScalerWakesAfterTheQueueWaits(t *testing.T) {
	s := newScaler(2, oneMinute)
	steps := []struct {
		second, queued int
		want           []int
	}{
		{0, 0, nil},
		{2, 5, nil},        // queued from here
		{10, 5, nil},       // 8 s
		{11, unknown, nil}, // the queue can't be read: it goes on from there
		{12, 5, []int{0}},  // 10 s: the first
		{14, 5, nil},       // asked already
		{42, 5, []int{1}},  // 40 s: the second
		{60, 5, nil},
		{72, 5, []int{0}},     // a minute since the first was asked
		{74, 9, nil},          // never a third: there are two
		{76, 0, nil},          // the queue is empty
		{78, 3, nil},          // queued again, from here
		{88, 3, nil},          // 10 s, but the first was asked 16 s ago
		{132, 3, []int{0, 1}}, // 54 s: both, each asked over a minute ago
	}
	for _, step := range steps {
		if got := numbers(s.step(atSecond(step.second), step.queued, nil)); !slices.Equal(got, step.want) {
			t.Fatalf("at %d s with %d queued: woke %v, want %v", step.second, step.queued, got, step.want)
		}
	}
}

func TestScalerWithoutExecutorsWakesNone(t *testing.T) {
	s := newScaler(0, oneMinute)
	for i := range 100 {
		if got := s.step(atSecond(i), 50, of("o/a")); got != nil {
			t.Fatalf("woke %v", got)
		}
	}
}

// Two executors, one tenant with learned short gaps, one with long ones: the scaler and the executors'
// clocks together, as the machines run them.
func TestAnExecutorStaysForTheBuildsItWasWokenFor(t *testing.T) {
	waits := map[string]time.Duration{"o/a": 2 * time.Minute, "o/b": 15 * time.Minute}
	s := newScaler(1, func(leases []lease) time.Duration {
		wait := time.Duration(0)
		for _, l := range leases {
			wait = max(wait, waits[l.builder])
		}
		return wait
	})
	a, b := lease{"o/a", "1"}, lease{"o/b", "2"}
	clock := &idleClock{last: atSecond(0), wait: idleDefault}
	stopped := -1
	var added []lease
	for now := 0; now <= 3600 && stopped < 0; now += 2 {
		// A builds for 20 minutes and queues in the first one. B builds from the second minute on, and
		// the main machine serves it alone. The executor itself has work only in the first minute.
		var open []lease
		if now < 1200 {
			open = append(open, a)
		}
		if now >= 120 {
			open = append(open, b)
		}
		queued := 0
		if now < 60 {
			queued = 20
		}
		for _, ask := range s.step(atSecond(now), queued, open) {
			added = append(added, ask.added...)
			clock.asked(atSecond(now), strconv.Itoa(int(ask.idle/time.Second)))
		}
		if now < 60 {
			clock.worked(atSecond(now))
		}
		if _, over := clock.over(atSecond(now)); over {
			stopped = now
		}
	}
	if !slices.Equal(added, []lease{a}) {
		t.Fatalf("woken for %v, want A's build only", added)
	}
	// A's build ended at 1200 s, and the last request for it was at most leaseAgain before.
	if stopped < 1200+120-32 || stopped > 1200+120 {
		t.Fatalf("stopped at %d s, want A's 2 minutes after its build's end at 1200 s", stopped)
	}
}

func TestABuildThatQueuesLaterJoinsTheLease(t *testing.T) {
	s := newScaler(1, oneMinute)
	a, b := lease{"o/a", "1"}, lease{"o/b", "2"}
	s.step(atSecond(0), 5, []lease{a})
	if asks := s.step(atSecond(10), 5, []lease{a}); len(asks) != 1 || !slices.Equal(asks[0].added, []lease{a}) {
		t.Fatalf("first wake: %v", asks)
	}
	s.step(atSecond(40), 5, []lease{a}) // asked to stay
	// Still queued a minute later, now with B's calls too.
	asks := s.step(atSecond(70), 5, []lease{a, b})
	if len(asks) != 1 || !slices.Equal(asks[0].added, []lease{b}) {
		t.Fatalf("second wake: %v", asks)
	}
	// Only B's build is left: it keeps the executor.
	if asks := s.step(atSecond(100), 0, []lease{b}); len(asks) != 1 || asks[0].added != nil {
		t.Fatalf("B's build: %v", asks)
	}
}

func TestScalerPrefersAnAwakeThenAWarmExecutor(t *testing.T) {
	s := newScaler(3, oneMinute)
	a, b := []lease{{"o/a", "1"}}, []lease{{"o/b", "2"}}
	// wake queues from `from` and returns whom the first wake, 10 s later, asks.
	wake := func(from int, open []lease) []int {
		s.step(atSecond(from), 1, open)
		got := numbers(s.step(atSecond(from+10), 1, open))
		s.step(atSecond(from+12), 0, nil)
		return got
	}
	if got := wake(0, a); !slices.Equal(got, []int{0}) {
		t.Fatalf("nothing known: %v", got)
	}
	s.executors[2].warm["o/b"] = true // as if B's queue had once needed all three
	if got := wake(1000, b); !slices.Equal(got, []int{2}) {
		t.Fatalf("all asleep, the third has B's files: %v", got)
	}
	// The third is awake until 1070. The first has A's files, but would have to wake: the third has
	// been asked already, and it takes A's work.
	if got := wake(1030, a); got != nil {
		t.Fatalf("the third is awake: %v", got)
	}
	if got := wake(2000, a); !slices.Equal(got, []int{0}) {
		t.Fatalf("all asleep again: %v", got)
	}
}

const serverText = `# HELP queue_size Queue size.
# TYPE queue_size gauge
queue_size{queue_name="cpu",} 7.0
queue_size{queue_name="other",} 3.0
queue_size_total 99.0
`

func TestGauge(t *testing.T) {
	if v, ok := gauge(serverText, "queue_size", `queue_name="cpu"`); !ok || v != 7 {
		t.Fatalf("cpu queue: %v %v", v, ok)
	}
	if v, ok := gauge(serverText, "queue_size"); !ok || v != 10 {
		t.Fatalf("all queues: %v %v", v, ok)
	}
	if _, ok := gauge(serverText, "pre_queue_size"); ok {
		t.Fatal("found a metric that isn't there")
	}
	if v, ok := gauge("execution_slot_usage 2.0\n", "execution_slot_usage"); !ok || v != 2 {
		t.Fatalf("without labels: %v %v", v, ok)
	}
}

func TestBusy(t *testing.T) {
	cases := []struct {
		text string
		err  error
		want bool
	}{
		{"execution_slot_usage 0.0\ninput_fetch_slot_usage 0.0\n", nil, false},
		{"execution_slot_usage 1.0\ninput_fetch_slot_usage 0.0\n", nil, true},
		{"execution_slot_usage 0.0\ninput_fetch_slot_usage 3.0\n", nil, true},
		{"execution_slot_usage 0.0\ninput_fetch_slot_usage 0.0\nreport_result_slot_usage 1.0\n", nil, true},
		{"jvm_threads 40.0\n", nil, true}, // not the worker's metrics yet
		{"", errors.New("connection refused"), true},
	}
	for _, c := range cases {
		if got := busy(c.text, c.err); got != c.want {
			t.Errorf("busy(%q, %v) = %v", c.text, c.err, got)
		}
	}
}

func TestWakeRequests(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	clock := &idleClock{last: time.Unix(0, 0), wait: idleDefault}
	other := make(chan struct{}, 1)
	server := httptest.NewServer(awakeHandler(sha256.Sum256([]byte(key)), "image", clock, other))
	defer server.Close()
	if err := wakeOne(server.Client(), server.URL+wakePath+"?idle=240", "wrong", "image"); err == nil {
		t.Fatal("a refused wake was taken for a wake")
	}
	if err := wakeOne(server.Client(), server.URL+wakePath+"?idle=240", key, "another"); !errors.Is(err, errOtherImage) {
		t.Fatalf("a main machine with another image: %v", err)
	}
	// The handler sends it after the answer, so this may be first.
	select {
	case <-other:
	case <-time.After(10 * time.Second):
		t.Fatal("the executor doesn't stop for a main machine with another image")
	}
	if wait, over := clock.over(time.Now()); wait != idleDefault || !over {
		t.Fatalf("refused requests changed the clock: %v %v", wait, over)
	}
	if err := wakeOne(server.Client(), server.URL+wakePath+"?idle=240", key, "image"); err != nil {
		t.Fatal(err)
	}
	if wait, over := clock.over(time.Now()); wait != 4*time.Minute || over {
		t.Fatalf("after a wake: %v %v", wait, over)
	}
}

// While one machine takes over from another, both ask this executor, which works for one of them.
func TestAnExecutorOfOneMachineGoesOn(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	clock := &idleClock{last: time.Unix(0, 0), wait: idleDefault}
	server := httptest.NewServer(awakeHandler(sha256.Sum256([]byte(key)), "blue", clock, nil))
	defer server.Close()
	for range 2 {
		if err := wakeOne(server.Client(), server.URL+wakePath+"?idle=240", key, "green"); !errors.Is(err, errOtherImage) {
			t.Fatalf("the other machine: %v", err)
		}
		if _, over := clock.over(time.Now()); !over {
			t.Fatal("the other machine keeps it awake")
		}
	}
	if err := wakeOne(server.Client(), server.URL+wakePath+"?idle=240", key, "blue"); err != nil {
		t.Fatalf("its own machine, after that: %v", err)
	}
}

func TestExecutorNames(t *testing.T) {
	if got := executorNames(" a.flycast, ,b.flycast,"); !slices.Equal(got, []string{"a.flycast", "b.flycast"}) {
		t.Fatalf("%v", got)
	}
	if got := executorNames(""); got != nil {
		t.Fatalf("%v", got)
	}
}

func TestWakeIdleStaysWithinBounds(t *testing.T) {
	for seconds, want := range map[int]time.Duration{
		1:     idleMin,
		240:   4 * time.Minute,
		99999: idleMax,
	} {
		if got := wakeIdle(seconds); got != want {
			t.Errorf("wakeIdle(%d) = %v, want %v", seconds, got, want)
		}
	}
}
