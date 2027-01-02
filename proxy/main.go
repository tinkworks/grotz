// Command proxy stands between the internet and Buildfarm, which has no way to check who is
// connecting. Every call needs a key in the x-grotz-key header: the shared one, or with x-grotz-tenant the
// tenant's own (tenant.go).
//
//	proxy listen COMMAND...   open the public port, then run COMMAND cut off from the network
//	proxy serve               check keys and forward calls; exits with 0 when nobody is building
//	proxy history             send records of calls from standard input to DATABASE_URL (history.go)
//	proxy results             store the pages of builds that standard input describes (results.go)
//	proxy wake                wake the executors named on standard input (scale.go)
//	proxy store               copy the worker's cache to a bucket and read it back (store.go)
//	proxy delegate            give Buildfarm what proxy store has (delegate.go)
//	proxy awake               on an executor: answer wake requests, exit 0 when idle (scale.go)
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tinkworks/grotz/netns"
)

const (
	keyHeader = "x-grotz-key"
	// A machine that woke up and got no call with the key was woken by a scanner: sleep again soon.
	wakeGrace = 2 * time.Minute
	// Prometheus ports inside the network namespace (buildfarm.yml and start.sh).
	serverMetrics = "127.0.0.1:9091"
	workerMetrics = "127.0.0.1:9090"
	// Buildfarm's server, in there too.
	buildfarmServer = "127.0.0.1:8980"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("proxy: ")
	var err error
	switch {
	case len(os.Args) > 2 && os.Args[1] == "listen":
		err = listen(os.Args[2:])
	case len(os.Args) == 2 && os.Args[1] == "serve":
		err = serve()
	case len(os.Args) == 2 && os.Args[1] == "history":
		err = history()
	case len(os.Args) == 2 && os.Args[1] == "results":
		err = results()
	case len(os.Args) == 2 && os.Args[1] == "wake":
		err = wake()
	case len(os.Args) == 2 && os.Args[1] == "awake":
		err = awake()
	case len(os.Args) == 2 && os.Args[1] == "store":
		err = storeMain()
	case len(os.Args) == 2 && os.Args[1] == "delegate":
		err = delegateMain()
	case (len(os.Args) == 3 || len(os.Args) == 4) && os.Args[1] == "machine":
		err = machine(filepath.Join(recordsDir, controlSocket), os.Args[2:], os.Stdout)
	case len(os.Args) == 4 && os.Args[1] == "forward":
		err = forward(os.Args[2], os.Args[3])
	default:
		err = errors.New("usage: proxy listen COMMAND... | proxy serve | proxy history | proxy results | proxy wake | proxy awake | proxy store | proxy delegate | proxy machine status|test|hold|free|drain [SECONDS] | proxy forward LISTEN TARGET")
	}
	if err != nil {
		log.Fatal(err)
	}
}

// readKey fails rather than let anything run open.
func readKey() ([32]byte, error) {
	key := os.Getenv("GROTZ_KEY")
	if len(key) < 32 || strings.TrimSpace(key) != key {
		return [32]byte{}, errors.New("GROTZ_KEY must be set, to at least 32 characters with no spaces around them")
	}
	return sha256.Sum256([]byte(key)), nil
}

