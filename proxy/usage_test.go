package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const readPath = "/google.bytestream.ByteStream/Read"

// newTestUsage has a clock that stands at noon until the test moves it.
func newTestUsage(t *testing.T, limits string) (*usage, *time.Time) {
	t.Helper()
	u, err := newUsage(limits, filepath.Join(t.TempDir(), usageFileName))
	if err != nil || u == nil {
		t.Fatalf("newUsage: %v, %v", u, err)
	}
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	u.now = func() time.Time { return now }
	return u, &now
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &logged
}

func TestParseLimits(t *testing.T) {
	got, err := parseLimits("acme/a=25:100,*=0.5:1.25,legacy=1:1")
	want := map[string]limit{"acme/a": {25e9, 100e9}, "*": {5e8, 125e7}, "legacy": {1e9, 1e9}}
	if err != nil || len(got) != len(want) {
		t.Fatalf("got %v, %v", got, err)
	}
	for name, l := range want {
		if got[name] != l {
			t.Errorf("%s: %v, want %v", name, got[name], l)
		}
	}
	for _, bad := range []string{
		" ", ",", "acme/a", "acme/a=", "acme/a=5", "acme/a=5:", "acme/a=:5", "acme/a=1:2:3", "acme/a=1:2,",
		"acme=1:2", "acme/a/b=1:2", "/a=1:2", "acme/=1:2", "**=1:2", "acme/*=1:2", "acme/a =1:2", " acme/a=1:2",
		"acme/a= 1:2", "acme/a=1:2 ", "acme/a=1:2\n", "acme/a=2:1", "acme/a=0:1", "acme/a=0:0", "acme/a=-1:2",
		"acme/a=+1:2", "acme/a=1e1:20", "acme/a=0x1:2", "acme/a=Inf:Inf", "acme/a=NaN:NaN", "acme/a=01:2",
		"acme/a=.5:1", "acme/a=1.:2", "acme/a=1.2345:2", "acme/a=1:1000001", "acme/a=1:2,acme/a=1:2",
		"*=1:2,*=1:2", "=1:2", strings.Repeat("a", 200) + "/a=1:2",
	} {
		if got, err := parseLimits(bad); err == nil {
			t.Errorf("%q was taken: %v", bad, got)
		} else if strings.Contains(err.Error(), "acme") {
			t.Errorf("%q is repeated: %v", bad, err)
		}
	}
	if u, err := newUsage("acme/a=x", ""); err == nil || u != nil {
		t.Errorf("newUsage took a malformed list")
	}
}

func TestLimitOf(t *testing.T) {
	u, _ := newTestUsage(t, "acme/a=1:2,*=3:4")
	for tenant, hard := range map[string]int64{"acme/a": 2e9, "acme/b": 4e9, legacyTenant: 0} {
		if l, ok := u.limitOf(tenant); l.hard != hard || ok != (hard > 0) {
			t.Errorf("%s: %v, %v", tenant, l, ok)
		}
	}
	u, _ = newTestUsage(t, "acme/a=1:2")
	if _, ok := u.limitOf("acme/b"); ok {
		t.Error("a tenant that isn't named is limited without *")
	}
	u, _ = newTestUsage(t, "legacy=1:2")
	if l, ok := u.limitOf(legacyTenant); !ok || l.hard != 2e9 {
		t.Error("legacy isn't limited when named")
	}
}

