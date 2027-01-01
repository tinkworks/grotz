package main

// Build results, the sending half. `proxy serve` has only loopback, so it hands each page's contents as a
// line of JSON to `proxy results`, which `proxy listen` started outside the namespace, and which alone has
// the bucket's key. That makes one HTML page of each build and puts it into an S3-compatible bucket, at
// t/<owner>/<repo>/<invocation id>. Nothing here may slow down or fail a build.
//
// A finished page is never replaced. The bucket itself sees to that: a new page is stored only if there is
// none (If-None-Match), and a page is replaced only if it is the unfinished one that was read or written
// before (If-Match). So nobody can put a forged page in place of a finished one, this process included
// after a restart. A tenant's own key can still forge the page of a build that hasn't ended, or that never
// was: the page says when events came over more than one connection.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	resultsPrefix = "RESULTS_" // all of these settings go to `proxy results` only
	resultsFdEnv  = "RESULTS_FD"
	resultsPidEnv = "RESULTS_PID"

	maxPageLine    = 16 << 20 // of JSON
	maxPageHTML    = 8 << 20
	maxPagesWait   = 64 << 20 // bytes of pages that wait for the bucket
	resultsWorkers = 4
	// R2 takes one write a second for each object.
	samePageEvery = 1200 * time.Millisecond
	// For what is left when the machine stops; start.sh waits 15 s.
	resultsEnd = 12 * time.Second
)

var (
	tenantPart   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	invocationID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// pageKey is where a build's page is stored. It refuses whatever could lead to another tenant's pages.
func pageKey(tenant, invocation string) (string, bool) {
	if !invocationID.MatchString(invocation) || len(tenant) > 200 {
		return "", false
	}
	if tenant == legacyTenant {
		return "t/legacy/legacy/" + invocation, true
	}
	owner, repo, ok := strings.Cut(tenant, "/")
	for _, part := range []string{owner, repo} {
		if !ok || !tenantPart.MatchString(part) || part == "." || part == ".." {
			return "", false
		}
	}
	if owner == "legacy" && repo == "legacy" {
		return "", false // those are the old key's
	}
	return "t/" + tenant + "/" + invocation, true
}

// resultsSettings are the child's settings.
var resultsSettings = []string{"RESULTS_ENDPOINT", "RESULTS_BUCKET", "RESULTS_ACCESS_KEY_ID", "RESULTS_SECRET_ACCESS_KEY"}

// startResults starts `proxy results` outside the namespace, as its own user, with its settings and nothing
// else of this environment. It returns the command's environment without them, and with the pipe's other end
// as RESULTS_FD and the child as RESULTS_PID. Without all four settings, or if it can't start, there are no
// results, and builds go on.
func startResults(environment []string, pipes *[]*os.File) []string {
	var kept, child []string
	set := 0
	for _, v := range environment {
		name, value, _ := strings.Cut(v, "=")
		switch {
		case slices.Contains(resultsSettings, name):
			child = append(child, v)
			if value != "" {
				set++
			}
			continue
		case strings.HasPrefix(name, resultsPrefix):
			continue
		case name == "PATH" || name == "SSL_CERT_FILE" || name == "SSL_CERT_DIR":
			child = append(child, v)
		}
		kept = append(kept, v)
	}
	if set < len(resultsSettings) {
		if set > 0 {
			log.Printf("results: off, because not all of %s are set", strings.Join(resultsSettings, ", "))
		}
		return kept
	}
	self, err := os.Executable()
	if err != nil {
		log.Printf("results: %v", err)
		return kept
	}
	read, write, err := os.Pipe()
	if err != nil {
		log.Printf("results: %v", err)
		return kept
	}
	defer read.Close()
	cmd := exec.Command(self, "results")
	cmd.Env = child
	cmd.Stdin = read
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 2006, Gid: 2006, Groups: []uint32{}}}
	if err := cmd.Start(); err != nil {
		log.Printf("results: %v", err)
		write.Close()
		return kept
	}
	// Still close-on-exec: listen clears that once every child has started.
	*pipes = append(*pipes, write)
	return append(kept, resultsFdEnv+"="+strconv.Itoa(int(write.Fd())), resultsPidEnv+"="+strconv.Itoa(cmd.Process.Pid))
}