// listen opens the port, then moves into a new network namespace that has only a loopback device
// and runs the command there. So nothing else can be reached from outside the machine, whatever
// address it listens on (Buildfarm's worker has no setting for that). The open port keeps working,
// because a socket belongs to the namespace it was made in. Callers queue on it until `serve`
// takes over, so the first call after a wake-up waits instead of failing.
func listen(command []string) error {
	if _, err := readTenants(); err != nil {
		return err
	}
	if _, err := parseLimits(os.Getenv(limitsEnv)); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", ":8080")
	if err != nil {
		return err
	}
	file, err := listener.(*net.TCPListener).File()
	if err != nil {
		return err
	}
	// The children start before the port loses close-on-exec below, so that none of them gets it. None gets
	// GROTZ_ROOT or GROTZ_REVOKED either: each has an environment of its own. The store and the results come
	// first, because they take their settings out of what the others see.
	environment := startStore(os.Environ())
	var pipes []*os.File
	environment = startResults(environment, &pipes)
	if os.Getenv("DATABASE_URL") != "" {
		environment = startHistory(environment, &pipes)
	}
	if names := os.Getenv(executorsEnv); len(executorNames(names)) > 0 {
		environment = startWake(environment, names, &pipes)
	}
	// Only now that the children run, so that none holds another's pipe.
	for _, pipe := range pipes {
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, pipe.Fd(), syscall.F_SETFD, 0); errno != 0 {
			return os.NewSyscallError("fcntl", errno)
		}
	}
	fd := file.Fd()
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFD, 0); errno != 0 {
		return os.NewSyscallError("fcntl", errno) // it must survive the exec below
	}
	// The private listeners, if any, are made here too: the machine's private address is only
	// visible before the namespace change (private.go).
	var private []privateListener
	if ports := os.Getenv("PRIVATE_PORTS"); ports != "" {
		var err error
		if private, err = openPrivate(strings.Split(ports, ",")); err != nil {
			return err
		}
	}
	// Only this thread changes namespace, and it is the one that becomes the command.
	runtime.LockOSThread()
	if err := syscall.Unshare(syscall.CLONE_NEWNET); err != nil {
		return os.NewSyscallError("unshare", err)
	}
	if err := netns.LoopbackUp(); err != nil {
		return err
	}
	environment = append(openDelegate(environment), "LISTENER_FD="+strconv.Itoa(int(fd)))
	if len(private) > 0 {
		var fds []string
		for _, listener := range private {
			fds = append(fds, listener.port+"="+strconv.Itoa(int(listener.file.Fd())))
		}
		environment = append(environment,
			privateFdsEnv+"="+strings.Join(fds, ","),
			privateAllowEnv+"="+os.Getenv(privateAllowEnv))
	}
	return os.NewSyscallError("exec", syscall.Exec(command[0], command, environment))
}

// startHistory starts `proxy history` here, where Neon can be reached, as its own user and with nothing of
// this environment but the database's address. It returns the command's environment: without that
// address, and with the pipe's other end as HISTORY_FD and the child as HISTORY_PID, which it adds to pipes. If it can't
// start, there is no history, and builds go on.
func startHistory(environment []string, pipes *[]*os.File) []string {
	var kept, child []string
	for _, v := range environment {
		name, _, _ := strings.Cut(v, "=")
		switch name {
		case "DATABASE_URL":
			child = append(child, v)
			continue
		case "PATH", "SSL_CERT_FILE", "SSL_CERT_DIR":
			child = append(child, v)
		}
		kept = append(kept, v)
	}
	self, err := os.Executable()
	if err != nil {
		log.Printf("history: %v", err)
		return kept
	}
	read, write, err := os.Pipe()
	if err != nil {
		log.Printf("history: %v", err)
		return kept
	}
	defer read.Close()
	cmd := exec.Command(self, "history")
	cmd.Env = child
	cmd.Stdin = read
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 2005, Gid: 2005, Groups: []uint32{}}}
	if err := cmd.Start(); err != nil {
		log.Printf("history: %v", err)
		write.Close()
		return kept
	}
	// Still close-on-exec, so that a child started after this one doesn't hold it: listen clears
	// that last (inherit).
	*pipes = append(*pipes, write)
	return append(kept, "HISTORY_FD="+strconv.Itoa(int(write.Fd())), "HISTORY_PID="+strconv.Itoa(cmd.Process.Pid))
}

