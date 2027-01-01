package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "write the golden page")

func TestPageKey(t *testing.T) {
	for _, test := range []struct{ tenant, id, want string }{
		{"owner/repo", fixtureID, "t/owner/repo/" + fixtureID},
		{legacyTenant, fixtureID, "t/legacy/legacy/" + fixtureID},
		{"legacy/legacy", fixtureID, ""}, // that is the old key's place
		{"../..", fixtureID, ""},
		{"./repo", fixtureID, ""},
		{"owner", fixtureID, ""},
		{"owner/repo/x", fixtureID, ""},
		{"owner/re%2fpo", fixtureID, ""},
		{"", fixtureID, ""},
		{strings.Repeat("a", 200) + "/b", fixtureID, ""},
		{"owner/repo", "", ""},
		{"owner/repo", "../x/" + fixtureID, ""},
		{"owner/repo", fixtureID + "\n", ""},
		{"owner/repo", strings.ToUpper(fixtureID), ""},
	} {
		got, ok := pageKey(test.tenant, test.id)
		if got != test.want || ok != (test.want != "") {
			t.Errorf("%q, %q: %q, %v", test.tenant, test.id, got, ok)
		}
	}
}

// The examples of "Signature Calculations for the Authorization Header" in Amazon S3's API reference.
func TestSignS3(t *testing.T) {
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		method, url, body, signature string
		header                       map[string]string
	}{
		{"GET", "https://examplebucket.s3.amazonaws.com/test.txt", "",
			"f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41", map[string]string{"Range": "bytes=0-9"}},
		{"PUT", "https://examplebucket.s3.amazonaws.com/test%24file.text", "Welcome to Amazon S3.",
			"98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd",
			map[string]string{"Date": "Fri, 24 May 2013 00:00:00 GMT", "X-Amz-Storage-Class": "REDUCED_REDUNDANCY"}},
	} {
		request, err := http.NewRequest(test.method, test.url, strings.NewReader(test.body))
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range test.header {
			request.Header.Set(name, value)
		}
		sum := sha256.Sum256([]byte(test.body))
		signS3(request, hex.EncodeToString(sum[:]), "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", now)
		if got := request.Header.Get("Authorization"); !strings.HasSuffix(got, ",Signature="+test.signature) {
			t.Errorf("%s: %s", test.method, got)
		}
	}
}

// fixtureLine is what serve sends at the end of the recorded build.
func fixtureLine(t *testing.T, tenant string) []byte {
	sink := &pageSink{}
	g := newBesIngest(nil, sink.send)
	g.now = func() time.Time { return time.UnixMilli(1798814088000) }
	conn := &besConn{tenant: tenant, kept: true, secrets: []string{fixtureKey}}
	for i, event := range fixtureEvents(t) {
		g.keep(conn, streamID(fixtureID), int64(i+1), wrapped(event))
	}
	return sink.lines[len(sink.lines)-1]
}

func TestGoldenPage(t *testing.T) {
	const name = "testdata/failed-build.html"
	got, state, err := pageHTML(fixtureLine(t, "owner/repo"))
	if err != nil || state != stateFinished {
		t.Fatal(state, err)
	}
	if *update {
		if err := os.WriteFile(name, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the page changed; look at it after `go test ./proxy -run TestGoldenPage -update`")
	}
}

func TestPageIsInert(t *testing.T) {
	evil := `</pre><script>alert(1)</script><img src=x onerror=alert(1)>"'`
	page := buildPage{
		Tenant: "a/a", Invocation: fixtureID, State: stateFinished, Command: evil, Patterns: []string{evil}, Terminal: evil,
		ExitName: evil, Errors: []string{evil}, Failures: []*failure{{Label: evil, Reason: evil, Actions: []failedStep{{evil, 1}}}},
		Metrics: &metrics{Runners: []runner{{evil, 1}}},
	}
	line, _ := json.Marshal(page)
	html, _, err := pageHTML(line)
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`(?i)<(script|img|a|iframe|link|form)\b`).Match(html) {
		t.Errorf("text became a tag: %s", html)
	}
	if !bytes.Contains(html, []byte(`content="default-src 'none'; style-src 'sha256-`)) || bytes.Contains(html, []byte("ZgotmplZ")) {
		t.Errorf("the policy or the style is broken: %.600s", html)
	}
	// Much to escape: the terminal goes before the errors do.
	page.Terminal = strings.Repeat(`"`, 2<<20)
	line, _ = json.Marshal(page)
	if html, _, err = pageHTML(line); err != nil || len(html) > maxPageHTML || !bytes.Contains(html, []byte("Other errors")) {
		t.Errorf("a large page: %d bytes, %v", len(html), err)
	}
}

