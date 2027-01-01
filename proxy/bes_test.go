package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	fixtureID  = "5b1c0f5e-6d1f-4c39-9a53-0c1f6c7c9a01"
	fixtureKey = "not-a-real-key-0123456789abcdef0123456789abcdef"
)

// fixtureEvents are the events of a failed build of test/project, as Bazel 9.3.3 wrote them in a container
// with --build_event_binary_file: a genrule that fails, one that needs it, a test that fails and one that
// passes. Its options hold made-up secrets.
func fixtureEvents(t testing.TB) [][]byte {
	t.Helper()
	data, err := os.ReadFile("testdata/failed-build.bep")
	if err != nil {
		t.Fatal(err)
	}
	var events [][]byte
	for len(data) > 0 {
		size, n := uvarint(data)
		events = append(events, data[n:n+int(size)])
		data = data[n+int(size):]
	}
	return events
}

func bytesField(field int, value []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(field)<<3|2)
	return append(binary.AppendUvarint(out, uint64(len(value))), value...)
}

func numberField(field int, value uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field)<<3), value)
}

func joined(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func wrapped(event []byte) []byte {
	return bytesField(60, joined(bytesField(1, []byte("type.googleapis.com/build_event_stream.BuildEvent")), bytesField(2, event)))
}

func besFrame(message []byte) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)
}

func streamID(invocation string) []byte {
	return joined(bytesField(1, []byte("a-build")), bytesField(6, []byte(invocation)))
}

func besRequest(invocation string, sequence int, event []byte) []byte {
	return besFrame(bytesField(4, joined(bytesField(1, streamID(invocation)), numberField(2, uint64(sequence)), bytesField(3, event))))
}

func progress(text string) []byte { return wrapped(bytesField(3, bytesField(2, []byte(text)))) }

// pageSink keeps the pages that an ingest sends.
type pageSink struct {
	mu    sync.Mutex
	pages []buildPage
	lines [][]byte
}

func (s *pageSink) send(line []byte, final bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var page buildPage
	if err := json.Unmarshal(line, &page); err != nil {
		panic(err)
	}
	if final != (page.State == stateFinished) {
		panic("final doesn't say the same as the state")
	}
	s.pages, s.lines = append(s.pages, page), append(s.lines, line)
}

func (s *pageSink) last(t *testing.T) buildPage {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pages) == 0 {
		t.Fatal("no page was sent")
	}
	return s.pages[len(s.pages)-1]
}

func serveBes(t testing.TB, ingest http.Handler, tenant string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ingest.ServeHTTP(w, r.WithContext(withTenant(r.Context(), tenant)))
	}))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Close() })
	return "http://" + listener.Addr().String()
}

func http2Client() *http.Client {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Client{Transport: &http.Transport{Protocols: protocols}, Timeout: 30 * time.Second}
}

// publish sends a stream and returns the acknowledged numbers.
func publish(t testing.TB, url string, body io.Reader) []int64 {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, url+besStream, body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/grpc")
	request.Header.Set(keyHeader, fixtureKey)
	response, err := http2Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if status := response.Trailer.Get("Grpc-Status"); status != "0" {
		t.Fatalf("grpc-status %q", status)
	}
	return ackedNumbers(t, answer)
}

func ackedNumbers(t testing.TB, answer []byte) []int64 {
	t.Helper()
	var acked []int64
	frames := &besFrames{in: bufio.NewReader(bytes.NewReader(answer))}
	for {
		message, whole, err := frames.next(1 << 20)
		if err == io.EOF {
			return acked
		}
		if err != nil || !whole {
			t.Fatalf("a broken answer: %v", err)
		}
		acked = append(acked, number(message, 2))
	}
}

func wantAcks(t testing.TB, got []int64, from, to int) {
	t.Helper()
	var want []int64
	for i := from; i <= to; i++ {
		want = append(want, int64(i))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("acknowledged %v, want %d to %d", got, from, to)
	}
}

func fixtureStream(t testing.TB, invocation string) (body []byte, count int) {
	for _, event := range fixtureEvents(t) {
		count++
		body = append(body, besRequest(invocation, count, wrapped(event))...)
	}
	count++
	return append(body, besRequest(invocation, count, bytesField(59, numberField(1, 1)))...), count
}

func TestBesKeepsWhatFailed(t *testing.T) {
	sink := &pageSink{}
	url := serveBes(t, newBesIngest(nil, sink.send), "owner/repo")
	body, count := fixtureStream(t, fixtureID)
	wantAcks(t, publish(t, url, bytes.NewReader(body)), 1, count)

	if len(sink.pages) < 2 || sink.pages[0].State != stateRunning {
		t.Errorf("%d pages; want one at the first failure and one at the end", len(sink.pages))
	}
	page := sink.last(t)
	if page.State != stateFinished || !page.ExitKnown || page.ExitCode != 1 || page.ExitName != "BUILD_FAILURE" {
		t.Errorf("outcome: %+v", page)
	}
	if page.Command != "test" || page.Bazel != "9.3.3" || len(page.Patterns) != 4 || page.Started != 1798814076894 || page.Finished != 1798814087866 {
		t.Errorf("about: %+v", page)
	}
	if page.Built != 2 || page.TestsPassed != 1 || page.TestsFailed != 1 {
		t.Errorf("counts: %d built, %d passed, %d failed", page.Built, page.TestsPassed, page.TestsFailed)
	}
	failures := map[string]*failure{}
	for _, f := range page.Failures {
		failures[f.Label] = f
	}
	if len(failures) != 3 {
		t.Fatalf("failures: %v", failures)
	}
	fails := failures["//:fails"]
	if !fails.Target || !reflect.DeepEqual(fails.Actions, []failedStep{{"Genrule", 3}}) ||
		len(fails.Errors) != 1 || !strings.Contains(fails.Errors[0], "the reason it fails") {
		t.Errorf("//:fails: %+v", fails)
	}
	if needs := failures["//:needs_fails"]; !needs.Target || needs.Errors != nil {
		t.Errorf("//:needs_fails: %+v", needs)
	}
	test := failures["//:failing_test"]
	if test.Target || !reflect.DeepEqual(test.Test, &failedTest{"FAILED", 1, 27}) ||
		!strings.Contains(strings.Join(test.Errors, "\n"), "expected 4, got 5") {
		t.Errorf("//:failing_test: %+v", test)
	}
	if page.Errors != nil {
		t.Errorf("errors of no target: %q", page.Errors)
	}
	if m := page.Metrics; m == nil || m.Actions != 19 || m.WallMillis != 9481 || m.CriticalPath != 205 || m.CacheMisses != 19 || len(m.Runners) != 3 {
		t.Errorf("metrics: %+v", m)
	}
	for _, line := range sink.lines {
		// The key and made-up secrets, options, an action's command, the environment, the host and the user.
		for _, secret := range []string{"not-a-real", "API_TOKEN", "--remote_header", "genrule-setup", "BUILD_HOST", "builder", "strategy"} {
			if bytes.Contains(line, []byte(secret)) {
				t.Errorf("%q is in what leaves the namespace", secret)
			}
		}
	}
}

