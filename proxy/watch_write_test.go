package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testID   = "0b6f0a1e-7c1d-4f0e-9a55-1c2d3e4f5a6b"
	testHash = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
)

var testName = "own/repo/uploads/" + testID + "/blobs/" + testHash + "/300000"

// writeRequest is one framed WriteRequest. Fields can come in any order: "name", "offset", "data", "finish".
func writeRequest(order []string, name string, offset uint64, data int, finish bool) []byte {
	var m []byte
	for _, field := range order {
		switch {
		case field == "name" && name != "":
			m = append(binary.AppendUvarint(append(m, 1<<3|2), uint64(len(name))), name...)
		case field == "offset" && offset != 0:
			m = binary.AppendUvarint(append(m, 2<<3), offset)
		case field == "finish" && finish:
			m = append(m, 3<<3, 1)
		case field == "data" && data != 0:
			m = append(binary.AppendUvarint(append(m, 10<<3|2), uint64(data)), make([]byte, data)...)
		}
	}
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(m))), m...)
}

var usual = []string{"name", "offset", "finish", "data"}

func fed(stream []byte, chunk int) *writeRecord {
	u := &uploadState{}
	for len(stream) > 0 {
		n := min(chunk, len(stream))
		u.feed(stream[:n])
		stream = stream[n:]
	}
	return u.record()
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func shortHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:6])
}

func TestParseAWriteCutAnywhere(t *testing.T) {
	stream := writeRequest(usual, testName, 0, 200, false)
	stream = append(stream, writeRequest(usual, "", 200, 0, false)...) // no data
	stream = append(stream, writeRequest(usual, testName, 200, 300, false)...)
	// finish_write and write_offset after the data
	stream = append(stream, writeRequest([]string{"data", "finish", "offset"}, "", 500, 70, true)...)
	want := `{"upload":"` + shortHash(testID) + `","size":300000,"write_offset":500,"data":570,"finish_write":true,"client_ended":false}`
	for chunk := 1; chunk <= len(stream); chunk++ {
		if got := asJSON(t, fed(stream, chunk)); got != want {
			t.Fatalf("in pieces of %d: got %s, want %s", chunk, got, want)
		}
	}
	for cut := range len(stream) {
		u := &uploadState{}
		u.feed(stream[:cut])
		u.feed(stream[cut:])
		if got := asJSON(t, u.record()); got != want {
			t.Fatalf("cut at %d: got %s", cut, got)
		}
	}
}

func TestParseAPartOfAWrite(t *testing.T) {
	first := writeRequest(usual, testName, 0, 200, false)
	second := writeRequest(usual, "", 200, 300, false)
	stream := append(bytes.Clone(first), second[:len(second)-100]...)
	got := fed(stream, 7)
	if *got.WriteOffset != 200 || *got.Data != 400 || *got.FinishWrite {
		t.Fatalf("got %s", asJSON(t, got))
	}
	// A message without an offset is at 0.
	got = fed(append(bytes.Clone(second), writeRequest(usual, "", 0, 0, true)...), 1000)
	if *got.WriteOffset != 0 || !*got.FinishWrite {
		t.Fatalf("got %s", asJSON(t, got))
	}
	if got := fed(nil, 1); got.WriteOffset != nil || *got.Data != 0 || got.Size != nil {
		t.Fatalf("got %s before any byte", asJSON(t, got))
	}
}

func TestParseGivesUp(t *testing.T) {
	good := writeRequest(usual, testName, 0, 10, false)
	compressed := bytes.Clone(good)
	compressed[0] = 1
	for what, bad := range map[string][]byte{
		"a compressed frame":  compressed,
		"text":                []byte("GET / HTTP/1.1\r\n"),
		"a huge message":      {0, 0xff, 0xff, 0xff, 0xff},
		"another field":       {0, 0, 0, 0, 2, 4 << 3, 1},
		"a wrong wire type":   {0, 0, 0, 0, 2, 10 << 3, 1},
		"data past the end":   {0, 0, 0, 0, 3, 10<<3 | 2, 9, 0},
		"a cut varint":        {0, 0, 0, 0, 2, 2 << 3, 0x80},
		"a tag without value": {0, 0, 0, 0, 1, 2 << 3},
		"an endless varint":   append([]byte{0, 0, 0, 0, 20, 2 << 3}, bytes.Repeat([]byte{0x80}, 19)...),
	} {
		for _, chunk := range []int{1, 1000} {
			got := fed(append(bytes.Clone(good), bad...), chunk)
			if got.Parse != "unknown" || got.Data != nil || got.WriteOffset != nil || got.Upload == "" {
				t.Errorf("%s in pieces of %d: got %s", what, chunk, asJSON(t, got))
			}
		}
	}
	noise := make([]byte, 4096)
	for seed := range 200 {
		for i := range noise {
			sum := sha256.Sum256([]byte{byte(seed), byte(i), byte(i >> 8)})
			noise[i] = sum[0]
		}
		noise[0] = 0
		copy(noise[1:], []byte{0, 0, 1, 0})
		fed(noise, 1+seed%9) // must not panic
	}
}

