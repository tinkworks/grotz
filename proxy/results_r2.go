package main

// Action results that outlive the machine's disk (#94). Buildfarm keeps them in Valkey, which is lost in a
// crash, and a new machine has none. With a bucket (store.go), this part of `proxy serve` keeps a copy there,
// through `proxy store` (store_results.go), which has the bucket's key:
//
//   - A result that an action or an upload has just made is passed on. No call waits for that.
//   - When Buildfarm has no result, the bucket is asked once. What it has is given to Buildfarm, and then
//     Buildfarm is asked again. So it is Buildfarm that answers, and it looks first whether the files are there.
//
// Each tenant has its own place in the bucket. What goes there is checked here once more, GROTZ_ROOT or
// not: the action must be the tenant's, and one that may be cached. So a lookup can only bring back what the
// caller's own tenant was allowed to write, for an action of its own.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const (
	getResultMethod = reapi + "ActionCache/GetActionResult"

	// A GetActionResultRequest is a digest, a few flags and the names of files to inline.
	maxGetRequest = 64 << 10

	keepers     = 4        // calls at once that pass results on
	maxKeeping  = 32 << 20 // bytes of results that wait for them
	maxKept     = 4096     // and how many
	keepLimit   = 10 * time.Second
	returnLimit = 5 * time.Second // for Buildfarm to take a result
)

// kept is a result on its way to the store.
type kept struct {
	tenant string
	action blobDigest
	result []byte
}

type resultKeeper struct {
	next      http.Handler
	actions   *namespaces // reads actions
	transport http.RoundTripper
	buildfarm string
	store     *http.Client

	limit     time.Duration // for the store's answer: more than its own limit, so only one that hangs takes it
	pause     time.Duration // and then it isn't asked for a while
	downUntil atomic.Int64

	queue chan kept
	size  atomic.Int64

	restored, refused, without, dropped, unfit, storeErrors atomic.Int64
}

// newResultKeeper returns nil if the store keeps no results, or if Buildfarm couldn't read their files.
func newResultKeeper(next http.Handler, transport http.RoundTripper, buildfarm string) *resultKeeper {
	if os.Getenv(resultsSocketEnv) == "" || os.Getenv(delegateFdEnv) == "" {
		return nil
	}
	k := makeResultKeeper(next, transport, "http://"+buildfarm, &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", resultsSocket)
		},
		MaxIdleConnsPerHost: 256,
		DisableCompression:  true,
	})
	for range keepers {
		go k.keep(context.Background())
	}
	return k
}

func makeResultKeeper(next http.Handler, transport http.RoundTripper, buildfarm string, store http.RoundTripper) *resultKeeper {
	return &resultKeeper{
		next: next, transport: transport, buildfarm: buildfarm,
		actions: &namespaces{transport: transport, buildfarm: buildfarm},
		store:   &http.Client{Transport: store},
		limit:   400 * time.Millisecond, pause: 5 * time.Second,
		queue: make(chan kept, maxKept),
	}
}

func (k *resultKeeper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("content-type"), "application/grpc") || r.Header.Get("Content-Encoding") != "" {
		k.next.ServeHTTP(w, r)
		return
	}
	switch r.URL.Path {
	case getResultMethod:
		k.get(w, r)
	case updateResultMethod:
		k.update(w, r)
	case executeMethod:
		k.execute(w, r)
	default:
		k.next.ServeHTTP(w, r)
	}
}

// wholeMessage returns the one message of a request, and a request that can be forwarded in its place. The
// message is nil if this isn't for here to understand; then Buildfarm gets it as it came.
func wholeMessage(r *http.Request, limit int) ([]byte, *http.Request) {
	again := *r
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+5+1))
	if err != nil || len(body) > limit+5 {
		again.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		return nil, &again
	}
	again.Body = io.NopCloser(bytes.NewReader(body))
	message, err := oneMessage(body)
	if err != nil {
		return nil, &again
	}
	return message, &again
}

// --- Lookups

func (k *resultKeeper) get(w http.ResponseWriter, r *http.Request) {
	message, r := wholeMessage(r, maxGetRequest)
	// GetActionResultRequest: instance_name is 1, action_digest 2, digest_function 6.
	action, err := requestDigest(message, 2, 6)
	if err != nil {
		k.next.ServeHTTP(w, r)
		return
	}
	first := k.forward(w, r)
	if !first.missed {
		return
	}
	result := k.look(r.Context(), tenantOf(r.Context()), action)
	if result == nil {
		first.release()
		return
	}
	if err := k.giveBack(r.Context(), message, result); err != nil {
		if r.Context().Err() == nil {
			k.refused.Add(1)
			log.Printf("results: buildfarm didn't take one from the bucket: %v", err)
		}
		first.release()
		return
	}
	again := *r
	again.Body = io.NopCloser(bytes.NewReader(grpcFrame(message)))
	if second := k.forward(w, &again); second.missed {
		k.without.Add(1)
		second.release()
		return
	}
	k.restored.Add(1)
}