func TestBesAcknowledgesWhatItCannotKeep(t *testing.T) {
	sink := &pageSink{}
	url := serveBes(t, newBesIngest(nil, sink.send), "owner/repo")
	huge := make([]byte, maxBesEvent+100)
	compressed := besRequest(fixtureID, 5, progress("x"))
	compressed[0] = 1
	body := joined(
		besRequest(fixtureID, 1, []byte("\xff\xff\xff")),
		besRequest(fixtureID, 2, wrapped([]byte("\x0a\xff"))),
		besRequest(fixtureID, 3, bytesField(60, huge)), // too large: its number comes first
		besFrame([]byte("\x22\xff\x01")),               // no number
		compressed,
		besRequest(fixtureID, 6, nil),
		besRequest(fixtureID, 7, wrapped(joined(bytesField(14, bytesField(3, nil)), numberField(20, 1)))),
	)
	wantAcks(t, publish(t, url, bytes.NewReader(body)), 1, 7)
	if page := sink.last(t); page.State != stateFinished || page.ExitCode != 0 {
		t.Errorf("page: %+v", page)
	}

	// An id that isn't a UUID has no page, and its build goes on.
	before := len(sink.pages)
	for _, id := range []string{"", "../../other/repo/" + fixtureID, strings.ToUpper(fixtureID)} {
		body, count := fixtureStream(t, id)
		wantAcks(t, publish(t, url, bytes.NewReader(body)), 1, count)
	}
	if len(sink.pages) != before {
		t.Error("a page was made for an id that isn't a UUID")
	}
}

func TestBesAcknowledgesAtOnce(t *testing.T) {
	url := serveBes(t, newBesIngest(nil, (&pageSink{}).send), "owner/repo")
	out, in := io.Pipe()
	request, _ := http.NewRequest(http.MethodPost, url+besStream, out)
	done := make(chan error, 1)
	go func() {
		response, err := http2Client().Do(request)
		if err != nil {
			done <- err
			return
		}
		defer response.Body.Close()
		for i := 1; i <= 3; i++ {
			message := besAck(streamID(fixtureID), int64(i))
			if _, err := io.ReadFull(response.Body, message); err != nil {
				done <- err
				return
			}
			if got := number(message[5:], 2); got != int64(i) || !bytes.Equal(lengthField(message[5:], 1), streamID(fixtureID)) {
				done <- fmt.Errorf("answer %d: %q", i, message)
				return
			}
			if i < 3 { // only now the next event
				go in.Write(besRequest(fixtureID, i+1, progress("x\n")))
			}
		}
		in.Close()
		_, err = io.Copy(io.Discard, response.Body)
		done <- err
	}()
	in.Write(besRequest(fixtureID, 1, progress("x\n")))
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("an event wasn't acknowledged before the next one")
	}
}

// The history has one row for a stream, with its status and its bytes.
func TestBesIsInTheHistory(t *testing.T) {
	read, write := io.Pipe()
	rec := newRecorder(write)
	ingest := newBesIngest(nil, (&pageSink{}).send)
	url := serveBes(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { rec.serve(ingest, w, r) }), "owner/repo")
	body, count := fixtureStream(t, fixtureID)
	wantAcks(t, publish(t, url, bytes.NewReader(body)), 1, count)
	go rec.close()
	var row record
	if err := json.NewDecoder(read).Decode(&row); err != nil {
		t.Fatal(err)
	}
	if row.Method != besStream || row.Status == nil || *row.Status != 0 || row.Tenant != "owner/repo" || row.BytesIn != int64(len(body)) || row.BytesOut == 0 {
		t.Errorf("row: %+v", row)
	}
}

// A build can say nothing for longer than a client may take to read an acknowledgement.
func TestBesSilence(t *testing.T) {
	sink := &pageSink{}
	g := newBesIngest(nil, sink.send)
	g.ackWait = 100 * time.Millisecond
	url := serveBes(t, g, "owner/repo")
	out, in := io.Pipe()
	go func() {
		in.Write(besRequest(fixtureID, 1, progress("x\n")))
		time.Sleep(6 * g.ackWait)
		in.Write(besRequest(fixtureID, 2, wrapped(numberField(20, 1))))
		in.Close()
	}()
	wantAcks(t, publish(t, url, out), 1, 2)
	if page := sink.last(t); page.State != stateFinished {
		t.Errorf("page: %+v", page)
	}
}

