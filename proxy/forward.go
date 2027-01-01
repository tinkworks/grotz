package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"sync/atomic"
	"time"
)

// forward listens on one address and sends each connection to another. The executor role uses it
// (start-executor.sh): Buildfarm finds the main worker's CAS by the name that worker registered in
// Valkey, 127.0.0.1:8981, which is right inside the main machine's namespace and nowhere else. On
// the executor, that address forwards to the main machine's private link. So does Valkey's, because a
// forward waits while the main machine restarts (dialWait). An executor that connects by itself asks
// for work without a pause. Every action it has in hand when the main machine restarts is lost either way.
//
// Each connection begins with the greeting in private.go. It returns nil once the main machine turns out to
// have another image: this executor can do nothing for it, and start-executor.sh then stops it.
func forward(listen, target string) error {
	image, err := imageID(imageFile)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	return serveForward(listener, target, linkID(image))
}

// How long a connection waits for the main machine. A client may give up before that and connect again
// (Buildfarm's Valkey client does after 10 s): what matters is that it isn't refused at once.
const forwardWait = 30 * time.Second

// dialWait connects to target and greets it, and tries again until limit has passed: the main machine's name
// is unknown and its ports are closed for some seconds when it restarts. Another image ends it at once.
func dialWait(target, id string, limit time.Duration) (net.Conn, error) {
	end := time.Now().Add(limit)
	for {
		connection, err := net.DialTimeout("tcp", target, 5*time.Second)
		if err == nil {
			if err = greet(connection, id); err == nil {
				return connection, nil
			}
			connection.Close()
			if errors.Is(err, errOtherMain) {
				return nil, err
			}
		}
		if !time.Now().Before(end) {
			// Without err, which can have the main machine's name.
			return nil, fmt.Errorf("no connection to the main machine in %s", limit)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func serveForward(listener net.Listener, target, id string) error {
	var other atomic.Bool
	for {
		connection, err := listener.Accept()
		if other.Load() {
			if err == nil {
				connection.Close()
			}
			return nil
		}
		if err != nil {
			return err
		}
		go func() {
			defer connection.Close()
			backend, err := dialWait(target, id, forwardWait)
			if err != nil {
				if !errors.Is(err, errOtherMain) {
					log.Printf("forward: %v", err)
				} else if !other.Swap(true) {
					log.Printf("forward: %v; stopping", err)
					listener.Close()
				}
				return
			}
			defer backend.Close()
			pipe(connection, backend)
		}()
	}
}