// resultsSender is serve's side: it takes Bazel's events and writes pages to the pipe.
type resultsSender struct {
	*besIngest
	lines   chan []byte
	waiting atomic.Int64 // bytes in lines
	stop    chan struct{}
	done    chan struct{}
	closing sync.Once
}

// newResults is nil without RESULTS_FD.
func newResults(fd string) *resultsSender {
	number, err := strconv.Atoi(fd)
	if err != nil {
		return nil
	}
	s := newResultsSender(os.NewFile(uintptr(number), "results"), []string{os.Getenv("GROTZ_KEY"), os.Getenv("GROTZ_ROOT")})
	go s.run()
	return s
}

func newResultsSender(out io.WriteCloser, secrets []string) *resultsSender {
	s := &resultsSender{lines: make(chan []byte, 1024), stop: make(chan struct{}), done: make(chan struct{})}
	s.besIngest = newBesIngest(secrets, s.add)
	go s.write(out)
	return s
}

// add never waits. An unfinished build's page is written again soon, so it goes first when there is no room.
func (s *resultsSender) add(line []byte, final bool) {
	room := int64(maxPagesWait)
	if !final {
		room /= 4
	}
	if s.waiting.Add(int64(len(line))) <= room {
		select {
		case s.lines <- line:
			return
		default:
		}
	}
	s.waiting.Add(-int64(len(line)))
	if final {
		log.Print("results: a page was dropped, because too many wait")
	}
}

func (s *resultsSender) write(out io.WriteCloser) {
	defer close(s.done)
	defer out.Close()
	broken := false
	put := func(line []byte) {
		s.waiting.Add(-int64(len(line)))
		if broken {
			return
		}
		if _, err := out.Write(line); err != nil {
			log.Printf("results: %v; no more pages are written", err)
			broken = true
		}
	}
	for {
		select {
		case line := <-s.lines:
			put(line)
		case <-s.stop:
			for {
				select {
				case line := <-s.lines:
					put(line)
				default:
					return
				}
			}
		}
	}
}

// close writes what is waiting, for at most a few seconds, and ends the pipe.
func (s *resultsSender) close() {
	s.closing.Do(func() {
		s.besIngest.close()
		close(s.stop)
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
		}
	})
}

// results is `proxy results`: it stores the pages that standard input describes until `proxy serve` and
// start.sh have closed the pipe, and ends with 0 whatever the bucket did.
func results() error {
	signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	b, err := newBucket(os.Getenv("RESULTS_ENDPOINT"), os.Getenv("RESULTS_BUCKET"),
		os.Getenv("RESULTS_ACCESS_KEY_ID"), os.Getenv("RESULTS_SECRET_ACCESS_KEY"))
	if err != nil {
		log.Printf("results: %v; no page is stored", err)
		_, _ = io.Copy(io.Discard, os.Stdin)
		return nil
	}
	newPublisher(b, log.Printf).run(os.Stdin, resultsEnd)
	return nil
}

// waitingPage is the newest page of a build that isn't stored yet.
type waitingPage struct {
	line  []byte
	final bool
}

// publisher stores pages, a few at once, so that one that hangs doesn't hold up the others. Of each
// build it keeps only the newest page that waits.
type publisher struct {
	bucket  *bucket
	logf    func(format string, args ...any)
	backoff []time.Duration // between tries of a finished page
	every   time.Duration   // between two writes of one page

	mu      sync.Mutex
	changed *sync.Cond
	pages   map[string]waitingPage
	order   []string
	busy    map[string]bool
	stored  map[string]storedPage // the unfinished pages that this process wrote
	bytes   int
	ended   bool
}

type storedPage struct {
	etag string
	at   time.Time
}

func newPublisher(b *bucket, logf func(string, ...any)) *publisher {
	p := &publisher{
		bucket: b, logf: logf, backoff: []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}, every: samePageEvery,
		pages: map[string]waitingPage{}, busy: map[string]bool{}, stored: map[string]storedPage{},
	}
	p.changed = sync.NewCond(&p.mu)
	return p
}

