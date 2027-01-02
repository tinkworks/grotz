package main

// A bucket that answers, and doesn't have what it says it has (#116).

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
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// deepAction does what Bazel does for an action whose inputs are found one after the other, as a directory names
// the next: it asks for all, uploads what is missing and begins. If one can't be read it begins again, 5 times,
// with Bazel's pauses. It returns how many tries that took, or 0 if the build fails.
func deepAction(s *store, inputs []digest) int {
	return queuedAction(s, inputs, func() time.Duration { return 0 })
}

// queuedAction is deepAction with a wait in the queue between each question and the reads.
func queuedAction(s *store, inputs []digest, queue func() time.Duration) int {
	disk := map[digest]bool{}
	for try := range 6 {
		for i, missing := range s.missing(context.Background(), inputs) {
			if missing {
				disk[inputs[i]] = true
			}
		}
		time.Sleep(queue())
		lost := false
		for _, d := range inputs {
			if disk[d] {
				continue
			}
			if _, err := readAll(s, d, 0); err != nil {
				lost = true
				break
			}
			disk[d] = true
		}
		if !lost {
			return try + 1
		}
		time.Sleep(100 * time.Millisecond << try)
	}
	return 0
}

// promiseStore has the limits that grotz runs with.
func promiseStore(t *testing.T) (*bucketServer, *store) {
	server, bucket := newBucketServer(t)
	s := newStore(bucket, t.TempDir(), filepath.Join(t.TempDir(), "uploaded"))
	t.Cleanup(s.cancel)
	go s.breaker.run(s.ctx)
	return server, s
}

func newBlobs(n int) []digest {
	digests := make([]digest, n)
	for i := range digests {
		_, digests[i] = blob(100 + i)
	}
	return digests
}

// liar says of every blob that it is there, and answers a GET with what get does. get returns false for what the
// server should answer itself.
func liar(get func(w http.ResponseWriter, key string, size int) bool) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		key := strings.TrimPrefix(r.URL.Path, "/blobs/")
		var size int
		// Not of the journal's object: its name ends at random, and that can be a number too.
		if hash, name, _ := strings.Cut(path.Base(key), "-"); len(hash) == 2*sha256.Size {
			size, _ = strconv.Atoi(name)
		}
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", fmt.Sprint(size))
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			return false
		case http.MethodGet:
			return !get(w, key, size)
		}
		return true
	}
}

func notThere(w http.ResponseWriter, _ string, _ int) bool {
	w.WriteHeader(http.StatusNotFound)
	return true
}

func wrongBytes(w http.ResponseWriter, _ string, size int) bool {
	w.Header().Set("Content-Length", fmt.Sprint(size))
	_, _ = w.Write(make([]byte, size))
	return true
}

// Whatever a bucket that promises too much does with a GET, each action of a build passes within Bazel's tries.
func TestStoreBrokenPromises(t *testing.T) {
	journal := func(key string) bool { return strings.HasPrefix(key, "cas/journal-") }
	for name, test := range map[string]struct {
		get    func(w http.ResponseWriter, key string, size int) bool
		closes bool // the probe can't tell, so it has to be the pauses that protect the builds
	}{
		"has nothing":     {get: notThere},
		"all bytes wrong": {get: wrongBytes},
		"has nothing but what the probe reads": {closes: true, get: func(w http.ResponseWriter, key string, size int) bool {
			return !journal(key) && notThere(w, key, size)
		}},
		"all bytes wrong but what the probe reads": {closes: true, get: func(w http.ResponseWriter, key string, size int) bool {
			return !journal(key) && wrongBytes(w, key, size)
		}},
		"all of another size": {get: func(w http.ResponseWriter, _ string, size int) bool { return wrongBytes(w, "", size+1) }},
	} {
		for _, parallel := range []int{1, 8} {
			t.Run(fmt.Sprintf("%s, %d at once", name, parallel), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					server, s := promiseStore(t)
					s.checkJournal()
					if err := s.putJournalObject(t.Context()); err != nil {
						t.Fatal(err)
					}
					server.hook(liar(test.get))
					var failed atomic.Int64
					var wait sync.WaitGroup
					for range parallel {
						wait.Go(func() {
							for range 40 { // one action after the other, over more than two minutes
								if deepAction(s, newBlobs(20)) == 0 {
									failed.Add(1)
								}
								time.Sleep(3 * time.Second)
							}
						})
					}
					wait.Wait()
					if n := failed.Load(); n > 0 {
						t.Errorf("%d of %d actions failed", n, 40*parallel)
					}
					opens := s.breaker.opens.Load()
					if !test.closes && (opens != 1 || !s.breaker.isOpen()) {
						t.Errorf("opened %d times, and is open: %v", opens, s.breaker.isOpen())
					}
					// 3 s, 4, 16 and 64 s, and a little more.
					if test.closes && (opens < 3 || opens > 5) {
						t.Errorf("opened %d times", opens)
					}
				})
			})
		}
	}
}