// fakeS3 stores objects as R2 does, with conditions.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string]http.Header
	bodies  map[string]string
	writes  []string
	fail    int // the next requests get a 500
	lose    bool
}

func (s *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=id/") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if s.fail > 0 {
		s.fail--
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "<Error><Code>InternalError</Code><Message>no</Message></Error>")
		return
	}
	old := s.objects[r.URL.Path]
	if r.Method == http.MethodHead {
		if old == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for name, value := range old {
			w.Header()[name] = value
		}
		return
	}
	if r.Header.Get("If-None-Match") == "*" && old != nil || r.Header.Get("If-Match") != "" && (old == nil || old.Get("ETag") != r.Header.Get("If-Match")) {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	body, _ := io.ReadAll(r.Body)
	etag := fmt.Sprintf(`"%d"`, len(s.writes))
	header := http.Header{}
	header.Set("ETag", etag)
	header.Set(stateHeader, r.Header.Get(stateHeader))
	header.Set(hashHeader, r.Header.Get(hashHeader))
	s.objects[r.URL.Path], s.bodies[r.URL.Path] = header, string(body)
	s.writes = append(s.writes, r.URL.Path+" "+r.Header.Get(stateHeader))
	if s.lose {
		s.lose = false
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("ETag", etag)
}

func newFakeS3(t *testing.T) (*fakeS3, func() *publisher, *[]string) {
	s := &fakeS3{objects: map[string]http.Header{}, bodies: map[string]string{}}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	var mu sync.Mutex
	var logged []string
	return s, func() *publisher {
		b, err := newBucket(server.URL, "pages", "id", "secret")
		if err != nil {
			t.Fatal(err)
		}
		p := newPublisher(b, func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logged = append(logged, fmt.Sprintf(format, args...))
		})
		p.every, p.backoff = 0, []time.Duration{time.Millisecond, time.Millisecond}
		return p
	}, &logged
}

func pageLine(tenant, state, terminal string) string {
	line, _ := json.Marshal(buildPage{Tenant: tenant, Invocation: fixtureID, State: state, Terminal: terminal})
	return string(line) + "\n"
}

func TestPublisherNeverReplacesAFinishedPage(t *testing.T) {
	s3, start, logged := newFakeS3(t)
	path := "/pages/t/a/a/" + fixtureID
	run := func(lines string) { start().run(strings.NewReader(lines), 10*time.Second) }

	run(pageLine("a/a", stateRunning, "one"))
	// Another process, which doesn't know the page: the machine restarted.
	run(pageLine("a/a", stateFinished, "real"))
	if !strings.Contains(s3.bodies[path], "real") || len(s3.writes) != 2 {
		t.Fatalf("after a restart: %v", s3.writes)
	}
	run(pageLine("a/a", stateFinished, "forged"))
	run(pageLine("a/a", stateRunning, "forged"))
	if len(s3.writes) != 2 || !strings.Contains(s3.bodies[path], "real") {
		t.Errorf("a finished page was replaced: %v", s3.writes)
	}
	if len(*logged) != 2 || !strings.Contains((*logged)[0], "which stays") {
		t.Errorf("log: %q", *logged)
	}
	run(pageLine("b/b", stateFinished, "b's"))
	if !strings.Contains(s3.bodies[path], "real") || !strings.Contains(s3.bodies["/pages/t/b/b/"+fixtureID], "b&#39;s") {
		t.Errorf("another tenant: %v", s3.writes)
	}
	run(pageLine("../a", stateFinished, "x") + "nonsense\n")
	if len(s3.writes) != 3 {
		t.Errorf("written: %v", s3.writes)
	}
}

