package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// textBlob is a blob that shrinks to a bit more than half.
func textBlob(size int) ([]byte, digest) {
	data, _ := blob(size)
	for i := range data {
		if i%16 >= 6 {
			data[i] = "0123456789abcdef"[i%16]
		}
	}
	return data, digest{sha256.Sum256(data), int64(size)}
}

func gzipped(data []byte) []byte {
	var out bytes.Buffer
	w, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	_, _ = w.Write(data)
	_ = w.Close()
	return out.Bytes()
}

// storePacked puts an object there as grotz would.
func storePacked(server *bucketServer, d digest, object []byte) {
	server.setMarked(d.key(), object, packMark(int64(len(object)), d.size))
}

// What is copied comes back as it was, from any offset, and is asked for with one HEAD.
func TestPackRoundTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		for _, size := range []int{packFrom - 1, packFrom, packFrom + 1, wholeBlob, wholeBlob + 1, 9<<20 + 7} {
			data, d := textBlob(size)
			putFile(t, s, data, hex.EncodeToString(d.hash[:]))
			s.copyOnce(file{hash: d.hash}, nil)
			object := server.get(d.key())
			if packed := server.mark(d.key()) != ""; packed != (size >= packFrom) || packed != (len(object) < size*2/3) {
				t.Errorf("%d bytes: packed is %t, %d bytes in the bucket", size, packed, len(object))
			}
			s.present.drop(d)
			heads := server.count(http.MethodHead)
			if s.missing(context.Background(), []digest{d})[0] {
				t.Errorf("%d bytes: missing", size)
			}
			if n := server.count(http.MethodHead) - heads; n != 1 {
				t.Errorf("%d bytes: %d HEADs", size, n)
			}
			for _, offset := range []int64{0, 1, int64(size) / 2, int64(size) - 1, int64(size)} {
				if got, err := readAll(s, d, offset); err != nil || !bytes.Equal(got, data[offset:]) {
					t.Errorf("%d bytes from %d: %d bytes, %v", size, offset, len(got), err)
				}
			}
		}
		if s.count.sentBytes.Load() > s.count.uploadBytes.Load()*2/3 {
			t.Errorf("%d bytes sent of %d", s.count.sentBytes.Load(), s.count.uploadBytes.Load())
		}
	})
}

// What doesn't shrink goes as it is, and that is found out without packing it.
func TestPackNotWorthIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		random, d := blob(20 << 20)
		tried := &countedReads{ReaderAt: bytes.NewReader(random)}
		if packed, err := s.pack(tried, d); packed != nil || err != nil || tried.bytes > 1<<20 {
			t.Errorf("packed: %t, %v, after %d bytes", packed != nil, err, tried.bytes)
		}
		// This one looks as if it did, where it is tried.
		const piece = 64 << 10
		half, _ := blob(20 << 20)
		for i := range 8 {
			clear(half[(len(half)-piece)/7*i:][:piece])
		}
		for _, data := range [][]byte{random, half} {
			d := digest{sha256.Sum256(data), int64(len(data))}
			putFile(t, s, data, hex.EncodeToString(d.hash[:]))
			s.copyOnce(file{hash: d.hash}, nil)
			if !bytes.Equal(server.get(d.key()), data) || server.mark(d.key()) != "" {
				t.Error("not stored as it is")
			}
			if got, err := readAll(s, d, 5); err != nil || !bytes.Equal(got, data[5:]) {
				t.Errorf("%d bytes, %v", len(got), err)
			}
		}
	})
}

type countedReads struct {
	io.ReaderAt
	bytes int
}

func (c *countedReads) ReadAt(p []byte, at int64) (int, error) {
	n, err := c.ReaderAt.ReadAt(p, at)
	c.bytes += n
	return n, err
}