// Every second blob is there. The good reads between the others don't make it a good bucket.
func TestStoreEverySecondPromise(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		var inputs []digest
		for i := range 30 {
			data, d := blob(100 + i)
			if i%2 == 0 {
				server.set(d.key(), data)
			}
			inputs = append(inputs, d)
		}
		server.hook(liar(func(http.ResponseWriter, string, int) bool { return false }))
		if deepAction(s, inputs) == 0 {
			t.Error("the build failed")
		}
	})
}

// However long an action waits in the queue between the question and the reads, it passes.
func TestStorePromisesInTheQueue(t *testing.T) {
	always := func(d time.Duration) func() time.Duration { return func() time.Duration { return d } }
	upTo := func(d time.Duration) func() time.Duration {
		return func() time.Duration { return time.Duration(rand.Int64N(int64(d))) }
	}
	for _, queue := range []struct {
		name string
		wait func() time.Duration
	}{
		{"0 s", always(0)}, {"8 s", always(8 * time.Second)}, {"20 s", always(20 * time.Second)}, {"31 s", always(31 * time.Second)},
		{"120 s", always(2 * time.Minute)}, {"up to 8 s", upTo(8 * time.Second)}, {"up to 5 min", upTo(5 * time.Minute)},
	} {
		for _, bucket := range []string{"has nothing", "all bytes wrong", "keeps what is new"} {
			for _, parallel := range []int{1, 8, 32} {
				t.Run(fmt.Sprintf("%s, %s, %d at once", queue.name, bucket, parallel), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						server, s := promiseStore(t)
						server.hook(liar(func(w http.ResponseWriter, key string, size int) bool {
							switch {
							case bucket == "all bytes wrong":
								return wrongBytes(w, key, size)
							case bucket == "keeps what is new" && server.get(key) != nil:
								return false
							}
							return notThere(w, key, size)
						}))
						var failed atomic.Int64
						var wait sync.WaitGroup
						for range parallel {
							wait.Go(func() {
								for range 30 {
									if queuedAction(s, newBlobs(12), queue.wait) == 0 {
										failed.Add(1)
									}
									time.Sleep(3 * time.Second)
								}
							})
						}
						wait.Wait()
						if n := failed.Load(); n > 0 {
							t.Errorf("%d of %d actions failed", n, 30*parallel)
						}
					})
				})
			}
		}
	}
}

// Good reads of other files, of the same action or of others, don't make up for a broken promise.
func TestStoreGoodReadsBetween(t *testing.T) {
	for _, readers := range []int{0, 4} {
		t.Run(fmt.Sprintf("%d other readers", readers), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, s := promiseStore(t)
				server.hook(liar(func(http.ResponseWriter, string, int) bool { return false }))
				good := func() digest {
					data, d := blob(100)
					server.set(d.key(), data)
					return d
				}
				stop := make(chan struct{})
				var wait sync.WaitGroup
				for range readers {
					wait.Go(func() {
						for {
							select {
							case <-stop:
								return
							case <-time.After(10 * time.Millisecond):
								if d := good(); !s.missing(t.Context(), []digest{d})[0] {
									_, _ = readAll(s, d, 0)
								}
							}
						}
					})
				}
				for i := range 20 {
					var inputs []digest
					for _, bad := range newBlobs(8) {
						inputs = append(inputs, bad)
						if readers == 0 {
							for range 25 {
								inputs = append(inputs, good())
							}
						}
					}
					if queuedAction(s, inputs, func() time.Duration { return time.Second }) == 0 {
						t.Errorf("action %d failed", i)
					}
				}
				close(stop)
				wait.Wait()
			})
		})
	}
}