// A client that never reads its acknowledgements loses its stream, and so its place.
func TestBesUnreadAcknowledgements(t *testing.T) {
	g := newBesIngest(nil, (&pageSink{}).send)
	g.ackWait = 200 * time.Millisecond
	url := serveBes(t, g, "owner/repo")
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: &http.Transport{Protocols: protocols, HTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 10}}}
	out, in := io.Pipe()
	defer out.Close()
	sent := make(chan int, 1)
	go func() {
		n := 0
		for ; ; n++ {
			if _, err := in.Write(besRequest(fixtureID, n+1, nil)); err != nil {
				break
			}
		}
		sent <- n
	}()
	response, err := client.Post(url+besStream, "application/grpc", out)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	select {
	case n := <-sent:
		t.Logf("ended after %d events", n)
	case <-time.After(20 * time.Second):
		t.Fatal("the stream is still open")
	}
}

// One tenant's broken-off builds take no room from another's, and its newest ones stay.
func TestBesBrokenOffBuilds(t *testing.T) {
	g := newBesIngest(nil, (&pageSink{}).send)
	now := time.Unix(1798814076, 0)
	g.now = func() time.Time { now = now.Add(time.Millisecond); return now }
	id := func(i int) string { return fmt.Sprintf("%08x%s", i, fixtureID[8:]) }
	breakOff := func(tenant string, i int) *besConn {
		conn := &besConn{tenant: tenant, kept: g.enter(tenant)}
		g.keep(conn, streamID(id(i)), 1, progress("x\n"))
		g.leave(conn)
		return conn
	}
	for i := range 300 {
		breakOff("a/a", i)
	}
	if len(g.builds) != maxBesTenantStreams || g.builds["t/a/a/"+id(299)] == nil || g.builds["t/a/a/"+id(299-maxBesTenantStreams)] != nil {
		t.Errorf("%d builds of one tenant", len(g.builds))
	}
	for tenant := range 20 {
		for i := range maxBesTenantStreams {
			if conn := breakOff(fmt.Sprintf("b/%d", tenant), i); conn.build == nil {
				t.Fatalf("tenant %d, build %d: no room", tenant, i)
			}
		}
	}
	if len(g.builds) > 2*maxBesStreams {
		t.Errorf("%d builds", len(g.builds))
	}
}

// One tenant's event is being scrubbed, which can take long: nobody else waits for it.
func TestBesTenantsDoNotWaitForEachOther(t *testing.T) {
	g := newBesIngest(nil, (&pageSink{}).send)
	busy := &besConn{tenant: "a/a", kept: g.enter("a/a")}
	g.keep(busy, streamID(fixtureID), 1, progress("x\n"))
	busy.build.mu.Lock() // as while it scrubs
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The same build over a new connection, which may wait for it, but not with everybody's lock.
		go g.keep(&besConn{tenant: "a/a", kept: true}, streamID(fixtureID), 2, progress("x\n"))
		time.Sleep(50 * time.Millisecond)
		g.look(g.now().Add(time.Hour))
		conn := &besConn{tenant: "b/b", kept: g.enter("b/b")}
		g.keep(conn, streamID(fixtureID), 1, wrapped(numberField(20, 1)))
		g.leave(conn)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("another tenant waits")
	}
	busy.build.mu.Unlock()
}

func TestBesLifecycle(t *testing.T) {
	url := serveBes(t, newBesIngest(nil, nil), "owner/repo")
	request, _ := http.NewRequest(http.MethodPost, url+besLifecycle, strings.NewReader("\x00\x00\x00\x00\x02hi"))
	response, err := http2Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if string(body) != "\x00\x00\x00\x00\x00" || response.Trailer.Get("Grpc-Status") != "0" {
		t.Errorf("%q, %v", body, response.Trailer)
	}
}

func TestBesBounds(t *testing.T) {
	g := newBesIngest(nil, (&pageSink{}).send)
	var conns []*besConn
	for i := range maxBesTenantStreams + 1 {
		conn := &besConn{tenant: "a/a"}
		if conn.kept = g.enter("a/a"); conn.kept != (i < maxBesTenantStreams) {
			t.Fatalf("stream %d: kept %v", i, conn.kept)
		}
		conns = append(conns, conn)
	}
	if !g.enter("b/b") {
		t.Error("another tenant's stream isn't kept")
	}
	for _, conn := range conns {
		g.leave(conn)
	}
	if g.open != 1 || g.streams["a/a"] != 0 {
		t.Errorf("after the end: %d open, %v", g.open, g.streams)
	}

	conn := &besConn{tenant: "a/a"}
	b := newBesBuild(conn, fixtureID, time.Now())
	for i := range maxPageFailures + 5 {
		b.take(wrapped(joined(bytesField(1, bytesField(5, bytesField(1, fmt.Appendf(nil, "//:t%d", i)))), bytesField(8, nil))))
		b.take(progress(fmt.Sprintf("ERROR: //:t%d: it failed\n%s\n", i, strings.Repeat("long ", maxPageError/4))))
	}
	page := b.contents()
	if len(page.Failures) != maxPageFailures || page.MoreFailures != 5 || page.MoreErrors != maxPageFailures+5-maxPageErrors {
		t.Errorf("%d failures and %d more, %d more errors", len(page.Failures), page.MoreFailures, page.MoreErrors)
	}
	if len(page.Terminal) > maxPageTerminal || !page.TerminalCut || !strings.HasPrefix(page.Terminal, "ERROR: //") && !strings.HasPrefix(page.Terminal, "long ") {
		t.Errorf("the terminal: %d bytes, cut %v", len(page.Terminal), page.TerminalCut)
	}
	line, _ := json.Marshal(page)
	if len(line) > 3<<20 {
		t.Errorf("a page of %d bytes", len(line))
	}
}

