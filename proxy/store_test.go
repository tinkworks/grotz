package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTestStore has short limits. Nothing runs until start.
func newTestStore(t *testing.T, bucket *s3Bucket) *store {
	t.Helper()
	dir := t.TempDir()
	return newTestStoreAt(t, bucket, filepath.Join(dir, "cache"), filepath.Join(dir, "uploaded"))
}

func newTestStoreAt(t *testing.T, bucket *s3Bucket, cache, journal string) *store {
	t.Helper()
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	s := newStore(bucket, cache, journal)
	s.headLimit, s.batchLimit, s.idleLimit = 200*time.Millisecond, 200*time.Millisecond, 200*time.Millisecond
	s.scanDelay, s.scanEvery = 10*time.Millisecond, 50*time.Millisecond
	s.breaker.first, s.breaker.most = 20*time.Millisecond, 50*time.Millisecond
	t.Cleanup(s.cancel)
	return s
}

func blob(size int) ([]byte, digest) {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(rand.Uint32())
	}
	return data, digest{sha256.Sum256(data), int64(size)}
}

func readAll(s *store, d digest, offset int64) ([]byte, error) {
	r, err := s.open(context.Background(), d, offset)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// putFile stores a file as the worker does: under another name first.
func putFile(t *testing.T, s *store, data []byte, name string) {
	t.Helper()
	temporary := filepath.Join(s.dir, name+".6f1c1c9a-0000-4000-8000-000000000000")
	if err := errors.Join(os.WriteFile(temporary, data, 0o444), os.Rename(temporary, filepath.Join(s.dir, name))); err != nil {
		t.Fatal(err)
	}
}

func soon(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("not in 5 s: %s", what)
}

func TestStoreReads(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	for _, size := range []int{1, 1000, wholeBlob, wholeBlob + 1, 9<<20 + 7} {
		data, d := blob(size)
		if _, err := readAll(s, d, 0); !errors.Is(err, errNoObject) {
			t.Errorf("%d bytes, not there: %v", size, err)
		}
		s.bad.drop(d)
		server.set(d.key(), data)
		for _, offset := range []int64{0, int64(size) / 2, int64(size)} {
			if got, err := readAll(s, d, offset); err != nil || !bytes.Equal(got, data[offset:]) {
				t.Errorf("%d bytes from %d: %d bytes, %v", size, offset, len(got), err)
			}
		}
		if !s.journal.has(d.hash, 0) {
			t.Errorf("%d bytes: would be copied back", size)
		}
	}
}

// What doesn't have its hash never arrives whole and isn't called present, though a HEAD finds it. It is
// not deleted: the next copy replaces it, and a late reader of the wrong one must not remove that.
func TestStoreCorrupt(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	for _, size := range []int{1000, wholeBlob + 100_000} {
		for _, change := range []string{"a byte", "cut short"} {
			data, d := blob(size)
			wrong := bytes.Clone(data)
			wrong[size-1] ^= 1
			if change == "cut short" {
				wrong = wrong[:size-1]
			}
			server.set(d.key(), wrong)
			s.present.add(d)
			s.journal.add(d.hash, time.Time{})
			got, err := readAll(s, d, 0)
			if err == nil || len(got) >= size || size <= wholeBlob && len(got) > 0 {
				t.Errorf("%d bytes, %s: gave out %d, %v", size, change, len(got), err)
			}
			if server.count(http.MethodDelete) != 0 {
				t.Errorf("%d bytes, %s: deleted", size, change)
			}
			if missing := s.missing(context.Background(), []digest{d}); !missing[0] {
				t.Errorf("%d bytes, %s: present", size, change)
			}
			if s.journal.has(d.hash, 0) {
				t.Errorf("%d bytes, %s: would not be copied again", size, change)
			}
			putFile(t, s, data, hex.EncodeToString(d.hash[:]))
			s.copyOnce(file{hash: d.hash})
			if got, err := readAll(s, d, 0); err != nil || !bytes.Equal(got, data) || s.missing(context.Background(), []digest{d})[0] {
				t.Errorf("%d bytes, %s: copied again, and then %v", size, change, err)
			}
		}
	}
	if n := s.count.corrupt.Load(); n != 4 {
		t.Errorf("counted %d corrupt blobs", n)
	}
}

// A connection that ends or stands still on the way is taken up where it was.
func TestStoreResumes(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	data, d := blob(wholeBlob * 2)
	server.set(d.key(), data)
	var calls atomic.Int64
	server.hook(func(w http.ResponseWriter, r *http.Request) bool {
		n := calls.Add(1)
		if n > 2 {
			return true
		}
		var from int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); err == nil {
			w.Header().Set("Content-Length", fmt.Sprint(len(data)-from))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		}
		_, _ = w.Write(data[from : from+1<<20])
		_ = http.NewResponseController(w).Flush()
		if n == 2 {
			<-r.Context().Done() // stands still until the store leaves
		}
		panic(http.ErrAbortHandler)
	})
	if got, err := readAll(s, d, 0); err != nil || !bytes.Equal(got, data) {
		t.Errorf("%d bytes, %v", len(got), err)
	}
	if calls.Load() != 3 {
		t.Errorf("%d calls", calls.Load())
	}
}