// run reads until the end, then gives what is left at most limit.
func (p *publisher) run(in io.Reader, limit time.Duration) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var workers sync.WaitGroup
	for range resultsWorkers {
		workers.Go(func() { p.work(ctx) })
	}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64<<10), maxPageLine)
	for scanner.Scan() {
		p.take(bytes.Clone(scanner.Bytes()))
	}
	if err := scanner.Err(); err != nil {
		p.logf("results: %v", err)
		_, _ = io.Copy(io.Discard, in)
	}
	timer := time.AfterFunc(limit, cancel)
	defer timer.Stop()
	p.mu.Lock()
	p.ended = true
	p.changed.Broadcast()
	p.mu.Unlock()
	workers.Wait()
}

func (p *publisher) take(line []byte) {
	var about struct {
		Tenant     string `json:"tenant"`
		Invocation string `json:"invocation"`
		State      string `json:"state"`
	}
	if json.Unmarshal(line, &about) != nil {
		p.logf("results: a page is malformed")
		return
	}
	// Checked again here: this process holds the bucket's key.
	key, ok := pageKey(about.Tenant, about.Invocation)
	if !ok {
		p.logf("results: a page has no proper place")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	old, waits := p.pages[key]
	if old.final {
		return // the first end counts
	}
	for p.bytes-len(old.line)+len(line) > maxPagesWait && len(p.order) > 0 {
		// The oldest that is unfinished, or else the oldest.
		at := max(slices.IndexFunc(p.order, func(k string) bool { return !p.pages[k].final }), 0)
		gone := p.order[at]
		p.order = slices.Delete(p.order, at, at+1)
		p.bytes -= len(p.pages[gone].line)
		delete(p.pages, gone)
		p.logf("results: a page was dropped, because too many wait for the bucket")
		if gone == key {
			old, waits = waitingPage{}, false
		}
	}
	if !waits {
		p.order = append(p.order, key)
	}
	p.bytes += len(line) - len(old.line)
	p.pages[key] = waitingPage{line, about.State == stateFinished}
	p.changed.Signal()
}

// next waits for a page that no other worker is busy with.
func (p *publisher) next() (key string, page waitingPage, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		at := slices.IndexFunc(p.order, func(k string) bool { return !p.busy[k] })
		if at >= 0 {
			key = p.order[at]
			page = p.pages[key]
			p.order = slices.Delete(p.order, at, at+1)
			delete(p.pages, key)
			p.bytes -= len(page.line)
			p.busy[key] = true
			return key, page, true
		}
		if p.ended && len(p.order) == 0 {
			return "", waitingPage{}, false
		}
		p.changed.Wait()
	}
}

func (p *publisher) work(ctx context.Context) {
	for {
		key, page, ok := p.next()
		if !ok {
			return
		}
		p.store(ctx, key, page)
		p.mu.Lock()
		delete(p.busy, key)
		p.changed.Broadcast()
		p.mu.Unlock()
	}
}

var errFinished = errors.New("there is a finished page for this build already, which stays")

func (p *publisher) store(ctx context.Context, key string, waiting waitingPage) {
	html, state, err := pageHTML(waiting.line)
	if err != nil {
		p.logf("results: %v", err)
		return
	}
	for try := 0; ; try++ {
		p.mu.Lock()
		before := p.stored[key]
		p.mu.Unlock()
		pause(ctx, p.every-time.Since(before.at))
		etag, failed := p.bucket.replace(ctx, key, before.etag, html, state)
		if failed == nil {
			p.mu.Lock()
			if waiting.final {
				delete(p.stored, key)
			} else {
				if len(p.stored) >= 4*maxBesStreams {
					clear(p.stored) // it can be read from the bucket again
				}
				p.stored[key] = storedPage{etag, time.Now()}
			}
			p.mu.Unlock()
			return
		}
		if err == nil || ctx.Err() == nil {
			err = failed // and not that the time is up, if something else went wrong before
		}
		var answer statusError
		refused := errors.As(err, &answer) && answer.status/100 == 4 && answer.status != http.StatusConflict &&
			answer.status != http.StatusRequestTimeout && answer.status != http.StatusTooManyRequests
		if !waiting.final || try >= len(p.backoff) || errors.Is(err, errFinished) || refused || ctx.Err() != nil {
			break
		}
		pause(ctx, p.backoff[try])
	}
	p.logf("results: a page was not stored: %v", err)
}

