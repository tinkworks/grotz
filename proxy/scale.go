package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Executors that wake on demand (#29 workstream 4, #45). On the main machine, `proxy serve` reads
// Buildfarm's queue every few seconds and decides which executors should be awake. It can't reach
// them from its network namespace, so it writes their numbers to a pipe, and `proxy wake`, started
// by `proxy listen` outside the namespace, sends each a key-checked request on its private flycast
// address. Fly's proxy starts a stopped machine when a request arrives, so no Fly API token is on a
// machine that runs actions. On an executor, `proxy awake` answers those requests and ends when the
// worker has had nothing to do for a while, which stops the machine.
const (
	executorsEnv = "EXECUTORS" // comma-separated flycast names of the executor apps, in waking order
	wakeFdEnv    = "WAKE_FD"
	wakePidEnv   = "WAKE_PID"
	wakePort     = "8080"
	wakePath     = "/wake"
	imageHeader  = "x-grotz-image" // the main machine's linkID (private.go), in a wake request
	imageFile    = "/etc/image-id"
	// The scaler's pace: wake the first executor once actions have queued this long, one more for
	// each further step, and ask again an executor that should be awake this often.
	wakeAfter = 10 * time.Second
	wakeStep  = 30 * time.Second
	wakeAgain = time.Minute
	// An executor is asked to stay this often while a build it was woken for runs: well within
	// idleMin, so that a late request doesn't let it stop.
	leaseAgain = 30 * time.Second
	// An executor that refuses is asked again this often, for longer than an orderly stop takes: its worker
	// has 100 s (start-executor.sh), and Fly kills the machine after 120 (kill_timeout).
	retryEvery = 5 * time.Second
	retryFor   = 2 * time.Minute
	// A stopped machine takes a few seconds. Fly's proxy may hold a request for one that is stopping, so
	// don't wait long: the next try can start it.
	wakeTimeout = 20 * time.Second
	// The line to proxy wake that says whether (true or false) actions have queued for wakeAfter.
	waitingLine = "waiting"
	// An executor on another image than this machine isn't asked again for this long.
	refusedFor = 5 * time.Minute
	// Set on an executor whose MAIN_HOST is one machine and not the app: then another machine of the app, with
	// another image, may ask it while it works for its own (drain.go).
	oneMainEnv = "MAIN_IS_ONE_MACHINE"
	// unknown is the length of a queue that can't be read.
	unknown = -1
	// How often the queue and an executor's worker are read.
	scalePoll = 2 * time.Second
	idlePoll  = 5 * time.Second
)

// scaler decides which executors to wake from how long actions have been queued, and keeps each awake
// while a build it was woken for runs (its leases). It has no clock of its own.
type scaler struct {
	queuedSince time.Time
	waiting     bool // what proxy wake was last told: whether actions have queued for wakeAfter
	executors   []executor
	idleFor     func([]lease) time.Duration
}

// executor is what the scaler knows of one: only what it asked for, since executors don't report back.
type executor struct {
	lastWake time.Time // when it was last asked because actions queued
	lastAsk  time.Time // when it was last asked for any reason
	until    time.Time // with nothing to do, it is awake until then
	leases   []lease   // the builds it was woken for since it last slept
	// The tenants it was ever woken for: its cache has their files.
	warm map[string]bool
}

// ask is a request to an executor: be awake, and stop after idle with nothing to do.
type ask struct {
	executor int
	idle     time.Duration
	added    []lease // the builds it was not yet woken for
}

func newScaler(executors int, idleFor func([]lease) time.Duration) *scaler {
	s := &scaler{executors: make([]executor, executors), idleFor: idleFor}
	for i := range s.executors {
		s.executors[i].warm = map[string]bool{}
	}
	return s
}

// step takes the number of queued actions and the builds with an Execute call open at now, and returns
// what to ask of which executors.
func (s *scaler) step(now time.Time, queued int, open []lease) []ask {
	var asks []ask
	send := func(i int, added []lease) {
		e := &s.executors[i]
		e.lastAsk = now
		idle := s.idleFor(e.leases)
		e.until = now.Add(idle)
		asks = append(asks, ask{i, idle, added})
	}
	for _, i := range s.wanted(now, queued, open) {
		e := &s.executors[i]
		if !e.lastWake.IsZero() && now.Sub(e.lastWake) < wakeAgain {
			continue
		}
		e.lastWake = now
		if !now.Before(e.until) {
			e.leases = nil // it slept since
		}
		// Buildfarm doesn't say whose actions are queued: it is for every build that waits for one now.
		// A build that starts later, when nothing queues, is none of them.
		var added []lease
		for _, l := range open {
			if !slices.Contains(e.leases, l) {
				added = append(added, l)
				e.warm[l.builder] = true
			}
		}
		e.leases = append(e.leases, added...)
		send(i, added)
	}
	for i := range s.executors {
		e := &s.executors[i]
		if now.Before(e.until) && now.Sub(e.lastAsk) >= leaseAgain &&
			slices.ContainsFunc(e.leases, func(l lease) bool { return slices.Contains(open, l) }) {
			send(i, nil)
		}
	}
	return asks
}

// wanted returns the executors that should be awake for the queue: one more the longer it lasts, first
// those that are awake, then those whose cache knows a tenant that builds now, then in EXECUTORS' order.
func (s *scaler) wanted(now time.Time, queued int, open []lease) []int {
	if queued == unknown {
		return nil
	}
	if queued <= 0 {
		s.queuedSince = time.Time{}
		return nil
	}
	if s.queuedSince.IsZero() {
		s.queuedSince = now
	}
	waited := now.Sub(s.queuedSince)
	if waited < wakeAfter {
		return nil
	}
	rank := func(i int) int {
		e := &s.executors[i]
		switch {
		case now.Before(e.until):
			return 0
		case slices.ContainsFunc(open, func(l lease) bool { return e.warm[l.builder] }):
			return 1
		}
		return 2
	}
	order := make([]int, len(s.executors))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return rank(a) - rank(b) })
	return order[:min(len(order), 1+int((waited-wakeAfter)/wakeStep))]
}

