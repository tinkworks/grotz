package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const readMethod = "/google.bytestream.ByteStream/Read"

func events(t *testing.T, w *watcher) []eventRecord {
	t.Helper()
	w.file.Lock()
	defer w.file.Unlock()
	data, err := os.ReadFile(filepath.Join(w.records, "calls.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var all []eventRecord
	for lines := bufio.NewScanner(bytes.NewReader(data)); lines.Scan(); {
		var e eventRecord
		if err := json.Unmarshal(lines.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		all = append(all, e)
	}
	return all
}

func kinds(all []eventRecord) string {
	var names []string
	for _, e := range all {
		names = append(names, e.Event)
	}
	return strings.Join(names, " ")
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for limit := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal(what)
		}
	}
}

func (w *watcher) add(start time.Time) *openCall {
	c := &openCall{watch: w, method: readMethod, start: start}
	c.bodyDone.Store(true)
	c.last.Store(start.UnixNano())
	w.open[c] = struct{}{}
	return c
}

func TestWatchTellsAStallFromAQuietCall(t *testing.T) {
	w := newWatcher(t.TempDir(), t.TempDir())
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	a, b := w.add(t0), w.add(t0)

	b.moved(at(20), true)
	w.look(at(29))
	if got := events(t, w); got != nil {
		t.Fatalf("recorded too soon: %v", got)
	}
	w.look(at(31)) // a stands still, b moves
	w.look(at(36))
	if got := kinds(events(t, w)); got != "quiet" {
		t.Fatalf("got %q, want one quiet", got)
	}
	if _, err := os.Stat(filepath.Join(w.records, wantThreads)); err != nil {
		t.Fatal("the threads were not asked for:", err)
	}
	w.look(at(51)) // now both
	w.look(at(56))
	got := events(t, w)
	if kinds(got) != "quiet stall" {
		t.Fatalf("got %q, want quiet stall", kinds(got))
	}
	stall := got[1]
	if stall.Open != 2 || stall.Quiet != 2 || stall.WaitsFor[waitsForAnswer] != 2 || stall.Calls[0].QuietSeconds != 51 {
		t.Fatalf("wrong stall: %+v", stall)
	}
	a.moved(at(57), true)
	b.moved(at(57), true)
	w.look(at(58))
	got = events(t, w)
	if kinds(got) != "quiet stall over" || got[2].Seconds != 27 {
		t.Fatalf("got %q %v, want it over after 27 s", kinds(got), got[len(got)-1].Seconds)
	}
	if _, err := os.Stat(filepath.Join(w.records, wantThreads)); !os.IsNotExist(err) {
		t.Fatal("the threads are still asked for:", err)
	}
	if a.longest.Load() != int64(57*time.Second) {
		t.Fatalf("longest %v, want 57 s", time.Duration(a.longest.Load()))
	}
	w.look(at(90)) // it begins again
	if got := kinds(events(t, w)); got != "quiet stall over stall" {
		t.Fatalf("got %q", got)
	}
	if w.stalls.Load() != 2 || w.quiets.Load() != 2 {
		t.Fatalf("counted %d stalls in %d", w.stalls.Load(), w.quiets.Load())
	}
}

// One call can stay stuck through several stalls.
func TestEachStallIsRecorded(t *testing.T) {
	w := newWatcher(t.TempDir(), t.TempDir())
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	w.add(t0)
	b := w.add(t0)
	w.look(at(31))
	b.moved(at(32), true)
	w.look(at(36))
	w.look(at(63))
	w.look(at(68))
	if got := kinds(events(t, w)); got != "stall stall" {
		t.Fatalf("got %q, want two stalls", got)
	}
}

// New calls arrive during a stall, send their request and stand still too. It stays one stall.
func TestNewCallsDoNotHideAStall(t *testing.T) {
	w := newWatcher(t.TempDir(), t.TempDir())
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	w.add(t0)
	w.add(t0)
	for s := 0; s <= 600; s += 5 {
		if s%10 == 0 { // so there is always one that isn't quiet yet
			w.add(at(s)).moved(at(s+1), false)
		}
		w.look(at(s + 2))
	}
	if got := kinds(events(t, w)); got != "stall" {
		t.Fatalf("got %q, want one stall", got)
	}
}

// An upload sends nothing back until it ends, but its bytes are progress.
func TestAnUploadIsProgress(t *testing.T) {
	w := newWatcher(t.TempDir(), t.TempDir())
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	w.add(t0)
	w.add(t0)
	upload := w.add(t0)
	for s := 5; s <= 120; s += 5 {
		upload.moved(at(s+1), false)
		w.look(at(s + 2))
	}
	if got := kinds(events(t, w)); got != "quiet" {
		t.Fatalf("got %q, want quiet", got)
	}
}

func TestOneSilentCallIsNoStall(t *testing.T) {
	w := newWatcher(t.TempDir(), t.TempDir())
	t0 := time.Now()
	w.add(t0)
	w.look(t0.Add(time.Minute))
	if got := kinds(events(t, w)); got != "quiet" {
		t.Fatalf("got %q, want quiet", got)
	}
}

func TestWatchedCalls(t *testing.T) {
	for path, want := range map[string]bool{
		readMethod: true,
		"/build.bazel.remote.execution.v2.ActionCache/GetActionResult": true,
		"/build.bazel.remote.execution.v2.Execution/Execute":           false,
		"/build.bazel.remote.execution.v2.Execution/WaitExecution":     false,
		"/":        false,
		"/metrics": false,
	} {
		if watched(path) != want {
			t.Errorf("watched(%q) = %v", path, !want)
		}
	}
}

// Each side that a call can wait for, through a real ReverseProxy over HTTP/2.
func TestWatchKnowsWhoACallWaitsFor(t *testing.T) {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	release := make(chan struct{})
	buildfarm := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("do") {
		case "read":
			_, _ = io.Copy(io.Discard, r.Body)
		case "send":
			_, _ = io.Copy(io.Discard, r.Body)
			for r.Context().Err() == nil {
				if _, err := w.Write(make([]byte, 1<<16)); err != nil {
					return
				}
			}
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	buildfarm.Config.Protocols = protocols
	buildfarm.Start()
	defer buildfarm.Close()
	defer close(release)
	target, err := url.Parse(buildfarm.URL)
	if err != nil {
		t.Fatal(err)
	}
	forward := &httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(target) },
		Transport: &http.Transport{Protocols: protocols, DisableCompression: true},
	}

	for _, c := range []struct {
		name, do string
		send     int  // bytes
		more     bool // then the upload stays open
		want     string
	}{
		{"nothing more to send", "read", 1, false, waitsForAnswer},
		{"an upload that stopped", "read", 1, true, waitsForUpload},
		{"an upload nobody reads", "", 32 << 20, true, waitsForReader},
		{"an answer nobody reads", "send", 1, false, waitsForTheClient},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWatcher(t.TempDir(), t.TempDir())
			w.now = func() time.Time { return time.Now().Add(cutAfter) } // as if it had lasted that long
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { w.serve(forward, rw, r) }))
			server.Config.Protocols = protocols
			server.Start()
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body, upload := io.Pipe()
			defer body.Close()
			go func() {
				_, _ = upload.Write(make([]byte, c.send))
				if !c.more {
					upload.Close()
				}
			}()
			r, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+readMethod, body)
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("do", c.do)
			go func() {
				client := &http.Client{Transport: &http.Transport{Protocols: protocols}}
				if response, err := client.Do(r); err == nil {
					<-ctx.Done() // the body stays unread
					response.Body.Close()
				}
			}()
			// Quiet for 200 ms, and waiting for the side we expect.
			eventually(t, "it never waited for "+c.want, func() bool {
				w.mu.Lock()
				defer w.mu.Unlock()
				for call := range w.open {
					if call.quiet(time.Now()) > 200*time.Millisecond && call.waitsFor() == c.want {
						return true
					}
				}
				return false
			})
			w.look(time.Now().Add(2 * time.Second))
			cancel()
			// Its end must not change the side.
			eventually(t, "the cut call was not recorded", func() bool { return len(events(t, w)) > 0 })
			if got := events(t, w)[0]; got.Event != eventCut || got.Calls[0].WaitsFor != c.want {
				t.Fatalf("got %s waiting for %q, want cut and %q", got.Event, got.Calls[0].WaitsFor, c.want)
			}
		})
	}
}