func TestParseResourceNamesOfUploads(t *testing.T) {
	id := shortHash(testID)
	upload := "uploads/" + testID + "/"
	for name, want := range map[string]struct {
		size       int64
		compressed bool
	}{
		upload + "blobs/" + testHash + "/5":                         {5, false},
		"a/b/c/" + upload + "blobs/" + testHash + "/0":              {0, false},
		upload + "compressed-blobs/zstd/" + testHash + "/7":         {7, true},
		"x/" + upload + "blobs/blake3/" + testHash + "/8":           {8, false},
		upload + "blobs/" + testHash + "/9/some/file.txt":           {9, false},
		upload + "compressed-blobs/deflate/sha1/" + testHash + "/2": {2, true},
	} {
		got, size, compressed := parseUpload(name)
		if got != id || size != want.size || compressed != want.compressed {
			t.Errorf("%s: got %q %d %v", name, got, size, compressed)
		}
	}
	for _, name := range []string{
		"", "secret", "blobs/" + testHash + "/5", upload + "blobs/" + testHash, upload + "blobs/secret/5",
		upload + "blobs/" + testHash + "/secret", upload + "blobs/" + testHash + "/-1",
		upload + "blobs/" + testHash + "/99999999999999999999", upload + "secret/" + testHash + "/5",
		"uploads//blobs/" + testHash + "/5", upload + "compressed-blobs/zstd/" + testHash,
		strings.Repeat("a/", maxName) + upload + "blobs/" + testHash + "/5",
	} {
		got := fed(writeRequest(usual, name, 3, 10, true), 5)
		text := asJSON(t, got)
		if got.Upload != "" || got.Size != nil || *got.Data != 10 || *got.WriteOffset != 3 || !*got.FinishWrite ||
			strings.Contains(text, "secret") || strings.Contains(text, testHash) {
			t.Errorf("%.80q: got %s", name, text)
		}
	}
}

// upload is an open call of the watcher, to which the test sends.
type upload struct {
	send *io.PipeWriter
	stop context.CancelFunc
	done chan struct{}
}

func open(w *watcher, path string) upload {
	body, send := io.Pipe()
	ctx, stop := context.WithCancel(context.Background())
	u := upload{send, stop, make(chan struct{})}
	r := httptest.NewRequest(http.MethodPost, path, body).WithContext(ctx)
	go func() {
		defer close(u.done)
		w.serve(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}), httptest.NewRecorder(), r)
	}()
	return u
}

// say returns when the bytes have been read and looked at: the pipe takes the empty write only then.
func (u upload) say(p []byte) {
	_, _ = u.send.Write(p)
	_, _ = u.send.Write(nil)
}

func quietWrites(t *testing.T, w *watcher) []*writeRecord {
	t.Helper()
	w.since, w.stalled = time.Time{}, false
	_ = os.Remove(filepath.Join(w.records, "calls.jsonl"))
	w.look(time.Now().Add(time.Minute))
	var all []*writeRecord
	for _, call := range events(t, w)[0].Calls {
		all = append(all, call.Write)
	}
	return all
}

