package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const testImage = "0123abcd"

func newTestResults(t *testing.T, s *store) *resultStore {
	t.Helper()
	s.results = newResultStore(s, testImage)
	s.results.sweep = 10 * time.Millisecond
	return s.results
}

// actionResult encodes an ActionResult with these files, and a directory for each tree.
func actionResult(files []digest, trees ...digest) []byte {
	var out []byte
	for _, d := range files {
		out = append(out, protoBytes(2, join(protoBytes(1, []byte("out")), protoBytes(2, digestMessage(d))))...)
	}
	for _, d := range trees {
		out = append(out, protoBytes(3, join(protoBytes(1, []byte("dir")), protoBytes(3, digestMessage(d))))...)
	}
	return append(out, protoBytes(9, protoBytes(1, []byte("worker")))...)
}

// testTree encodes a Tree with one file in its root and one in a child.
func testTree(root, child digest) []byte {
	directory := func(d digest) []byte {
		return protoBytes(1, join(protoBytes(1, []byte("f")), protoBytes(2, digestMessage(d)), protoNumber(4, 1)))
	}
	return join(protoBytes(1, directory(root)), protoBytes(2, directory(child)))
}

func storeBlob(t *testing.T, s *store, size int) digest {
	t.Helper()
	data, d := blob(size)
	putFile(t, s, data, hex.EncodeToString(d.hash[:]))
	return d
}

func mustKey(t *testing.T, r *resultStore, tenant string, action digest) string {
	t.Helper()
	key, ok := r.key(tenant, action)
	if !ok {
		t.Fatalf("no key for %s", tenant)
	}
	return key
}

// A result is in the bucket only after each of its files, those in its directories too.
func TestResultWaitsForItsFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		file1, inRoot, inChild := storeBlob(t, s, 1000), storeBlob(t, s, 1001), storeBlob(t, s, 1002)
		tree := testTree(inRoot, inChild)
		treeDigest := digestOfBytes(tree)
		putFile(t, s, tree, hex.EncodeToString(treeDigest.hash[:]))
		_, action := blob(100)
		key := mustKey(t, r, "acme/one", action)
		result := actionResult([]digest{file1}, treeDigest)
		close(s.checked)
		r.start()
		if !r.offer(key, result) {
			t.Fatal("the result isn't taken")
		}
		for _, d := range []digest{file1, treeDigest, inRoot, inChild} {
			time.Sleep(time.Second)
			if server.get(key) != nil {
				t.Fatalf("the result is in the bucket before %x", d.hash[:4])
			}
			if !r.idle() {
				t.Error("a stop would wait for a result that waits for its files")
			}
			s.copyOnce(file{hash: d.hash}, nil)
		}
		time.Sleep(time.Second)
		if got := r.look(context.Background(), key); !bytes.Equal(got, result) {
			t.Errorf("got %d bytes back", len(got))
		}
		if len(r.waiting) != 0 || r.size != 0 {
			t.Errorf("%d results still wait, with %d bytes", len(r.waiting), r.size)
		}
	})
}

// The bucket was emptied: nothing that the old journal says may let a result go.
func TestResultWaitsForTheJournalsCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		_, gone := blob(1000)
		s.journal.add(gone.hash, time.Time{})
		_, action := blob(100)
		key := mustKey(t, r, legacyTenant, action)
		r.offer(key, actionResult([]digest{gone}))
		server.hook(func(http.ResponseWriter, *http.Request) bool { time.Sleep(50 * time.Millisecond); return true })
		r.start()
		startWithoutWatch(s)
		time.Sleep(5 * time.Second)
		if server.get(key) != nil {
			t.Error("a result was stored without its file")
		}
	})
}