// What can happen with a good bucket doesn't open the breaker.
func TestStoreHonestBucket(t *testing.T) {
	for name, test := range map[string]func(t *testing.T, server *bucketServer, s *store){
		"deleted after the HEAD": func(t *testing.T, server *bucketServer, s *store) {
			data, d := blob(100)
			server.set(d.key(), data)
			if s.missing(t.Context(), []digest{d})[0] {
				t.Fatal("missing")
			}
			server.set(d.key(), nil)
			for range 10 {
				s.bad.drop(d) // after the minute in which it is missing
				if _, err := readAll(s, d, 0); !errors.Is(err, errNoObject) {
					t.Errorf("read: %v", err)
				}
			}
		},
		"one damaged, read by many": func(t *testing.T, server *bucketServer, s *store) {
			for i, size := range []int{100, wholeBlob + 1} {
				data, d := blob(size)
				data[0] ^= 1
				server.set(d.key(), data)
				if s.missing(t.Context(), []digest{d})[0] {
					t.Fatal("missing")
				}
				if i == 1 {
					time.Sleep(promiseLife + time.Second) // so that it counts as not promised
				}
				var wait sync.WaitGroup
				for range 100 {
					wait.Go(func() {
						if _, err := readAll(s, d, 0); err == nil {
							t.Error("read")
						}
					})
				}
				wait.Wait()
			}
		},
		"one damaged in 25": func(t *testing.T, server *bucketServer, s *store) {
			var inputs []digest
			for i := range 500 {
				data, d := blob(100 + i)
				if i%25 == 0 {
					data[0] ^= 1
				}
				server.set(d.key(), data)
				inputs = append(inputs, d)
			}
			s.missing(t.Context(), inputs)
			for _, d := range inputs {
				_, _ = readAll(s, d, 0)
			}
			if n := s.count.corrupt.Load(); n != 20 {
				t.Errorf("%d corrupt", n)
			}
		},
		"never promised": func(_ *testing.T, _ *bucketServer, s *store) {
			for _, d := range newBlobs(50) {
				_, _ = readAll(s, d, 0)
			}
		},
		"promised too long ago": func(t *testing.T, server *bucketServer, s *store) {
			digests := newBlobs(50)
			server.hook(liar(notThere))
			s.missing(t.Context(), digests)
			time.Sleep(promiseLife + time.Second)
			for _, d := range digests {
				_, _ = readAll(s, d, 0)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, s := promiseStore(t)
				test(t, server, s)
				if s.breaker.opens.Load() != 0 {
					t.Error("the breaker opened")
				}
			})
		})
	}
}

// breakPromises opens the breaker, and leaves the server as it was.
func breakPromises(t *testing.T, server *bucketServer, s *store) {
	t.Helper()
	server.hook(liar(notThere))
	defer server.hook(nil)
	for _, d := range newBlobs(3) {
		if s.breaker.isOpen() || s.missing(t.Context(), []digest{d})[0] { // a good HEAD before each
			t.Fatal("open too early")
		}
		_, _ = readAll(s, d, 0)
	}
	if !s.breaker.isOpen() {
		t.Fatal("still closed")
	}
}

// Once it is open, what was promised is missing at once, and nothing is asked. Nor does an earlier promise count
// when it closes again.
func TestStoreMissingAfterBrokenPromises(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		data, d := blob(100)
		server.set(d.key(), data)
		if s.missing(t.Context(), []digest{d})[0] {
			t.Fatal("missing")
		}
		breakPromises(t, server, s)
		began, asked := time.Now(), server.count(http.MethodHead)
		if !s.missing(t.Context(), []digest{d})[0] {
			t.Error("present while the breaker is open")
		}
		if time.Since(began) > 0 || server.count(http.MethodHead) != asked {
			t.Error("it was asked for")
		}
		soon(t, "closes", func() bool { return !s.breaker.isOpen() })
		asked = server.count(http.MethodHead)
		if s.missing(t.Context(), []digest{d})[0] || server.count(http.MethodHead) != asked+1 {
			t.Error("present without a new question, or missing")
		}
	})
}

// The probe after broken promises: a good bucket is let in again, whatever became of the object that the probe
// reads, and the mark of a bucket that was emptied isn't hidden.
func TestStoreProbePromise(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		s.checkJournal()
		key := s.journalObject()
		for _, test := range []struct {
			name   string
			object []byte
			want   []byte
		}{
			{"good", []byte(journalText), []byte(journalText)},
			{"damaged", []byte("This tells"), []byte(journalText)},
			{"gone", nil, nil},
		} {
			server.set(key, test.object)
			s.untrue.Store(true)
			if err := s.probe(t.Context()); err != nil && !errors.Is(err, errNoObject) || s.untrue.Load() {
				t.Errorf("%s: %v", test.name, err)
			}
			if !bytes.Equal(server.get(key), test.want) {
				t.Errorf("%s: the bucket now has %q", test.name, server.get(key))
			}
		}
		for name, get := range map[string]func(http.ResponseWriter, string, int) bool{"nothing": notThere, "wrong bytes": wrongBytes} {
			server.hook(liar(get))
			s.untrue.Store(true)
			if err := s.probe(t.Context()); err == nil || errors.Is(err, errNoObject) || !s.untrue.Load() {
				t.Errorf("a bucket that gives %s is good again: %v", name, err)
			}
		}
	})
}