func TestQuietWritesCountEachOther(t *testing.T) {
	w := newWatcher(t.TempDir(), t.TempDir())
	w.now = func() time.Time { return time.Now().Add(cutAfter) }
	a, b, other := open(w, writePath), open(w, writePath), open(w, writePath)
	a.say(writeRequest(usual, testName, 0, 100, false))
	b.say(writeRequest(usual, testName, 0, 40, false))
	other.say(writeRequest(usual, strings.Replace(testName, testID, "another", 1), 0, 1, false))
	b.send.Close()
	eventually(t, "b's end was not seen", func() bool {
		for _, r := range quietWrites(t, w) {
			if r.ClientEnded {
				return true
			}
		}
		return false
	})
	same := map[uint64]int{}
	for _, r := range quietWrites(t, w) {
		same[*r.Data] = *r.SameUpload
		if r.ClientEnded != (*r.Data == 40) || *r.Size != 300000 {
			t.Fatalf("got %s", asJSON(t, r))
		}
	}
	if same[100] != 1 || same[40] != 1 || same[1] != 0 {
		t.Fatalf("got %v", same)
	}
	data, err := os.ReadFile(filepath.Join(w.records, "calls.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), testID) || strings.Contains(string(data), testHash) {
		t.Fatalf("the id or the hash is in %s", data)
	}

	b.stop() // b is cut off: its own record counts a
	<-b.done
	eventually(t, "the cut call was not recorded", func() bool {
		all := events(t, w)
		return all[len(all)-1].Event == eventCut
	})
	all := events(t, w)
	if r := all[len(all)-1].Calls[0].Write; *r.SameUpload != 1 || !r.ClientEnded || *r.Data != 40 {
		t.Fatalf("got %s", asJSON(t, r))
	}
	for _, r := range quietWrites(t, w) {
		if *r.SameUpload != 0 {
			t.Fatalf("after b ended: %s", asJSON(t, r))
		}
	}
	a.stop()
	a.send.Close()
	other.stop()
	other.send.Close()
	<-a.done
	<-other.done
	eventually(t, "the last two calls were not recorded", func() bool { // or they write while the directory goes
		cut := 0
		for _, e := range events(t, w) {
			if e.Event == eventCut {
				cut++
			}
		}
		return cut == 2 // quietWrites has removed the record of b
	})
}

// A call that ends between its record and the count is not taken off the others.
func TestSameUploadOfACallThatHasJustEnded(t *testing.T) {
	w := newWatcher(t.TempDir(), t.TempDir())
	now := time.Now()
	a, b := w.add(now), w.add(now)
	a.upload, b.upload = &uploadState{id: "x"}, &uploadState{id: "x"}
	calls := []callRecord{a.record(now), b.record(now)}
	delete(w.open, a)
	w.countSame(calls)
	if *calls[0].Write.SameUpload != 1 || *calls[1].Write.SameUpload != 0 {
		t.Fatalf("got %s", asJSON(t, calls))
	}
}

// A stream that breaks off was not ended by the client.
func TestAResetIsNoEndOfTheStream(t *testing.T) {
	u := &uploadState{}
	body := &watchedBody{ReadCloser: io.NopCloser(errorReader{}), call: &openCall{upload: u}}
	_, _ = body.Read(make([]byte, 1))
	if u.record().ClientEnded {
		t.Fatal("a reset counted as the end")
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// The records of other calls have the fields they had.
func TestOtherCallsHaveTheRecordTheyHad(t *testing.T) {
	w := newWatcher(t.TempDir(), t.TempDir())
	now := time.Now()
	for _, path := range []string{readMethod, "/google.bytestream.ByteStream/QueryWriteStatus"} {
		a := open(w, path)
		a.say(writeRequest(usual, testName, 0, 1, false))
		w.mu.Lock()
		for call := range w.open {
			call.start = now
			call.last.Store(now.UnixNano())
			call.longest.Store(0)
			r := call.record(now.Add(time.Second))
			got := asJSON(t, r)
			want := `{"method":"` + path + `","seconds":1,"bytes_in":` + strconv.FormatInt(r.BytesIn, 10) +
				`,"bytes_out":0,"quiet_seconds":1,"longest_seconds":1,"waits_for":"` + r.WaitsFor + `"}`
			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		}
		w.mu.Unlock()
		a.stop()
		a.send.Close()
		<-a.done
	}
}

// One Write of 4 MB in Bazel's messages of 16 KB, through serve. It also runs on the code before the parser.
func BenchmarkWatchedWrite(b *testing.B) {
	var stream []byte
	const chunk, total = 16 << 10, 4 << 20
	for offset := 0; offset < total; offset += chunk {
		name := ""
		if offset == 0 {
			name = testName
		}
		stream = append(stream, writeRequest(usual, name, uint64(offset), chunk, offset+chunk == total)...)
	}
	w := newWatcher(b.TempDir(), b.TempDir())
	buffer := make([]byte, 32<<10)
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		for {
			if _, err := r.Body.Read(buffer); err != nil {
				return
			}
		}
	})
	body := bytes.NewReader(stream)
	answer := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/google.bytestream.ByteStream/Write", nil)
	b.SetBytes(int64(len(stream)))
	b.ReportAllocs()
	for b.Loop() {
		body.Reset(stream)
		r.Body = io.NopCloser(body)
		w.serve(next, answer, r)
	}
}
