package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// handed is a machine as the handover sees it: a front as in serve, a Buildfarm that answers with what the test says,
// and the real store and delegate with a bucket of the test's own.
type handed struct {
	*handover
	dir    string
	store  *store
	bucket *bucketServer
	files  *savedFiles
	stuck  atomic.Bool // the bucket takes no files
	// buildfarm answers a call. What it returns is the message, and the gRPC status.
	buildfarm func(w http.ResponseWriter, r *http.Request) ([]byte, string)
	front     string
}

func newHanded(t *testing.T) *handed {
	t.Helper()
	m := &handed{dir: t.TempDir()}
	server, bucket := newBucketServer(t)
	m.bucket = server
	server.hook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && m.stuck.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return false
		}
		return true
	})
	m.store = patient(newTestStore(t, bucket))
	m.store.start()
	g := newDelegate("/no/such/socket")
	// As in store.go and delegate.go, once they have the line for it.
	inner := httpTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !m.store.serveSaved(w, r) {
			m.store.ServeHTTP(w, r)
		}
	})
	g.store.Transport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", inner)
	}
	m.files = newSavedFiles(httpTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !g.passSaved(w, r) {
			g.ServeHTTP(w, r)
		}
	}))
	m.restart()

	backend := httpTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		message, status := m.buildfarm(w, r)
		if message != nil {
			_, _ = w.Write(grpcFrame(message))
		}
		w.Header().Set("Grpc-Status", status)
	})
	proxied := newBuildfarmProxy(backend, newTransport())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	front := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !m.enter() {
			turnAway(w, r)
			return
		}
		defer m.leave()
		m.handover.handler(proxied).ServeHTTP(w, r)
	}))
	go func() { _ = front.Serve(listener) }()
	t.Cleanup(func() { _ = front.Close() })
	m.front = listener.Addr().String()
	return m
}

func httpTestServer(t *testing.T, h http.HandlerFunc) string { return serveHTTP2(t, h) }

// restart is a new process on the same volume.
func (m *handed) restart() {
	m.handover = newHandover(m.dir, "image", m.files)
	m.poll = 10 * time.Millisecond
	m.result, m.lookup = time.Minute, time.Minute
}

type reply struct {
	message []byte
	status  string
	err     error
}