// breakOne has the bucket break one more promise.
func breakOne(t *testing.T, server *bucketServer, s *store) {
	t.Helper()
	server.hook(liar(notThere))
	defer server.hook(nil)
	d := newBlobs(1)[0]
	if s.missing(t.Context(), []digest{d})[0] {
		t.Fatal("missing")
	}
	_, _ = readAll(s, d, 0)
}

// After it has opened, one broken promise opens it again, for longer, until the others are long ago. Answers
// without a file aren't good reads.
func TestBreakerAfterBrokenPromises(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		breakPromises(t, server, s)
		soon(t, "closes", func() bool { return !s.breaker.isOpen() })
		time.Sleep(s.breaker.stretch + time.Second)
		for _, d := range newBlobs(2 * stretchReads) { // never promised
			_, _ = readAll(s, d, 0)
		}
		if s.breaker.trusted() {
			t.Error("trusted for answers without a file")
		}
		breakOne(t, server, s)
		if !s.breaker.isOpen() {
			t.Error("closed after one, when it had opened before")
		}
		began := time.Now()
		soon(t, "closes", func() bool { return !s.breaker.isOpen() })
		if took := time.Since(began); took < 4*time.Second {
			t.Errorf("the second pause took %v", took)
		}
		time.Sleep(promiseMemory)
		breakOne(t, server, s)
		if s.breaker.isOpen() {
			t.Error("open after one, when the others were long ago")
		}
	})
}

// It stays open until nothing promised was asked for in vain for a while: the action's next question would
// find it closed otherwise, and be told the same as before.
func TestBreakerStaysOpenWhilePromisesBreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		late := newBlobs(5)
		server.hook(liar(notThere))
		s.missing(t.Context(), late)
		breakPromises(t, server, s)
		for _, d := range late { // actions that had waited in the queue
			time.Sleep(quiet * 9 / 10)
			if !s.breaker.isOpen() {
				t.Fatal("closed")
			}
			_, _ = readAll(s, d, 0)
		}
		for _, d := range newBlobs(100) { // never promised
			_, _ = readAll(s, d, 0)
		}
		time.Sleep(quiet * 9 / 10)
		if !s.breaker.isOpen() {
			t.Error("closed before Bazel's longest pause is over")
		}
		time.Sleep(quiet)
		if s.breaker.isOpen() {
			t.Error("still open")
		}
	})
}

// A promise that was forgotten because there were too many counts all the same.
func TestStorePromisesForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		s.told.most = 8
		server.hook(liar(notThere))
		first := newBlobs(3)
		s.missing(t.Context(), first)
		s.missing(t.Context(), newBlobs(8))
		if _, ok := s.told.told[first[0]]; ok || len(s.told.told) > 8 {
			t.Fatalf("nothing was forgotten, %d are remembered", len(s.told.told))
		}
		for _, d := range first {
			_, _ = readAll(s, d, 0)
		}
		if !s.breaker.isOpen() {
			t.Error("closed")
		}
	})
	synctest.Test(t, func(t *testing.T) {
		p := newPromises(time.Minute, 8)
		for _, d := range newBlobs(8) {
			p.add(d, 0)
		}
		time.Sleep(time.Minute + time.Second)
		p.add(newBlobs(1)[0], 0)
		if _, ok := p.get(newBlobs(1)[0]); ok || len(p.told) != 1 {
			t.Errorf("what was too old counts as forgotten, and %d are remembered", len(p.told))
		}
	})
}

// A forgotten promise, too, is broken once, however many read the file at the same time.
func TestStorePromiseForgottenReadByMany(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		s.told.forgot = time.Now()
		server.hook(liar(notThere))
		d := newBlobs(1)[0]
		var wait sync.WaitGroup
		for range 100 {
			wait.Go(func() { _, _ = readAll(s, d, 0) })
		}
		wait.Wait()
		if s.breaker.isOpen() {
			t.Error("open")
		}
	})
}