// Thousands at once: few at a time, in the time there is, and only what is there is present.
func TestStoreMissingMany(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	s.headLimit, s.batchLimit = 2*time.Second, 2*time.Second // a busy machine is not a bucket that fails
	var now, most atomic.Int64
	server.hook(func(http.ResponseWriter, *http.Request) bool {
		n := now.Add(1)
		defer now.Add(-1)
		for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
		}
		time.Sleep(10 * time.Millisecond)
		return true
	})
	var digests []digest
	for i := range 4000 {
		data, d := blob(20)
		if i%2 == 0 {
			server.set(d.key(), data)
		}
		digests = append(digests, d)
	}
	began := time.Now()
	wrong, unasked := 0, 0
	for i, missing := range s.missing(context.Background(), digests) {
		if !missing && i%2 == 1 {
			wrong++
		}
		if missing && i%2 == 0 {
			unasked++
		}
	}
	took := time.Since(began)
	t.Logf("4000 in %v, %d present ones not asked, at most %d at once", took, unasked, most.Load())
	if wrong > 0 || took > s.batchMost+time.Second || most.Load() > int64(cap(s.heads)) {
		t.Errorf("%d wrong, %v, %d at once", wrong, took, most.Load())
	}
	// What is present is remembered.
	before := server.count(http.MethodHead)
	if s.missing(context.Background(), digests[:1])[0] || server.count(http.MethodHead) != before {
		t.Error("asked again, or forgotten")
	}
	// An object of another size isn't the blob.
	_, d := blob(50)
	server.set(d.key(), []byte("short"))
	if !s.missing(context.Background(), []digest{d})[0] {
		t.Error("present with another size")
	}
}

// However the bucket fails, questions and reads end soon with "missing", and after a few failures at
// once. When it works again, so does the store.
func TestStoreBucketFails(t *testing.T) {
	data, d := blob(1000)
	large, l := blob(wholeBlob + 1)
	for name, fail := range map[string]func(w http.ResponseWriter, r *http.Request) bool{
		"hangs": func(_ http.ResponseWriter, r *http.Request) bool {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return false
		},
		"hangs after the headers": func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusInternalServerError)
				return false
			}
			w.Header().Set("Content-Length", "1000")
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return false
		},
		"errors": func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusServiceUnavailable)
			return false
		},
		"refuses the key": func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusForbidden)
			return false
		},
		"cuts": func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) },
	} {
		t.Run(name, func(t *testing.T) {
			server, bucket := newBucketServer(t)
			s := newTestStore(t, bucket)
			server.set(d.key(), data)
			server.set(l.key(), large)
			go s.breaker.run(s.ctx)
			server.hook(fail)
			began := time.Now()
			for range 20 {
				if !s.missing(context.Background(), []digest{d})[0] {
					t.Fatal("present")
				}
				for _, d := range []digest{d, l} {
					if got, err := readAll(s, d, 0); err == nil || int64(len(got)) >= d.size {
						t.Fatalf("read %d bytes, %v", len(got), err)
					}
					s.bad.drop(d) // as if each round were for other blobs
				}
			}
			if took := time.Since(began); took > 3*time.Second {
				t.Errorf("20 rounds took %v", took)
			}
			if s.breaker.opens.Load() == 0 {
				t.Error("the breaker never opened")
			}
			server.hook(nil)
			s.bad.drop(d)
			soon(t, "present again", func() bool { return !s.missing(context.Background(), []digest{d})[0] })
			if got, err := readAll(s, d, 0); err != nil || !bytes.Equal(got, data) {
				t.Errorf("after that: %v", err)
			}
		})
	}
}

