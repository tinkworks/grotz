package main

import (
	"bufio"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// testValkey stands for Valkey on the main machine: it answers each line with "action", and keeps what came.
type testValkey struct {
	mu   sync.Mutex
	got  []string
	port string
}

func (s *testValkey) lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got...)
}

func newTestValkey(t *testing.T) *testValkey {
	t.Helper()
	listener := testListen(t, "127.0.0.1:0")
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	s := &testValkey{port: port}
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				lines := bufio.NewScanner(c)
				for lines.Scan() {
					s.mu.Lock()
					s.got = append(s.got, lines.Text())
					s.mu.Unlock()
					if strings.HasPrefix(lines.Text(), "grotz-link") {
						_, _ = io.WriteString(c, "-ERR unknown command 'grotz-link/1', with args beginning with: \r\n")
						continue
					}
					_, _ = io.WriteString(c, "action\n")
				}
			}()
		}
	}()
	return s
}

func testListen(t *testing.T, address string) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return listener
}

// testExecutor starts an executor's forward and returns its address and what ends it.
func testExecutor(t *testing.T, target, id string) (string, <-chan error) {
	t.Helper()
	front := testListen(t, "127.0.0.1:0")
	ended := make(chan error, 1)
	go func() { ended <- serveForward(front, target, id) }()
	return front.Addr().String(), ended
}

// testTake asks for an action, as the worker does, and returns the answer, or "" when there is none.
func testTake(t *testing.T, address string) string {
	t.Helper()
	c, err := net.Dial("tcp", address)
	if err != nil {
		return ""
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	_, _ = io.WriteString(c, "take\n")
	answer, _ := bufio.NewReader(c).ReadString('\n')
	return answer
}

func testStops(t *testing.T, ended <-chan error) {
	t.Helper()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("ended with %v, want nil: the machine must stop in order", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the executor goes on for a main machine with another image")
	}
}

// The main machine restarts while the executor is awake, once with its image and then with another (#136).
func TestAnExecutorWorksOnlyForItsImage(t *testing.T) {
	store := newTestValkey(t)
	networks := parseAllow("127.0.0.1")
	first := testListen(t, "127.0.0.1:0")
	address := first.Addr().String()
	go servePrivate(first, store.port, linkID("old"), networks)
	executor, ended := testExecutor(t, address, linkID("old"))
	if got := testTake(t, executor); got != "action\n" {
		t.Fatalf("same image: got %q", got)
	}

	first.Close()
	again := testListen(t, address)
	go servePrivate(again, store.port, linkID("old"), networks)
	begun := time.Now()
	if got := testTake(t, executor); got != "action\n" {
		t.Fatalf("same image after a restart: got %q", got)
	}
	if took := time.Since(begun); took > 2*time.Second {
		t.Errorf("same image after a restart: waited %v", took)
	}

	// Its port is open before anything there reads it, as in `proxy listen`, and the executor asks by then.
	again.Close()
	before := len(store.lines())
	replaced := testListen(t, address)
	got := make(chan string, 1)
	go func() { got <- testTake(t, executor) }()
	time.Sleep(200 * time.Millisecond)
	go servePrivate(replaced, store.port, linkID("new"), networks)
	if answer := <-got; answer != "" {
		t.Fatalf("another image: got %q", answer)
	}
	testStops(t, ended)
	if lines := store.lines(); len(lines) != before {
		t.Fatalf("another image's Valkey got %q", lines[before:])
	}
}

// An executor from before the greeting sends the worker's first bytes. They go nowhere, and its connection
// stays open, so that it doesn't connect again without a pause.
func TestAnExecutorWithoutTheGreetingGetsNothing(t *testing.T) {
	for _, first := range []string{
		"*1\r\n$4\r\nPING\r\n", // less than a greeting
		"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + strings.Repeat("x", 200),
	} {
		t.Run(first[:3], func(t *testing.T) {
			t.Parallel()
			store := newTestValkey(t)
			front := testListen(t, "127.0.0.1:0")
			go servePrivate(front, store.port, testLink, parseAllow("127.0.0.1"))
			c, err := net.Dial("tcp", front.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_, _ = io.WriteString(c, first)
			_ = c.SetReadDeadline(time.Now().Add(greetWait + time.Second))
			n, err := c.Read(make([]byte, 1))
			var timeout net.Error
			if n != 0 || !errors.As(err, &timeout) || !timeout.Timeout() {
				t.Errorf("got %d bytes and %v, want silence", n, err)
			}
			if lines := store.lines(); len(lines) != 0 {
				t.Errorf("the service got %q", lines)
			}
		})
	}
}

// A main machine from before the greeting passes it on to Valkey, which doesn't know the command. Nothing
// of the worker's follows it, and the executor stops.
func TestAMainMachineWithoutTheGreetingIsLeft(t *testing.T) {
	store := newTestValkey(t)
	executor, ended := testExecutor(t, net.JoinHostPort("127.0.0.1", store.port), testLink)
	if got := testTake(t, executor); got != "" {
		t.Fatalf("got %q", got)
	}
	testStops(t, ended)
	if lines := store.lines(); len(lines) != 1 || lines[0] != linkHello+testLink {
		t.Fatalf("Valkey got %q", lines)
	}
}

// A main machine that ends, or hasn't begun to answer, isn't another image.
func TestNoAnswerIsNotAnotherImage(t *testing.T) {
	for _, answer := range []string{"", linkOther[:len(linkOther)-6]} {
		near, far := net.Pipe()
		go func() {
			_, _ = io.ReadFull(far, make([]byte, len(linkHello+testLink+"\n")))
			_, _ = io.WriteString(far, answer)
			far.Close()
		}()
		if err := greet(near, testLink); err == nil || errors.Is(err, errOtherMain) {
			t.Errorf("after %q: %v", answer, err)
		}
		near.Close()
	}
}

// Either side of a wake request from before the greeting takes the other for another image, even with the
// same one: they can't work together, so the executor must stop instead of staying awake for nothing.
func TestAWakeBetweenOldAndNewIsRefused(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	for _, c := range []struct{ main, executor string }{{"image", testLink}, {testLink, "image"}} {
		other := make(chan struct{}, 1)
		clock := &idleClock{last: time.Now(), wait: idleDefault}
		server := httptest.NewServer(awakeHandler(sha256.Sum256([]byte(key)), c.executor, clock, other))
		if err := wakeOne(&http.Client{Timeout: 5 * time.Second}, server.URL+wakePath, key, c.main); !errors.Is(err, errOtherImage) {
			t.Errorf("%+v: %v", c, err)
		}
		select {
		case <-other:
		case <-time.After(5 * time.Second):
			t.Errorf("%+v: the executor goes on", c)
		}
		server.Close()
	}
}
