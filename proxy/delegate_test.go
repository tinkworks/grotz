package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// startDelegate serves a delegate whose store is the handler, or nobody if it is nil.
func startDelegate(t *testing.T, store http.Handler) (*delegate, func(method string, message []byte) (string, []byte)) {
	t.Helper()
	g := newDelegate("/no/such/socket")
	if store != nil {
		dialTest(t, httptest.NewTestServer(t, store), g.store.Transport.(*http.Transport))
	}
	g.question, g.read, g.idle, g.pause = 300*time.Millisecond, 300*time.Millisecond, 300*time.Millisecond, 50*time.Millisecond
	g.notice, g.young = 100*time.Millisecond, 0
	server := httptest.NewTestServer(t, nil)
	server.Config = newDelegateServer(g)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	transport := &http.Transport{Protocols: protocols}
	dialTest(t, server, transport)
	client := &http.Client{Transport: transport}
	// call returns the gRPC status and the bytes of all messages, without their frames.
	return g, func(method string, message []byte) (string, []byte) {
		t.Helper()
		body := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)
		request, _ := http.NewRequest(http.MethodPost, "http://delegate/"+method, bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/grpc")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var out []byte
		for {
			message, err := readMessage(response.Body, 1<<20)
			if err != nil {
				break
			}
			out = append(out, message...)
		}
		status := response.Header.Get("Grpc-Status")
		if status == "" {
			status = response.Trailer.Get("Grpc-Status")
		}
		return status, out
	}
}

const (
	delegateFind = "build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs"
	delegateRead = "google.bytestream.ByteStream/Read"
)

func protoBytes(number uint64, value []byte) []byte {
	out := binary.AppendUvarint(nil, number<<3|2)
	return append(binary.AppendUvarint(out, uint64(len(value))), value...)
}

func protoNumber(number, value uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(nil, number<<3), value)
}

func digestMessage(d digest) []byte {
	return append(protoBytes(1, []byte(hex.EncodeToString(d.hash[:]))), protoNumber(2, uint64(d.size))...)
}

func findRequest(digests ...digest) []byte {
	out := protoBytes(1, []byte("shard"))
	for _, d := range digests {
		out = append(out, protoBytes(2, digestMessage(d))...)
	}
	return append(out, protoNumber(3, 1)...)
}

func readRequest(d digest, offset uint64) []byte {
	out := protoBytes(1, []byte("shard/blobs/"+strings.TrimPrefix(strings.Replace(d.key(), "-", "/", 1), "cas/")))
	if offset > 0 {
		out = append(out, protoNumber(2, offset)...)
	}
	return out
}

func TestDelegate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		_, call := startDelegate(t, newTestStore(t, bucket))
		data, d := blob(wholeBlob + 300_000)
		compressed := func(d digest) []byte {
			return protoBytes(1, []byte("shard/compressed-blobs/zstd/"+strings.Replace(strings.TrimPrefix(d.key(), "cas/"), "-", "/", 1)))
		}
		small, s := blob(7)
		_, absent := blob(9)
		server.set(d.key(), data)
		server.set(s.key(), small)

		status, answer := call(delegateFind, findRequest(d, absent, s))
		if status != "0" || !bytes.Equal(answer, protoBytes(2, digestMessage(absent))) {
			t.Errorf("FindMissingBlobs: %s, %x", status, answer)
		}
		// BLAKE3 has hashes as long as SHA-256's.
		blake := append(protoBytes(2, digestMessage(s)), protoNumber(3, 9)...)
		if status, answer := call(delegateFind, blake); status != "0" || !bytes.Equal(answer, protoBytes(2, digestMessage(s))) {
			t.Errorf("FindMissingBlobs for BLAKE3: %s, %x", status, answer)
		}
		for _, offset := range []uint64{0, 1, wholeBlob} {
			status, answer := call(delegateRead, readRequest(d, offset))
			var got []byte
			_ = eachField(answer, func(_ uint64, value []byte) error { got = append(got, value...); return nil })
			if status != "0" || !bytes.Equal(got, data[offset:]) {
				t.Errorf("Read from %d: %s, %d bytes", offset, status, len(got))
			}
		}
		for name, request := range map[string][]byte{
			"absent":     readRequest(absent, 0),
			"past end":   readRequest(s, 100),
			"compressed": compressed(s),
			"blake3":     protoBytes(1, []byte("shard/blobs/blake3/"+strings.Replace(strings.TrimPrefix(s.key(), "cas/"), "-", "/", 1))),
			"a part":     append(readRequest(s, 0), protoNumber(3, 2)...),
			"nonsense":   protoBytes(1, []byte("x")),
		} {
			if status, answer := call(delegateRead, request); status != "5" || len(answer) > 0 {
				t.Errorf("Read, %s: %s, %d bytes", name, status, len(answer))
			}
		}
		// It was refused compressed, so the next question has Bazel upload it. The other one is still there.
		if status, answer := call(delegateFind, findRequest(d, s)); status != "0" || !bytes.Equal(answer, protoBytes(2, digestMessage(s))) {
			t.Errorf("FindMissingBlobs after a compressed read: %s, %x", status, answer)
		}
		if status, _ := call("google.bytestream.ByteStream/Write", nil); status != "12" {
			t.Errorf("Write: %s", status)
		}
	})
}