func TestBesReconnect(t *testing.T) {
	sink := &pageSink{}
	g := newBesIngest(nil, sink.send)
	now := time.Unix(1798814076, 0)
	g.now = func() time.Time { return now }
	id := streamID(fixtureID)
	first := &besConn{tenant: "a/a", kept: true}
	g.keep(first, id, 1, progress("one\n"))
	g.keep(first, id, 2, progress("two\n"))
	// The connection broke, and the second event's acknowledgement was lost.
	second := &besConn{tenant: "a/a", kept: true}
	g.keep(second, id, 2, progress("two\n"))
	g.keep(second, id, 3, progress("three\n"))
	g.keep(first, id, 4, progress("late\n"))
	g.keep(second, id, 4, wrapped(numberField(20, 1)))
	page := sink.last(t)
	if page.Terminal != "one\ntwo\nthree\n" || page.Connections != 2 || page.Partial || page.Rival {
		t.Errorf("after a reconnect: %+v", page)
	}
	// Once it has ended, nobody changes it.
	sent := len(sink.pages)
	g.keep(&besConn{tenant: "a/a", kept: true}, id, 1, wrapped(numberField(20, 1)))
	if len(sink.pages) != sent {
		t.Error("a finished build was sent again")
	}

	// The same id of another tenant is another build.
	g.keep(&besConn{tenant: "b/b", kept: true}, id, 1, wrapped(numberField(20, 1)))
	if page := sink.last(t); page.Tenant != "b/b" || page.Terminal != "" {
		t.Errorf("another tenant's: %+v", page)
	}

	// Two clients at the same time.
	g.look(now)
	real, forged := &besConn{tenant: "a/a", kept: true}, &besConn{tenant: "a/a", kept: true}
	g.keep(real, id, 1, progress("real\n"))
	g.keep(forged, id, 2, progress("forged\n"))
	now = now.Add(besLate + time.Second)
	g.keep(real, id, 2, progress("real\n"))
	g.keep(forged, id, 3, wrapped(numberField(20, 1)))
	if page := sink.last(t); !page.Rival || page.Connections != 2 {
		t.Errorf("two clients: %+v", page)
	}

	// The machine restarted: a build begins in the middle, and then breaks off.
	g.look(now)
	late := &besConn{tenant: "a/a", kept: true}
	g.keep(late, id, 7, progress("x\n"))
	g.leave(late)
	if page := sink.last(t); !page.Partial || page.State != stateLost {
		t.Errorf("after a restart: %+v", page)
	}
	g.look(now.Add(besComeBack + time.Second))
	if len(g.builds) != 0 {
		t.Errorf("%d builds are remembered", len(g.builds))
	}
}

func TestScrubAcrossBorders(t *testing.T) {
	text := "start " + fixtureKey + " end\n" +
		"\x1b[31m\x1b[1mERROR: \x1b[0mcolour, and a key with a code in it: not-a-real\x1b[0m-key-0123456789abcdef0123456789abcdef\n" +
		"with a zero-width space: not-a-real-key-0123\u200b456789abcdef0123456789abcdef\n" +
		"password=hunter2 and more\nAuthorization: Basic aHVudGVyMg==\n" +
		"ghp_0123456789abcdefghijABCDEFGHIJ012345 AKIAIOSFODNN7EXAMPLE\n" +
		"{\"token\": \"hunter2hunter2\"}\nhttps://me:hunter2@example.com/x\n" +
		"-----BEGIN RSA PRIVATE KEY-----\nhunter2\nhunter2\n-----END RSA PRIVATE KEY-----\nafter the key\n" +
		"  'build' options: --remote_header=x-grotz-key=hunter2 --jobs=8\n" +
		"ERROR: /src/BUILD:1:8: Executing genrule //:m failed: (Exit 1): bash failed: error executing Genrule command (from genrule rule target //:m) /bin/bash -c 'x; \necho '\\''hunter2'\\''\necho \"ERROR: odd\" && false\n'\n" +
		"line one\n" +
		"ERROR: /src/BUILD:2:8: Executing genrule //:v failed: (Exit 1): bash failed: error executing Genrule command (from genrule rule target //:v) \n" +
		"  (cd /out/execroot/_main && \\\n  exec env - \\\n    ANYTHING=hunter2 \\\n    PATH=/bin \\\n  /bin/bash -c 'x; \necho hunter2\n')\n# Configuration: b7ae\n" +
		"line two\u202e\n" +
		"an unfinished line hunter2=" + fixtureKey
	want := "start [removed] end\n" +
		"ERROR: colour, and a key with a code in it: [removed]\n" +
		"with a zero-width space: [removed]\n" +
		"password=[removed] and more\nAuthorization: [removed]\n" +
		"[removed] [removed]\n" +
		"{\"token\": [removed]}\nhttps://[removed]@example.com/x\n" +
		"[removed]\nafter the key\n" +
		"  'build' options: [removed]\n" +
		"ERROR: /src/BUILD:1:8: Executing genrule //:m failed: (Exit 1): bash failed: error executing Genrule command (from genrule rule target //:m) [command removed]\n" +
		"line one\n" +
		"ERROR: /src/BUILD:2:8: Executing genrule //:v failed: (Exit 1): bash failed: error executing Genrule command (from genrule rule target //:v) [command removed]\n" +
		"# Configuration: b7ae\nline two\nan unfinished line hunter2=[removed]\n"
	scrub := newScrubber([]string{fixtureKey})
	for cut := 0; cut <= len(text); cut++ {
		var got strings.Builder
		l := lineScrubber{scrub: &scrub, out: func(line string) { got.WriteString(line + "\n") }}
		l.write([]byte(text[:cut]))
		l.write([]byte(text[cut:]))
		l.flush()
		if got.String() != want {
			t.Fatalf("cut at %d:\n%s\nwant:\n%s", cut, got.String(), want)
		}
	}
}