// gauge returns the sum of a Prometheus metric's samples whose labels contain every one of labels,
// and whether there was any.
func gauge(text, name string, labels ...string) (float64, bool) {
	var sum float64
	found := false
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, name)
		if !ok || rest == "" || (rest[0] != ' ' && rest[0] != '{') {
			continue
		}
		matched := true
		for _, label := range labels {
			if !strings.Contains(rest, label) {
				matched = false
			}
		}
		if !matched {
			continue
		}
		fields := strings.Fields(rest[strings.LastIndexByte(rest, '}')+1:])
		if len(fields) == 0 {
			continue
		}
		value, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			continue
		}
		sum += value
		found = true
	}
	return sum, found
}

// scrape reads a loopback Prometheus endpoint.
func scrape(ctx context.Context, addr string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/metrics", nil)
	if err != nil {
		return "", err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metrics %s: %s", addr, response.Status)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	return string(body), err
}

// queueLength is the number of actions that wait for a machine: in Buildfarm's queue, from the server's
// metrics, and held back by the proxy. The held ones are known even when the metrics aren't.
func queueLength(text string, held int) int {
	queued, ok := gauge(text, "queue_size", `queue_name="cpu"`)
	if !ok && held == 0 {
		return unknown
	}
	return int(queued) + held
}

// scale runs in `proxy serve`: it reads the server's queue and writes the number of each executor to
// ask and the seconds it should wait idle (idle.go), one per line, to the pipe, and a line when actions
// begin or cease to need one, so that no executor is asked again for nothing. It logs which builds each
// was woken for. It never affects calls.
func scale(ctx context.Context, executors int, seen *builds, fair *admission, pipe io.Writer) {
	s := newScaler(executors, seen.idleFor)
	ticker := time.NewTicker(scalePoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			text, err := scrape(ctx, serverMetrics)
			pipe = scaleOnce(s, now, text, err, seen, fair, pipe)
		}
	}
}

