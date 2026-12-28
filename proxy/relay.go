package main

// The connections on both sides of the proxy, set up so that an upload nobody reads holds up nothing
// but itself.
//
// In HTTP/2 every stream has a window, the bytes it may send before the other side has read them, and
// so has the connection, for all its streams together. Both Go and Buildfarm (grpc-java) give the two
// the same size, 1 MiB. So a single upload whose reader has stopped fills the connection's window, and
// then no other call on it can send a byte, not even the few of a lookup in the cache. Fly sends
// everybody's calls over a few connections, and one led on to Buildfarm, so all builds stood still, with
// the machine idle, until the stuck call's client gave up (#76).

import (
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	// Calls at once on one of Fly's connections, and what each may send before it is read. A smaller
	// window would slow a single upload down: it sends no more than that in a round trip.
	maxStreams   = 1000
	streamWindow = 1 << 20
	// What a connection takes from all its calls together, which bounds the proxy's memory. So this many
	// uploads can stand still, each with its window full, before they hold up the other calls on it.
	stuckUploads = 256
	// Connections to Buildfarm for uploads. Past that, uploads share.
	uploadLanes = 128

	uploadPath = "/google.bytestream.ByteStream/Write"
)

// newServer serves callers: Fly's proxy, or another machine through flycast.
func newServer(handler http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true) // Fly's health check
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{
		Handler:   handler,
		Protocols: protocols,
		HTTP2: &http.HTTP2Config{
			MaxConcurrentStreams:          maxStreams,
			MaxReceiveBufferPerStream:     streamWindow,
			MaxReceiveBufferPerConnection: stuckUploads * streamWindow,
		},
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No read or write timeout: a call lasts as long as its compile or upload.
	}
}

// backend sends calls on to Buildfarm. Its windows can't be set apart from here, so uploads get
// connections of their own, and everything else, which Buildfarm always reads to its end, shares one.
type backend struct {
	calls *http.Transport

	mu      sync.Mutex
	uploads [uploadLanes]struct {
		transport *http.Transport
		busy      int
	}
}

func newBackend() *backend {
	b := &backend{calls: cleartextHTTP2()}
	for i := range b.uploads {
		b.uploads[i].transport = cleartextHTTP2()
	}
	return b
}

func cleartextHTTP2() *http.Transport {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Transport{Protocols: protocols, DisableCompression: true, IdleConnTimeout: 2 * time.Minute}
}

func (b *backend) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != uploadPath {
		return b.calls.RoundTrip(r)
	}
	lane := b.take()
	response, err := b.uploads[lane].transport.RoundTrip(r)
	if err != nil {
		b.release(lane)
		return nil, err
	}
	response.Body = &releasing{response.Body, sync.OnceFunc(func() { b.release(lane) })}
	return response, nil
}

// take returns the first of the least busy lanes, so that as few connections as possible stay open.
func (b *backend) take() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	least := 0
	for i := range b.uploads {
		if b.uploads[i].busy < b.uploads[least].busy {
			least = i
		}
	}
	b.uploads[least].busy++
	return least
}

func (b *backend) release(lane int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.uploads[lane].busy--
}

// releasing is a response's body that gives the upload's lane back when it is closed.
type releasing struct {
	io.ReadCloser
	release func()
}

func (r *releasing) Close() error {
	defer r.release()
	return r.ReadCloser.Close()
}