func TestWindowMovesOnAndCrossingsAreLoggedOnce(t *testing.T) {
	logged := captureLog(t)
	u, now := newTestUsage(t, "*=1:2")
	lines := func(want int, what string) {
		t.Helper()
		if got := strings.Count(logged.String(), "\n"); got != want {
			t.Fatalf("%s: %d lines, want %d:\n%s", what, got, want, logged)
		}
	}
	u.count("acme/a", hourUse{Uploaded: 1e9})
	lines(0, "at the soft limit, not over it")
	*now = now.Add(time.Hour)
	if side := u.count("acme/a", hourUse{Outputs: 5e8}); side != overSoft {
		t.Fatalf("side %q", side)
	}
	u.count("acme/a", hourUse{Outputs: 1})
	lines(1, "over the soft limit")
	for range 3 {
		if side := u.count("acme/a", hourUse{Uploaded: 2e8}); side != overSoft && side != overHard {
			t.Fatalf("side %q", side)
		}
	}
	lines(2, "over the hard limit")
	if u.sideOf("acme/a") != overHard || u.sideOf("acme/b") != underLimits {
		t.Error("sideOf")
	}
	// The first hour leaves the window 24 hours after it began: 1.1 GB stay.
	*now = time.Date(2027, 1, 2, 11, 59, 59, 0, time.UTC)
	if u.sideOf("acme/a") != overHard {
		t.Error("the window moved too early")
	}
	*now = now.Add(time.Second)
	if u.sideOf("acme/a") != overSoft {
		t.Errorf("side %q a day later", u.sideOf("acme/a"))
	}
	u.count("acme/a", hourUse{}) // as its next upload does first
	u.count("acme/a", hourUse{Uploaded: 2e9})
	lines(3, "over the hard limit again")
	*now = now.Add(72 * time.Hour)
	if u.sideOf("acme/a") != underLimits {
		t.Error("nothing should be left")
	}
	for _, want := range []string{"acme/a wrote 1.5 GB in 24 hours, over its soft limit of 1 GB", "over its hard limit of 2 GB"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("no %q in:\n%s", want, logged)
		}
	}
}

func TestRefusalSaysWhyAndUntilWhen(t *testing.T) {
	u, now := newTestUsage(t, "*=1:2")
	u.count("acme/a", hourUse{Uploaded: 15e8}) // 12:00
	*now = now.Add(150 * time.Minute)
	u.count("acme/a", hourUse{Uploaded: 1e9}) // 14:30
	got := u.refusal("acme/a")
	want := "grotz: acme/a is over its storage limit: it wrote 2.5 GB in the last 24 hours, and its limit is 2 GB. " +
		"Until about 12:00 UTC on 2 January it can only read: cached results still work, but nothing new is stored or run"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// What a gRPC message can hold as it is.
	for _, c := range got {
		if c < ' ' || c > '~' || c == '%' {
			t.Errorf("%q in the message", c)
		}
	}
}

func TestFileRoundTrip(t *testing.T) {
	logged := captureLog(t)
	u, now := newTestUsage(t, "*=1:2")
	u.count("acme/a", hourUse{Uploaded: 9e8, Updates: 2})
	*now = now.Add(time.Hour)
	u.count("acme/a", hourUse{Outputs: 2e8, Executes: 3})
	u.count(legacyTenant, hourUse{Uploaded: 7})
	u.save()
	if info, err := os.Stat(u.file); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%v, %v", info, err)
	}
	if names, _ := filepath.Glob(u.file + "*"); len(names) != 1 {
		t.Errorf("left over: %v", names)
	}
	read := func() *usage {
		again := &usage{limits: u.limits, file: u.file, now: u.now, tenants: map[string]*tenantUse{}}
		again.load()
		return again
	}
	again := read()
	hour := again.hour()
	if got, want := again.tenant("acme/a").window(hour), (hourUse{hour, 9e8, 2e8, 2, 3}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := again.tenant(legacyTenant).window(hour).bytes(); got != 7 {
		t.Errorf("legacy: %d", got)
	}
	before := logged.Len()
	again.count("acme/a", hourUse{Uploaded: 1})
	if logged.Len() != before {
		t.Errorf("a start logs the crossing again:\n%s", logged)
	}
	*now = now.Add(23 * time.Hour) // the first hour is over, the second isn't
	if got := read().tenant("acme/a").window(u.hour()).bytes(); got != 2e8 {
		t.Errorf("a day later: %d", got)
	}
}

