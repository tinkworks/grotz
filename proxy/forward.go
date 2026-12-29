package main

import (
	"fmt"
	"log"
	"net"
	"time"
)

// forward listens on one address and sends each connection to another. The executor role uses it
// (start-executor.sh): Buildfarm finds the main worker's CAS by the name that worker registered in
// Valkey, 127.0.0.1:8981, which is right inside the main machine's namespace and nowhere else. On
// the executor, that address forwards to the main machine's private link. So does Valkey's, because a
// forward waits while the main machine restarts (dialWait). An executor that connects by itself asks
// for work without a pause, and fails each action whose inputs it is still fetching. Actions that run
// when the main machine stops are lost either way: it forgets its queue.
func forward(listen, target string) error {
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	return serveForward(listener, target)
}

// How long a connection waits for the main machine. A client may give up before that and connect again
// (Buildfarm's Valkey client does after 10 s): what matters is that it isn't refused at once.
const forwardWait = 30 * time.Second

// dialWait connects to target, and tries again until limit has passed: the main machine's name is
// unknown and its ports are closed for some seconds when it restarts.
func dialWait(target string, limit time.Duration) (net.Conn, error) {
	end := time.Now().Add(limit)
	for {
		connection, err := net.DialTimeout("tcp", target, 5*time.Second)
		if err == nil {
			return connection, nil
		}
		if !time.Now().Before(end) {
			return nil, fmt.Errorf("no connection in %s: %w", limit, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func serveForward(listener net.Listener, target string) error {
	for {
		connection, err := listener.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer connection.Close()
			backend, err := dialWait(target, forwardWait)
			if err != nil {
				log.Printf("forward: %v", err)
				return
			}
			defer backend.Close()
			pipe(connection, backend)
		}()
	}
}