// A file that isn't what its name says is packed for nothing, and never stored.
func TestPackWrongFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		data, d := textBlob(3 << 20)
		data[len(data)-1] ^= 1
		putFile(t, s, data, hex.EncodeToString(d.hash[:]))
		s.copyOnce(file{hash: d.hash}, nil)
		if server.count(http.MethodPut) != 0 || s.count.corruptFiles.Load() != 1 {
			t.Errorf("%d PUTs, %d corrupt files", server.count(http.MethodPut), s.count.corruptFiles.Load())
		}
	})
}

// A wrong object never comes out whole. What its sizes show, a HEAD finds; for the rest it is a read.
func TestPackCorrupt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		for _, size := range []int{2 << 20, wholeBlob + 3<<20} {
			data, d := textBlob(size)
			good := gzipped(data)
			changed := func(at int) []byte {
				object := bytes.Clone(good)
				object[at] ^= 0x10
				return object
			}
			for _, c := range []struct {
				name   string
				object []byte
				mark   string // another than it should have
				head   bool   // finds it
			}{
				{"cut short", good[:len(good)-1000], packMark(int64(len(good)), d.size), true},
				{"of another size", good, packMark(int64(len(good)), d.size+1), true},
				{"of another form", good, "zstd-1-2", true},
				{"without its mark", good, "none", true},
				{"cut short before it was stored", good[:len(good)-1000], "", false},
				{"without its end", good[:len(good)-4], "", false},
				{"a wrong byte at the start", changed(0), "", false},
				{"a wrong byte", changed(len(good) / 2), "", false},
				{"a wrong checksum", changed(len(good) - 6), "", false},
				{"one byte too few", gzipped(data[:size-1]), "", false},
				{"one byte too many", gzipped(append(bytes.Clone(data), 0)), "", false},
				{"much too much", append(bytes.Clone(good), gzipped(make([]byte, 64<<20))...), "", false},
				{"something after it", append(bytes.Clone(good), "more"...), "", false},
				{"another file", gzipped(make([]byte, size)), "", false},
			} {
				mark := c.mark
				switch mark {
				case "":
					mark = packMark(int64(len(c.object)), d.size)
				case "none":
					mark = ""
				}
				server.setMarked(d.key(), c.object, mark)
				clear(s.breaker.unkept) // each is the only one
				s.bad.drop(d)
				s.present.drop(d)
				s.journal.add(d.hash, time.Time{})
				if missing := s.missing(context.Background(), []digest{d})[0]; missing != c.head {
					t.Errorf("%d bytes, %s: missing is %t", size, c.name, missing)
				}
				corrupt := s.count.corrupt.Load()
				got, err := readAll(s, d, 0)
				if !errors.Is(err, errCorrupt) || len(got) >= size || size <= wholeBlob && len(got) > 0 {
					t.Errorf("%d bytes, %s: gave out %d, %v", size, c.name, len(got), err)
				}
				if s.count.corrupt.Load() != corrupt+1 || s.journal.has(d.hash, 0) || !s.missing(context.Background(), []digest{d})[0] {
					t.Errorf("%d bytes, %s: not noted", size, c.name)
				}
			}
		}
		if server.count(http.MethodDelete) != 0 {
			t.Error("deleted")
		}
	})
}

// An object is unpacked up to one byte more than its blob has, and no further.
func TestPackStopsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		_, d := textBlob(wholeBlob + 1)
		// 256 MB, in a quarter of one.
		object := gzipped(make([]byte, 256<<20))
		storePacked(server, d, object)
		source := s.source(context.Background(), d)
		defer source.Close()
		got, err := io.Copy(io.Discard, &unpacked{from: source, left: d.size})
		if !errors.Is(err, errCorrupt) || got >= d.size {
			t.Errorf("gave out %d bytes, %v", got, err)
		}
		if source.at > 100_000 {
			t.Errorf("%d bytes of %d were read", source.at, len(object))
		}
	})
}