func TestBadFileStartsEmpty(t *testing.T) {
	for _, bad := range []string{
		"", "{", "null", "{}", "[]", `{"tenants":{"acme/a":{"hours":[{"hour":-1}]}}}`,
		`{"tenants":{"acme/a":{"hours":[{"hour":1,"uploaded":9223372036854775807}]}}}`,
		`{"tenants":{"acme/a":{"hours":[{"uploaded":"x"}]}}}`,
	} {
		logged := captureLog(t)
		file := filepath.Join(t.TempDir(), usageFileName)
		if err := os.WriteFile(file, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		u, err := newUsage("*=1:2", file)
		if err != nil || len(u.tenants) != 0 {
			t.Errorf("%q: %v, %v", bad, u, err)
		}
		if !strings.Contains(logged.String(), "start at 0") {
			t.Errorf("%q: nothing in the log", bad)
		}
		u.count("acme/a", hourUse{Uploaded: 5})
		u.save()
		if u, _ = newUsage("*=1:2", file); u.sideOf("acme/a") != underLimits || u.tenant("acme/a").window(u.hour()).bytes() != 5 {
			t.Errorf("%q: the next save didn't replace it", bad)
		}
	}
}

func TestSaveFailureIsLoggedOnceAndTriedAgain(t *testing.T) {
	logged := captureLog(t)
	u, _ := newTestUsage(t, "*=1:2")
	file := u.file
	u.file = filepath.Join(t.TempDir(), "missing", usageFileName)
	u.count("acme/a", hourUse{Uploaded: 5})
	u.save()
	u.save()
	if got := strings.Count(logged.String(), "\n"); got != 1 {
		t.Errorf("%d lines:\n%s", got, logged)
	}
	u.file = file
	u.save()
	if _, err := os.Stat(file); err != nil {
		t.Error(err)
	}
}

func testExecuteResponse(cached bool) []byte {
	digest := func(size uint64) []byte {
		return append(field(1, []byte(strings.Repeat("a", 64))), testVarintField(2, size)...)
	}
	result := bytes.Join([][]byte{
		field(2, append(field(1, []byte("out/a")), field(2, digest(3e8))...)),
		field(2, append(field(1, []byte("out/empty")), field(2, field(1, []byte("e3b0")))...)),
		field(3, append(field(1, []byte("out/tree")), field(3, digest(500))...)),
		testVarintField(4, 1),           // exit_code
		field(5, []byte("stdout here")), // stdout_raw
		field(6, digest(40)),
		field(8, digest(2)),
	}, nil)
	response := field(1, result)
	if cached {
		response = append(response, testVarintField(2, 1)...)
	}
	return field(5, append(field(1, []byte("type.googleapis.com/build.bazel.remote.execution.v2.ExecuteResponse")), field(2, response)...))
}

// limitedServer is the proxy's way to a made-up Buildfarm, over HTTP/2, with the tenant taken from a header.
func limitedServer(t *testing.T, u *usage, buildfarm http.HandlerFunc) func(path, tenant string, body io.Reader) *http.Response {
	t.Helper()
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	serve := func(h http.Handler) *url.URL {
		server := httptest.NewUnstartedServer(h)
		server.Config = newServer(h)
		server.Start()
		t.Cleanup(server.Close)
		u, _ := url.Parse(server.URL)
		return u
	}
	backend := serve(buildfarm)
	forward := u.wrap(&httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(backend) },
		Transport: &http.Transport{Protocols: protocols},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) { // as in serve
			if errors.Is(err, errOverLimit) {
				return
			}
			t.Errorf("taken for a fault of Buildfarm's: %v", err)
			refuse(w, r, "14", "buildfarm did not answer", http.StatusBadGateway)
		},
	})
	front := serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forward.ServeHTTP(w, r.WithContext(withTenant(r.Context(), r.Header.Get("test-tenant"))))
	}))
	client := &http.Client{Transport: &http.Transport{Protocols: protocols}, Timeout: 30 * time.Second}
	return func(path, tenant string, body io.Reader) *http.Response {
		t.Helper()
		request, _ := http.NewRequest(http.MethodPost, front.String()+path, io.NopCloser(body))
		request.Header.Set("content-type", "application/grpc")
		request.Header.Set("test-tenant", tenant)
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		return response
	}
}

func status(r *http.Response) string {
	return r.Header.Get("grpc-status") + r.Trailer.Get("grpc-status")
}

func answerOK(w http.ResponseWriter, r *http.Request) {
	_, err := io.Copy(io.Discard, r.Body)
	if err != nil {
		return
	}
	w.Header().Set("Trailer", "Grpc-Status")
	w.Header().Set("content-type", "application/grpc")
	w.WriteHeader(http.StatusOK)
	w.Header().Set("Grpc-Status", "0")
}