func TestResultsOfOthersAreMisses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		_, action := blob(100)
		result := actionResult(nil)
		day := journalDay(time.Time{})
		one := mustKey(t, r, "acme/one", action)
		server.set(one, sealResult(one, day, result))
		if got := r.look(context.Background(), one); !bytes.Equal(got, result) {
			t.Fatal("not found")
		}
		other := newResultStore(s, "another image")
		two, legacy := mustKey(t, r, "acme/two", action), mustKey(t, r, legacyTenant, action)
		for what, key := range map[string]string{
			"another tenant": two, "the shared key": legacy, "another image": mustKey(t, other, "acme/one", action),
		} {
			if r.look(context.Background(), key) != nil {
				t.Errorf("%s gets it", what)
			}
			// Not even if somebody copies the object there.
			server.set(key, server.get(one))
			if r.look(context.Background(), key) != nil {
				t.Errorf("%s gets a copy", what)
			}
		}
		for _, tenant := range []string{"", "x", "../..", "../one", "acme/..", "./one", "acme/one/two", "acme/one\n"} {
			if key, ok := r.key(tenant, action); ok {
				t.Errorf("the tenant %q has the key %s", tenant, key)
			}
		}
	})
}

func TestWhatIsNoResultIsAMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		_, action := blob(100)
		_, output := blob(10)
		key := mustKey(t, r, legacyTenant, action)
		day := journalDay(time.Time{})
		good := sealResult(key, day, actionResult([]digest{output}))
		flipped := bytes.Clone(good)
		flipped[len(flipped)-1] ^= 1
		older := bytes.Clone(good)
		older[len(resultMark)+1]++
		for what, object := range map[string][]byte{
			"nothing": {}, "a page": []byte("<html>sorry</html>"), "cut short": good[:len(good)-1], "only a head": good[:resultHead-1],
			"a changed byte": flipped, "another day": older,
			"no protocol buffer": sealResult(key, day, []byte{0xff, 0xff, 0xff}),
			"a failed action":    sealResult(key, day, join(actionResult(nil), protoNumber(4, 1))),
			"too large":          sealResult(key, day, join(actionResult(nil), protoBytes(5, make([]byte, maxResult)))),
		} {
			server.set(key, object)
			if r.look(context.Background(), key) != nil {
				t.Errorf("%s is given out", what)
			}
		}
		server.set(key, good)
		if r.look(context.Background(), key) == nil {
			t.Error("the good one isn't given out")
		}
		if s.breaker.isOpen() {
			t.Error("the breaker opened")
		}
	})
}

// A result counts for no longer than its oldest file, whenever it was stored itself.
func TestResultGoesWithItsOldestFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const days = 10
		_, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		s.expireDays = days
		r := newTestResults(t, s)
		r.sweep = 10 * time.Minute // a month goes by
		close(s.checked)
		r.start()
		_, old := blob(1000)
		_, young := blob(1000)
		start := time.Now()
		s.journal.add(old.hash, time.Time{})
		time.Sleep(4 * 24 * time.Hour)
		s.journal.add(young.hash, time.Time{})
		_, action := blob(100)
		key := mustKey(t, r, legacyTenant, action)
		r.offer(key, actionResult([]digest{young, old}))
		time.Sleep(time.Hour)
		for range 30 * 24 {
			time.Sleep(time.Hour)
			there := r.look(context.Background(), key) != nil
			age := time.Since(start)
			if there && age > (days-1)*24*time.Hour {
				t.Fatalf("still given out when its file is %s old", age)
			}
			if !there && age < (days-2)*24*time.Hour {
				t.Fatalf("gone when its file is %s old", age)
			}
		}
		// A file that will be copied again soon isn't there for long enough.
		_, late := blob(100)
		lateKey := mustKey(t, r, legacyTenant, late)
		r.offer(lateKey, actionResult([]digest{old}))
		time.Sleep(time.Hour)
		if r.look(context.Background(), lateKey) != nil {
			t.Error("stored with a file that is about to go")
		}
	})
}

func TestResultLookupHasALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		var wait atomic.Int64
		server.hook(func(w http.ResponseWriter, r *http.Request) bool {
			select {
			case <-time.After(time.Duration(wait.Load())):
			case <-r.Context().Done():
				return false
			}
			return true
		})
		_, action := blob(100)
		key := mustKey(t, r, legacyTenant, action)
		look := func() time.Duration {
			start := time.Now()
			if r.look(context.Background(), key) != nil {
				t.Error("found")
			}
			return time.Since(start)
		}
		wait.Store(int64(time.Hour))
		for range breakerFailures {
			if took := look(); took > 310*time.Millisecond {
				t.Errorf("a lookup took %s", took)
			}
		}
		asked := server.count(http.MethodGet)
		for range 1000 {
			if took := look(); took != 0 {
				t.Fatalf("a lookup after %d that were too slow took %s", breakerFailures, took)
			}
		}
		if server.count(http.MethodGet) != asked {
			t.Error("the bucket was asked")
		}
		if s.breaker.isOpen() {
			t.Error("slow results keep the files from being read")
		}
		wait.Store(0)
		time.Sleep(r.pause)
		look()
		if server.count(http.MethodGet) != asked+1 {
			t.Error("the pause doesn't end")
		}
		s.breaker.open(callGet, errSlow)
		look()
		if server.count(http.MethodGet) != asked+1 {
			t.Error("asked while the breaker is open")
		}
	})
}

// A caller that leaves says nothing of the bucket.
func TestResultLookupAbandoned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		server.hook(func(_ http.ResponseWriter, r *http.Request) bool { <-r.Context().Done(); return false })
		for range 3 * breakerFailures {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			r.look(ctx, "ac/x")
			cancel()
		}
		if r.paused() || s.breaker.isOpen() {
			t.Error("the bucket isn't asked any more")
		}
	})
}

func TestResultFiles(t *testing.T) {
	_, a := blob(10)
	_, b := blob(20)
	empty := digest{}
	files, trees, err := resultFiles(join(actionResult([]digest{a, empty}, b), protoBytes(6, digestMessage(b)), protoBytes(8, nil)))
	if err != nil || len(files) != 2 || files[0] != a || files[1] != b || len(trees) != 1 || trees[0] != b {
		t.Errorf("got %v, %v, %v", files, trees, err)
	}
	for what, result := range map[string][]byte{
		"a file without a digest":     protoBytes(2, protoBytes(1, []byte("out"))),
		"a directory without a tree":  protoBytes(3, protoBytes(1, []byte("dir"))),
		"a directory in another form": protoBytes(3, join(protoBytes(3, digestMessage(a)), protoBytes(5, digestMessage(b)))),
		"another hash function":       protoBytes(6, join(protoBytes(1, []byte(strings.Repeat("a", 40))), protoNumber(2, 5))),
		"stdout twice":                join(protoBytes(6, digestMessage(a)), protoBytes(6, digestMessage(b))),
		"a failed action":             protoNumber(4, 1),
		"a file that is a number":     protoNumber(2, 1),
		"cut short":                   actionResult([]digest{a})[:20],
	} {
		if _, _, err := resultFiles(result); err == nil {
			t.Errorf("%s is taken", what)
		}
	}
}

func TestResultsWaitingAreBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		close(s.checked)
		_, never := blob(1000)
		large := join(actionResult([]digest{never}), protoBytes(5, make([]byte, 3<<20)))
		taken := 0
		for range 100 {
			_, action := blob(100)
			if r.offer(mustKey(t, r, legacyTenant, action), large) {
				taken++
			}
		}
		if taken == 0 || taken == 100 || r.size > maxWaiting {
			t.Errorf("%d results wait, with %d bytes", taken, r.size)
		}
		go r.sweeps()
		time.Sleep(r.patience + time.Second)
		if n, size := waitingNow(r); n != 0 || size != 0 {
			t.Errorf("%d results wait for ever, with %d bytes", n, size)
		}
	})
}

