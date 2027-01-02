package main

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"
)

// until waits for something that no channel tells.
func until(t *testing.T, what string, is func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !is(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not yet: %s", what)
		}
	}
}

// counts are the slots taken, the operations with a name, and the calls without a caller.
func (rig *fairRig) counts() (charged, names, stranded int) {
	rig.a.mu.Lock()
	defer rig.a.mu.Unlock()
	return rig.a.charged, len(rig.a.names), rig.a.stranded
}

func (rig *fairRig) check(t *testing.T, when string, charged, stranded int) {
	t.Helper()
	if c, _, s := rig.counts(); c != charged || s != stranded {
		t.Errorf("%s: %d slots taken and %d calls without a caller, want %d and %d", when, c, s, charged, stranded)
	}
}

// abandon calls Execute for an action and leaves once Buildfarm has it.
func (rig *fairRig) abandon(t *testing.T, digest string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	call := rig.call(ctx, "Execute", "a/a", executeRequest(digest))
	if got := within(t, "start", rig.started); got != digest {
		t.Fatalf("%q started", got)
	}
	if digest != "slow and silent" {
		until(t, "the operation has a name", func() bool { _, names, _ := rig.counts(); return names == 1 })
	}
	cancel()
	within(t, "end", call)
	until(t, "the caller has gone", func() bool { return rig.open.Load() == 0 })
}

func TestCancelledBuildsGetNoMoreThanTheSlots(t *testing.T) {
	const slots, builds = 4, 5
	rig := rigWith(t, testAdmission(t, fmt.Sprint(slots)))
	started := 0
	for build := range builds {
		ctx, cancel := context.WithCancel(context.Background())
		var calls []<-chan answer
		for i := range slots {
			calls = append(calls, rig.call(ctx, "Execute", "a/a", executeRequest(fmt.Sprintf("slow %d %d", build, i))))
		}
		before := started
		until(t, "every call is forwarded or held", func() bool {
			for len(rig.started) > 0 {
				<-rig.started
				started++
			}
			return started-before+int(rig.a.held.Load()) == slots
		})
		cancel()
		for _, call := range calls {
			within(t, "end", call)
		}
		until(t, "the callers have gone", func() bool { return rig.open.Load() == 0 })
	}
	if started != slots {
		t.Errorf("%d actions of %d cancelled builds are at work on %d slots", started, builds, slots)
	}
	if len(rig.gone) > 0 {
		t.Error("the proxy left the line while it ran")
	}
	rig.check(t, "after the builds", slots, slots)
	if !rig.a.busy() {
		t.Error("the machine may sleep")
	}
	// Each that ends gives its slot back.
	next := rig.call(context.Background(), "Execute", "b/b", executeRequest("quick"))
	within(t, "held call", rig.waiting)
	for range slots {
		rig.release <- struct{}{}
	}
	if got := within(t, "answer", next); got.err != nil || got.status("Grpc-Status") != "0" {
		t.Errorf("the next call: status %q, %v", got.status("Grpc-Status"), got.err)
	}
	until(t, "nothing is left", func() bool { return !rig.a.busy() && rig.open.Load() == 0 })
	checkEmpty(t, rig.a)
}

func TestACallerThatComesBackHasItsSlotStill(t *testing.T) {
	rig := newFairRig(t)
	rig.abandon(t, "slow")
	rig.check(t, "after the caller has gone", 1, 1)
	held := rig.call(context.Background(), "Execute", "b/b", executeRequest("quick"))
	within(t, "held call", rig.waiting)

	for _, back := range []struct {
		method string
		body   []byte
	}{{"WaitExecution", waitRequest("slow")}, {"Execute", executeRequest("slow")}} {
		ctx, cancel := context.WithCancel(context.Background())
		call := rig.call(ctx, back.method, "a/a", back.body)
		if got := within(t, "call", rig.started); got != "slow" {
			t.Fatalf("%q reached Buildfarm", got)
		}
		// Its stream takes the place of the one without a caller, which is given up.
		within(t, "end of the old stream", rig.gone)
		rig.check(t, "with "+back.method, 1, 0)
		cancel()
		within(t, "end", call)
		until(t, "the caller has gone again", func() bool { return rig.open.Load() == 1 })
		rig.check(t, "after "+back.method, 1, 1)
	}

	// The answer is for whoever is there.
	last := rig.call(context.Background(), "WaitExecution", "a/a", waitRequest("slow"))
	within(t, "call", rig.started)
	within(t, "end of the old stream", rig.gone)
	rig.release <- struct{}{}
	got := within(t, "answer", last)
	if got.err != nil || got.status("Grpc-Status") != "0" || len(got.messages) != 2 ||
		!bytes.Contains(got.messages[1], []byte("result of slow")) {
		t.Errorf("%d messages, status %q, %v", len(got.messages), got.status("Grpc-Status"), got.err)
	}
	within(t, "answer", held)
	until(t, "the callers have gone", func() bool { return rig.open.Load() == 0 })
	checkEmpty(t, rig.a)
}

// The stream ends in other ways too, and its slot is free then.
func TestAStreamWithoutACallerThatEnds(t *testing.T) {
	for _, digest := range []string{
		"slow and silent", // the caller left before the first answer
		"slow and cut",    // the stream is lost
	} {
		rig := newFairRig(t)
		rig.abandon(t, digest)
		rig.check(t, digest, 1, 1)
		rig.release <- struct{}{}
		until(t, "the slot is free", func() bool { return !rig.a.busy() })
		checkEmpty(t, rig.a)
	}
}

