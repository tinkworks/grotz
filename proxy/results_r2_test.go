package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// keeperRig is a resultKeeper between a caller, a Buildfarm with an action cache and a store.
type keeperRig struct {
	*resultKeeper
	front http.Handler // as in serve, with the namespaces if there is a root

	mu      sync.Mutex
	actions map[string][]byte // blobs, by hash
	results map[string][]byte // Buildfarm's action cache
	lost    map[string]bool   // results whose files Buildfarm doesn't find
	stored  map[string][]byte // the store, by path
	gets    int               // GetActionResult calls that Buildfarm got
	asked   int               // lookups that the store got
	status  string            // instead of Buildfarm's answer
	hang    bool              // the store
}

func newKeeperRig(t *testing.T, root bool) *keeperRig {
	t.Helper()
	rig := &keeperRig{actions: map[string][]byte{}, results: map[string][]byte{}, lost: map[string]bool{}, stored: map[string][]byte{}}
	cleartext := new(http.Protocols)
	cleartext.SetUnencryptedHTTP2(true)
	buildfarm := httptest.NewTestServer(t, http.HandlerFunc(rig.buildfarmCall))
	buildfarm.Config.Protocols = cleartext
	transport := &http.Transport{Protocols: cleartext, DisableCompression: true}
	dialTest(t, buildfarm, transport)
	store := &http.Transport{}
	dialTest(t, httptest.NewTestServer(t, http.HandlerFunc(rig.storeCall)), store)
	rig.resultKeeper = makeResultKeeper(newBuildfarmProxy("buildfarm", transport), transport, "http://buildfarm", store)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go rig.keep(ctx)
	rig.front = rig.resultKeeper
	if root {
		rig.front = &namespaces{next: rig.resultKeeper, transport: transport, buildfarm: "http://buildfarm"}
	}
	return rig
}

func (rig *keeperRig) buildfarmCall(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	message, err := oneMessage(body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	rig.mu.Lock()
	defer rig.mu.Unlock()
	hash := func(field uint64) string { return string(lengthField(lengthField(message, field), 1)) }
	answer := func(message []byte) {
		w.Header().Set("Content-Type", "application/grpc")
		_, _ = w.Write(grpcFrame(message))
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
	}
	refused := func(status string) { refuse(w, r, status, "no", http.StatusNotFound) }
	switch r.URL.Path {
	case readBlobsMethod:
		digest := lengthField(message, 2)
		data, ok := rig.actions[string(lengthField(digest, 1))]
		if !ok {
			answer(protoBytes(1, join(protoBytes(1, digest), protoBytes(3, protoNumber(1, 5)))))
			return
		}
		answer(protoBytes(1, join(protoBytes(1, digest), protoBytes(2, data))))
	case getResultMethod:
		rig.gets++
		result, ok := rig.results[hash(2)]
		switch {
		case rig.status != "":
			refused(rig.status)
		case !ok || rig.lost[hash(2)]:
			refused("5")
		default:
			answer(result)
		}
	case updateResultMethod:
		if rig.status != "" {
			refused(rig.status)
			return
		}
		rig.results[hash(2)] = bytes.Clone(lengthField(message, 3))
		answer(lengthField(message, 3))
	case executeMethod:
		w.Header().Set("Content-Type", "application/grpc")
		_, _ = w.Write(realOperation(nil))
		_, _ = w.Write(realOperation(rig.results["execute"]))
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
	}
}

func (rig *keeperRig) storeCall(w http.ResponseWriter, r *http.Request) {
	if rig.hang {
		<-r.Context().Done()
		return
	}
	body, _ := io.ReadAll(r.Body)
	rig.mu.Lock()
	defer rig.mu.Unlock()
	if r.Method == http.MethodPut {
		rig.stored[r.URL.Path] = body
		w.WriteHeader(http.StatusAccepted)
		return
	}
	rig.asked++
	if result, ok := rig.stored[r.URL.Path]; ok {
		_, _ = w.Write(result)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

// call returns the gRPC status and the first message, if any.
func (rig *keeperRig) call(tenant, method string, message []byte) (status string, answer []byte) {
	request := httptest.NewRequest(http.MethodPost, "http://grotz"+method, bytes.NewReader(grpcFrame(message)))
	request.Header.Set("Content-Type", "application/grpc")
	request.Header.Set("Te", "trailers")
	w := httptest.NewRecorder()
	rig.front.ServeHTTP(w, request.WithContext(withTenant(request.Context(), tenant)))
	if got := grpcStatus(w.Header()); got != nil {
		status = fmt.Sprint(*got)
	}
	if body := w.Body.Bytes(); len(body) >= 5 {
		answer, _ = oneMessage(body)
	}
	synctest.Wait()
	return status, answer
}

func (rig *keeperRig) action(properties ...[]byte) blobDigest {
	action := testAction(properties...)
	d := digestOf(action)
	rig.actions[d.hash] = action
	return d
}

func lookupOf(d blobDigest) []byte {
	return join(protoBytes(1, []byte("main")), protoBytes(2, d.encode()))
}
func updateOf(d blobDigest, result []byte) []byte {
	return join(protoBytes(1, []byte("main")), protoBytes(2, d.encode()), protoBytes(3, result))
}
func storedAt(tenant string, d blobDigest) string {
	return fmt.Sprintf("/ac/%s/%s-%d", tenant, d.hash, d.size)
}

func TestAMissIsLookedForInTheBucket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newKeeperRig(t, false)
		d := rig.action()
		result := actionResult(nil)

		// Nobody has it: one question, and Buildfarm isn't asked again.
		if status, _ := rig.call(legacyTenant, getResultMethod, lookupOf(d)); status != "5" || rig.gets != 1 || rig.asked != 1 {
			t.Errorf("a true miss: status %s, buildfarm asked %d times, the store %d times", status, rig.gets, rig.asked)
		}
		rig.stored[storedAt(legacyTenant, d)] = result
		if status, got := rig.call(legacyTenant, getResultMethod, lookupOf(d)); status != "0" || !bytes.Equal(got, result) {
			t.Errorf("from the bucket: status %s, %d bytes", status, len(got))
		}
		asked := rig.asked
		if status, _ := rig.call(legacyTenant, getResultMethod, lookupOf(d)); status != "0" || rig.asked != asked {
			t.Errorf("a hit asks the store, or isn't one: status %s", status)
		}
		// Buildfarm has the last word: it doesn't find the files.
		rig.lost[d.hash] = true
		if status, got := rig.call(legacyTenant, getResultMethod, lookupOf(d)); status != "5" || got != nil {
			t.Errorf("without its files: status %s", status)
		}
		if rig.restored.Load() != 1 || rig.without.Load() != 1 {
			t.Errorf("counted %d and %d", rig.restored.Load(), rig.without.Load())
		}
		// Any other failure isn't a miss.
		asked, rig.status = rig.asked, "14"
		if status, _ := rig.call(legacyTenant, getResultMethod, lookupOf(d)); status != "14" || rig.asked != asked {
			t.Errorf("an error: status %s", status)
		}
	})
}

func TestBuildfarmRefusesAResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newKeeperRig(t, false)
		d := rig.action()
		rig.stored[storedAt(legacyTenant, d)] = actionResult(nil)
		rig.transport = roundTrip(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })
		if status, _ := rig.call(legacyTenant, getResultMethod, lookupOf(d)); status != "5" {
			t.Errorf("status %s", status)
		}
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBuildfarmIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newKeeperRig(t, false)
		rig.next = newBuildfarmProxy("buildfarm", roundTrip(func(*http.Request) (*http.Response, error) { return nil, io.EOF }))
		if status, _ := rig.call(legacyTenant, getResultMethod, lookupOf(rig.action())); status != "14" {
			t.Errorf("status %q", status)
		}
	})
}

func TestAStoreThatHangsCostsLittle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newKeeperRig(t, false)
		rig.hang = true
		start := time.Now()
		for range 1000 {
			if status, _ := rig.call(legacyTenant, getResultMethod, lookupOf(rig.action())); status != "5" {
				t.Fatalf("status %s", status)
			}
		}
		if took := time.Since(start); took > rig.limit+100*time.Millisecond {
			t.Errorf("1000 misses took %s", took)
		}
	})
}

func TestNewResultsGoToTheStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newKeeperRig(t, false)
		result := actionResult(nil)
		kept := func(d blobDigest) bool {
			got, ok := rig.stored[storedAt(legacyTenant, d)]
			return ok && bytes.Equal(got, result)
		}
		d := rig.action(property("a", "1"))
		if status, _ := rig.call(legacyTenant, updateResultMethod, updateOf(d, result)); status != "0" || !kept(d) {
			t.Errorf("UpdateActionResult: status %s, kept %t", status, kept(d))
		}
		rig.status = "7"
		d = rig.action(property("a", "2"))
		if rig.call(legacyTenant, updateResultMethod, updateOf(d, result)); kept(d) {
			t.Error("a result that Buildfarm refused is kept")
		}
		rig.status = ""
		for name, c := range map[string]struct {
			response []byte
			want     bool
		}{
			"has run":        {protoBytes(1, result), true},
			"has run, OK":    {join(protoBytes(1, result), protoBytes(3, nil)), true},
			"from the cache": {join(protoBytes(1, result), protoNumber(2, 1)), false},
			"timed out":      {join(protoBytes(1, result), protoBytes(3, protoNumber(1, 4))), false},
			"failed":         {protoBytes(1, join(result, protoNumber(4, 1))), false},
			"no result":      {protoBytes(3, nil), false},
		} {
			rig.results["execute"] = c.response
			d := rig.action(property("case", name))
			if rig.call(legacyTenant, executeMethod, protoBytes(6, d.encode())); kept(d) != c.want {
				t.Errorf("an action that %s: kept %t", name, !c.want)
			}
		}
		// An action that says it must not be cached.
		action := join(testAction(), protoNumber(7, 1))
		d = digestOf(action)
		rig.actions[d.hash] = action
		rig.results["execute"] = protoBytes(1, result)
		if rig.call(legacyTenant, executeMethod, protoBytes(6, d.encode())); kept(d) {
			t.Error("a result that must not be cached is kept")
		}
	})
}