// call makes a call like Bazel's, on its own connection unless there is a transport.
func (m *handed) call(transport *http.Transport, path string) reply {
	if transport == nil {
		transport = newTransport()
		defer transport.CloseIdleConnections()
	}
	r, _ := http.NewRequest(http.MethodPost, "http://"+m.front+path, bytes.NewReader(grpcFrame(nil)))
	r.Header.Set("Content-Type", "application/grpc")
	r.Header.Set("Te", "trailers")
	r.Header.Set("Grpc-Accept-Encoding", "gzip")
	response, err := transport.RoundTrip(r)
	if err != nil {
		return reply{err: err}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	a := reply{status: response.Header.Get("Grpc-Status"), err: err}
	if a.status == "" {
		a.status = response.Trailer.Get("Grpc-Status")
	}
	if len(body) > 0 {
		a.message, a.err = oneMessage(body)
	}
	return a
}

func (m *handed) start(path string) <-chan reply {
	done := make(chan reply, 1)
	go func() { done <- m.call(nil, path) }()
	return done
}

// output stores a file in the worker's cache, as an action does just before its result.
func (m *handed) output(t *testing.T, data []byte) digest {
	t.Helper()
	d := digest{sha256.Sum256(data), int64(len(data))}
	putFile(t, m.store, data, hex.EncodeToString(d.hash[:]))
	return d
}

func executed(result []byte) []byte { return field(5, field(2, field(1, result))) }

func stillWaits(t *testing.T, done <-chan reply) {
	t.Helper()
	select {
	case a := <-done:
		t.Fatalf("the result was given out before its files were in the bucket: %+v", a)
	case <-time.After(300 * time.Millisecond):
	}
}

func (m *handed) change(t *testing.T, mode string, limit time.Duration) {
	t.Helper()
	if err := m.set(context.Background(), mode, limit); err != nil {
		t.Fatal(err)
	}
}

func TestAHeldResultWaitsForItsFiles(t *testing.T) {
	m := newHanded(t)
	m.change(t, modeHold, 0)
	for _, path := range []string{executeMethod, reapi + "Execution/WaitExecution", reapi + "ActionCache/GetActionResult"} {
		m.stuck.Store(true)
		plain, _ := blob(1000)
		inTree, _ := blob(2000)
		said, _ := blob(50)
		var all []digest
		m.buildfarm = func(_ http.ResponseWriter, r *http.Request) ([]byte, string) {
			if r.Header.Get("Grpc-Accept-Encoding") != "" {
				t.Error("Buildfarm may compress an answer that must be read")
			}
			files := m.output(t, inTree)
			tree := m.output(t, field(2, field(1, field(2, digestMessage(files)))))
			out, text := m.output(t, plain), m.output(t, said)
			all = []digest{files, tree, out, text}
			result := join(field(2, field(2, digestMessage(out))), field(3, field(3, digestMessage(tree))), field(6, digestMessage(text)))
			if strings.HasSuffix(r.URL.Path, getResultPath) {
				return result, "0"
			}
			return executed(result), "0"
		}
		done := m.start(path)
		stillWaits(t, done)
		m.stuck.Store(false)
		if a := <-done; a.err != nil || a.status != "0" || a.message == nil {
			t.Fatalf("%s: %+v", path, a)
		}
		for i, d := range all {
			if m.bucket.get(d.key()) == nil {
				t.Errorf("%s: file %d isn't in the bucket", path, i)
			}
		}
	}
}

// An action that failed isn't kept in the bucket, but what it printed is, and its caller waits only for that.
func TestAHeldFailureWaitsForItsOutputOnly(t *testing.T) {
	m := newHanded(t)
	m.change(t, modeHold, 0)
	data, _ := blob(50)
	var out digest
	m.buildfarm = func(http.ResponseWriter, *http.Request) ([]byte, string) {
		out = m.output(t, data)
		return executed(join(protoNumber(4, 1), field(8, digestMessage(out)))), "0"
	}
	start := time.Now()
	if a := m.call(nil, executeMethod); a.err != nil || a.status != "0" || a.message == nil {
		t.Fatalf("%+v", a)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("it took %s", took)
	}
	if m.bucket.get(out.key()) == nil {
		t.Error("its output isn't in the bucket")
	}
	soon(t, "the machine is saved", func() bool { return m.status().Saved })
}

func TestAFreeMachineDoesNotWait(t *testing.T) {
	m := newHanded(t)
	m.stuck.Store(true)
	data, _ := blob(1000)
	m.buildfarm = func(http.ResponseWriter, *http.Request) ([]byte, string) {
		return executed(field(2, field(2, digestMessage(m.output(t, data))))), "0"
	}
	if a := m.call(nil, executeMethod); a.err != nil || a.status != "0" {
		t.Fatalf("%+v", a)
	}
	if m.status().Saved {
		t.Error("a free machine promises nothing")
	}
	// What it gave out counts from the moment it holds.
	m.change(t, modeHold, 0)
	time.Sleep(200 * time.Millisecond)
	if s := m.status(); s.Saved {
		t.Fatalf("saved, but the bucket has nothing: %+v", s)
	}
	m.stuck.Store(false)
	soon(t, "the files are saved", func() bool { return m.status().Saved })
	if m.bucket.get(m.output(t, data).key()) == nil {
		t.Error("saved without the file")
	}
}

func TestAHeldResultHasALimit(t *testing.T) {
	m := newHanded(t)
	m.result, m.lookup = 100*time.Millisecond, 100*time.Millisecond
	m.change(t, modeHold, 0)
	soon(t, "an empty cache is saved", func() bool { return m.status().Saved })
	m.stuck.Store(true)
	data, _ := blob(1000)
	m.buildfarm = func(_ http.ResponseWriter, r *http.Request) ([]byte, string) {
		result := field(2, field(2, digestMessage(m.output(t, data))))
		if strings.HasSuffix(r.URL.Path, getResultPath) {
			return result, "0"
		}
		return executed(result), "0"
	}
	if a := m.call(nil, reapi+"ActionCache/GetActionResult"); a.status != "5" || a.message != nil {
		t.Errorf("a lookup is a miss then: %+v", a)
	}
	if !m.status().Saved {
		t.Error("nothing was given out, so all of it is saved")
	}
	// The action has run: its build must go on. But the machine isn't saved any more.
	if a := m.call(nil, executeMethod); a.status != "0" || a.message == nil {
		t.Errorf("%+v", a)
	}
	if m.status().Saved {
		t.Error("saved, with a result out whose file isn't")
	}
	m.stuck.Store(false)
	soon(t, "the file is saved after all", func() bool { return m.status().Saved })
}

func TestTheModeOutlivesAStart(t *testing.T) {
	m := newHanded(t)
	m.stuck.Store(true)
	data, _ := blob(1000)
	m.output(t, data)
	boot := m.status().Boot
	m.change(t, modeHold, 0)
	m.restart()
	if s := m.status(); s.Mode != modeHold || s.Boot == boot || s.Saved {
		t.Fatalf("after a start: %+v", s)
	}
	m.stuck.Store(false)
	soon(t, "saved", func() bool { return m.status().Saved })
	// A machine that drained and is started again is wanted again. It takes calls, and still holds.
	m.change(t, modeDrain, time.Minute)
	m.restart()
	if s := m.status(); s.Mode != modeHold || !m.enter() {
		t.Fatalf("after a drain and a start: %+v", s)
	}
	m.change(t, modeFree, 0)
	m.restart()
	if s := m.status(); s.Mode != modeFree {
		t.Fatalf("after free and a start: %+v", s)
	}
}

func TestReadMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), modeFileName)
	if readMode(path, false) != modeFree || readMode(path, true) != modeHold {
		t.Error("a new volume: as the machine was made")
	}
	for text, want := range map[string]string{"free\n": modeFree, "hold\n": modeHold, "": modeHold, "drain": modeHold, "fre": modeHold} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := readMode(path, true); got != want {
			t.Errorf("%q: %s", text, got)
		}
		if got := readMode(path, false); got != want {
			t.Errorf("%q: %s", text, got)
		}
	}
	if readMode(t.TempDir(), false) != modeHold {
		t.Error("a file that can't be read must hold")
	}
}