func serve() error {
	who, err := readTenants()
	if err != nil {
		return err
	}
	minutes, err := strconv.Atoi(os.Getenv("IDLE_MINUTES"))
	if err != nil || minutes < 0 {
		return errors.New("IDLE_MINUTES must be a number (0: never sleep)")
	}
	idle := time.Duration(minutes) * time.Minute
	fd, err := strconv.Atoi(os.Getenv("LISTENER_FD"))
	if err != nil {
		return errors.New("LISTENER_FD is missing: start this through `proxy listen`")
	}
	listener, err := net.FileListener(os.NewFile(uintptr(fd), "listener"))
	if err != nil {
		return err
	}
	limits, err := newUsage(os.Getenv(limitsEnv), filepath.Join(recordsDir, usageFileName))
	if err != nil {
		return err
	}
	defer limits.save()
	go limits.run()
	// Without HISTORY_FD (no DATABASE_URL), calls go straight through, unrecorded.
	var rec *recorder
	if v := os.Getenv("HISTORY_FD"); v != "" {
		if hfd, err := strconv.Atoi(v); err == nil {
			rec = newRecorder(os.NewFile(uintptr(hfd), "history"))
			rec.limits = limits
			defer rec.close()
		}
	}
	// Without RESULTS_FD (not all of RESULTS_* are set), Bazel's events go to Buildfarm like any call.
	pages := newResults(os.Getenv(resultsFdEnv))
	if pages != nil {
		defer pages.close()
	}
	if rec != nil || pages != nil || limits != nil {
		// start.sh ends this with TERM before the history and the results: write out what is waiting first.
		terminated := make(chan os.Signal, 1)
		signal.Notify(terminated, syscall.SIGTERM)
		go func() {
			<-terminated
			limits.save()
			if pages != nil {
				pages.close()
			}
			if rec != nil {
				rec.close()
			}
			os.Exit(0)
		}()
	}

	// Executors to wake when actions queue (scale.go), with each repository's gaps between builds
	// (idle.go).
	seen := newBuilds()
	// With GROTZ_FAIR=1, the calls wait here for their tenant's turn (admit.go).
	fair, err := newAdmission(os.Getenv(fairEnv), os.Getenv(fairSlotsEnv), &seen.held)
	if err != nil {
		return err
	}
	if v := os.Getenv(wakeFdEnv); v != "" {
		if wfd, err := strconv.Atoi(v); err == nil {
			go scale(context.Background(), len(executorNames(os.Getenv(executorsEnv))), seen, fair, os.NewFile(uintptr(wfd), "wake"))
		}
	}

	// The private link's listeners, made before the namespace change (private.go).
	networks := parseAllow(os.Getenv(privateAllowEnv))
	image := ""
	if os.Getenv(privateFdsEnv) != "" {
		if image, err = imageID(imageFile); err != nil {
			return err
		}
	}
	for _, spec := range strings.Split(os.Getenv(privateFdsEnv), ",") {
		if spec == "" {
			continue
		}
		port, fd, ok := strings.Cut(spec, "=")
		number, err := strconv.Atoi(fd)
		if !ok || err != nil {
			return errors.New("PRIVATE_FDS is malformed")
		}
		listener, err := net.FileListener(os.NewFile(uintptr(number), "private-"+port))
		if err != nil {
			return err
		}
		go servePrivate(listener, port, linkID(image), networks)
	}

	transport := newTransport()
	change := startHandover(transport)
	// What a tenant may not do is refused before it waits for a slot.
	forward := fair.handler(change.handler(newBuildfarmProxy(buildfarmServer, fair.transport(transport))))
	// Inside the namespaces, so that it only sees what a tenant may do.
	keeper := newResultKeeper(forward, transport, buildfarmServer)
	if keeper != nil {
		forward = keeper
	}
	if who.root != nil {
		forward = &namespaces{next: forward, transport: transport, buildfarm: "http://" + buildfarmServer}
	}

	watch := newWatcher(recordsDir, dumpsDir)
	go watch.run(context.Background())

	var active, lastUsed atomic.Int64
	lastUsed.Store(time.Now().Add(min(wakeGrace, idle) - idle).UnixNano())
	// Inside the history, so that it has the refused calls too.
	limited := limits.wrap(forward)
	next := limited
	if rec != nil {
		next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { rec.serve(limited, w, r) })
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return // 200 and nothing else
		}
		if r = who.admit(w, r); r == nil {
			return
		}
		if !change.enter() {
			turnAway(w, r)
			return
		}
		defer change.leave()
		active.Add(1)
		defer func() {
			lastUsed.Store(time.Now().UnixNano())
			active.Add(-1)
		}()
		if strings.HasSuffix(r.URL.Path, executePathSuffix) {
			builder, id := buildOf(r)
			seen.start(builder, id, time.Now())
			defer func() { seen.end(builder, id, time.Now()) }()
		}
		if pages != nil && isBes(r.URL.Path) {
			// Not watched: a stream is silent while Bazel has nothing to say, and lasts as long as the build.
			if rec != nil {
				rec.serve(pages, w, r)
			} else {
				pages.ServeHTTP(w, r)
			}
			return
		}
		switch r.URL.Path {
		case "/metrics":
			forwardMetrics(w, r, serverMetrics)
			return
		case "/metrics/worker":
			forwardMetrics(w, r, workerMetrics)
			return
		case "/metrics/store":
			forwardMetrics(w, r, delegateAddress)
			return
		case "/metrics/proxy":
			watch.serveMetrics(w, r)
			fair.serveMetrics(w, r)
			if r.Method == http.MethodGet {
				limits.writeMetrics(w)
				keeper.writeMetrics(w)
			}
			return
		case "/records":
			watch.serveRecords(w, r)
			return
		case "/records/threads":
			watch.serveThreads(w, r)
			return
		}
		watch.serve(next, w, r)
	}

	server := newServer(http.HandlerFunc(handler))
	server.RegisterOnShutdown(fair.close)

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for range time.Tick(time.Second) {
			if change.over() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = server.Shutdown(ctx)
				return
			}
			if fair.busy() {
				lastUsed.Store(time.Now().UnixNano()) // a cancelled build's actions still run
			}
			quiet := min(time.Since(time.Unix(0, lastUsed.Load())), time.Since(change.askedAt()))
			if idle > 0 && active.Load() == 0 && quiet > idle {
				log.Print("no calls, going to sleep")
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = server.Shutdown(ctx) // the process ends either way
				return
			}
		}
	}()
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped
	return nil
}