// scaleOnce does one round with the server's metrics, or the error from reading them. It returns the pipe,
// or nil once that is broken: `proxy wake` has ended, and no executor wakes until the machine starts again.
// Builds go on here, and those executors that are awake still stop, so fair must still hear of it.
func scaleOnce(s *scaler, now time.Time, text string, err error, seen *builds, fair *admission, pipe io.Writer) io.Writer {
	if err != nil {
		text = "" // nothing known is nothing to wake for, but builds still keep theirs awake
	} else {
		fair.setMachines(machinesAwake(text))
	}
	if pipe == nil {
		return nil
	}
	var lines strings.Builder
	asks := s.step(now, queueLength(text, int(seen.held.Load())), seen.open())
	if waiting := !s.queuedSince.IsZero() && now.Sub(s.queuedSince) >= wakeAfter; waiting != s.waiting {
		s.waiting = waiting
		fmt.Fprintf(&lines, "%s %t\n", waitingLine, waiting)
	}
	for _, a := range asks {
		for _, l := range a.added {
			log.Printf("wake: executor %d for %q, invocation %q", a.executor, l.builder, l.invocation)
		}
		fmt.Fprintf(&lines, "%d %d\n", a.executor, int(a.idle/time.Second))
	}
	if lines.Len() > 0 {
		if _, err := io.WriteString(pipe, lines.String()); err != nil {
			log.Printf("wake: %v; executors won't wake until the next start", err)
			return nil
		}
	}
	return pipe
}

// startWake starts `proxy wake` outside the namespace, as nobody, with the key and the executors'
// names and nothing else. It returns the command's environment with the pipe's other end as WAKE_FD,
// which it adds to pipes.
// If it can't start, no executor wakes, and builds go on here.
func startWake(environment []string, names string, pipes *[]*os.File) []string {
	self, err := os.Executable()
	if err != nil {
		log.Printf("wake: %v", err)
		return environment
	}
	read, write, err := os.Pipe()
	if err != nil {
		log.Printf("wake: %v", err)
		return environment
	}
	defer read.Close()
	cmd := exec.Command(self, "wake")
	cmd.Env = []string{"GROTZ_KEY=" + os.Getenv("GROTZ_KEY"), executorsEnv + "=" + names, "PATH=" + os.Getenv("PATH")}
	cmd.Stdin = read
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}}
	if err := cmd.Start(); err != nil {
		log.Printf("wake: %v", err)
		write.Close()
		return environment
	}
	// Still close-on-exec: listen clears that once every child has started.
	*pipes = append(*pipes, write)
	return append(environment, wakeFdEnv+"="+strconv.Itoa(int(write.Fd())), wakePidEnv+"="+strconv.Itoa(cmd.Process.Pid))
}