func TestHoldNeedsTheBucket(t *testing.T) {
	m := newHandover(t.TempDir(), "image", nil)
	if err := m.set(context.Background(), modeHold, 0); err == nil {
		t.Error("held without a bucket")
	}
	// A store that doesn't know the question, as one of an older image.
	old := newHandover(t.TempDir(), "image", newSavedFiles(serveHTTP2(t, http.NotFoundHandler())))
	if err := old.set(context.Background(), modeDrain, time.Minute); err == nil {
		t.Error("drained with a store that can't say what is saved")
	}
	if m.status().Mode != modeFree || old.status().Mode != modeFree {
		t.Error("the mode changed all the same")
	}
}

func TestDrainEndsOpenCallsFirst(t *testing.T) {
	m := newHanded(t)
	arrived, finish := make(chan bool), make(chan bool)
	m.buildfarm = func(_ http.ResponseWriter, r *http.Request) ([]byte, string) {
		if r.URL.Path == executeMethod {
			arrived <- true
			<-finish
		}
		return executed(nil), "0"
	}
	busy := newTransport()
	defer busy.CloseIdleConnections()
	done := make(chan reply, 1)
	go func() { done <- m.call(busy, executeMethod) }()
	<-arrived
	m.change(t, modeDrain, time.Hour)
	if a := m.call(busy, executeMethod); a.status != "14" {
		t.Fatalf("a new call is refused so that Bazel makes it again: %+v", a)
	}
	soon(t, "the files are saved", func() bool { return m.status().Saved })
	if m.over() {
		t.Fatal("over, with a call still open")
	}
	finish <- true
	if a := <-done; a.err != nil || a.status != "0" {
		t.Fatalf("the open call didn't end well: %+v", a)
	}
	soon(t, "the drain is over", m.over)
	if err := m.set(context.Background(), modeFree, 0); err == nil {
		t.Error("a machine that stops took calls again")
	}
}

func TestADrainIsUndone(t *testing.T) {
	m := newHanded(t)
	m.buildfarm = func(http.ResponseWriter, *http.Request) ([]byte, string) { return executed(nil), "0" }
	m.change(t, modeDrain, time.Hour)
	if a := m.call(nil, executeMethod); a.status != "14" {
		t.Fatalf("%+v", a)
	}
	m.change(t, modeHold, 0)
	if a := m.call(nil, executeMethod); a.status != "0" {
		t.Fatalf("it doesn't take calls again: %+v", a)
	}
	if m.over() {
		t.Error("it stops all the same")
	}
}