// A blob that couldn't be read isn't called present, though a HEAD finds it.
func TestStoreUnreadableIsMissing(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	data, d := blob(1000)
	server.set(d.key(), data)
	server.hook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusInternalServerError)
			return false
		}
		return true
	})
	if s.missing(context.Background(), []digest{d})[0] {
		t.Fatal("missing at first")
	}
	if _, err := readAll(s, d, 0); err == nil {
		t.Fatal("read")
	}
	if !s.missing(context.Background(), []digest{d})[0] {
		t.Error("still present")
	}
}

// trickle has a server send every object at a rate, in bytes a second.
func trickle(server *bucketServer, rate int) {
	server.hook(func(w http.ResponseWriter, r *http.Request) bool {
		data := server.get(strings.TrimPrefix(r.URL.Path, "/blobs/"))
		if r.Method != http.MethodGet || data == nil {
			return true
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		began := time.Now()
		for sent := 0; sent < len(data) && r.Context().Err() == nil; {
			part := data[sent:min(len(data), sent+max(1, rate/100))]
			_, _ = w.Write(part)
			_ = http.NewResponseController(w).Flush()
			sent += len(part)
			time.Sleep(time.Until(began.Add(time.Duration(sent) * time.Second / time.Duration(rate))))
		}
		return false
	})
}

// A bucket that sends a little all the time never stands still. Below the least rate its blobs are missing
// soon all the same, and the breaker opens; above it they are read.
func TestStoreTrickles(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	s.slack = 600 * time.Millisecond
	// A busy machine is not a bucket that fails.
	s.headLimit, s.batchLimit, s.idleLimit = 2*time.Second, 2*time.Second, 2*time.Second
	trickle(server, 16*minRate)
	for _, size := range []int{wholeBlob, wholeBlob + 1<<20} {
		data, d := blob(size)
		server.set(d.key(), data)
		if got, err := readAll(s, d, 0); err != nil || !bytes.Equal(got, data) {
			t.Errorf("above the rate, %d bytes: %d, %v", size, len(got), err)
		}
	}
	if s.count.readErrors.Load() != 0 {
		t.Errorf("above the rate: %d errors", s.count.readErrors.Load())
	}
	trickle(server, minRate/4)
	reads := 0
	for ; reads < breakerFailures && !s.breaker.isOpen(); reads++ { // a read can count as two failures
		data, d := blob(wholeBlob + reads - 1)
		server.set(d.key(), data)
		if s.missing(context.Background(), []digest{d})[0] {
			t.Fatal("missing at first")
		}
		began := time.Now()
		if got, err := readAll(s, d, 0); err == nil {
			t.Errorf("below the rate, %d bytes: %d, %v", d.size, len(got), err)
		}
		if took := time.Since(began); took > 4*time.Second {
			t.Errorf("below the rate: took %v", took)
		}
		if !s.missing(context.Background(), []digest{d})[0] {
			t.Error("below the rate: still present")
		}
	}
	if n := s.count.readErrors.Load(); n != int64(reads) || !s.breaker.isOpen() {
		t.Errorf("below the rate: %d errors in %d reads, breaker open: %v", n, reads, s.breaker.isOpen())
	}
}

// A fast start is no credit for a trickle after it.
func TestStoreTricklesLater(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	s.slack = 300 * time.Millisecond
	data, d := blob(40 << 20)
	server.hook(func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = w.Write(data[:39<<20])
		for i := 39 << 20; r.Context().Err() == nil; i++ {
			_, _ = w.Write(data[i : i+1])
			_ = http.NewResponseController(w).Flush()
			time.Sleep(20 * time.Millisecond)
		}
		return false
	})
	began := time.Now()
	if _, err := readAll(s, d, 0); err == nil {
		t.Error("read")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("took %v", took)
	}
}