func TestScrubKnowsSecrets(t *testing.T) {
	scrub := newScrubber(nil)
	// Put together here, so that no scanner takes them for real ones.
	x := strings.Repeat("aB3", 14)
	for _, test := range []struct{ line, want string }{
		{"DB_PASS=hunter2", "DB_PASS=[removed]"},
		{"db-pass: hunter2", "db-pass: [removed]"},
		{"pass=hunter2", "pass=[removed]"},
		{"password = hunter2", "password = [removed]"},
		{"password: hunter2", "password: [removed]"},
		{`password = "correct horse`, "password = [removed]"},
		{"PASSWD='a b' x", "PASSWD=[removed] x"},
		{"api_key = hunter2", "api_key = [removed]"},
		{"aws_secret_access_key = " + x, "aws_secret_access_key = [removed]"},
		{"token = abcdefg1", "token = [removed]"},
		{`"client_secret": "hunter2"`, `"client_secret": [removed]`},
		{"mysql --password hunter2 db", "mysql --password [removed] db"},
		{"curl -u me:hunter2 x", "curl -u [removed] x"},
		{"https://" + x + "@github.com/a", "https://[removed]@github.com/a"},
		{"https://me:hunter2@example.com/a", "https://[removed]@example.com/a"},
		{"postgresql://me:hunter2@db/x", "postgresql://[removed]@db/x"},
		{"GET /x?token=hunter2", "GET /x?token=[removed]"},
		{"GET /x?a=b&sig=hunter2&c=d", "GET /x?a=b&sig=[removed]&c=d"},
		{"https://hooks.slack.com/" + "services/T0/B0/x", "https://hooks.slack.com/services/[removed]"},
		{"//registry.example/:_authToken=hunter2", "//registry.example/:_authToken=[removed]"},
		{"_auth=hunter2", "_auth=[removed]"},
		{"Authorization: Bearer hunter2", "Authorization: [removed]"},
		{"got Bearer " + x, "got Bearer [removed]"},
		{"got Basic aHVudGVyMg==", "got Basic [removed]"},
		{"Cookie: a=b; c=d", "Cookie: [removed]"},
		{"x npm_" + x + " x", "x [removed] x"},
		{"x glpat" + "-" + x + " x", "x [removed] x"},
		{"x ghp_" + x + " x", "x [removed] x"},
		{"x github_pat_" + x + " x", "x [removed] x"},
		{"x AKIA" + "ABCDEFGHIJKLMNOP x", "x [removed] x"},
		{"x sk-" + "proj-" + x + " x", "x [removed] x"},
		{"x sk_" + "live_" + x + " x", "x [removed] x"},
		{"x xoxb" + "-1234-" + x + " x", "x [removed] x"},
		{"x xapp" + "-1-" + x + " x", "x [removed] x"},
		{"x AIza" + x + " x", "x [removed] x"},
		{"x GOCSPX" + "-" + x + " x", "x [removed] x"},
		{"x cfut_" + x + " x", "x [removed] x"},
		{"x v1.0-" + strings.Repeat("0a", 12) + "-" + strings.Repeat("0a", 73) + " x", "x [removed] x"},
		{"x fo1_" + x + " x", "x [removed] x"},
		{"x FlyV1 fm2_" + x + ",fm2_" + x + " x", "x [removed] x"},
		{"x fm2_" + x + " x", "x [removed] x"},
		{"x hvs." + x + " x", "x [removed] x"},
		{"x pypi-" + x + " x", "x [removed] x"},
		{"x eyJ" + x + "." + x + "." + x + " x", "x [removed] x"},
		{"-----BEGIN PRIVATE " + `KEY-----\nabc\n-----END PRIVATE KEY----- x`, "[removed] x"},
		// JSON within a string, and within another.
		{`{\"password\":\"hunter2xyz\"}`, `{\"password\":[removed]}`},
		{`{\"token\": \"` + x + `\", \"a\": 1}`, `{\"token\": [removed], \"a\": 1}`},
		{`{\\\"password\\\":\\\"hun\\\\\\\"ter2\\\",\\\"a\\\":1}`, `{\\\"password\\\":[removed],\\\"a\\\":1}`},
		{`{\"Authorization\":\"Bearer hunter2\"}`, `{\"Authorization\":[removed]`},
		// A quote, a space, an @ or a / within the secret.
		{`PASSWORD="a\"hunter2xyz"`, `PASSWORD=[removed]`},
		{`PASSWORD="a\"hunter2 xyz" b`, `PASSWORD=[removed] b`},
		{`{"password":"a\"hunter2 xyz","a":1}`, `{"password":[removed],"a":1}`},
		{`password: "a\"hunter2 xyz" b`, `password: [removed] b`},
		{`PASSWORD='a'\''hunter2 xyz'\''c d' b`, `PASSWORD=[removed] b`},
		{`PASSWORD=a\ hunter2 b`, `PASSWORD=[removed] b`},
		{`--test_env=A="a\"b hunter2" b`, `--test_env=[removed] b`},
		{`x --token "a\"b hunter2" b`, `x --token [removed] b`},
		{"https://me:hun@ter2@host", "https://[removed]@host"},
		{"https://me:hun/ter2@host", "https://[removed]@host"},
		{"https://me:h/u@n/ter2@host/a b@c", "https://[removed]@host/a b@c"},
		{"https://me:hun?t#er2@host", "https://[removed]@host"},
		{"https://git:hunter2@host/a", "https://[removed]@host/a"},
		// What could be a word is hidden where it's likely no prose.
		{`{"token": "identifier"}`, `{"token": [removed]}`},
		{"token: abcd1efgh2", "token: [removed]"},
		{"token: abcdefghijklmnop", "token: [removed]"},
		{"token: 'hunter22'", "token: [removed]"},
		{"got Basic bWU6aHVudGVy", "got Basic [removed]"}, // me:hunter, without a digit
	} {
		if got := scrub.line(test.line); got != test.want {
			t.Errorf("%q became %q, want %q", test.line, got, test.want)
		}
		// However the output is cut into events, the page is the same.
		if strings.Contains(test.line, "PRIVATE KEY") {
			continue // what comes before its end is dropped there, and its own test has it
		}
		for cut := range len(test.line) + 1 {
			var got []string
			l := lineScrubber{scrub: &scrub, out: func(line string) { got = append(got, line) }}
			l.write([]byte(test.line[:cut]))
			l.write([]byte(test.line[cut:] + "\n"))
			if !reflect.DeepEqual(got, []string{test.want}) {
				t.Errorf("%q, cut at %d, became %q", test.line, cut, got)
			}
		}
	}
}