// A second build with the same id is refused, and the log says so once: by serve while it still remembers the
// first, and by the bucket after that.
func TestSecondBuildWithTheSameID(t *testing.T) {
	s3, start, logged := newFakeS3(t)
	var serveLog bytes.Buffer
	log.SetOutput(&serveLog)
	defer log.SetOutput(os.Stderr)
	var lines bytes.Buffer
	g := newBesIngest(nil, func(line []byte, _ bool) { lines.Write(line) })
	build := func(text string) {
		conn := &besConn{tenant: "a/a", kept: g.enter("a/a")}
		for i := 1; i <= 3; i++ {
			g.keep(conn, streamID(fixtureID), int64(i), progress(text+"\n"))
		}
		g.keep(conn, streamID(fixtureID), 4, wrapped(numberField(20, 1)))
		g.leave(conn)
		start().run(&lines, 10*time.Second)
	}
	count := func() (serve, bucket int) {
		return strings.Count(serveLog.String(), "which stays"), strings.Count(strings.Join(*logged, "\n"), "which stays")
	}

	build("real")
	if serve, bucket := count(); serve != 0 || bucket != 0 || len(s3.writes) != 1 {
		t.Fatalf("the first: %d and %d lines, writes %v", serve, bucket, s3.writes)
	}
	build("at once")
	if serve, bucket := count(); serve != 1 || bucket != 0 {
		t.Errorf("right after the end: %d and %d lines", serve, bucket)
	}
	g.look(g.now())
	if len(g.builds) != 0 {
		t.Fatal("the first build is still remembered")
	}
	build("later")
	if serve, bucket := count(); serve != 1 || bucket != 1 {
		t.Errorf("later: %d and %d lines", serve, bucket)
	}
	if body := s3.bodies["/pages/t/a/a/"+fixtureID]; len(s3.writes) != 1 || !strings.Contains(body, "real") {
		t.Errorf("the page was replaced: %v", s3.writes)
	}
}

func TestPublisherKeepsOnlyTheNewest(t *testing.T) {
	p := newPublisher(nil, t.Logf)
	for range 100 {
		p.take([]byte(pageLine("a/a", stateRunning, "x")))
	}
	p.take([]byte(pageLine("a/a", stateFinished, "real")))
	p.take([]byte(pageLine("a/a", stateFinished, "forged")))
	if len(p.order) != 1 || !bytes.Contains(p.pages[p.order[0]].line, []byte("real")) {
		t.Errorf("%d wait", len(p.order))
	}
	for i := range 100 {
		line, _ := json.Marshal(buildPage{Tenant: fmt.Sprintf("a/%d", i), Invocation: fixtureID, State: stateRunning, Terminal: strings.Repeat("x", 1<<20)})
		p.take(line)
	}
	total := 0
	for _, page := range p.pages {
		total += len(page.line)
	}
	if p.bytes != total || total > maxPagesWait || len(p.pages) != len(p.order) || !slices.Contains(p.order, "t/a/a/"+fixtureID) {
		t.Errorf("%d bytes, counted %d; %d pages, %d in order", total, p.bytes, len(p.pages), len(p.order))
	}
}