// A caller that leaves says nothing of the bucket, unless it had waited for it for long: the worker gives up
// on inputs that take a minute, and would be promised the same blob again.
func TestStoreCallerLeaves(t *testing.T) {
	for _, size := range []int{1000, wholeBlob + 1} {
		for _, patience := range []time.Duration{time.Minute, 50 * time.Millisecond} {
			server, bucket := newBucketServer(t)
			s := newTestStore(t, bucket)
			s.patience, s.idleLimit = patience, time.Minute
			data, d := blob(size)
			server.set(d.key(), data)
			server.hook(func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet {
					<-r.Context().Done()
				}
				return true
			})
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			time.AfterFunc(150*time.Millisecond, cancel)
			r, err := s.open(ctx, d, 0)
			if err == nil {
				_, err = io.ReadAll(r)
				r.Close()
			}
			if err == nil {
				t.Fatal("read")
			}
			gaveUp := patience < time.Second
			if got := s.count.readErrors.Load() == 1; got != gaveUp {
				t.Errorf("%d bytes, patience %v: counted: %v", size, patience, got)
			}
			if got := s.missing(context.Background(), []digest{d})[0]; got != gaveUp {
				t.Errorf("%d bytes, patience %v: missing: %v", size, patience, got)
			}
			if s.breaker.failures[callGet] != 0 {
				t.Errorf("%d bytes: the breaker counts a caller that left", size)
			}
		}
	}
}

// Callers that don't take their blobs hold no more memory than there are places, and keep nobody waiting.
func TestStoreSlowCallers(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	s.holdLimit = 20 * time.Millisecond
	s.idleLimit = 5 * time.Second // the test's own server is busy
	s.slack = 10 * time.Second
	data, d := blob(wholeBlob)
	server.set(d.key(), data)
	heap := func() int64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	before := heap()
	const callers = 300
	readers := make([]io.ReadCloser, callers)
	var wait sync.WaitGroup
	for i := range readers {
		wait.Go(func() {
			r, err := s.open(context.Background(), d, 0)
			if err != nil {
				t.Error(err)
				return
			}
			readers[i] = r
			_, _ = io.ReadFull(r, make([]byte, 1000))
		})
	}
	wait.Wait()
	if t.Failed() {
		t.FailNow()
	}
	if held := heap() - before; held > int64(cap(s.large)*wholeBlob+callers*128<<10) {
		t.Errorf("%d callers hold %d MiB", callers, held>>20)
	}
	began := time.Now()
	if got, err := readAll(s, d, 0); err != nil || !bytes.Equal(got, data) || time.Since(began) > 3*time.Second {
		t.Errorf("one more: %d bytes, %v, %v", len(got), err, time.Since(began))
	}
	for _, r := range readers {
		r.Close()
		r.Close()
	}
	if len(s.large) != 0 {
		t.Errorf("%d places are still taken", len(s.large))
	}
	if s.bad.has(d) {
		t.Error("callers that left made it missing")
	}
}