// What a test prints can be made to be slow to scrub. Each of these lines takes some milliseconds; where the
// time grows with the square of the length, it's many seconds.
func TestScrubHostileLines(t *testing.T) {
	scrub := newScrubber(nil)
	for _, part := range []string{
		`password="`, `password=\"`, `token: '`, `token: \"`, `token: 'a' `, `token: "" `, "key", "key=", "key ", "token: ", "token: a.b ",
		"http://", "http://a:b", "http://a:b/", "http://a:1/", "http://a:b@", "http://a:b/\"", "a@", "a:b@", `\`, `\"`, `'a'\"`, `="`, `=\"`, "basic ", "--token ", "--a_env=",
	} {
		for _, start := range []string{"", "password=", "password='a'", `token: \\"`, "http://a:b", "basic "} {
			line := start + strings.Repeat(part, maxScrubLine/len(part))
			began := time.Now()
			scrub.line(line)
			if took := time.Since(began); took > 2*time.Second {
				t.Errorf("%q and many %q: %v", start, part, took)
			}
		}
	}
}

// A name that is too long to be scrubbed whole isn't shown: its beginning could end within a key.
func TestLongNames(t *testing.T) {
	b := newBesBuild(&besConn{secrets: []string{fixtureKey}}, fixtureID, time.Now())
	for _, limit := range []int{maxPageLabel, 4 * maxPageLabel, maxScrubName} {
		for off := range len(fixtureKey) + 2 {
			// The spaces are dropped, so what is left of the name is short enough to be shown.
			name := "//a:" + strings.Repeat(" ", limit-off-4) + fixtureKey + strings.Repeat("y", 100)
			if got := b.short([]byte(name)); strings.Contains(got, "not-") {
				t.Fatalf("%d before byte %d: %q", off, limit, got)
			}
		}
	}
}

func TestScrubPrivateKeys(t *testing.T) {
	for _, kind := range []string{"-----X RSA PRIVATE KEY-----", "-----X PRIVATE KEY-----", "-----X OPENSSH PRIVATE KEY-----", "-----X PGP PRIVATE KEY BLOCK-----", "---- X SSH2 ENCRYPTED PRIVATE KEY ----"} {
		b := newBesBuild(&besConn{}, fixtureID, time.Now())
		b.take(progress("one\n" + strings.Replace(kind, "X", "BEGIN", 1) + "\nVersion: 1\n\nhunter2\n=abcd\n" + strings.Replace(kind, "X", "END", 1) + "\ntwo\n"))
		if got := b.contents().Terminal; got != "one\n[removed]\ntwo\n" {
			t.Errorf("%s: %q", kind, got)
		}
	}
}

func TestScrubLeavesErrorsReadable(t *testing.T) {
	scrub := newScrubber(nil)
	for _, line := range []string{
		"greeting.cc:3:5: error: 'token::kind' is not a member of 'foo::key'",
		"error: no member named 'password' in 'foo::password::hash'",
		"let token = lexer.next();",
		"assert key == other.key",
		"if password == other {",
		"ERROR: no such target '//keys:token_test': target 'token_test' not declared",
		"//keys:secret_test    FAILED in 0.0s",
		"ERROR: /src/pass/BUILD:3:8: Compiling pass.cc failed: (Exit 1)",
		"3 passed, 2 failed; compass=north bypass = 1",
		"test_pass (suite.Case) ... ok",
		"error: expected token: ';' before '}'",
		"key: value",
		"basic authentication is not supported",
		"fetching git+ssh://git@github.com/a/b",
		"see https://example.com/a?b=c and //pkg@1.2:lib",
		"risk-assessment-of-the-whole-project",
		"glibc-compatibility-layer-for-everyone",
		"sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"user: the name is missing",
		"a.cc:1:2: error: expected token: identifier1",
		"expected token: 'identifier'",
		"unexpected token: 'parseError', wanted key: 'some_name'",
		"Basic configuration2",
		"https://host/@scope/pkg",
		"https://host:8080/a@b",
		"see (https://host:8080), or https://[::1]:80/a@b",
		`{"url":"https://host","x":"a/b","mail":"c@d"}`,
	} {
		if got := scrub.line(line); got != line {
			t.Errorf("%q became %q", line, got)
		}
	}
}