// breakOff has a server send a part of an object, and then end the connection, n times.
func breakOff(server *bucketServer, d digest, part int, n int64) *atomic.Int64 {
	var sent atomic.Int64
	var calls atomic.Int64
	server.hook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return true
		}
		object, from := server.get(d.key()), 0
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); err != nil && from != 0 {
			return true
		}
		if calls.Add(1) > n {
			sent.Add(int64(len(object) - from))
			return true
		}
		etag := sha256.Sum256(object)
		w.Header().Set("ETag", `"`+hex.EncodeToString(etag[:8])+`"`)
		w.Header().Set(packedHeader, server.mark(d.key()))
		w.Header().Set("Content-Length", fmt.Sprint(len(object)-from))
		if from > 0 {
			w.WriteHeader(http.StatusPartialContent)
		}
		_, _ = w.Write(object[from : from+part])
		sent.Add(int64(part))
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})
	return &sent
}

// A connection that breaks is taken up inside the packed object, and no byte comes twice.
func TestPackResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		data, d := textBlob(12 << 20)
		object := gzipped(data)
		storePacked(server, d, object)
		for _, part := range []int{5, len(object) * 45 / 100} {
			sent := breakOff(server, d, part, 2)
			if got, err := readAll(s, d, 7<<20); err != nil || !bytes.Equal(got, data[7<<20:]) {
				t.Errorf("broken off after %d: %d bytes, %v", part, len(got), err)
			}
			if sent.Load() != int64(len(object)) {
				t.Errorf("broken off after %d: %d bytes came, of %d", part, sent.Load(), len(object))
			}
		}
	})
}

// A copy that replaces the object in the middle of a read isn't mixed with it, nor is it called corrupt.
func TestPackReplacedWhileRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		data, d := textBlob(12 << 20)
		object := gzipped(data)
		storePacked(server, d, object)
		breakOff(server, d, len(object)/2, 1)
		r, err := s.open(context.Background(), d, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if _, err := io.ReadFull(r, make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
		server.set(d.key(), data)
		if _, err := io.Copy(io.Discard, r); !errors.Is(err, errReplaced) || s.count.corrupt.Load() != 0 {
			t.Errorf("%v, %d corrupt", err, s.count.corrupt.Load())
		}
	})
}

// The speed of a bucket is that of the bytes which it sends. One that sends them fast enough isn't slow because
// they are few, and one that sends them slowly isn't fast because much comes out of them.
func TestPackBucketSpeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		s.readIdle = 2 * time.Second
		data, d := textBlob(60 << 20)
		storePacked(server, d, gzipped(data))
		trickle(server, 2*goodRate)
		if got, err := readAll(s, d, 0); err != nil || !bytes.Equal(got, data) || s.breaker.opens.Load() != 0 {
			t.Errorf("a good bucket: %d bytes, %v, %d opens", len(got), err, s.breaker.opens.Load())
		}
		if lost := s.meter.total.Load(); lost > 1000 {
			t.Errorf("a good bucket: %d ms lost", lost)
		}

		much := make([]byte, 200<<20)
		for at := 0; at < len(much); at += 1 << 20 {
			part, _ := blob(8 << 10)
			copy(much[at:], part)
		}
		z := digest{sha256.Sum256(much), int64(len(much))}
		storePacked(server, z, gzipped(much)) // about 2 MB
		trickle(server, 100_000)              // and 10 MB a second come out
		if _, err := readAll(s, z, 0); err == nil || s.meter.total.Load() < 4000 {
			t.Errorf("a slow bucket: %v, %d ms lost", err, s.meter.total.Load())
		}
	})
}

