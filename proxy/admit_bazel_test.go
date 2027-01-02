package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeExecution is as much of the remote execution API as Bazel needs to build genrules. It runs nothing:
// each output is a file with its path in it.
type fakeExecution struct {
	mu       sync.Mutex
	blobs    map[string][]byte // by hash
	finished map[string]bool   // the actions that ran
	running  int
	most     int            // the most that ran at once
	refused  bool           // the first call was told that an input is missing
	calls    map[string]int // by method
	runs     int
}

func resultsDigest(blob []byte) []byte {
	sum := sha256.Sum256(blob)
	m := appendField(nil, 1, []byte(hex.EncodeToString(sum[:])))
	return binary.AppendUvarint(append(m, 2<<3), uint64(len(blob)))
}

func (f *fakeExecution) store(blob []byte) []byte {
	d := resultsDigest(blob)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blobs[string(lengthField(d, 1))] = blob
	return d
}

func (f *fakeExecution) load(digest []byte) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.blobs[string(lengthField(digest, 1))]
}

func allFields(message []byte, want uint64) (out [][]byte) {
	_ = eachField(message, func(field uint64, value []byte) error {
		if field == want {
			out = append(out, value)
		}
		return nil
	})
	return out
}

func anyMessage(name string, value []byte) []byte {
	return appendField(appendField(nil, 1, []byte("type.googleapis.com/"+name)), 2, value)
}

func (f *fakeExecution) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	f.mu.Lock()
	f.calls[method]++
	f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	var messages [][]byte
	for len(body) >= 5 {
		size := int(binary.BigEndian.Uint32(body[1:]))
		messages = append(messages, body[5:5+size])
		body = body[5+size:]
	}
	w.Header().Set("Content-Type", "application/grpc")
	refuseWith := func(status string) { w.Header().Set("Grpc-Status", status) }
	send := func(message []byte) {
		_, _ = w.Write(grpcFrame(message))
		_ = http.NewResponseController(w).Flush()
	}
	if len(messages) == 0 {
		refuseWith("3")
		return
	}
	request := messages[0]
	switch method {
	case "GetCapabilities":
		version := []byte{1 << 3, 2, 2 << 3, 0} // 2.0
		cache := appendField(nil, 1, []byte{1}) // SHA-256
		cache = appendField(cache, 2, []byte{1 << 3, 1})
		execution := []byte{1 << 3, 1, 2 << 3, 1}
		send(appendField(appendField(appendField(appendField(nil, 1, cache), 2, execution), 4, version), 5, version))
	case "GetActionResult":
		refuseWith("5")
		return
	case "FindMissingBlobs":
		var missing []byte
		for _, digest := range allFields(request, 2) {
			if size, _ := varintField(digest, 2); size > 0 && f.load(digest) == nil {
				missing = appendField(missing, 2, digest)
			}
		}
		send(missing)
	case "BatchUpdateBlobs":
		var answers []byte
		for _, one := range allFields(request, 2) {
			answers = appendField(answers, 1, appendField(nil, 1, f.store(bytes.Clone(lengthField(one, 2)))))
		}
		send(answers)
	case "Write":
		var blob []byte
		for _, m := range messages {
			blob = append(blob, lengthField(m, 10)...)
		}
		f.store(blob)
		send(binary.AppendUvarint([]byte{1 << 3}, uint64(len(blob))))
	case "Read":
		parts := strings.Split(string(lengthField(request, 1)), "/")
		f.mu.Lock()
		blob := f.blobs[parts[len(parts)-2]]
		f.mu.Unlock()
		send(appendField(nil, 10, blob))
	case "Execute":
		f.execute(w, r, lengthField(request, 6), send)
		return
	default:
		refuseWith("12")
		return
	}
	w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
}

func (f *fakeExecution) execute(w http.ResponseWriter, r *http.Request, digest []byte, send func([]byte)) {
	f.mu.Lock()
	first := !f.refused && f.runs > 0
	if first {
		f.refused = true
	}
	f.mu.Unlock()
	if first {
		// google.rpc.Status with a PreconditionFailure: all violations are of the type MISSING, so Bazel
		// uploads the inputs again and repeats the call.
		violation := appendField(appendField(nil, 1, []byte("MISSING")), 2, []byte("blobs/x/1"))
		status := appendField([]byte{1 << 3, 9}, 3, anyMessage("google.rpc.PreconditionFailure", appendField(nil, 1, violation)))
		w.Header().Set("Grpc-Status", "9")
		w.Header().Set("Grpc-Status-Details-Bin", base64.RawStdEncoding.EncodeToString(status))
		return
	}
	f.mu.Lock()
	f.running++
	f.most = max(f.most, f.running)
	f.mu.Unlock()
	name := appendField(nil, 1, []byte("shard/executions/"+string(lengthField(digest, 1))[:8]))
	send(name)
	select {
	case <-time.After(700 * time.Millisecond):
	case <-r.Context().Done():
	}
	command := f.load(lengthField(f.load(digest), 1))
	var result []byte
	for _, path := range append(allFields(command, 3), allFields(command, 7)...) {
		result = appendField(result, 2, appendField(appendField(nil, 1, path), 2, f.store(append([]byte("made "), path...))))
	}
	f.mu.Lock()
	f.running--
	f.runs++
	f.finished[string(digest)] = true
	f.mu.Unlock()
	done := append(name, 3<<3, 1)
	send(appendField(done, 5, anyMessage("build.bazel.remote.execution.v2.ExecuteResponse", appendField(nil, 1, result))))
	w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
}

