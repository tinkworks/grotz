package main

import (
	"io"
	"net"
	"testing"
	"time"
)

// testWelcome answers a greeting as a main machine with the same image does.
func testWelcome(c net.Conn) {
	_, _ = io.ReadFull(c, make([]byte, len(linkHello+testLink+"\n")))
	_, _ = io.WriteString(c, linkSame)
}

// The main machine restarts: its port is closed when the connection comes, and open soon after.
func TestForwardWaitsForItsTarget(t *testing.T) {
	reserved, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := reserved.Addr().String()
	reserved.Close()
	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close()
	go func() { _ = serveForward(front, target, testLink) }()

	c, err := net.Dial("tcp", front.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond) // at least one try fails
	backend, err := net.Listen("tcp", target)
	if err != nil {
		t.Skipf("another program took the port: %v", err)
	}
	defer backend.Close()
	go func() {
		if b, err := backend.Accept(); err == nil {
			defer b.Close()
			testWelcome(b)
			_, _ = io.Copy(b, b)
		}
	}()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	got := make([]byte, 5)
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q", got)
	}
}

func TestDialWaitGivesUp(t *testing.T) {
	reserved, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := reserved.Addr().String()
	reserved.Close()
	if c, err := dialWait(target, testLink, 300*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("connected to a closed port")
	}
}

func TestForward(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); testWelcome(c); _, _ = io.Copy(c, c) }()
		}
	}()
	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close()
	go func() { _ = serveForward(front, backend.Addr().String(), testLink) }()

	c, err := net.Dial("tcp", front.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q", got)
	}
}