// Large files wait for one another and not small ones for them, new ones come before old ones, and no more than
// packers are under way.
func TestPackQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		s.idleLimit = time.Minute
		release := make(chan struct{})
		var under, most atomic.Int64
		var order []string
		server.hook(func(_ http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPut && r.Header.Get(packedHeader) != "" {
				most.Store(max(most.Load(), under.Add(1)))
				<-release
				under.Add(-1)
				server.mu.Lock()
				order = append(order, r.URL.Path)
				server.mu.Unlock()
			}
			return true
		})
		put := func(data []byte, d digest) file {
			putFile(t, s, data, hex.EncodeToString(d.hash[:]))
			return file{hash: d.hash}
		}
		for range uploaders {
			go s.copyFiles()
		}
		for range uploaders {
			s.repair <- put(textBlob(packFrom)) // as a scan does
		}
		for range packers {
			go s.packFiles()
		}
		synctest.Wait()
		data, fresh := textBlob(packFrom + 1)
		s.queue <- put(data, fresh)
		data, small := blob(1000)
		s.queue <- put(data, small)
		time.Sleep(time.Second)
		if server.get(small.key()) == nil {
			t.Error("a small file waits for large ones")
		}
		close(release)
		soon(t, "all copies", func() bool { return s.waiting() == 0 && s.active.Load() == 0 })
		if most.Load() != packers {
			t.Errorf("%d at once", most.Load())
		}
		if !strings.Contains(strings.Join(order[:packers+2], " "), fresh.key()) {
			t.Error("a new file waits for all old ones")
		}
	})
}

// A stop with a large file on its way takes no longer, and the file is left for the next start.
func TestPackStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, bucket := newBucketServer(t)
		s := newTestStore(t, bucket)
		s.pace.rate = 1 << 20
		startWithoutWatch(s)
		data, d := textBlob(30 << 20)
		putFile(t, s, data, hex.EncodeToString(d.hash[:]))
		s.offer(hex.EncodeToString(d.hash[:]))
		time.Sleep(time.Second)
		began := time.Now()
		s.stop(300 * time.Millisecond)
		if took := time.Since(began); took > 400*time.Millisecond {
			t.Errorf("the stop took %v", took)
		}
		time.Sleep(time.Second)
		if s.active.Load() != 0 || server.get(d.key()) != nil || s.journal.has(d.hash, 0) {
			t.Error("still under way, or noted as copied")
		}
	})
}

// BenchmarkPack packs and unpacks the files of the directory in GROTZ_PACK_SAMPLE, as the store does.
func BenchmarkPack(b *testing.B) {
	names, _ := filepath.Glob(filepath.Join(os.Getenv("GROTZ_PACK_SAMPLE"), "*"))
	if os.Getenv("GROTZ_PACK_SAMPLE") == "" || len(names) == 0 {
		b.Skip("no sample")
	}
	s := newStore(&s3Bucket{}, b.TempDir(), filepath.Join(b.TempDir(), "uploaded"))
	s.pace.rate = 1e12
	for b.Loop() {
		var size, sent int64
		var packing, unpacking time.Duration
		plain := 0
		for _, name := range names {
			data, err := os.ReadFile(name)
			if err != nil {
				b.Fatal(err)
			}
			d := digest{sha256.Sum256(data), int64(len(data))}
			size += d.size
			began := time.Now()
			packed, err := s.pack(bytes.NewReader(data), d)
			packing += time.Since(began)
			if err != nil {
				b.Fatal(err)
			}
			if packed == nil {
				plain++
				sent += d.size
				continue
			}
			sent += packed.size
			began = time.Now()
			r, err := gzip.NewReader(packed.reader())
			if err == nil {
				_, err = io.Copy(io.Discard, newVerified(r, d))
			}
			if err != nil {
				b.Fatal(err)
			}
			unpacking += time.Since(began)
		}
		b.ReportMetric(100*float64(sent)/float64(size), "%left")
		b.ReportMetric(float64(size)/1e6/packing.Seconds(), "pack-MB/s")
		b.ReportMetric(float64(size)/1e6/unpacking.Seconds(), "unpack-MB/s")
		b.ReportMetric(float64(plain), "plain")
	}
}