// Of a large event, the middle is left out, but what it begins or ends still counts.
func TestScrubLargeEvents(t *testing.T) {
	scrub := newScrubber(nil)
	filler := strings.Repeat("password=hunter2 token: 'hunter2' https://me:hunter2@example.com a filler\n", 1<<20/75)
	key := "-----BEGIN PRIVATE " + "KEY-----\n" + strings.Repeat("hunter2\n", 20)
	for _, test := range []struct{ name, text string }{
		{"filler", "first\n" + strings.Repeat(filler, 3) + "last\n"},
		{"a key that begins in the middle", "first\n" + filler + key + strings.Repeat("\n", 300) + "-----END PRIVATE KEY-----\nlast\n"},
		{"a command", "first\n" + filler + "  (cd /x && \\\n  exec env - \\\n" + strings.Repeat("    ANYTHING=hunter2 \\\n", 4000) + "  /bin/true)\n" + filler + "last\n"},
		{"a key that begins there and ends in the end", "first\n" + filler + "-----BEGIN PRIVATE " + "KEY-----\n" + strings.Repeat(strings.Repeat("hunter2", 200)+"\n", 250) + "-----END PRIVATE KEY-----\nlast\n"},
	} {
		var out strings.Builder
		l := lineScrubber{scrub: &scrub, out: func(line string) { out.WriteString(line + "\n") }}
		start := time.Now()
		l.write([]byte(test.text))
		t.Logf("%s: %d bytes in %v", test.name, len(test.text), time.Since(start))
		got := out.String()
		if !strings.HasPrefix(got, "first\n") || !strings.HasSuffix(got, "last\n") || !strings.Contains(got, " lines are left out]\n") {
			t.Errorf("%s: %.100q ... %q", test.name, got, got[max(len(got)-100, 0):])
		}
		if strings.Contains(got, "hunter2") || len(got) > maxPageTerminal*3/2 {
			t.Errorf("%s: a secret, or %d bytes", test.name, len(got))
		}
	}
}

func TestScrubLongCommands(t *testing.T) {
	long := strings.Repeat("x", maxScrubLine+10)
	scrub := newScrubber(nil)
	for _, variable := range []string{"A=" + long, "A='" + long + " " + long + "'", "A='" + long + "\nit'\\''s " + long + "'"} {
		var got []string
		l := lineScrubber{scrub: &scrub, out: func(line string) { got = append(got, line) }}
		text := "  (cd /x && \\\n  exec env - \\\n    " + variable + " \\\n    B=hunter2 \\\n  /bin/true)\nafter\n"
		for len(text) > 0 { // in pieces
			n := min(len(text), 50_000)
			l.write([]byte(text[:n]))
			text = text[n:]
		}
		if !reflect.DeepEqual(got, []string{"after"}) {
			t.Errorf("%d lines: %.100q", len(got), got)
		}
	}
	// A private key that begins at the end of a long line.
	var got []string
	l := lineScrubber{scrub: &scrub, out: func(line string) { got = append(got, line) }}
	l.write([]byte("a " + long + "-----BEGIN PRIVATE " + "KEY-----\nhunter2\n-----END PRIVATE KEY-----\nafter\n"))
	if !reflect.DeepEqual(got, []string{"a [the rest of the line is cut]", "after"}) {
		t.Errorf("%.200q", got)
	}
}

func TestScrubLongLines(t *testing.T) {
	scrub := newScrubber([]string{fixtureKey})
	for _, pad := range []string{"x", "x ", "password=abc "} {
		for off := range len(fixtureKey) + 2 {
			line := strings.Repeat(pad, maxScrubLine/len(pad)+1)[:maxScrubLine-off] + fixtureKey + strings.Repeat("y", maxScrubLine) + "\nnext\n"
			var got []string
			l := lineScrubber{scrub: &scrub, out: func(line string) { got = append(got, line) }}
			l.write([]byte(line))
			if len(got) != 2 || got[1] != "next" || len(got[0]) > maxShownLine+100 || strings.Contains(got[0], "not-") {
				t.Fatalf("pad %q, %d before the cut: %d lines, the first of %d bytes", pad, off, len(got), len(got[0]))
			}
		}
	}
}

func TestErrorsOfTargets(t *testing.T) {
	b := newBesBuild(&besConn{}, fixtureID, time.Now())
	b.failure([]byte("@@//a:b"))
	b.take(progress("[1 / 2] Compiling\nERROR: /src/a/BUILD:1:8: Compiling x.cc failed: (Exit 1): gcc failed: error executing CppCompile command (from cc_library rule target //a:b) gcc -c x.cc\n" +
		"x.cc:1: error\nERROR: a program's own\nmore\nINFO: Found 1 target...\nnot an error\n" +
		"ERROR: no such target '//:nothere': not declared\nERROR: Build did NOT complete successfully\n"))
	page := b.contents()
	if want := []string{"ERROR: /src/a/BUILD:1:8: Compiling x.cc failed: (Exit 1): gcc failed: error executing CppCompile command (from cc_library rule target //a:b) [command removed]\nx.cc:1: error\nERROR: a program's own\nmore"}; !reflect.DeepEqual(page.Failures[0].Errors, want) {
		t.Errorf("//a:b: %q", page.Failures[0].Errors)
	}
	if want := []string{"ERROR: no such target '//:nothere': not declared"}; !reflect.DeepEqual(page.Errors, want) {
		t.Errorf("others: %q", page.Errors)
	}
}

func TestFlakyTestIsNoFailure(t *testing.T) {
	b := newBesBuild(&besConn{}, fixtureID, time.Now())
	b.test([]byte("//:t"), 4, 1, 5, false)
	if len(b.page.Failures) != 1 {
		t.Fatal("a failed attempt isn't shown")
	}
	b.test([]byte("//:t"), 2, 2, 9, true)
	if len(b.page.Failures) != 0 || b.page.TestsFlaky != 1 {
		t.Errorf("%+v", b.page)
	}
}