// forward passes a call on. Its answer has gone to the caller after that, unless it is a miss.
func (k *resultKeeper) forward(w http.ResponseWriter, r *http.Request) *missWriter {
	m := &missWriter{ResponseWriter: w, header: http.Header{}}
	k.next.ServeHTTP(m, r)
	m.WriteHeader(http.StatusOK) // if nobody has: net/http would do it now
	return m
}

// look asks the store, and returns nil if it has no result or doesn't answer.
func (k *resultKeeper) look(caller context.Context, tenant string, action blobDigest) []byte {
	if time.Now().UnixNano() < k.downUntil.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(caller, k.limit)
	defer cancel()
	response, err := k.ask(ctx, http.MethodGet, tenant, action, nil)
	var result []byte
	if err == nil {
		defer response.Body.Close()
		if response.StatusCode == http.StatusNotFound {
			return nil
		}
		if response.StatusCode != http.StatusOK {
			err = fmt.Errorf("HTTP %d", response.StatusCode)
		} else {
			result, err = io.ReadAll(io.LimitReader(response.Body, maxResult))
		}
	}
	if err != nil {
		if caller.Err() == nil {
			k.down(err)
		}
		return nil
	}
	return result
}

func (k *resultKeeper) down(err error) {
	k.storeErrors.Add(1)
	now := time.Now()
	if was := k.downUntil.Swap(now.Add(k.pause).UnixNano()); now.UnixNano()-was > int64(time.Minute) {
		log.Printf("results: the store doesn't answer, so there are none from the bucket: %v", err)
	}
}

func (k *resultKeeper) ask(ctx context.Context, method, tenant string, action blobDigest, body []byte) (*http.Response, error) {
	address := &url.URL{Scheme: "http", Host: "store", Path: fmt.Sprintf("/ac/%s/%s-%d", tenant, action.hash, action.size)}
	request, err := http.NewRequestWithContext(ctx, method, address.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	return k.store.Do(request)
}

// giveBack puts a result into Buildfarm's action cache, for the action and the instance of a
// GetActionResultRequest. UpdateActionResultRequest: instance_name is 1, action_digest 2, action_result 3,
// digest_function 5.
func (k *resultKeeper) giveBack(ctx context.Context, lookup, result []byte) error {
	ctx, cancel := context.WithTimeout(ctx, returnLimit)
	defer cancel()
	var message []byte
	if instance := lengthField(lookup, 1); instance != nil {
		message = appendBytes(message, 1, instance)
	}
	message = appendBytes(message, 2, lengthField(lookup, 2))
	message = appendBytes(message, 3, result)
	message = appendNumber(message, 5, 1)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, k.buildfarm+updateResultMethod, bytes.NewReader(grpcFrame(message)))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/grpc")
	request.Header.Set("Te", "trailers")
	response, err := k.transport.RoundTrip(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	// Its answer is the result again. The status comes after it.
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return err
	}
	status := response.Trailer.Get("Grpc-Status")
	if status == "" {
		status = response.Header.Get("Grpc-Status")
	}
	if status != "0" {
		return fmt.Errorf("HTTP status %d, gRPC status %q", response.StatusCode, status)
	}
	return nil
}

// missWriter holds back an answer that says NOT_FOUND, and passes any other on. Buildfarm says it in the
// headers of an answer without a message (gRPC's "Trailers-Only").
type missWriter struct {
	http.ResponseWriter
	header http.Header // until it is known which one this is
	passed bool
	missed bool
}

func (m *missWriter) Header() http.Header {
	if m.passed {
		return m.ResponseWriter.Header()
	}
	return m.header
}

func (m *missWriter) WriteHeader(status int) {
	if m.passed || m.missed || status < 200 {
		return
	}
	if status == http.StatusOK && m.header.Get("Grpc-Status") == "5" {
		m.missed = true
		return
	}
	m.pass(status)
}

func (m *missWriter) pass(status int) {
	m.passed = true
	to := m.ResponseWriter.Header()
	for name, values := range m.header {
		to[name] = values
	}
	m.ResponseWriter.WriteHeader(status)
}

// release sends the answer that was held back.
func (m *missWriter) release() {
	m.missed = false
	m.pass(http.StatusOK)
}