// executorNames splits EXECUTORS.
func executorNames(value string) []string {
	var names []string
	for name := range strings.SplitSeq(value, ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// wake asks the executors that standard input names to start, or to stay.
func wake() error {
	key := os.Getenv("GROTZ_KEY")
	names := executorNames(os.Getenv(executorsEnv))
	if key == "" || len(names) == 0 {
		return fmt.Errorf("wake: GROTZ_KEY and %s must be set", executorsEnv)
	}
	image, err := imageID(imageFile)
	if err != nil {
		return fmt.Errorf("wake: %w", err)
	}
	return wakeFrom(os.Stdin, &http.Client{Timeout: wakeTimeout}, names, key, linkID(image))
}

// wakeFrom reads scale's lines. Each executor has its own goroutine while it is asked, and only one.
func wakeFrom(input io.Reader, client *http.Client, names []string, key, image string) error {
	var waiting atomic.Bool
	wakers := make([]waker, len(names))
	lines := bufio.NewScanner(input)
	for lines.Scan() {
		first, second, _ := strings.Cut(lines.Text(), " ")
		if first == waitingLine {
			waiting.Store(second == "true")
			continue
		}
		i, err := strconv.Atoi(first)
		if err != nil || i < 0 || i >= len(names) {
			continue
		}
		idle, err := strconv.Atoi(second)
		if err != nil || idle <= 0 {
			continue
		}
		wakers[i].ask(names[i], idle, &waiting, func(idle int) error {
			return wakeOne(client, fmt.Sprintf("http://%s:%s%s?idle=%d", names[i], wakePort, wakePath, idle), key, image)
		})
	}
	return lines.Err()
}

// waker asks one executor, again and again while it refuses: it may be stopping, and can only start once
// it has stopped.
type waker struct {
	mu      sync.Mutex
	asking  bool      // a goroutine is at it
	fresh   bool      // the scaler asked since the last try
	idle    int       // the seconds it last asked for
	refused time.Time // it has another image: not asked until then
}

// ask has the executor asked now, or by the goroutine that is at it already.
func (w *waker) ask(name string, idle int, waiting *atomic.Bool, send func(idle int) error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if time.Now().Before(w.refused) {
		return
	}
	w.fresh, w.idle = true, idle
	if !w.asking {
		w.asking = true
		go w.keepAsking(name, waiting, send)
	}
}

// keepAsking tries once for each time the scaler asked, and again only while actions are queued: a
// machine isn't started for work that is gone.
func (w *waker) keepAsking(name string, waiting *atomic.Bool, send func(idle int) error) {
	var err error
	for end := time.Now().Add(retryFor); ; time.Sleep(retryEvery) {
		w.mu.Lock()
		try, idle := w.fresh || waiting.Load(), w.idle
		w.fresh = false
		w.mu.Unlock()
		if try {
			err = send(idle)
		}
		w.mu.Lock()
		other := errors.Is(err, errOtherImage)
		if other {
			w.refused = time.Now().Add(refusedFor)
		}
		if other || !w.fresh && (err == nil || !time.Now().Before(end)) {
			w.asking = false
			w.mu.Unlock()
			if err != nil {
				log.Printf("wake %s: %v", name, err)
			}
			return
		}
		w.mu.Unlock()
	}
}

var errOtherImage = errors.New("it has another image than this machine, or an older proxy: redeploy it (grotz pool deploy)")

// imageID is the sha256 of an image's /etc/image-id, which names all that can change a result.
func imageID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func wakeOne(client *http.Client, url, key, image string) error {
	request, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		return err
	}
	request.Header.Set(keyHeader, key)
	request.Header.Set(imageHeader, image)
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	response.Body.Close()
	if response.StatusCode == http.StatusConflict {
		return errOtherImage
	}
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("answered %s", response.Status)
	}
	return nil
}

// busy says whether an executor's worker has anything in hand, from its metrics: an action fetching
// inputs, running, or writing its outputs to the main machine. Metrics it can't
// read count as busy: the worker may still be listing its cache.
func busy(text string, err error) bool {
	if err != nil {
		return true
	}
	total := 0.0
	seen := false
	for _, name := range []string{"execution_slot_usage", "input_fetch_slot_usage", "report_result_slot_usage"} {
		if v, ok := gauge(text, name); ok {
			total += v
			seen = true
		}
	}
	return !seen || total > 0
}

// idleClock says when an executor should stop: once it has had no work and no wake request for a while.
// The main machine repeats the request while a build that the executor was woken for runs, so what
// other builds do on the main machine doesn't keep the executor awake. Safe for concurrent use.
type idleClock struct {
	mu   sync.Mutex
	last time.Time
	wait time.Duration
	// The executor is stopping, and nothing changes that: a wake request is refused from then on.
	stopping bool
}

