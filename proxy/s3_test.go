package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// bucketServer is enough of S3 for the tests. Before it answers a call it calls before, which can answer
// instead, by returning false, or wait.
type bucketServer struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	marks   map[string]string // of packed objects
	calls   map[string]int    // by method
	before  func(w http.ResponseWriter, r *http.Request) bool
}

func newBucketServer(t *testing.T) (*bucketServer, *s3Bucket) {
	t.Helper()
	b := &bucketServer{objects: map[string][]byte{}, marks: map[string]string{}, calls: map[string]int{}}
	b.Server = httptest.NewTestServer(t, b)
	bucket := &s3Bucket{Endpoint: "http://bucket", Bucket: "blobs", KeyID: "id", SecretKey: "secret", Region: "auto"}
	if err := bucket.open(); err != nil {
		t.Fatal(err)
	}
	dialTest(t, b.Server, bucket.client.Transport.(*http.Transport))
	return b, bucket
}

// dialTest connects a transport to a test server, in memory: a test in a synctest bubble then has a clock of
// its own, which only moves when everything waits. So what such a test measures doesn't depend on the machine.
func dialTest(t *testing.T, server *httptest.Server, transport *http.Transport) {
	dial := server.Client().Transport.(*http.Transport).DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err == nil { // otherwise it takes all that is sent, whether the other end reads it or not
			conn.(interface{ SetReadBufferSize(int) }).SetReadBufferSize(64 << 10)
		}
		return conn, err
	}
	t.Cleanup(func() {
		server.CloseClientConnections()
		transport.CloseIdleConnections()
	})
}

func (b *bucketServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	method := r.Method
	if r.URL.Path == "/blobs" {
		method = "LIST"
	}
	b.calls[method]++
	before := b.before
	b.mu.Unlock()
	if before != nil && !before(w, r) {
		return
	}
	if r.URL.Path == "/blobs" {
		b.list(w, r)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/blobs/")
	switch r.Method {
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		if err != nil || r.Header.Get("X-Amz-Checksum-Sha256") != base64.StdEncoding.EncodeToString(sum[:]) ||
			r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, "<Error><Code>BadDigest</Code></Error>")
			return
		}
		b.setMarked(key, body, r.Header.Get(packedHeader))
	case http.MethodDelete:
		b.set(key, nil)
		w.WriteHeader(http.StatusNoContent)
	default:
		data := b.get(key)
		if data == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		etag := sha256.Sum256(data)
		w.Header().Set("ETag", `"`+hex.EncodeToString(etag[:8])+`"`)
		if mark := b.mark(key); mark != "" {
			w.Header().Set(packedHeader, mark)
		}
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		if from, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes="); ok {
			offset, _ := strconv.Atoi(strings.TrimSuffix(from, "-"))
			w.Header().Set("Content-Length", strconv.Itoa(len(data)-offset))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[offset:])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}
}

// list answers ListObjectsV2, 1000 names at a time. The token of a part is the last name before it.
func (b *bucketServer) list(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	query := r.URL.Query()
	after := strings.TrimPrefix(query.Get("continuation-token"), "a/+= ")
	var names []string
	for name := range b.objects {
		if strings.HasPrefix(name, query.Get("prefix")) && name > after {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	more := ""
	if len(names) > 1000 {
		names = names[:1000]
		more = "<NextContinuationToken>a/+= " + names[999] + "</NextContinuationToken>"
	}
	fmt.Fprintf(w, `<?xml version="1.0"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>%t</IsTruncated>%s`, more != "", more)
	for _, name := range names {
		fmt.Fprintf(w, "<Contents><Key>%s</Key><Size>1</Size></Contents>", name)
	}
	fmt.Fprint(w, "</ListBucketResult>")
}

func (b *bucketServer) get(key string) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.objects[key]
}

func (b *bucketServer) mark(key string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.marks[key]
}

func (b *bucketServer) set(key string, data []byte) { b.setMarked(key, data, "") }

func (b *bucketServer) setMarked(key string, data []byte, mark string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if data == nil {
		delete(b.objects, key)
		delete(b.marks, key)
	} else {
		b.marks[key] = mark
		b.objects[key] = data
	}
}

func (b *bucketServer) count(method string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[method]
}

func (b *bucketServer) hook(before func(w http.ResponseWriter, r *http.Request) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.before = before
}

// The two examples of AWS's own description of Signature Version 4 for S3.
func TestSign(t *testing.T) {
	b := &s3Bucket{
		KeyID: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", Region: "us-east-1",
		now: func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) },
	}
	get, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	get.Header.Set("Range", "bytes=0-9")
	b.sign(get, emptySum)
	if got := get.Header.Get("Authorization"); got != "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, "+
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41" {
		t.Errorf("GET: %s", got)
	}
	put, _ := http.NewRequest(http.MethodPut, "https://examplebucket.s3.amazonaws.com/test$file.text", nil)
	put.Header.Set("Date", "Fri, 24 May 2013 00:00:00 GMT")
	put.Header.Set("X-Amz-Storage-Class", "REDUCED_REDUNDANCY")
	sum := sha256.Sum256([]byte("Welcome to Amazon S3."))
	b.sign(put, hex.EncodeToString(sum[:]))
	if got := put.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature=98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd") {
		t.Errorf("PUT: %s", got)
	}
	list, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil)
	b.sign(list, emptySum)
	if got := list.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7") {
		t.Errorf("list: %s", got)
	}
}