func (m *missWriter) Write(p []byte) (int, error) {
	m.WriteHeader(http.StatusOK)
	if m.missed {
		return len(p), nil
	}
	return m.ResponseWriter.Write(p)
}

// FlushError does nothing while the answer is held back: a flush would send the headers.
func (m *missWriter) FlushError() error {
	m.WriteHeader(http.StatusOK)
	if m.missed {
		return nil
	}
	return http.NewResponseController(m.ResponseWriter).Flush()
}

func (m *missWriter) Unwrap() http.ResponseWriter { return m.ResponseWriter }

// --- New results

func (k *resultKeeper) execute(w http.ResponseWriter, r *http.Request) {
	// ExecuteRequest: action_digest is 6, digest_function 9.
	action, err := requestDigest(peekMessage(r), 6, 9)
	if err != nil {
		k.next.ServeHTTP(w, r)
		return
	}
	tenant := tenantOf(r.Context())
	k.next.ServeHTTP(&outputWriter{ResponseWriter: w, sniff: &queueSniffer{onResponse: func(response []byte) {
		if result := newResult(response); result != nil {
			k.offer(kept{tenant, action, bytes.Clone(result)})
		}
	}}}, r)
}

// newResult returns the result of an ExecuteResponse if the action has just run, and well: result is 1,
// cached_result 2, status 3, and the status's code 1.
func newResult(response []byte) []byte {
	if cached, _ := varintField(response, 2); cached != 0 {
		return nil
	}
	if code, _ := varintField(lengthField(response, 3), 1); code != 0 {
		return nil
	}
	result := lengthField(response, 1)
	if code, _ := varintField(result, 4); code != 0 { // ActionResult.exit_code
		return nil
	}
	return result
}

func (k *resultKeeper) update(w http.ResponseWriter, r *http.Request) {
	message, r := wholeMessage(r, maxUpdateRequest)
	action, err := requestDigest(message, 2, 5)
	k.next.ServeHTTP(w, r)
	if err != nil {
		return
	}
	result, err := pick(message, map[uint64]uint64{3: 2})
	if status := grpcStatus(w.Header()); err == nil && result[3].bytes != nil && status != nil && *status == 0 {
		k.offer(kept{tenantOf(r.Context()), action, result[3].bytes})
	}
}

// offer never waits. A result that is dropped is only missing after the next crash.
func (k *resultKeeper) offer(one kept) {
	size := int64(len(one.result))
	if k.size.Add(size) <= maxKeeping {
		select {
		case k.queue <- one:
			return
		default:
		}
	}
	k.size.Add(-size)
	k.dropped.Add(1)
}

func (k *resultKeeper) keep(ctx context.Context) {
	for {
		select {
		case one := <-k.queue:
			k.keepOne(ctx, one)
			k.size.Add(-int64(len(one.result)))
		case <-ctx.Done():
			return
		}
	}
}

func (k *resultKeeper) keepOne(ctx context.Context, one kept) {
	action, err := k.actions.readAction(ctx, one.action)
	if err != nil || !mayKeep(one.tenant, action) {
		k.unfit.Add(1)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, keepLimit)
	defer cancel()
	response, err := k.ask(ctx, http.MethodPut, one.tenant, one.action, one.result)
	if err == nil {
		response.Body.Close()
		if response.StatusCode != http.StatusAccepted {
			err = errors.New(response.Status)
		}
	}
	if err != nil {
		k.dropped.Add(1)
	}
}

// mayKeep says whether an action is the tenant's, and not marked do_not_cache (7).
func mayKeep(tenant string, action []byte) bool {
	owners, err := actionTenants(action)
	if err != nil || !mayWrite(tenant, owners) {
		return false
	}
	flags, err := pick(action, map[uint64]uint64{7: 0})
	return err == nil && flags[7].number == 0
}

// writeMetrics adds to the watcher's answer to GET /metrics/proxy.
func (k *resultKeeper) writeMetrics(w io.Writer) {
	if k == nil {
		return
	}
	for _, m := range []struct {
		name  string
		value int64
	}{
		{"grotz_results_restored_total", k.restored.Load()},
		{"grotz_results_without_files_total", k.without.Load()},
		{"grotz_results_refused_total", k.refused.Load()},
		{"grotz_results_dropped_total", k.dropped.Load()},
		{"grotz_results_unfit_total", k.unfit.Load()},
		{"grotz_results_store_errors_total", k.storeErrors.Load()},
	} {
		fmt.Fprintf(w, "# TYPE %s counter\n%s %d\n", m.name, m.name, m.value)
	}
}