func (c *idleClock) worked(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = now
}

// asked takes a wake request's ?idle=SECONDS, if it has one. It is false if the executor is stopping.
func (c *idleClock) asked(now time.Time, idle string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopping {
		return false
	}
	c.last = now
	if seconds, err := strconv.Atoi(idle); err == nil {
		c.wait = wakeIdle(seconds)
	}
	return true
}

// stop returns the wait, and whether it has passed. If it has, the executor must stop: asked is false from
// then on. Both are under one lock, so no request is answered as if the executor stayed when it doesn't.
func (c *idleClock) stop(now time.Time) (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopping = c.stopping || now.Sub(c.last) >= c.wait
	return c.wait, c.stopping
}

// awakeHandler answers wake requests that have the key. One from a main machine with another image gets
// 409 and is sent to other: that machine was deployed without this one, and a result from here could be
// wrong there (start-executor.sh only knows the image the main machine had when this one was deployed). The
// private link lets nothing of this one through to that machine either (private.go); the 409 tells the main
// machine not to ask again, and reaches an executor that has no connection open.
// Without other, this executor works for one machine and goes on: a new machine asks while it still has
// actions of the old one. Only its own machine's requests keep it awake.
func awakeHandler(want [32]byte, image string, clock *idleClock, other chan<- struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		if r.URL.Path != wakePath || r.Method != http.MethodPost || !keyOK(want, r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if theirs := r.Header.Get(imageHeader); theirs != "" && theirs != image {
			w.WriteHeader(http.StatusConflict)
			if other == nil {
				return
			}
			_ = http.NewResponseController(w).Flush() // the process ends next
			select {
			case other <- struct{}{}:
			default:
			}
			return
		}
		if !clock.asked(time.Now(), r.URL.Query().Get("idle")) {
			w.WriteHeader(http.StatusServiceUnavailable) // proxy wake asks again, and that starts the machine
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// awake runs on an executor: it answers wake requests, and ends with 0 once the worker has been idle
// for a while, so that the machine stops, or once the main machine turns out to have another image. The
// while is EXECUTOR_IDLE_MINUTES until a wake request says otherwise with ?idle=SECONDS (idle.go), within
// idleMin and idleMax.
func awake() error {
	want, err := readKey()
	if err != nil {
		return err
	}
	minutes, err := strconv.Atoi(os.Getenv("EXECUTOR_IDLE_MINUTES"))
	if err != nil || minutes <= 0 {
		return fmt.Errorf("EXECUTOR_IDLE_MINUTES must be a number of minutes above 0")
	}
	image, err := imageID(imageFile)
	if err != nil {
		return err
	}
	clock := &idleClock{last: time.Now(), wait: time.Duration(minutes) * time.Minute}
	var other chan struct{}
	if os.Getenv(oneMainEnv) == "" {
		other = make(chan struct{}, 1)
	}
	server := &http.Server{
		Addr:              ":" + wakePort,
		Handler:           awakeHandler(want, linkID(image), clock, other),
		ReadHeaderTimeout: 10 * time.Second,
	}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	ticker := time.NewTicker(idlePoll)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-other:
			time.Sleep(time.Second) // the machine stops after this, and the answer must be out by then
			log.Printf("awake: %v; stopping", errOtherMain)
			return server.Close()
		case now := <-ticker.C:
			if busy(scrape(context.Background(), workerMetrics)) {
				clock.worked(now)
			} else if wait, over := clock.stop(now); over {
				log.Printf("awake: the worker was idle for %v, stopping", wait)
				return server.Close()
			}
		}
	}
}

// wakeIdle is the wait a wake request asks for, kept within idleMin and idleMax.
func wakeIdle(seconds int) time.Duration {
	return min(max(time.Duration(seconds)*time.Second, idleMin), idleMax)
}