// What a real Bazel makes of held calls. It needs bazelisk as `bazel` and the network, so it runs only with
// GROTZ_TEST_BAZEL=1. Buildfarm is a fake, with one slot for six actions. So most are held for a while
// (longer than --remote_timeout), then their Operation's name changes; one is refused with a status after its
// hold; and three are cut off while they are held.
func TestBazelWithHeldCalls(t *testing.T) {
	if os.Getenv("GROTZ_TEST_BAZEL") != "1" {
		t.Skip("GROTZ_TEST_BAZEL isn't 1")
	}
	version, err := os.ReadFile("../test/project/.bazelversion")
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeExecution{blobs: map[string][]byte{}, finished: map[string]bool{}, calls: map[string]int{}}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	buildfarm := httptest.NewUnstartedServer(fake)
	buildfarm.Config.Protocols = protocols
	buildfarm.Start()
	defer buildfarm.Close()
	target, err := url.Parse(buildfarm.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := testAdmission(t, "1")
	a.after = func(time.Duration) <-chan time.Time { return time.After(200 * time.Millisecond) }
	calls := a.handler(&httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(target) },
		Transport: a.transport(&http.Transport{Protocols: protocols, DisableCompression: true}),
	})
	var cut, notFound, executes, heldFrames atomic.Int64
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, executePathSuffix) {
			executes.Add(1)
			w = &cutWriter{ResponseWriter: w, held: &heldFrames, cut: &cut}
		}
		calls.ServeHTTP(w, r)
		if strings.HasSuffix(r.URL.Path, waitPathSuffix) && w.Header().Get("Grpc-Status") == "5" {
			notFound.Add(1)
		}
	}))
	front := httptest.NewUnstartedServer(nil)
	go func() { _ = server.Serve(front.Listener) }()
	defer server.Close()

	project := t.TempDir()
	var build strings.Builder
	for i := range 6 {
		fmt.Fprintf(&build, "genrule(name = \"g%d\", outs = [\"out%d\"], cmd = \"echo > $@\")\n", i, i)
	}
	for name, text := range map[string]string{
		"MODULE.bazel": "", "BUILD.bazel": build.String(), ".bazelversion": string(version),
	} {
		if err := os.WriteFile(filepath.Join(project, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	base := filepath.Join(project, "base")
	bazel := func(ctx context.Context, arguments ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "bazel", append([]string{"--nohome_rc", "--nosystem_rc", "--output_base=" + base}, arguments...)...)
		cmd.Dir = project
		return cmd.CombinedOutput()
	}
	defer func() {
		_, _ = bazel(context.Background(), "shutdown")
		_ = exec.Command("chmod", "-R", "u+w", base).Run() // or the directory can't be deleted
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := bazel(ctx, "build", "//:all", "--remote_executor=grpc://"+front.Listener.Addr().String(),
		"--spawn_strategy=remote", "--remote_local_fallback=false", "--remote_timeout=1", "--jobs=6",
		"--remote_download_all", "--lockfile_mode=off")
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		name := fmt.Sprintf("out%d", i)
		if text, err := os.ReadFile(filepath.Join(project, "bazel-bin", name)); err != nil || !strings.HasSuffix(string(text), name) {
			t.Errorf("%s: %q, %v", name, text, err)
		}
	}
	t.Logf("%d Execute calls, %d keepalives, %d cut while held, %d WaitExecution with a held name, %d runs, calls to Buildfarm %v",
		executes.Load(), heldFrames.Load(), cut.Load(), notFound.Load(), fake.runs, fake.calls)
	if fake.most != 1 || fake.runs != 6 || !fake.refused {
		t.Errorf("%d ran at once, %d runs, refused %v; want 1, 6, true", fake.most, fake.runs, fake.refused)
	}
	if cut.Load() != 3 || notFound.Load() < 3 || fake.calls["WaitExecution"] != 0 {
		t.Errorf("%d cut, %d answered with NOT_FOUND, and %d reached Buildfarm", cut.Load(), notFound.Load(), fake.calls["WaitExecution"])
	}
}

// cutWriter cuts the first three held calls off after their second keepalive.
type cutWriter struct {
	http.ResponseWriter
	held, cut *atomic.Int64
	mine      int
}

func (w *cutWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *cutWriter) Write(p []byte) (int, error) {
	if len(p) > 5 && strings.HasPrefix(string(lengthField(p[5:], 1)), heldName) {
		w.held.Add(1)
		if w.mine++; w.mine == 2 && w.cut.Load() < 3 && w.cut.Add(1) <= 3 {
			panic(http.ErrAbortHandler)
		}
	}
	return w.ResponseWriter.Write(p)
}