// No tenant gets or stores a result of another's, whichever way it asks.
func TestTenantsDontShareKeptResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, root := range []bool{true, false} {
			rig := newKeeperRig(t, root)
			result := actionResult(nil)
			one := rig.action(property(tenantProperty, "acme/one"))
			rig.results["execute"] = protoBytes(1, result)
			for _, tenant := range []string{"acme/two", legacyTenant} {
				rig.call(tenant, updateResultMethod, updateOf(one, result))
				rig.call(tenant, executeMethod, protoBytes(6, one.encode()))
			}
			if len(rig.stored) != 0 {
				t.Errorf("root %t: others stored %d results for the tenant's action", root, len(rig.stored))
			}
			rig.call("acme/one", updateResultMethod, updateOf(one, result))
			if len(rig.stored) != 1 || rig.stored[storedAt("acme/one", one)] == nil {
				t.Errorf("root %t: the tenant's own result isn't kept", root)
			}
			delete(rig.results, one.hash)
			for _, tenant := range []string{"acme/two", legacyTenant} {
				if status, _ := rig.call(tenant, getResultMethod, lookupOf(one)); status != "5" {
					t.Errorf("root %t: %s gets the result: status %s", root, tenant, status)
				}
			}
			if status, _ := rig.call("acme/one", getResultMethod, lookupOf(one)); status != "0" {
				t.Errorf("root %t: the tenant doesn't get its result: status %s", root, status)
			}
		}
	})
}

// What isn't understood here goes to Buildfarm as it came.
func TestOtherRequestsPass(t *testing.T) {
	var got []byte
	k := makeResultKeeper(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got, _ = io.ReadAll(r.Body) }), nil, "", nil)
	d := digestOf(testAction())
	for what, c := range map[string]struct {
		method string
		body   []byte
	}{
		"a large request":   {getResultMethod, grpcFrame(protoBytes(5, make([]byte, 2*maxGetRequest)))},
		"a larger update":   {updateResultMethod, grpcFrame(updateOf(d, make([]byte, maxUpdateRequest)))},
		"no message":        {getResultMethod, nil},
		"cut short":         {getResultMethod, grpcFrame(lookupOf(d))[:20]},
		"two messages":      {getResultMethod, join(grpcFrame(lookupOf(d)), grpcFrame(lookupOf(d)))},
		"compressed":        {getResultMethod, append([]byte{1}, grpcFrame(lookupOf(d))[1:]...)},
		"a large execution": {executeMethod, grpcFrame(protoBytes(1, []byte(strings.Repeat("x", 2*maxPeek))))},
		"another method":    {reapi + "Execution/WaitExecution", grpcFrame([]byte("x"))},
	} {
		request := httptest.NewRequest(http.MethodPost, "http://grotz"+c.method, bytes.NewReader(c.body))
		request.Header.Set("Content-Type", "application/grpc")
		got = nil
		k.ServeHTTP(httptest.NewRecorder(), request)
		if !bytes.Equal(got, c.body) {
			t.Errorf("%s: %d bytes arrive, not %d", what, len(got), len(c.body))
		}
	}
}

func TestKeepingIsBounded(t *testing.T) {
	k := makeResultKeeper(nil, nil, "", nil)
	for range 100 {
		k.offer(kept{result: make([]byte, 1<<20)})
	}
	if n := len(k.queue); n != maxKeeping>>20 || k.dropped.Load() != int64(100-n) || k.size.Load() != maxKeeping {
		t.Errorf("%d wait, %d dropped", n, k.dropped.Load())
	}
}

func TestNoKeeperWithoutTheStore(t *testing.T) {
	t.Setenv(resultsSocketEnv, "")
	t.Setenv(delegateFdEnv, "5")
	if newResultKeeper(nil, nil, "") != nil {
		t.Error("it runs without results in the store")
	}
	var k *resultKeeper
	k.writeMetrics(io.Discard)
}