// newTransport makes calls to Buildfarm: HTTP/2 without TLS.
func newTransport() *http.Transport {
	cleartextHTTP2 := new(http.Protocols)
	cleartextHTTP2.SetUnencryptedHTTP2(true)
	return &http.Transport{Protocols: cleartextHTTP2, DisableCompression: true}
}

// newBuildfarmProxy forwards calls to Buildfarm, without the key and the tenant.
func newBuildfarmProxy(address string, transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: address})
			r.Out.Header.Del(keyHeader)
			r.Out.Header.Del(tenantHeader)
		},
		Transport: transport,
		// No FlushInterval. Streams are flushed at once without it, and with it an error's headers
		// are sometimes flushed before its end, which Bazel reports as "unexpected EOS".
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, errOverLimit) {
				return // usage.go cut the upload off, and answers
			}
			if r.Context().Err() == nil {
				log.Printf("buildfarm: %v", err)
			}
			refuse(w, r, "14", "buildfarm did not answer", http.StatusBadGateway)
		},
	}
}

// forwardMetrics returns the Prometheus text from a loopback metrics server in the namespace. The key
// is checked before this is called. A scrape that finds the key can also wake the machine.
func forwardMetrics(w http.ResponseWriter, r *http.Request, addr string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/metrics", nil)
	if err != nil {
		http.Error(w, "metrics not available", http.StatusBadGateway)
		return
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		log.Printf("metrics %s: %v", addr, err)
		http.Error(w, "metrics not available", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if contentType := response.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(response.Body, 8<<20))
}

// keyOK checks the key and nothing else: no other header, x-grotz-client included, has a say.
func keyOK(want [32]byte, r *http.Request) bool {
	// Hashing first makes both sides the same length, so the time taken says nothing.
	got := sha256.Sum256([]byte(r.Header.Get(keyHeader)))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

// refuse answers a gRPC call with a gRPC status, so that clients show the message.
func refuse(w http.ResponseWriter, r *http.Request, code, message string, httpStatus int) {
	if !strings.HasPrefix(r.Header.Get("content-type"), "application/grpc") {
		w.WriteHeader(httpStatus)
		return
	}
	w.Header().Set("content-type", "application/grpc")
	w.Header().Set("grpc-status", code)
	w.Header().Set("grpc-message", message)
}