// After it has opened, an action that fails finds it open at its next question, also if the bucket needn't be asked
// for the file, or if it opens for another reason.
func TestBreakerDistrusts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		breakPromises(t, server, s)
		soon(t, "closes", func() bool { return !s.breaker.isOpen() })
		d := newBlobs(1)[0]
		s.told.add(d, 0)
		s.bad.add(d)
		if _, err := readAll(s, d, 0); err == nil || !s.breaker.isOpen() {
			t.Errorf("closed after a file that is known to be bad: %v", err)
		}
		soon(t, "closes", func() bool { return !s.breaker.isOpen() })
		s.breaker.mu.Lock()
		s.breaker.rounds = 0 // as after a good stretch
		s.breaker.mu.Unlock()
		time.Sleep(quiet)
		s.breaker.open(callGet, errSlow)
		time.Sleep(quiet * 9 / 10)
		if !s.breaker.isOpen() {
			t.Error("closed before Bazel's longest pause is over")
		}
	})
}

// A GET that is answered with 404 ends a row of failures: the bucket works.
func TestBreakerAnswerEndsRow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		fail := func() {
			for range breakerFailures - 1 {
				s.breaker.fail(callGet, errSlow)
			}
		}
		fail()
		server.hook(nil)
		if _, err := readAll(s, newBlobs(1)[0], 0); !errors.Is(err, errNoObject) {
			t.Fatal(err)
		}
		fail()
		if s.breaker.isOpen() {
			t.Error("open")
		}
	})
}

// --- Rules that no test had noticed the loss of

// A read whose connection always ends is given up after a few tries, though each brings something.
func TestStoreReadTries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		_, d := blob(wholeBlob)
		server.hook(func(w http.ResponseWriter, r *http.Request) bool {
			var from int
			status := http.StatusOK
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); err == nil {
				status = http.StatusPartialContent
			}
			w.Header().Set("Content-Length", fmt.Sprint(int(d.size)-from))
			w.WriteHeader(status)
			_, _ = w.Write(make([]byte, 1000))
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		})
		if _, err := readAll(s, d, 0); err == nil {
			t.Fatal("read")
		}
		if n := server.count(http.MethodGet); n != s.tries {
			t.Errorf("%d tries", n)
		}
	})
}

// A bucket whose reads fail stays shut out, though its HEADs are answered: the probe reads what failed.
func TestStoreReadsFailHeadsDoNot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		server.hook(liar(func(w http.ResponseWriter, _ string, _ int) bool {
			time.Sleep(time.Millisecond) // the clock stands still otherwise
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}))
		for _, d := range newBlobs(3) {
			_, _ = readAll(s, d, 0)
		}
		if !s.breaker.isOpen() {
			t.Fatal("still closed")
		}
		for range 100 {
			time.Sleep(time.Second)
			if !s.breaker.isOpen() {
				t.Fatal("closed because a HEAD was answered")
			}
		}
	})
}

// What the HEADs of a question found is missing all the same if the breaker opened meanwhile.
func TestStoreMissingBreakerOpens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		known, asked := newBlobs(1)[0], newBlobs(2)[1]
		s.present.add(known)
		there := liar(notThere)
		server.hook(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, asked.key()) {
				s.breaker.open(callGet, errSlow)
			}
			return there(w, r)
		})
		for i, missing := range s.missing(t.Context(), []digest{known, asked}) {
			if !missing {
				t.Errorf("blob %d is present, and no read would be let through", i)
			}
		}
	})
}

// A range that is answered with the whole object is an error, and not the rest of it.
func TestBucketIgnoresRange(t *testing.T) {
	server, b := newBucketServer(t)
	server.hook(func(w http.ResponseWriter, _ *http.Request) bool {
		fmt.Fprint(w, "some bytes")
		return false
	})
	body, _, err := b.Get(t.Context(), "key", 5)
	var failure *s3Error
	if !errors.As(err, &failure) || failure.Status != http.StatusOK {
		t.Errorf("Get from 5: %v", err)
	}
	if err == nil {
		got, _ := io.ReadAll(body)
		t.Errorf("read %q", got)
		body.Close()
	}
}

// A bucket that isn't there is a failure, and not a file that isn't.
func TestBucketGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, s := promiseStore(t)
		server.hook(func(w http.ResponseWriter, r *http.Request) bool {
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				fmt.Fprint(w, "<Error><Code>NoSuchBucket</Code></Error>")
			}
			return false
		})
		_, _, err := s.bucket.Get(t.Context(), "key", 0)
		var failure *s3Error
		if !errors.As(err, &failure) || failure.Code != "NoSuchBucket" || errors.Is(err, errNoObject) {
			t.Errorf("Get: %v", err)
		}
		// No HEAD can say so, but reads and copies do, and the breaker opens.
		for range 2 {
			data, d := blob(100)
			putFile(t, s, data, hex.EncodeToString(d.hash[:]))
			_, _ = readAll(s, d, 0)
		}
		if !s.breaker.isOpen() {
			t.Error("still closed")
		}
	})
}