func TestPublisherTriesAgain(t *testing.T) {
	s3, start, logged := newFakeS3(t)
	s3.fail = 2
	start().run(strings.NewReader(pageLine("a/a", stateFinished, "x")), 10*time.Second)
	if len(s3.writes) != 1 || len(*logged) != 0 {
		t.Errorf("writes %v, log %q", s3.writes, *logged)
	}
	// Stored, but the answer was lost.
	s3.lose = true
	start().run(strings.NewReader(pageLine("b/b", stateFinished, "x")), 10*time.Second)
	if len(s3.writes) != 2 || len(*logged) != 0 {
		t.Errorf("writes %v, log %q", s3.writes, *logged)
	}
	s3.fail = 100
	start().run(strings.NewReader(pageLine("c/c", stateFinished, "x")), 10*time.Second)
	if len(*logged) != 1 || !strings.Contains((*logged)[0], "HTTP 500 InternalError") {
		t.Errorf("log %q", *logged)
	}
	// Trying again doesn't help against a wrong key.
	tries := 0
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tries++
		w.WriteHeader(http.StatusForbidden)
	}))
	defer refuses.Close()
	p := start()
	p.bucket, _ = newBucket(refuses.URL, "pages", "id", "secret")
	p.run(strings.NewReader(pageLine("d/d", stateFinished, "x")), 10*time.Second)
	if tries != 1 || len(*logged) != 2 || !strings.Contains((*logged)[1], "HTTP 403") {
		t.Errorf("%d tries, log %q", tries, *logged)
	}
}

func TestSlowBucketHoldsNothingUp(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer server.Close()
	b, err := newBucket(server.URL, "pages", "id", "secret")
	if err != nil {
		t.Fatal(err)
	}
	read, write := io.Pipe()
	sender := newResultsSender(write, nil)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		newPublisher(b, t.Logf).run(read, 300*time.Millisecond)
	}()
	url := serveBes(t, sender, "owner/repo")
	start := time.Now()
	for i := range 20 {
		id := fmt.Sprintf("%08x%s", i, fixtureID[8:])
		body, count := fixtureStream(t, id)
		wantAcks(t, publish(t, url, bytes.NewReader(body)), 1, count)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("20 builds took %v", took)
	}
	sender.close()
	sender.close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the child didn't end")
	}
}

// A pipe that nobody reads, as when the child is stuck.
func TestStuckChildHoldsNothingUp(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	sender := newResultsSender(write, nil)
	line := bytes.Repeat([]byte("x"), 1<<20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 500 {
			sender.add(line, true)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a page waited for the pipe")
	}
	if n := sender.waiting.Load(); n > maxPagesWait {
		t.Errorf("%d bytes wait", n)
	}
}

func TestBucketErrorsNameNoSecrets(t *testing.T) {
	for _, endpoint := range []string{"", "account.r2.example", "https://", "https://u:p@account.r2.example", "https://account.r2.example/x", "ftp://account.r2.example"} {
		if _, err := newBucket(endpoint, "b", "id", "secret"); err == nil || strings.Contains(err.Error(), "account") {
			t.Errorf("%q: %v", endpoint, err)
		}
	}
	b, err := newBucket("http://account.invalid", "pages", "the-id", "the-secret")
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.replace(context.Background(), "t/a/a/"+fixtureID, "", nil, stateFinished)
	if err == nil || errors.Is(err, errFinished) || strings.Contains(err.Error(), "account") || strings.Contains(err.Error(), "the-") {
		t.Errorf("error: %v", err)
	}
}

func TestStartResultsNeedsAllSettings(t *testing.T) {
	var pipes []*os.File
	got := startResults([]string{"PATH=/bin", "GROTZ_KEY=k", "RESULTS_BUCKET=b", "RESULTS_SECRET_ACCESS_KEY=s", "RESULTS_ACCESS_KEY_ID=", "RESULTS_FD=3"}, &pipes)
	if !slices.Equal(got, []string{"PATH=/bin", "GROTZ_KEY=k"}) || len(pipes) != 0 {
		t.Errorf("%q, %d pipes", got, len(pipes))
	}
	if newResults("") != nil {
		t.Error("results are on without a pipe")
	}
}