func pause(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// bucket is an S3-compatible bucket, with paths of the form endpoint/bucket/key.
type bucket struct {
	endpoint         *url.URL
	name, id, secret string
	client           *http.Client
	now              func() time.Time
}

func newBucket(endpoint, name, id, secret string) (*bucket, error) {
	u, err := url.Parse(strings.TrimRight(endpoint, "/"))
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Path != "" {
		return nil, errors.New("RESULTS_ENDPOINT is not https://HOST") // not the value, which names the account
	}
	if !tenantPart.MatchString(name) || name == "." || name == ".." {
		return nil, errors.New("RESULTS_BUCKET is not a bucket's name")
	}
	if id == "" || secret == "" {
		return nil, errors.New("RESULTS_ACCESS_KEY_ID and RESULTS_SECRET_ACCESS_KEY must be set")
	}
	return &bucket{
		endpoint: u, name: name, id: id, secret: secret, now: time.Now,
		client: &http.Client{
			Timeout:       20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

const (
	stateHeader = "X-Amz-Meta-Grotz-State"
	hashHeader  = "X-Amz-Meta-Grotz-Hash"
)

// replace stores a page where there is none (etag is ""), or in place of the one with that etag. If
// something else is there, it takes the place of an unfinished page, and never of a finished one.
func (b *bucket) replace(ctx context.Context, key, etag string, html []byte, state string) (string, error) {
	sum := sha256.Sum256(html)
	hash := hex.EncodeToString(sum[:])
	for range 3 {
		header := http.Header{
			"Content-Type":  {"text/html; charset=utf-8"},
			"Cache-Control": {"private, no-cache"},
			stateHeader:     {state},
			hashHeader:      {hash},
		}
		if etag == "" {
			header.Set("If-None-Match", "*")
		} else {
			header.Set("If-Match", etag)
		}
		status, answer, err := b.do(ctx, http.MethodPut, key, header, html, hash)
		if err != nil {
			return "", err
		}
		if status != http.StatusPreconditionFailed && status != http.StatusNotFound {
			return answer.Get("ETag"), nil
		}
		status, answer, err = b.do(ctx, http.MethodHead, key, http.Header{}, nil, emptyHash)
		switch {
		case err != nil:
			return "", err
		case status == http.StatusNotFound:
			etag = ""
		case answer.Get(hashHeader) == hash:
			return answer.Get("ETag"), nil // the answer to an earlier try was lost
		case answer.Get(stateHeader) == stateFinished || answer.Get(stateHeader) == "":
			return "", errFinished
		default:
			etag = answer.Get("ETag")
		}
	}
	return "", errors.New("the page keeps changing")
}

const emptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// do sends one request. 404 and 412 are answers; any other status that isn't 2xx is a statusError.
func (b *bucket) do(ctx context.Context, method, key string, header http.Header, body []byte, hash string) (int, http.Header, error) {
	target := *b.endpoint
	target.Path = "/" + b.name + "/" + key
	request, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("bad endpoint")
	}
	request.Header = header
	signS3(request, hash, b.id, b.secret, "auto", b.now())
	response, err := b.client.Do(request)
	if err != nil {
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		// The log is no place for the account in the endpoint's name.
		return 0, nil, errors.New(strings.ReplaceAll(err.Error(), b.endpoint.Hostname(), "[endpoint]"))
	}
	defer response.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	switch {
	case response.StatusCode/100 == 2, response.StatusCode == http.StatusPreconditionFailed:
		return response.StatusCode, response.Header, nil
	case response.StatusCode == http.StatusNotFound && !bytes.Contains(text, []byte("NoSuchBucket")):
		return response.StatusCode, response.Header, nil
	}
	var failure struct{ Code string }
	_ = xml.Unmarshal(text, &failure)
	if !tenantPart.MatchString(failure.Code) || len(failure.Code) > 60 {
		failure.Code = ""
	}
	return 0, nil, statusError{response.StatusCode, failure.Code}
}

// statusError is an answer of the bucket that isn't success.
type statusError struct {
	status int
	code   string
}

func (e statusError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("HTTP %d %s", e.status, e.code))
}

// signS3 signs a request with AWS Signature Version 4, over all the headers it has by now.
func signS3(r *http.Request, payloadHash, id, secret, region string, now time.Time) {
	now = now.UTC()
	moment, day := now.Format("20060102T150405Z"), now.Format("20060102")
	r.Header.Set("X-Amz-Date", moment)
	r.Header.Set("X-Amz-Content-Sha256", payloadHash)

	headers := map[string]string{"host": r.URL.Host}
	for name, values := range r.Header {
		headers[strings.ToLower(name)] = strings.Join(strings.Fields(strings.Join(values, ",")), " ")
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)
	var canonical strings.Builder
	for _, name := range names {
		canonical.WriteString(name + ":" + headers[name] + "\n")
	}
	signed := strings.Join(names, ";")
	// The keys here need no escaping, and there is no query.
	request := strings.Join([]string{r.Method, r.URL.EscapedPath(), "", canonical.String(), signed, payloadHash}, "\n")
	sum := sha256.Sum256([]byte(request))
	scope := day + "/" + region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + moment + "\n" + scope + "\n" + hex.EncodeToString(sum[:])

	key := []byte("AWS4" + secret)
	for _, part := range []string{day, region, "s3", "aws4_request", toSign} {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+id+"/"+scope+",SignedHeaders="+signed+",Signature="+hex.EncodeToString(key))
}

//go:embed results.html
var pageSource string

//go:embed results.css
var pageStyle string

var pageTemplate = template.Must(template.New("page").Funcs(template.FuncMap{
	"style":    func() template.CSS { return template.CSS(pageStyle) },
	"styleSum": func() string { s := sha256.Sum256([]byte(pageStyle)); return base64.StdEncoding.EncodeToString(s[:]) },
	"when":     func(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04:05 UTC") },
	"took":     took,
	"plural": func(n int, one, many string) string {
		if n == 1 {
			return "1 " + one
		}
		return strconv.Itoa(n) + " " + many
	},
	"test": func(status string) string { return strings.ToLower(strings.ReplaceAll(status, "_", " ")) },
}).Parse(pageSource))

func took(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < 0:
		return "0 s"
	case d < 10*time.Second:
		return fmt.Sprintf("%.1f s", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%.0f s", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%d min %d s", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
	}
}

// pageHTML makes the page of a line from serve.
func pageHTML(line []byte) (html []byte, state string, err error) {
	var page buildPage
	if err := json.Unmarshal(line, &page); err != nil {
		return nil, "", errors.New("a page is malformed")
	}
	var out bytes.Buffer
	for {
		out.Reset()
		if err := pageTemplate.Execute(&out, &page); err != nil {
			return nil, "", fmt.Errorf("the page's template: %w", err)
		}
		if out.Len() <= maxPageHTML {
			break
		}
		if page.Terminal == "" {
			return nil, "", errors.New("a page is too large")
		}
		page.Terminal, page.TerminalCut = "", true
	}
	return out.Bytes(), page.State, nil
}

// Outcome is the page's first word, and Tone its colour.
func (p *buildPage) Outcome() string {
	switch {
	case p.State == stateRunning:
		if len(p.Failures) > 0 {
			return "Failing, still running"
		}
		return "Still running"
	case p.State == stateLost:
		return "No end was reported"
	case !p.ExitKnown:
		return "Ended without a result"
	case p.ExitCode == 0:
		return "Passed"
	case p.ExitCode == 3:
		return "Tests failed"
	case p.ExitCode == 4:
		return "Built, but there were no tests"
	case p.ExitCode == 8:
		return "Interrupted"
	default:
		return "Failed"
	}
}

func (p *buildPage) Tone() string {
	switch {
	case p.State == stateFinished && p.ExitKnown && p.ExitCode == 0:
		return "good"
	case p.State == stateFinished && p.ExitCode != 0 && p.ExitCode != 4 && p.ExitCode != 8, len(p.Failures) > 0:
		return "bad"
	default:
		return "open"
	}
}

// Took is how long the build took, or has taken so far.
func (p *buildPage) Took() int64 {
	if p.Started == 0 || p.Finished < p.Started {
		return 0
	}
	return p.Finished - p.Started
}

// Explained are the failures with something to read, and Others those that failed with them.
func (p *buildPage) Explained() []*failure { return p.failuresWith(true) }
func (p *buildPage) Others() []*failure    { return p.failuresWith(false) }

func (p *buildPage) failuresWith(errors bool) []*failure {
	var some []*failure
	for _, f := range p.Failures {
		if (len(f.Errors) > 0) == errors {
			some = append(some, f)
		}
	}
	return some
}