func TestHardLimitRefusesOnlyWrites(t *testing.T) {
	captureLog(t)
	u, _ := newTestUsage(t, "*=1:2")
	var reached atomic.Int64
	call := limitedServer(t, u, func(w http.ResponseWriter, r *http.Request) { reached.Add(1); answerOK(w, r) })
	u.count("acme/a", hourUse{Outputs: 3e9})
	u.count(legacyTenant, hourUse{Outputs: 3e9})

	writes := []string{writePath, batchUpdatePath, updateResultPath, executePath}
	for _, path := range writes {
		response := call(path, "acme/a", strings.NewReader("hello"))
		message := response.Header.Get("grpc-message")
		if status(response) != "7" || response.StatusCode != 200 || !strings.Contains(message, "it wrote 3 GB in the last 24 hours, and its limit is 2 GB") {
			t.Errorf("%s: %q %q", path, status(response), message)
		}
	}
	if reached.Load() != 0 {
		t.Errorf("%d refused calls reached Buildfarm", reached.Load())
	}
	for _, path := range []string{
		readPath, waitExecutionPath, "/google.bytestream.ByteStream/QueryWriteStatus",
		"/build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs",
		"/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchReadBlobs",
		"/build.bazel.remote.execution.v2.ContentAddressableStorage/GetTree",
		"/build.bazel.remote.execution.v2.ActionCache/GetActionResult",
		"/build.bazel.remote.execution.v2.Capabilities/GetCapabilities",
	} {
		if got := status(call(path, "acme/a", strings.NewReader("hello"))); got != "0" {
			t.Errorf("%s: a read got status %q", path, got)
		}
	}
	for _, tenant := range []string{"acme/b", legacyTenant} {
		for _, path := range writes {
			if got := status(call(path, tenant, strings.NewReader("hello"))); got != "0" {
				t.Errorf("%s by %s: status %q", path, tenant, got)
			}
		}
	}
	// 5 bytes each for the two uploads, one call each for the others.
	if got, want := u.tenant("acme/b").window(u.hour()), (hourUse{u.hour(), 10, 0, 1, 1}); got != want {
		t.Errorf("acme/b: %+v, want %+v", got, want)
	}
	var metrics bytes.Buffer
	u.writeMetrics(&metrics)
	for _, want := range []string{
		"# TYPE grotz_tenant_refused_calls_total counter\n", `grotz_tenant_refused_calls_total{tenant="acme/a"} 4` + "\n",
		`grotz_tenant_output_bytes{tenant="acme/a"} 3000000000` + "\n", `grotz_tenant_uploaded_bytes{tenant="acme/b"} 10` + "\n",
		`grotz_tenant_hard_limit_bytes{tenant="acme/b"} 2000000000` + "\n", `grotz_tenant_executions{tenant="acme/b"} 1` + "\n",
	} {
		if !strings.Contains(metrics.String(), want) {
			t.Errorf("no %q in:\n%s", want, &metrics)
		}
	}
	if strings.Contains(metrics.String(), `limit_bytes{tenant="legacy"}`) {
		t.Error("legacy has a limit")
	}
}

// One upload that never ends is stopped at the limit, with the reason, and counts.
func TestUploadIsCutOffAtTheHardLimit(t *testing.T) {
	logged := captureLog(t)
	u, _ := newTestUsage(t, "*=0.005:0.01")
	var received atomic.Int64
	ended := make(chan error, 1)
	call := limitedServer(t, u, func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		received.Store(n)
		ended <- err
	})
	response := call(writePath, "acme/a", endless{})
	if status(response) != "7" || !strings.Contains(response.Header.Get("grpc-message"), "its limit is 10 MB") {
		t.Errorf("%q %q", status(response), response.Header.Get("grpc-message"))
	}
	if err := <-ended; err == nil || received.Load() > 10e6 {
		t.Errorf("Buildfarm got %d bytes and %v", received.Load(), err)
	}
	if got := u.tenant("acme/a").window(u.hour()).Uploaded; got <= 10e6 || got > 11e6 {
		t.Errorf("counted %d", got)
	}
	if got := strings.Count(logged.String(), "\n"); got != 2 {
		t.Errorf("want a line for each limit, got:\n%s", logged)
	}
}

type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