// Without a place a blob goes through as it comes, and is checked all the same.
func TestStoreNoPlace(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	s.small, s.holdLimit = make(chan struct{}), time.Millisecond // never free
	g, call := startDelegate(t, s)
	data, d := blob(200_000)
	server.set(d.key(), data)
	if got, err := readAll(s, d, 100); err != nil || !bytes.Equal(got, data[100:]) {
		t.Errorf("%d bytes, %v", len(got), err)
	}
	for _, size := range []int{10, 3000, 200_000} {
		wrong, d := blob(size)
		wrong[size-1] ^= 1
		server.set(d.key(), wrong)
		if status, _ := call(delegateRead, readRequest(d, 0)); status != "5" && status != "10" {
			t.Errorf("%d corrupt bytes: %s", size, status)
		}
		if g.storeErrors.Load() != 0 {
			t.Errorf("%d corrupt bytes: the delegate takes the store for gone", size)
		}
		if !s.missing(context.Background(), []digest{d})[0] {
			t.Errorf("%d corrupt bytes: present", size)
		}
	}
}

// A question with a wrong size doesn't make a file be copied again, and an object of a wrong size does.
func TestStoreWrongSize(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	data, d := blob(1000)
	putFile(t, s, data, hex.EncodeToString(d.hash[:])+"_exec")
	s.copyOnce(file{hash: d.hash})
	s.present.drop(d)
	wrong := digest{d.hash, 999}
	if !s.missing(context.Background(), []digest{wrong})[0] {
		t.Error("the wrong size is present")
	}
	if _, err := readAll(s, wrong, 0); err == nil {
		t.Error("the wrong size was read")
	}
	if !s.journal.has(d.hash, 0) {
		t.Error("a wrong question has the file copied again")
	}
	server.set(d.key(), data[:999])
	if !s.missing(context.Background(), []digest{d})[0] || s.journal.has(d.hash, 0) {
		t.Error("an object of the wrong size stays")
	}
	s.copyOnce(file{hash: d.hash})
	if !bytes.Equal(server.get(d.key()), data) || s.missing(context.Background(), []digest{d})[0] {
		t.Error("it wasn't replaced")
	}
	server.set(d.key(), nil)
	s.present.drop(d)
	if !s.missing(context.Background(), []digest{d})[0] || s.journal.has(d.hash, 0) {
		t.Error("a lost object isn't copied again")
	}
}

// A read that is refused while the breaker is open is remembered too, past the moment when it closes.
func TestStoreReadWhileOpen(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	data, d := blob(100)
	server.set(d.key(), data)
	if s.missing(context.Background(), []digest{d})[0] {
		t.Fatal("missing at first")
	}
	for range breakerFailures {
		s.breaker.fail(callGet, errNoObject)
	}
	if _, err := readAll(s, d, 0); err == nil {
		t.Fatal("read while the breaker is open")
	}
	go s.breaker.run(s.ctx)
	soon(t, "the breaker closes", func() bool { return !s.breaker.isOpen() })
	if !s.missing(context.Background(), []digest{d})[0] {
		t.Error("present again")
	}
}

// A blob that was read counts from when it was stored, not from today.
func TestStoreReadKeepsAge(t *testing.T) {
	for _, size := range []int{100, wholeBlob + 1} {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		data, d := blob(size)
		server.hook(func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Length", fmt.Sprint(size))
			w.Header().Set("Last-Modified", time.Now().Add(-8*24*time.Hour).UTC().Format(http.TimeFormat))
			_, _ = w.Write(data)
			return false
		})
		if _, err := readAll(s, d, 0); err != nil {
			t.Fatal(err)
		}
		if !s.journal.has(d.hash, 0) || s.journal.has(d.hash, 10) {
			t.Errorf("%d bytes: its file isn't copied again in time", size)
		}
	}
}