func TestASlotWithoutACallerHasALimit(t *testing.T) {
	rig := newFairRig(t)
	rig.a.strandedPatience = 50 * time.Millisecond
	rig.abandon(t, "slow") // and it never ends
	got := within(t, "answer", rig.call(context.Background(), "Execute", "b/b", executeRequest("quick")))
	if got.err != nil || got.status("Grpc-Status") != "0" {
		t.Errorf("status %q, %v", got.status("Grpc-Status"), got.err)
	}
	within(t, "end of the stream", rig.gone)
	until(t, "the caller has gone", func() bool { return rig.open.Load() == 0 })
	checkEmpty(t, rig.a)
	if strandedPatience <= time.Hour {
		t.Error("an action may run for an hour")
	}
}

// Without GROTZ_FAIR, Buildfarm hears at once that a caller has gone, and nothing is held or remembered.
func TestWithoutFairACallEndsWithItsCaller(t *testing.T) {
	rig := rigWith(t, nil)
	for i := range 30 {
		ctx, cancel := context.WithCancel(context.Background())
		call := rig.call(ctx, "Execute", "a/a", executeRequest(fmt.Sprint("slow ", i)))
		within(t, "start", rig.started)
		cancel()
		within(t, "end", call)
		within(t, "end of the stream", rig.gone)
	}
	got := within(t, "answer", rig.call(context.Background(), "WaitExecution", "a/a", waitRequest("quick")))
	if got.err != nil || got.status("Grpc-Status") != "0" {
		t.Errorf("status %q, %v", got.status("Grpc-Status"), got.err)
	}
}

// The trailers come while the caller's side still works on the headers, or has gone.
func TestAnswersThatEndAtOnce(t *testing.T) {
	rig := rigWith(t, testAdmission(t, "1000"))
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-rig.started:
			case <-rig.encoding:
			case <-done:
				return
			}
		}
	}()
	var callers sync.WaitGroup
	for caller := range 16 {
		callers.Go(func() {
			for i := range 20 {
				ctx, cancel := context.WithCancel(context.Background())
				leaves := i%2 == 1
				if leaves {
					time.AfterFunc(time.Duration(rand.IntN(1000))*time.Microsecond, cancel)
				}
				digest := []string{"empty", "quick"}[i/2%2]
				got := <-rig.call(ctx, "Execute", "a/a", grpcFrame(appendField(appendField(nil, 6, []byte(digest)), 1, fmt.Append(nil, caller, " ", i))))
				cancel()
				if !leaves && (got.err != nil || got.status("Grpc-Status") != "0") {
					t.Errorf("%s: status %q, %v", digest, got.status("Grpc-Status"), got.err)
				}
				if !leaves && digest == "empty" && got.trailers.Get("Grpc-Message") != "nothing to say" {
					t.Errorf("trailers %v", got.trailers)
				}
			}
		})
	}
	callers.Wait()
	until(t, "nothing is left", func() bool { return !rig.a.busy() && rig.open.Load() == 0 })
	checkEmpty(t, rig.a)
}

// A deadline ends its caller's call, and not the stream that outlives it.
func TestADeadlineIsTheCallersOwn(t *testing.T) {
	for _, digest := range []string{"slow", "slow and silent"} {
		rig := newFairRig(t)
		rig.timeout = "300m"
		got := within(t, "end", rig.call(context.Background(), "Execute", "a/a", executeRequest(digest)))
		if got.err == nil && got.status("Grpc-Status") != "14" {
			t.Errorf("%s: status %q", digest, got.status("Grpc-Status"))
		}
		if timeout := within(t, "call", rig.timeouts); timeout != "" {
			t.Errorf("%s: Buildfarm ends the stream after %q", digest, timeout)
		}
		until(t, "the caller has gone", func() bool { return rig.open.Load() == 0 })
		rig.check(t, digest, 1, 1)
		rig.release <- struct{}{}
		until(t, "the slot is free", func() bool { return !rig.a.busy() })
		checkEmpty(t, rig.a)
	}
}

func TestGrpcTimeout(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"1H": time.Hour, "2M": 2 * time.Minute, "30S": 30 * time.Second, "300m": 300 * time.Millisecond,
		"5u": 5 * time.Microsecond, "99999999n": 99999999, "0S": 0,
	} {
		if got, ok := grpcTimeout(value); got != want || !ok {
			t.Errorf("%q: %v, %v", value, got, ok)
		}
	}
	for _, value := range []string{"", "S", "5", "5s", "-5S", "+5S", "99999999H", "123456789S"} {
		if got, ok := grpcTimeout(value); ok {
			t.Errorf("%q: %v", value, got)
		}
	}
}

func TestOperationName(t *testing.T) {
	long := strings.Repeat("n", 300)
	whole := grpcFrame(append(appendField(nil, 1, []byte(long)), 3<<3, 1))
	for n := range len(whole) {
		name, known := operationName(whole[:n])
		if want := n >= len(whole)-2; known != want || want && name != long {
			t.Fatalf("after %d bytes of %d: %q, %v", n, len(whole), name, known)
		}
	}
	for what, start := range map[string][]byte{
		"an empty message": grpcFrame(nil),
		"no name":          grpcFrame([]byte{3 << 3, 1}),
		"compressed":       append([]byte{1}, whole[1:]...),
		"a huge name":      grpcFrame(appendField(nil, 1, make([]byte, maxPeek+1)))[:20],
		"a broken length":  grpcFrame([]byte{1<<3 | 2, 200, 1, 'x'}),
	} {
		if name, known := operationName(start); name != "" || !known {
			t.Errorf("%s: %q, %v", what, name, known)
		}
	}
}