// A result of a few kilobytes that names a Tree again and again costs no more than one that names it once.
func TestResultReadsEachTreeOnce(t *testing.T) {
	_, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	r := newTestResults(t, s)
	_, one := blob(100)
	_, two := blob(200)
	content := testTree(one, two)
	tree := digestOfBytes(content)
	if err := os.WriteFile(filepath.Join(s.dir, file{hash: tree.hash}.name()), content, 0o600); err != nil {
		t.Fatal(err)
	}
	_, action := blob(100)
	key := mustKey(t, r, legacyTenant, action)
	again := make([]digest, 20_000)
	for i := range again {
		again[i] = tree
	}
	if !r.offer(key, actionResult(nil, again...)) {
		t.Fatal("refused")
	}
	if n := len(r.waiting[key].files); n != 3 {
		t.Errorf("it waits for %d files, not for the Tree and its two", n)
	}
	// Different ones have one limit together.
	half := digest{tree.hash, maxTree/2 + 1}
	if !r.offer(key, actionResult(nil, half)) {
		t.Error("one is refused")
	}
	if r.offer(key, actionResult(nil, half, digest{tree.hash, maxTree/2 + 2})) {
		t.Error("two that are too large together are taken")
	}
}

// waitingNow is how many results wait, and their bytes.
func waitingNow(r *resultStore) (int, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.waiting), r.size
}

func TestResultUploadIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		close(s.checked)
		r.start()
		var fails atomic.Int32
		fails.Store(2)
		server.hook(func(w http.ResponseWriter, r *http.Request) bool {
			if fails.Add(-1) < 0 {
				return true
			}
			w.WriteHeader(http.StatusInternalServerError)
			return false
		})
		_, action := blob(100)
		key := mustKey(t, r, legacyTenant, action)
		r.offer(key, actionResult(nil))
		time.Sleep(time.Second)
		if server.get(key) == nil {
			t.Error("it was given up")
		}
		fails.Store(3)
		_, action = blob(100)
		r.offer(mustKey(t, r, legacyTenant, action), actionResult(nil))
		time.Sleep(time.Second)
		if n, _ := waitingNow(r); n != 0 || r.uploadErrors.Load() != 1 {
			t.Errorf("%d still wait", n)
		}
	})
}

// What a stop can still bring to the bucket, it does.
func TestStopStoresResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		r.start()
		startWithoutWatch(s)
		server.hook(func(http.ResponseWriter, *http.Request) bool { time.Sleep(100 * time.Millisecond); return true })
		d := storeBlob(t, s, 1000)
		_, action := blob(100)
		key := mustKey(t, r, legacyTenant, action)
		r.offer(key, actionResult([]digest{d}))
		s.offer(hex.EncodeToString(d.hash[:]))
		s.stop(flushLimit)
		if server.get(d.key()) == nil || server.get(key) == nil {
			t.Error("the stop lost the file or its result")
		}
	})
}