func TestStoreExpire(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	s.expireDays = 10
	server.hook(func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Length", "5")
		age := 8 * 24 * time.Hour
		if strings.HasSuffix(r.URL.Path, "-6") {
			w.Header().Set("Content-Length", "6")
			age = 9*24*time.Hour + time.Hour
		}
		w.Header().Set("Last-Modified", time.Now().Add(-age).UTC().Format(http.TimeFormat))
		return false
	})
	_, young := blob(5)
	_, old := blob(6)
	if got := s.missing(context.Background(), []digest{young, old}); got[0] || !got[1] {
		t.Errorf("missing = %v", got)
	}
	if s.journal.has(young.hash, 10) {
		t.Error("a file past half the time isn't copied again")
	}
}

func TestStoreCopies(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	before, b := blob(100) // there when the store starts
	putFile(t, s, before, hex.EncodeToString(b.hash[:]))
	s.start()
	soon(t, "the file of before", func() bool { return server.get(b.key()) != nil })

	data, d := blob(3000)
	name := hex.EncodeToString(d.hash[:])
	putFile(t, s, data, name)
	putFile(t, s, data, name+"_exec")
	tool, x := blob(wholeBlob + 5) // only as a program
	putFile(t, s, tool, hex.EncodeToString(x.hash[:])+"_exec")
	// None of these may be copied.
	wrong, w := blob(40)
	putFile(t, s, wrong[:39], hex.EncodeToString(w.hash[:]))
	putFile(t, s, wrong, "blake3_"+hex.EncodeToString(w.hash[:]))
	putFile(t, s, wrong, "lru.txt")
	putFile(t, s, wrong, hex.EncodeToString(w.hash[:])+"_removed")
	_, e := blob(0)
	putFile(t, s, nil, hex.EncodeToString(e.hash[:]))
	_, l := blob(8)
	if err := errors.Join(
		os.Mkdir(filepath.Join(s.dir, hex.EncodeToString(w.hash[:])+"_dir"), 0o755),
		os.Symlink("/etc/passwd", filepath.Join(s.dir, hex.EncodeToString(l.hash[:])))); err != nil {
		t.Fatal(err)
	}
	last, z := blob(10)
	putFile(t, s, last, hex.EncodeToString(z.hash[:]))

	soon(t, "all copies", func() bool {
		return server.get(d.key()) != nil && server.get(x.key()) != nil && server.get(z.key()) != nil
	})
	if !bytes.Equal(server.get(x.key()), tool) {
		t.Error("the program has other bytes")
	}
	s.wantScan() // finds nothing new
	scans := s.count.scans.Load()
	soon(t, "a scan", func() bool { return s.count.scans.Load() > scans })
	s.stop(time.Second)
	// Four files and the journal's own object, each once.
	if n := server.count(http.MethodPut); n != 5+int(s.count.corruptFiles.Load()) && n != 5 {
		t.Errorf("%d PUTs", n)
	}
	if n := s.count.uploaded.Load(); n != 4 {
		t.Errorf("%d copied", n)
	}
	if s.count.corruptFiles.Load() == 0 {
		t.Error("the wrong file wasn't noticed")
	}
	server.mu.Lock()
	for key := range server.objects {
		if key != b.key() && key != d.key() && key != x.key() && key != z.key() && !strings.HasPrefix(key, "cas/journal-") {
			t.Errorf("stored %s", key)
		}
	}
	server.mu.Unlock()

	// The next start asks for the journal's object, and nothing else.
	puts, heads := server.count(http.MethodPut), server.count(http.MethodHead)
	again := newTestStoreAt(t, bucket, s.dir, s.journal.path)
	_ = os.Remove(filepath.Join(s.dir, hex.EncodeToString(w.hash[:]))) // it is tried at each start
	again.start()
	soon(t, "a scan", func() bool { return again.count.scans.Load() > 0 })
	time.Sleep(50 * time.Millisecond)
	again.stop(time.Second)
	if p, h := server.count(http.MethodPut)-puts, server.count(http.MethodHead)-heads; p != 0 || h != 1 {
		t.Errorf("the next start: %d PUTs, %d HEADs", p, h)
	}

	// An emptied bucket is filled again.
	server.mu.Lock()
	clear(server.objects)
	server.mu.Unlock()
	third := newTestStoreAt(t, bucket, s.dir, s.journal.path)
	third.start()
	soon(t, "all copies again", func() bool {
		return server.get(b.key()) != nil && server.get(d.key()) != nil && server.get(x.key()) != nil && server.get(z.key()) != nil
	})
}