// Whatever happens to the store, a question is answered with "missing" and a read with NOT_FOUND, soon.
func TestDelegateStoreFails(t *testing.T) {
	_, d := blob(100)
	for name, store := range map[string]http.Handler{
		"gone": nil,
		"hangs": http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}),
		"dies":   http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
		"errors": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, call := startDelegate(t, store)
				began := time.Now()
				for range 10 {
					if status, answer := call(delegateFind, findRequest(d)); status != "0" || !bytes.Equal(answer, protoBytes(2, digestMessage(d))) {
						t.Fatalf("FindMissingBlobs: %s, %x", status, answer)
					}
					if status, _ := call(delegateRead, readRequest(d, 0)); status != "5" {
						t.Fatalf("Read: %s", status)
					}
				}
				if took := time.Since(began); took > 4*time.Second {
					t.Errorf("10 rounds took %v", took)
				}
			})
		})
	}
}

// A read that fails on the way ends with ABORTED, after which the worker tries again from there, and
// never with an end that looks right.
func TestDelegateCut(t *testing.T) {
	_, d := blob(1 << 20)
	for name, end := range map[string]func(r *http.Request){
		"dies":  func(*http.Request) {},
		"hangs": func(r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g, call := startDelegate(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Length", "1048576")
					_, _ = w.Write(make([]byte, 500_000))
					_ = http.NewResponseController(w).Flush()
					end(r)
					panic(http.ErrAbortHandler)
				}))
				status, answer := call(delegateRead, readRequest(d, 0))
				if status != "10" || len(answer) == 0 || g.cut.Load() != 1 {
					t.Errorf("%s, %d bytes, cut %d", status, len(answer), g.cut.Load())
				}
			})
		})
	}
}

func TestDelegateMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, bucket := newBucketServer(t)
		for _, c := range []struct {
			store http.Handler
			want  string
		}{{newTestStore(t, bucket), "grotz_store_breaker_open 0\n"}, {nil, "grotz_store_up 0\n"}} {
			g, _ := startDelegate(t, c.store)
			request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil)
			recorder := httptest.NewRecorder()
			g.ServeHTTP(recorder, request)
			if !strings.Contains(recorder.Body.String(), c.want) {
				t.Errorf("no %q in\n%s", c.want, recorder.Body)
			}
		}
	})
}

// A read that the delegate gives up on is counted and makes the blob missing. One whose caller leaves does
// neither.
func TestDelegateGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, size := range []int{1000, wholeBlob + 1<<20} {
			for _, leaves := range []bool{false, true} {
				server, bucket := newBucketServer(t)
				s := newTestStore(t, bucket)
				s.readIdle, s.slack = 10*time.Second, 10*time.Second // it would wait for longer than the delegate
				data, d := blob(size)
				server.set(d.key(), data)
				reading := make(chan struct{}, 1)
				server.hook(func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method != http.MethodGet {
						return true
					}
					w.Header().Set("Content-Length", strconv.Itoa(size))
					_, _ = w.Write(data[:size/2])
					_ = http.NewResponseController(w).Flush()
					reading <- struct{}{}
					<-r.Context().Done()
					return false
				})
				g, call := startDelegate(t, s)
				if leaves {
					g.read, g.idle = 10*time.Second, 10*time.Second
					ctx, cancel := context.WithCancel(context.Background())
					go func() { <-reading; time.Sleep(50 * time.Millisecond); cancel() }()
					message := readRequest(d, 0)
					body := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)
					done := make(chan struct{})
					go func() {
						defer close(done)
						g.readBlob(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodPost, "/", bytes.NewReader(body)))
					}()
					<-done
					time.Sleep(100 * time.Millisecond)
				} else if status, _ := call(delegateRead, readRequest(d, 0)); status != "5" && status != "10" {
					t.Errorf("%d bytes: %s", size, status)
				}
				if got := s.count.readErrors.Load() == 1; got == leaves {
					t.Errorf("%d bytes, the caller leaves: %v; counted: %v", size, leaves, got)
				}
				if missing := s.missing(context.Background(), []digest{d})[0]; missing == leaves {
					t.Errorf("%d bytes, the caller leaves: %v; missing: %v", size, leaves, missing)
				}
			}
		}
	})
}

// A read that goes on where the last delegate died ends, and its blob is missing.
func TestDelegateAfterDeath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		data, d := blob(100)
		server.set(d.key(), data)
		g, call := startDelegate(t, newTestStore(t, bucket))
		g.young = time.Minute
		if status, answer := call(delegateRead, readRequest(d, 0)); status != "0" || len(answer) < 100 {
			t.Errorf("a new read: %s, %d bytes", status, len(answer))
		}
		if status, answer := call(delegateRead, readRequest(d, 50)); status != "5" || len(answer) > 0 {
			t.Errorf("the rest of a read: %s, %d bytes", status, len(answer))
		}
		if _, answer := call(delegateFind, findRequest(d)); len(answer) == 0 {
			t.Error("still present")
		}
	})
}

// Calls that come while the store isn't asked don't keep it from being asked again.
func TestDelegatePauseEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		data, d := blob(100)
		server.set(d.key(), data)
		g, call := startDelegate(t, newTestStore(t, bucket))
		g.down(context.Background(), io.EOF)
		for range 20 {
			if _, answer := call(delegateFind, findRequest(d)); len(answer) == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("still not asked")
	})
}
