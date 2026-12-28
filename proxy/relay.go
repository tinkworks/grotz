package main

// The server's side of the proxy, set up so that an upload nobody reads holds up nothing but itself.
//
// In HTTP/2 every stream has a window, the bytes it may send before the other side has read them, and
// so has the connection, for all its streams together. Go gives the two the same size, 1 MiB. So a
// single upload that Buildfarm had stopped reading filled the connection's window, and then no other
// call on it could send a byte, not even the few of a lookup in the cache. Fly sends everybody's calls
// over a few connections, so all builds stood still, with the machine idle, until the stuck call's
// client gave up (#76). On the way to Buildfarm this can't happen: grpc-java's connection window opens
// again as bytes arrive, read or not.

import (
	"net/http"
	"time"
)

const (
	// Calls at once on one connection, and what each may send before it is read. A smaller window
	// would slow a single upload down: it sends no more than that in a round trip.
	maxStreams   = 1000
	streamWindow = 1 << 20
	// This many uploads can stand still, each with its window full, before they hold up the other
	// calls on their connection. It bounds the memory a connection can take here.
	stuckUploads = 256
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
