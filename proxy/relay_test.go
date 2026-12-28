package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// counting counts what is read from it, which is what its request has sent.
type counting struct {
	io.Reader
	n *atomic.Int64
}

func (c counting) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// A Buildfarm that has stopped reading some uploads must still answer every other call (#76).
func TestStuckUploadsHoldUpNothingElse(t *testing.T) {
	// As Buildfarm's server: one window of 1 MiB for the whole connection, and the same for a stream.
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	release := make(chan struct{})
	buildfarm := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("stuck") != "" {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = io.Copy(w, r.Body)
	}))
	buildfarm.Config.Protocols = protocols
	buildfarm.Config.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerConnection: 1 << 20, MaxReceiveBufferPerStream: 1 << 20}
	buildfarm.Start()
	defer buildfarm.Close()
	defer close(release)
	target, err := url.Parse(buildfarm.URL)
	if err != nil {
		t.Fatal(err)
	}

	server := newServer(&httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(target) },
		Transport: newBackend(),
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()

	// As Fly: every client's calls on one connection.
	fly := &http.Client{Transport: cleartextHTTP2()}
	call := func(ctx context.Context, path, stuck string, body io.Reader) (int64, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+listener.Addr().String()+path, body)
		if err != nil {
			return 0, err
		}
		if stuck != "" {
			r.Header.Set("stuck", stuck)
		}
		response, err := fly.Do(r)
		if err != nil {
			return 0, err
		}
		defer response.Body.Close()
		return io.Copy(io.Discard, response.Body)
	}

	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	blob := bytes.Repeat([]byte("x"), 4<<20)
	var sent atomic.Int64
	for range 20 {
		go func() { _, _ = call(stop, uploadPath, "yes", counting{bytes.NewReader(blob), &sent}) }()
	}
	// Until they have sent all they can.
	for last := int64(-1); last != sent.Load() || last == 0; time.Sleep(300 * time.Millisecond) {
		last = sent.Load()
	}
	if sent.Load() >= 20*int64(len(blob)) {
		t.Fatal("the uploads weren't stuck, so nothing was tested")
	}

	ctx, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	if n, err := call(ctx, "/build.bazel.remote.execution.v2.ActionCache/GetActionResult", "", strings.NewReader("lookup")); n != 6 || err != nil {
		t.Errorf("a lookup beside stuck uploads: %d bytes, %v", n, err)
	}
	if n, err := call(ctx, uploadPath, "", bytes.NewReader(blob)); n != int64(len(blob)) || err != nil {
		t.Errorf("an upload beside stuck uploads: %d bytes, %v", n, err)
	}
}

func TestUploadLanes(t *testing.T) {
	b := newBackend()
	for want := range uploadLanes {
		if got := b.take(); got != want {
			t.Fatalf("upload %d got lane %d, want one of its own", want, got)
		}
	}
	if got := b.take(); got != 0 {
		t.Errorf("with all lanes busy an upload got lane %d, want 0 to be shared", got)
	}
	b.release(7)
	if got := b.take(); got != 7 {
		t.Errorf("got lane %d, want 7, the only free one", got)
	}
	// A failed call gives its lane back too.
	b = newBackend()
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:1"+uploadPath, nil)
	if response, err := b.RoundTrip(r); err == nil {
		response.Body.Close()
		t.Fatal("nothing listens there, but the call went through")
	}
	if got := b.take(); got != 0 {
		t.Errorf("got lane %d after a failed call, want 0 again", got)
	}
}