func TestListRefusesWhatItCannotRead(t *testing.T) {
	server, b := newBucketServer(t)
	for _, page := range []string{
		"", "<html>", "<Error><Code>AccessDenied</Code></Error>",
		"<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>", // and no word on how to go on
		"<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>a",
	} {
		server.hook(func(w http.ResponseWriter, _ *http.Request) bool { _, _ = io.WriteString(w, page); return false })
		if _, _, err := b.List(context.Background(), "ac/", ""); err == nil {
			t.Errorf("%q passes for a list", page)
		}
	}
}

func TestBucket(t *testing.T) {
	server, b := newBucketServer(t)
	ctx := context.Background()
	data := []byte("some bytes")
	const key = "a b/c+d" // must be escaped
	if _, err := b.Head(ctx, key); !errors.Is(err, errNoObject) {
		t.Errorf("Head of nothing: %v", err)
	}
	if err := b.Put(ctx, key, bytes.NewReader(data), int64(len(data)), sha256.Sum256(data)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(server.get(key), data) {
		t.Errorf("stored %q", server.objects)
	}
	if object, err := b.Head(ctx, key); err != nil || object.Size != int64(len(data)) || object.Modified.IsZero() {
		t.Errorf("Head: %+v, %v", object, err)
	}
	for _, offset := range []int64{0, 5} {
		body, object, err := b.Get(ctx, key, offset)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(body)
		if !bytes.Equal(got, data[offset:]) || object.Size != int64(len(data))-offset {
			t.Errorf("Get from %d: %q, %+v", offset, got, object)
		}
	}
	err := b.Put(ctx, key, bytes.NewReader(data), int64(len(data)), sha256.Sum256(nil))
	var failure *s3Error
	if !errors.As(err, &failure) || failure.Code != "BadDigest" {
		t.Errorf("Put with a wrong hash: %v", err)
	}
	if err := errors.Join(b.Delete(ctx, key), b.Delete(ctx, key)); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if server.get(key) != nil {
		t.Error("not deleted")
	}
}

// The address names the account, so it must not get into a log, and neither must the key.
func TestBucketErrorsNameNothing(t *testing.T) {
	b := &s3Bucket{Endpoint: "account123.invalid", Bucket: "secretbucket", KeyID: "id", SecretKey: "secret", Region: "auto"}
	if err := b.open(); err != nil {
		t.Fatal(err)
	}
	_, err := b.Head(context.Background(), "key")
	if err == nil || strings.Contains(err.Error(), "account123") || strings.Contains(err.Error(), "secretbucket") {
		t.Errorf("error = %v", err)
	}
	b = &s3Bucket{Endpoint: "https://account123.invalid/path", Bucket: "b", KeyID: "id", SecretKey: "secret", Region: "auto"}
	if err := b.open(); err == nil || strings.Contains(err.Error(), "account123") {
		t.Errorf("open: %v", err)
	}
}

// TestLiveBucket is test/r2-live.sh: it measures a real bucket, below the prefix test/, and removes what it
// stored.
func TestLiveBucket(t *testing.T) {
	if os.Getenv("GROTZ_R2_LIVE") != "yes" {
		t.Skip("only for test/r2-live.sh")
	}
	b := &s3Bucket{
		Endpoint: os.Getenv("R2_ENDPOINT"), Bucket: os.Getenv("R2_BUCKET"), Region: "auto",
		KeyID: os.Getenv("R2_ACCESS_KEY_ID"), SecretKey: os.Getenv("R2_SECRET_ACCESS_KEY"),
	}
	if err := b.open(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()
	prefix := fmt.Sprintf("test/%d/", time.Now().UnixNano())
	var stored []string
	t.Cleanup(func() {
		// Not ctx, which may be what ended.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, key := range stored {
			if err := b.Delete(ctx, key); err != nil {
				t.Errorf("left behind: %s: %v", key, err)
			} else if _, err := b.Head(ctx, key); !errors.Is(err, errNoObject) {
				t.Errorf("%s after Delete: %v", key, err)
			}
		}
		t.Logf("removed %d objects", len(stored))
	})
	store := func(key string, data []byte, payload string, checksum [32]byte) error {
		stored = append(stored, key) // before the PUT: one that fails may have stored it
		return b.put(ctx, key, bytes.NewReader(data), int64(len(data)), payload, checksum, "")
	}

	if _, err := b.Head(ctx, prefix+"nothing"); !errors.Is(err, errNoObject) {
		t.Fatalf("Head of nothing: %v", err)
	}
	for _, size := range []struct {
		name  string
		bytes int
		times int
	}{{"4 KB", 4 << 10, 30}, {"1 MB", 1 << 20, 20}, {"100 MB", 100 << 20, 3}} {
		var puts, heads, gets, firsts []time.Duration
		data := make([]byte, size.bytes)
		for n := range size.times {
			copy(data, fmt.Sprintf("%s%d", prefix, n))
			sum := sha256.Sum256(data)
			key := fmt.Sprintf("%s%d-%d", prefix, size.bytes, n)
			began := time.Now()
			if err := store(key, data, hex.EncodeToString(sum[:]), sum); err != nil {
				t.Fatalf("Put of %s: %v", size.name, err)
			}
			puts = append(puts, time.Since(began))
			began = time.Now()
			if object, err := b.Head(ctx, key); err != nil || object.Size != int64(size.bytes) {
				t.Fatalf("Head of %s: %+v, %v", size.name, object, err)
			}
			heads = append(heads, time.Since(began))
			began = time.Now()
			body, _, err := b.Get(ctx, key, 0)
			if err != nil {
				t.Fatalf("Get of %s: %v", size.name, err)
			}
			firsts = append(firsts, time.Since(began))
			hash := sha256.New()
			_, err = io.Copy(hash, body)
			body.Close()
			if err != nil || [32]byte(hash.Sum(nil)) != sum {
				t.Fatalf("Get of %s: wrong bytes, %v", size.name, err)
			}
			gets = append(gets, time.Since(began))
		}
		for _, call := range []struct {
			name  string
			times []time.Duration
		}{{"put", puts}, {"head", heads}, {"get, answer", firsts}, {"get, all", gets}} {
			slices.Sort(call.times)
			n := len(call.times)
			t.Logf("%-7s %-12s n=%-3d p50 %-8v p95 %-8v max %v", size.name, call.name, n,
				call.times[n/2].Round(time.Millisecond), call.times[(n*95+99)/100-1].Round(time.Millisecond),
				call.times[n-1].Round(time.Millisecond))
		}
	}

	data := []byte("a small object")
	sum, wrong := sha256.Sum256(data), sha256.Sum256([]byte("another"))
	if err := store(prefix+"right", data, hex.EncodeToString(sum[:]), sum); err != nil {
		t.Errorf("a right x-amz-checksum-sha256 is refused: %v", err)
	} else {
		t.Log("a right x-amz-checksum-sha256 is accepted")
	}
	// A packed object must come back with its mark, and as it was sent, whatever it looks like.
	var zipped bytes.Buffer
	w := gzip.NewWriter(&zipped)
	_, _ = w.Write(bytes.Repeat([]byte("a line of text\n"), 100_000))
	_ = w.Close()
	key, mark := prefix+"packed", packMark(int64(zipped.Len()), 1_500_000)
	stored = append(stored, key)
	if err := b.PutPacked(ctx, key, bytes.NewReader(zipped.Bytes()), int64(zipped.Len()), sha256.Sum256(zipped.Bytes()), mark); err != nil {
		t.Errorf("a packed object: %v", err)
	}
	head, err := b.Head(ctx, key)
	if err != nil || head.Packed != mark || head.Size != int64(zipped.Len()) {
		t.Errorf("Head of a packed object: %+v, %v", head, err)
	}
	for _, offset := range []int{0, 100} {
		body, object, err := b.Get(ctx, key, int64(offset))
		if err != nil {
			t.Errorf("Get of a packed object from %d: %v", offset, err)
			continue
		}
		got, err := io.ReadAll(body)
		body.Close()
		if err != nil || object.Packed != mark || object.ETag != head.ETag || !bytes.Equal(got, zipped.Bytes()[offset:]) {
			t.Errorf("Get of a packed object from %d: %+v, %d bytes, %v", offset, object, len(got), err)
		}
	}
	for _, c := range []struct {
		name, payload string
		checksum      [32]byte
	}{
		{"x-amz-checksum-sha256", hex.EncodeToString(sum[:]), wrong},
		{"x-amz-content-sha256", hex.EncodeToString(wrong[:]), sum},
	} {
		key := prefix + "wrong-" + c.name
		err := store(key, data, c.payload, c.checksum)
		_, headErr := b.Head(ctx, key)
		if err == nil || !errors.Is(headErr, errNoObject) {
			t.Errorf("a wrong %s: Put says %v, and then Head says %v", c.name, err, headErr)
		} else {
			t.Logf("a wrong %s is refused: %v", c.name, err)
		}
	}
}