func TestADrainHasALimit(t *testing.T) {
	m := newHanded(t)
	now := time.Now()
	m.now = func() time.Time { return now }
	m.stuck.Store(true)
	data, _ := blob(1000)
	m.output(t, data)
	m.enter() // a call that never ends
	m.change(t, modeDrain, time.Minute)
	now = now.Add(30 * time.Second)
	m.change(t, modeDrain, time.Minute) // asked again: the time goes on
	if m.over() {
		t.Error("over before its time")
	}
	now = now.Add(31 * time.Second)
	if m.over() {
		t.Error("over, with files that aren't in the bucket")
	}
	now = now.Add(flushPatience)
	if !m.over() {
		t.Error("the drain has no end")
	}
}

func TestMachineCommand(t *testing.T) {
	m := newHanded(t)
	// Not the test's directory, whose name can be too long for a socket.
	dir, err := os.MkdirTemp("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, controlSocket)
	ask := func(args ...string) machineStatus {
		t.Helper()
		var out bytes.Buffer
		var status machineStatus
		if err := machine(socket, args, &out); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(out.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	if s := ask("status"); !s.Starting {
		t.Errorf("before it is there: %+v", s)
	}
	for range 2 { // the second finds the socket of the first
		if err := m.listen(socket); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(socket); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("anyone can ask: %v %v", info, err)
	}
	if s := ask("status"); s.Starting || s.Mode != modeFree || s.Image != "image" || s.Boot == "" {
		t.Errorf("%+v", s)
	}
	if s := ask("hold"); s.Mode != modeHold || s.Error != "" {
		t.Errorf("%+v", s)
	}
	for _, wrong := range [][]string{{"drain"}, {"drain", "0"}, {"drain", "x"}, {"drain", "999999"}, {"other"}} {
		if s := ask(wrong...); s.Error == "" || s.Mode != modeHold {
			t.Errorf("%q: %+v", wrong, s)
		}
	}
	if s := ask("drain", "60"); s.Mode != modeDrain || s.Error != "" {
		t.Errorf("%+v", s)
	}
	if s := ask("free"); s.Mode != modeFree || s.Error != "" {
		t.Errorf("%+v", s)
	}
	m.test = func(context.Context) error { return errMalformed }
	ask("test")
	soon(t, "the self-test's answer", func() bool { return ask("status").Test == "fail" })
	if s := ask("status"); s.TestError == "" {
		t.Errorf("%+v", s)
	}
}

func TestSelfTest(t *testing.T) {
	for name, wrong := range map[string]string{"passes": "", "wrong output": "output", "fails": "exit", "refused": "status", "not in the bucket": "stuck"} {
		t.Run(name, func(t *testing.T) {
			m := newHanded(t)
			m.stuck.Store(wrong == "stuck")
			blobs := map[string][]byte{}
			m.buildfarm = func(_ http.ResponseWriter, r *http.Request) ([]byte, string) {
				body, _ := io.ReadAll(r.Body)
				message, _ := oneMessage(body)
				if r.URL.Path == updateBlobsMethod {
					_ = eachField(message, func(_ uint64, request []byte) error {
						blobs[string(lengthField(lengthField(request, 1), 1))] = lengthField(request, 2)
						return nil
					})
					return field(1, field(2, nil)), "0"
				}
				if skip, _ := varintField(message, 3); skip != 1 {
					t.Error("a result from the cache would prove nothing")
				}
				command := blobs[string(lengthField(lengthField(blobs[string(lengthField(lengthField(message, 6), 1))], 1), 1))]
				text := lengthField(command, 1) // the last argument
				switch wrong {
				case "output":
					text = []byte("another")
				case "exit":
					return executed(testVarintField(4, 1)), "0"
				case "status":
					return nil, "14"
				}
				return executed(field(2, join(field(1, []byte("out")), field(2, digestMessage(m.output(t, text)))))), "0"
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			if wrong == "stuck" {
				ctx, cancel = context.WithTimeout(context.Background(), time.Second)
			}
			defer cancel()
			err := selfTest(ctx, newTransport(), "http://"+m.front, m.files.base, m.files)
			if (err == nil) != (wrong == "") {
				t.Errorf("%v", err)
			}
		})
	}
}