func FuzzBes(f *testing.F) {
	for i, event := range fixtureEvents(f) {
		if len(event) < 4000 {
			f.Add(besRequest(fixtureID, i+1, wrapped(event)))
		}
	}
	f.Add(joined(besRequest(fixtureID, 1, progress("ERROR: //:x "+fixtureKey+"\n")), besRequest(fixtureID, 2, wrapped(numberField(20, 1)))))
	f.Fuzz(func(t *testing.T, body []byte) {
		var lines [][]byte
		g := newBesIngest(nil, func(line []byte, _ bool) { lines = append(lines, line) })
		conn := &besConn{tenant: "a/a", kept: true, secrets: []string{fixtureKey}}
		frames := &besFrames{in: bufio.NewReader(bytes.NewReader(body))}
		for {
			message, whole, err := frames.next(maxBesEvent)
			if err != nil {
				break
			}
			id, sequence, event, complete := orderedEvent(message)
			if whole && complete {
				g.keep(conn, id, sequence, event)
			}
			if _, whole, err := (&besFrames{in: bufio.NewReader(bytes.NewReader(besAck(id, sequence)))}).next(len(message) + 100); err != nil || !whole {
				t.Fatal("a broken acknowledgement")
			}
			// A build's events again, whatever the frame around them says.
			b := newBesBuild(conn, fixtureID, time.Now())
			b.take(event)
			b.take(wrapped(message))
		}
		g.leave(conn)
		for _, line := range lines {
			if bytes.Contains(line, []byte(fixtureKey)) {
				t.Fatal("the key is on a page")
			}
			if _, _, err := pageHTML(line); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// TestBesWithBazel runs the real thing, if Bazel is installed: a failed build's page, and builds that pass
// whatever becomes of their results.
func TestBesWithBazel(t *testing.T) {
	bazel, err := exec.LookPath("bazel")
	if err != nil || testing.Short() {
		t.Skip("needs bazel, and no -short")
	}
	version, err := os.ReadFile("../test/project/.bazelversion")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, text := range map[string]string{
		".bazelversion": string(version),
		"MODULE.bazel":  "",
		"BUILD.bazel": `genrule(name = "fails", outs = ["a"], cmd = "echo the reason it fails >&2; exit 3")
genrule(name = "works", outs = ["b"], cmd = "echo > $@")
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	run := func(args ...string) (int, string, time.Duration) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, bazel, append([]string{"--output_user_root=" + root, "--ignore_all_rc_files"}, args...)...)
		cmd.Dir = dir
		start := time.Now()
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil {
			t.Fatal(err)
		}
		return cmd.ProcessState.ExitCode(), string(out), time.Since(start)
	}
	defer func() {
		run("shutdown")
		_ = exec.Command("chmod", "-R", "u+w", root).Run()
	}()

	sink := &pageSink{}
	ingest := newBesIngest(nil, sink.send)
	var mu sync.Mutex
	seen := http.Header{}
	good := serveBes(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = r.Header.Clone()
		mu.Unlock()
		ingest.ServeHTTP(w, r)
	}), "owner/repo")
	flags := func(url string, more ...string) []string {
		return append([]string{"--spawn_strategy=local", "--bes_backend=grpc" + strings.TrimPrefix(url, "http"), "--bes_header=" + keyHeader + "=" + fixtureKey}, more...)
	}
	code, out, _ := run(append([]string{"build", "//:fails", "--invocation_id=" + strings.ToUpper(fixtureID)}, flags(good)...)...)
	if code != 1 {
		t.Fatalf("exit %d: %s", code, out)
	}
	page := sink.last(t)
	if page.Invocation != fixtureID || page.State != stateFinished || page.ExitCode != 1 || page.Connections != 1 || page.Partial ||
		len(page.Failures) != 1 || page.Failures[0].Label != "//:fails" || !strings.Contains(strings.Join(page.Failures[0].Errors, ""), "the reason it fails") {
		t.Errorf("page: %+v", page)
	}
	mu.Lock()
	if seen.Get(keyHeader) != fixtureKey {
		t.Error("--bes_header didn't send the key")
	}
	t.Logf("headers: %v", reflect.ValueOf(seen).MapKeys())
	mu.Unlock()

	// In CI the machine may go as soon as the build ends. Does Bazel send the rest when it is told to stop?
	slow := serveBes(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == besStream {
			time.Sleep(3 * time.Second)
		}
		ingest.ServeHTTP(w, r)
	}), "owner/repo")
	code, out, _ = run(append([]string{"build", "//:works", "--invocation_id=0" + fixtureID[1:]}, flags(slow, "--bes_upload_mode=nowait_for_upload_complete", "--bes_timeout=20s")...)...)
	run("shutdown")
	if page := sink.last(t); code != 0 || page.Invocation != "0"+fixtureID[1:] || page.State != stateFinished {
		t.Errorf("after a shutdown: exit %d: %s\n%+v", code, out, page)
	}

	hangs := serveBes(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }), "")
	refuses := serveBes(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { refuse(w, r, "16", "no", 401) }), "")
	// Ends without an error before the build does.
	early := serveBes(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == besLifecycle {
			ingest.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
	}), "")
	for _, mode := range []string{"wait_for_upload_complete", "nowait_for_upload_complete", "fully_async"} {
		for _, backend := range []struct{ name, url string }{
			{"works", good}, {"refuses", refuses}, {"ends early", early}, {"isn't there", "http://127.0.0.1:1"}, {"hangs", hangs},
		} {
			code, out, took := run(append([]string{"build", "//:works"}, flags(backend.url, "--bes_upload_mode="+mode, "--bes_timeout=2s")...)...)
			var said []string
			for line := range strings.Lines(out) {
				if strings.Contains(line, "Build Event") || strings.Contains(line, "BES") {
					said = append(said, strings.TrimSpace(line))
				}
			}
			t.Logf("%s, the backend %s: exit %d after %.1f s: %q", mode, backend.name, code, took.Seconds(), said)
			if code != 0 && mode != "wait_for_upload_complete" {
				t.Errorf("%s, the backend %s: the build failed with %d: %s", mode, backend.name, code, out)
			}
		}
	}
}

func BenchmarkScrub(b *testing.B) {
	scrub := newScrubber([]string{fixtureKey})
	l := lineScrubber{scrub: &scrub, out: func(string) {}}
	line := []byte("x.cc:12:34: warning: comparison of integer expressions of different signedness: 'int' and 'size_t'\n")
	b.SetBytes(int64(len(line)))
	for b.Loop() {
		l.write(line)
	}
}