func TestResultStoreHTTP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		close(s.checked)
		r.start()
		_, action := blob(100)
		name := strings.TrimPrefix(action.key(), "cas/")
		call := func(method, path string, body []byte) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			request := httptest.NewRequest(method, "http://store/", bytes.NewReader(body))
			request.URL.Path = path
			r.ServeHTTP(w, request)
			return w
		}
		if got := call(http.MethodPut, "/ac/acme/one/"+name, actionResult(nil)).Code; got != http.StatusAccepted {
			t.Errorf("PUT: %d", got)
		}
		time.Sleep(time.Second)
		if got := call(http.MethodGet, "/ac/acme/one/"+name, nil); got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), actionResult(nil)) {
			t.Errorf("GET: %d", got.Code)
		}
		for path, want := range map[string]int{
			"/ac/acme/two/" + name: http.StatusNotFound, "/ac/legacy/" + name: http.StatusNotFound,
			"/ac/acme/two/../one/" + name: http.StatusBadRequest, "/ac/../" + name: http.StatusBadRequest,
			"/ac/acme/one/x": http.StatusBadRequest, "/blob/x": http.StatusNotFound, "/ac/": http.StatusNotFound,
		} {
			if got := call(http.MethodGet, path, nil).Code; got != want {
				t.Errorf("GET %s: %d", path, got)
			}
		}
		if got := call(http.MethodPut, "/ac/acme/one/"+name, []byte{0xff}).Code; got != http.StatusUnprocessableEntity {
			t.Errorf("PUT of no result: %d", got)
		}
		var out strings.Builder
		s.writeMetrics(&out)
		for _, line := range []string{
			`grotz_store_results_asked_total{answer="hit"} 1`, `grotz_store_result_uploads_total{result="ok"} 1`,
			"grotz_store_results_waiting 0", `grotz_store_seconds_count{call="result"} 1`, `grotz_store_results_asked_total{answer="unlisted"} 2`,
		} {
			if !strings.Contains(out.String(), line+"\n") {
				t.Errorf("no %q in\n%s", line, out.String())
			}
		}
	})
}

func TestReadImageID(t *testing.T) {
	name := filepath.Join(t.TempDir(), "image-id")
	if _, err := readImageID(name); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no file: %v", err)
	}
	if err := os.WriteFile(name, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readImageID(name); err == nil {
		t.Error("an empty file names an image")
	}
	if err := os.WriteFile(name, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, err := readImageID(name); err != nil || !strings.HasPrefix(id, "ba7816bf") {
		t.Errorf("got %q, %v", id, err)
	}
}

func digestOfBytes(data []byte) digest { return digest{sha256.Sum256(data), int64(len(data))} }

// A build waits for no question about a result that the bucket doesn't have, once its names are listed.
func TestResultsAreListed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		r := newTestResults(t, s)
		close(s.checked)
		put := func(tenant string) string {
			_, action := blob(100)
			key := mustKey(t, r, tenant, action)
			server.set(key, sealResult(key, journalDay(time.Time{}), actionResult(nil)))
			return key
		}
		var keys []string
		for range 2500 {
			keys = append(keys, put("acme/one"))
		}
		_, nobodys := blob(100)
		missing := mustKey(t, r, "acme/one", nobodys)
		look := func(key string) (found bool, asked int) {
			before := server.count(http.MethodGet)
			found = r.look(context.Background(), key) != nil
			return found, server.count(http.MethodGet) - before
		}
		var fail atomic.Bool
		fail.Store(true)
		server.hook(func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/blobs" && fail.Load() && r.URL.Query().Has("continuation-token") {
				w.WriteHeader(http.StatusInternalServerError)
				return false
			}
			return true
		})
		r.start()
		time.Sleep(time.Second)
		// Half a list says nothing of what isn't in it.
		if _, asked := look(missing); asked != 1 {
			t.Errorf("asked %d times with half a list", asked)
		}
		for _, key := range keys {
			if found, _ := look(key); !found {
				t.Fatal("a result isn't found while the list isn't whole")
			}
		}
		fail.Store(false)
		time.Sleep(r.listAgain)
		if found, asked := look(missing); found || asked != 0 {
			t.Errorf("a result that isn't there: asked %d times", asked)
		}
		for _, key := range keys {
			if found, _ := look(key); !found {
				t.Fatal("a listed result isn't found")
			}
		}
		if got := server.count("LIST"); got != 2+3 {
			t.Errorf("%d parts were asked for", got)
		}
		// What this store uploads it knows, and what is gone it asks for once.
		r.offer(missing, actionResult(nil))
		time.Sleep(time.Second)
		if found, _ := look(missing); !found {
			t.Error("its own new result isn't found")
		}
		server.set(missing, nil)
		for want := 1; want >= 0; want-- {
			if found, asked := look(missing); found || asked != want {
				t.Errorf("a result that is gone: asked %d times, not %d", asked, want)
			}
		}
	})
}