// A cache that is deleted and made again, as start.sh does, is still watched.
func TestStoreCacheMadeAgain(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	s.start()
	soon(t, "a scan", func() bool { return s.count.scans.Load() > 0 })
	if err := os.RemoveAll(s.dir); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := os.Mkdir(s.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, d := blob(10)
	putFile(t, s, data, hex.EncodeToString(d.hash[:]))
	soon(t, "a copy", func() bool { return server.get(d.key()) != nil })
}

// An evicted file is no error, and one that is evicted while it is copied arrives whole.
func TestStoreEvicted(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	_, gone := blob(10)
	s.copyOnce(file{hash: gone.hash})
	if s.count.gone.Load() != 1 || s.count.uploadErrors.Load() != 0 {
		t.Errorf("gone = %d, errors = %d", s.count.gone.Load(), s.count.uploadErrors.Load())
	}
	data, d := blob(20 << 20)
	path := filepath.Join(s.dir, hex.EncodeToString(d.hash[:]))
	putFile(t, s, data, filepath.Base(path))
	server.hook(func(http.ResponseWriter, *http.Request) bool {
		_ = os.Remove(path)
		return true
	})
	s.copyOnce(file{hash: d.hash})
	if !bytes.Equal(server.get(d.key()), data) {
		t.Error("not copied whole")
	}
}

// A full queue drops files, doesn't wait, and a scan finds them later.
func TestStoreQueueFull(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	s.queue = make(chan file, 2)
	var digests []digest
	for range 50 {
		data, d := blob(10)
		digests = append(digests, d)
		putFile(t, s, data, hex.EncodeToString(d.hash[:]))
		s.offer(hex.EncodeToString(d.hash[:])) // nobody copies yet
	}
	if s.count.dropped.Load() != 48 {
		t.Errorf("dropped %d", s.count.dropped.Load())
	}
	s.start()
	soon(t, "all copies", func() bool {
		return !slices.ContainsFunc(digests, func(d digest) bool { return server.get(d.key()) == nil })
	})
}

// While the bucket hangs, files wait, and a stop doesn't.
func TestStoreUploadsWait(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	server.hook(func(_ http.ResponseWriter, r *http.Request) bool {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return false
	})
	s.start()
	var digests []digest
	for range 30 {
		data, d := blob(10)
		digests = append(digests, d)
		putFile(t, s, data, hex.EncodeToString(d.hash[:]))
	}
	soon(t, "the breaker", func() bool { return s.breaker.opens.Load() > 0 })
	server.hook(nil)
	soon(t, "all copies", func() bool {
		return !slices.ContainsFunc(digests, func(d digest) bool { return server.get(d.key()) == nil })
	})
	server.hook(func(_ http.ResponseWriter, r *http.Request) bool {
		_, _ = io.Copy(io.Discard, r.Body) // or the server doesn't see that the store left
		<-r.Context().Done()
		return false
	})
	data, d := blob(10)
	putFile(t, s, data, hex.EncodeToString(d.hash[:]))
	began := time.Now()
	s.stop(300 * time.Millisecond)
	if took := time.Since(began); took > time.Second {
		t.Errorf("the stop took %v", took)
	}
}

func TestJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uploaded")
	_, a := blob(1)
	_, b := blob(2)
	_, c := blob(3)
	j := openJournal(path, "one")
	j.add(a.hash, time.Time{})
	j.add(b.hash, time.Time{})
	j.add(c.hash, time.Now().Add(-6*24*time.Hour))
	j.forget(b.hash)
	id := j.id()
	j.close()
	info, err := os.Stat(path)
	if err != nil || info.Size() != journalHeader+4*int64(journalRecord) {
		t.Fatalf("size = %v, %v", info, err)
	}
	// A crash can cut off the end of the last record, which here forgets b.
	if err := os.Truncate(path, info.Size()-3); err != nil {
		t.Fatal(err)
	}
	j = openJournal(path, "one")
	if j.id() != id || j.len() != 3 || !j.has(a.hash, 0) || !j.has(c.hash, 0) {
		t.Errorf("read %d records", j.len())
	}
	if !j.has(a.hash, 10) || j.has(c.hash, 10) {
		t.Error("after half of the time in the bucket a file must be copied again")
	}
	j.close()
	if j = openJournal(path, "another"); j.len() != 0 || j.id() == id {
		t.Error("another bucket's journal was used")
	}
	j.close()
	// Nowhere to write: it works until the end of the process.
	j = openJournal(filepath.Join(t.TempDir(), "no", "such", "directory"), "one")
	j.add(a.hash, time.Time{})
	if !j.has(a.hash, 0) {
		t.Error("forgot at once")
	}
}