func TestLongAndCutCallsAreRecorded(t *testing.T) {
	w := newWatcher(t.TempDir(), t.TempDir())
	now := time.Now()
	ago := func(d time.Duration) *openCall {
		c := &openCall{method: readMethod, start: now.Add(-d)}
		c.last.Store(now.UnixNano())
		return c
	}
	w.ended(ago(59*time.Second), false, now)
	w.ended(ago(9*time.Second), true, now)
	w.ended(ago(61*time.Second), false, now)
	w.ended(ago(11*time.Second), true, now)
	got := events(t, w)
	if kinds(got) != "slow cut" || got[0].Calls[0].Seconds != 61 || got[1].Calls[0].Seconds != 11 {
		t.Fatalf("got %+v", got)
	}
}

func TestRecordsAreServedAndBounded(t *testing.T) {
	w := newWatcher(t.TempDir(), t.TempDir())
	get := func(serve http.HandlerFunc) string {
		answer := httptest.NewRecorder()
		serve(answer, httptest.NewRequest(http.MethodGet, "/records", nil))
		return answer.Body.String()
	}
	if got := get(w.serveRecords); got != "" {
		t.Fatalf("got %q before any record", got)
	}
	name := filepath.Join(w.records, "calls.jsonl")
	if err := os.WriteFile(name, append(bytes.Repeat([]byte("x"), maxRecordsFile), "\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	w.write(eventRecord{Event: eventOver})
	w.write(eventRecord{Event: eventOver})
	if got := strings.Count(get(w.serveRecords), "\n"); got != 3 {
		t.Fatalf("%d lines, want the old one and two new", got)
	}
	if info, err := os.Stat(name); err != nil || info.Size() > 1000 {
		t.Fatalf("the records didn't move to the older file: %v %v", info, err)
	}
	for file, text := range map[string]string{"2-server.txt": "two", "1-server.txt": "one\n", "3-server.txt.part": "half"} {
		if err := os.WriteFile(filepath.Join(w.dumps, file), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := get(w.serveThreads); got != "==> 1-server.txt\none\n==> 2-server.txt\ntwo" {
		t.Fatalf("got %q", got)
	}
	w.stalls.Add(3)
	if got := get(w.serveMetrics); !strings.Contains(got, "\ngrotz_stalls_total 3\n") {
		t.Fatalf("got %q", got)
	}
}

// Without its directory (a full or missing volume) calls still work.
func TestCallsWorkWithoutARecordsDirectory(t *testing.T) {
	w := newWatcher(filepath.Join(t.TempDir(), "missing"), "")
	t0 := time.Now()
	w.add(t0)
	w.look(t0.Add(time.Minute))
	w.look(t0.Add(2 * time.Minute))
	answer := httptest.NewRecorder()
	w.serve(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { _, _ = io.Copy(rw, r.Body) }),
		answer, httptest.NewRequest(http.MethodPost, readMethod, strings.NewReader("hello")))
	if answer.Body.String() != "hello" {
		t.Fatalf("got %q", answer.Body.String())
	}
}