// What was sent before Buildfarm refused an upload counts.
func TestFailedUploadCounts(t *testing.T) {
	u, _ := newTestUsage(t, "*=1:2")
	call := limitedServer(t, u, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		refuse(w, r, "13", "a fault", http.StatusInternalServerError)
	})
	if got := status(call(writePath, "acme/a", bytes.NewReader(make([]byte, 300_000)))); got != "13" {
		t.Errorf("status %q", got)
	}
	if got := u.tenant("acme/a").window(u.hour()).Uploaded; got != 300_000 {
		t.Errorf("counted %d", got)
	}
}

func TestOutputsAreCountedBeforeTheCallerSeesThem(t *testing.T) {
	u, _ := newTestUsage(t, "*=1:2")
	cached := false
	call := limitedServer(t, u, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/grpc")
		frames := append(testGrpcFrame(field(1, []byte("operations/x"))), testGrpcFrame(testExecuteResponse(cached))...)
		for i := 0; i < len(frames); i += 50 {
			_, _ = w.Write(frames[i:min(i+50, len(frames))])
			w.(http.Flusher).Flush()
		}
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
	})
	const size = 3e8 + 500 + 40 + 2
	for i, path := range []string{executePath, waitExecutionPath} {
		if got := status(call(path, "acme/a", strings.NewReader("x"))); got != "0" {
			t.Fatalf("%s: status %q", path, got)
		}
		if got := u.tenant("acme/a").window(u.hour()).Outputs; got != int64(i+1)*size {
			t.Errorf("%s: counted %d", path, got)
		}
	}
	cached = true
	call(executePath, "acme/a", strings.NewReader("x"))
	if got := u.tenant("acme/a").window(u.hour()); got.Outputs != 2*size || got.Executes != 2 {
		t.Errorf("after a result from the cache: %+v", got)
	}
}

// Run with -race. No call waits for another, and no byte is lost.
func TestManyUploadsAtOnce(t *testing.T) {
	u, _ := newTestUsage(t, "*=1:2")
	call := limitedServer(t, u, answerOK)
	stop := make(chan struct{})
	var saver, calls sync.WaitGroup
	saver.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				u.save()
				u.writeMetrics(io.Discard)
			}
		}
	})
	for i := range 200 {
		calls.Go(func() {
			tenant := []string{"acme/a", "acme/b"}[i%2]
			if got := status(call(writePath, tenant, bytes.NewReader(make([]byte, 100_000)))); got != "0" {
				t.Errorf("status %q", got)
			}
		})
	}
	calls.Wait()
	close(stop)
	saver.Wait()
	for _, tenant := range []string{"acme/a", "acme/b"} {
		if got := u.tenant(tenant).window(u.hour()).Uploaded; got != 100*100_000 {
			t.Errorf("%s: counted %d", tenant, got)
		}
	}
}

func TestHistoryMarksATenantOverALimit(t *testing.T) {
	u, _ := newTestUsage(t, "*=1:2")
	rec := &recorder{records: make(chan record, 8), limits: u}
	limited := u.wrap(http.HandlerFunc(answerOK))
	mark := func(path string) (string, int) {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("x"))
		r.Header.Set("content-type", "application/grpc")
		rec.serve(limited, httptest.NewRecorder(), r.WithContext(withTenant(context.Background(), "acme/a")))
		call := <-rec.records
		return call.OverLimit, *call.Status
	}
	for _, step := range []struct {
		more   int64
		path   string
		mark   string
		status int
	}{{0, writePath, "", 0}, {15e8, writePath, "soft", 0}, {1e9, writePath, "hard", 7}, {0, readPath, "hard", 0}} {
		u.count("acme/a", hourUse{Outputs: step.more})
		if mark, status := mark(step.path); mark != step.mark || status != step.status {
			t.Errorf("%+v: %q, status %d", step, mark, status)
		}
	}
}

func TestWithoutLimitsNothingChanges(t *testing.T) {
	u, err := newUsage("", "/nowhere")
	if u != nil || err != nil {
		t.Fatal(u, err)
	}
	next := http.NewServeMux()
	if u.wrap(next) != http.Handler(next) || u.sideOf("acme/a") != underLimits {
		t.Error("calls don't go straight through")
	}
	u.save()
	u.run()
	u.writeMetrics(io.Discard)
}