func TestMemoryIsBounded(t *testing.T) {
	m := newMemory(time.Minute, 100)
	for range 1000 {
		_, d := blob(8)
		m.add(d)
		if !m.has(d) {
			t.Fatal("forgot at once")
		}
		if len(m.until) > 100 {
			t.Fatalf("holds %d", len(m.until))
		}
	}
	m = newMemory(time.Millisecond, 100)
	_, d := blob(8)
	m.add(d)
	time.Sleep(3 * time.Millisecond)
	if m.has(d) {
		t.Error("remembers too long")
	}
}

func TestPacer(t *testing.T) {
	p := pacer{rate: 10000}
	began := time.Now()
	for range 10 {
		p.wait(context.Background(), 300)
	}
	if took := time.Since(began); took < 200*time.Millisecond || took > time.Second {
		t.Errorf("3000 bytes at 10000 a second took %v", took)
	}
}

// Without the settings the environment stays as it is, and with a part of them nothing starts and none
// of them goes on.
func TestStartStoreOff(t *testing.T) {
	plain := []string{"PATH=/bin", "GROTZ_KEY=k", "DATABASE_URL=d"}
	if got := startStore(slices.Clone(plain)); !slices.Equal(got, plain) {
		t.Errorf("environment = %q", got)
	}
	some := append(slices.Clone(plain), "R2_ENDPOINT=e", "R2_BUCKET=b", "R2_SECRET_ACCESS_KEY=s", "R2_ACCESS_KEY_ID=")
	if got := startStore(some); !slices.Equal(got, plain) {
		t.Errorf("environment = %q", got)
	}
	if got := openDelegate(slices.Clone(plain)); !slices.Equal(got, plain) {
		t.Errorf("environment = %q", got)
	}
}

func TestStoreMetrics(t *testing.T) {
	server, bucket := newBucketServer(t)
	s := newTestStore(t, bucket)
	data, d := blob(3000)
	server.set(d.key(), data)
	if _, err := readAll(s, d, 0); err != nil {
		t.Fatal(err)
	}
	up, u := blob(3000)
	putFile(t, s, up, hex.EncodeToString(u.hash[:]))
	s.copyOnce(file{hash: u.hash})
	var out strings.Builder
	s.writeMetrics(&out)
	for _, line := range []string{
		`grotz_store_reads_total{result="hit"} 1`,
		"grotz_store_read_bytes_total 3000",
		`grotz_store_uploads_total{result="ok"} 1`,
		"grotz_store_breaker_open 0",
		`grotz_store_seconds_count{call="get"} 1`,
		`grotz_store_upload_size_bytes_bucket{le="2048"} 0`,
		`grotz_store_upload_size_bytes_bucket{le="16384"} 1`,
		"grotz_store_upload_size_bytes_sum 3000",
	} {
		if !strings.Contains(out.String(), line+"\n") {
			t.Errorf("no %q in\n%s", line, out.String())
		}
	}
}
