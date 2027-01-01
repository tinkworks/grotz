package main

import (
	"bytes"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The private link: the proxy opens a few more listeners on the machine's private (Fly 6PN) address
// before it moves into its own network namespace, and forwards each accepted connection to the same
// port on loopback inside. The services (Buildfarm's server and worker, Valkey) keep listening on
// loopback only, so nothing outside the machine can reach them except through here, and only from the
// addresses in PRIVATE_ALLOW. Used by the executors (#29, #37).
//
// A machine that is allowed can still have another image, and so another compiler: an executor that was
// awake while the main machine was deployed connects again by itself (#136). So each connection begins with
// a greeting. The executor says which image it has; the main machine says whether that is its own, and only
// then is a byte passed on, in either direction. One process answers and passes on, so there is no moment
// in between, whenever the ports open. An executor from before this sends no greeting, and a main machine
// from before this answers with an error of Valkey's: nothing passes in either case.
const (
	privateFdsEnv   = "PRIVATE_FDS"   // "8980=7,8981=8,6379=9"
	privateAllowEnv = "PRIVATE_ALLOW" // comma-separated IPs or CIDRs; empty refuses every connection
	privateBindEnv  = "PRIVATE_BIND"  // an address to listen on; empty takes the machine's private IPv6
)

const (
	// An older side must take neither for its own protocol: to Valkey the first is an unknown command.
	linkHello = "grotz-link/1 " // then linkID and a line end
	linkSame  = "grotz-link/1 same\n"
	linkOther = "grotz-link/1 diff\n" // as long as linkSame
	// How long either side waits for the other's line. The main machine's ports take connections before
	// anything there reads them (main.go), so an executor tries again after this.
	greetWait = 5 * time.Second
	// How long a refused connection is kept, silent. A worker whose connection ends opens the next one at
	// once, so an executor from before the greeting would do that thousands of times a minute.
	refusedWait = 30 * time.Second
)

// linkID names what both machines must have in common: the image, and the greeting. Wake requests carry it
// too (scale.go). So an executor or a main machine from before the greeting, which can't work together with
// a newer one even if nothing else differs, takes that one for another image, and the executor stops
// instead of staying awake for nothing.
func linkID(image string) string { return image + "/link1" }

var errOtherMain = errors.New("the main machine has another image than this one")

// greet says on a new connection to the main machine which image this executor has. Any answer but
// linkSame is another image. None at all is a main machine that is starting or stopping.
func greet(connection net.Conn, id string) error {
	_ = connection.SetDeadline(time.Now().Add(greetWait))
	if _, err := io.WriteString(connection, linkHello+id+"\n"); err != nil {
		return errors.New("the main machine closed the connection")
	}
	answer := make([]byte, len(linkSame))
	n, err := io.ReadFull(connection, answer)
	if !bytes.HasPrefix([]byte(linkSame), answer[:n]) {
		return errOtherMain
	}
	if err != nil {
		return errors.New("the main machine didn't answer")
	}
	return connection.SetDeadline(time.Time{})
}

// privateListener is one listener made before the namespace change, kept as its file descriptor.
type privateListener struct {
	port string
	file *os.File
}

// openPrivate makes a listener for each port on the private address. It must run before the
// namespace change, where the machine's private address is still visible.
func openPrivate(ports []string) ([]privateListener, error) {
	var listeners []privateListener
	for _, port := range ports {
		if _, err := strconv.Atoi(port); err != nil {
			return nil, errors.New("PRIVATE_PORTS must be port numbers")
		}
		address := os.Getenv(privateBindEnv)
		if address == "" {
			var err error
			address, err = privateAddress()
			if err != nil {
				return nil, err
			}
		}
		listener, err := net.Listen("tcp", net.JoinHostPort(address, port))
		if err != nil {
			return nil, err
		}
		file, err := listener.(*net.TCPListener).File()
		listener.Close()
		if err != nil {
			return nil, err
		}
		fd := file.Fd()
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFD, 0); errno != 0 {
			return nil, os.NewSyscallError("fcntl", errno)
		}
		listeners = append(listeners, privateListener{port: port, file: file})
	}
	return listeners, nil
}

// privateAddress is the machine's Fly 6PN address: the first global unicast IPv6 address.
func privateAddress() (string, error) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return "", err
	}
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err != nil || ip.To4() != nil || !ip.IsGlobalUnicast() {
			continue
		}
		return ip.String(), nil
	}
	return "", errors.New("no private IPv6 address; set " + privateBindEnv)
}

// parseAllow reads PRIVATE_ALLOW into networks. A bare address is one host.
func parseAllow(value string) []*net.IPNet {
	var networks []*net.IPNet
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if !strings.Contains(item, "/") {
			if ip := net.ParseIP(item); ip != nil {
				bits := 128
				if ip.To4() != nil {
					ip, bits = ip.To4(), 32
				}
				networks = append(networks, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			}
			continue
		}
		if _, network, err := net.ParseCIDR(item); err == nil {
			networks = append(networks, network)
		}
	}
	return networks
}

func allowed(ip net.IP, networks []*net.IPNet) bool {
	for _, network := range networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// servePrivate accepts on a listener made by openPrivate and forwards each allowed connection to
// loopback:port, where the real service listens inside the namespace, if its greeting has id. It never returns.
func servePrivate(listener net.Listener, port, id string, networks []*net.IPNet) {
	for {
		connection, err := listener.Accept()
		if err != nil {
			log.Printf("private %s: %v", port, err)
			return
		}
		go forwardPrivate(connection, port, id, networks)
	}
}

func forwardPrivate(connection net.Conn, port, id string, networks []*net.IPNet) {
	defer connection.Close()
	peer := remoteIP(connection.RemoteAddr())
	if !allowed(peer, networks) {
		log.Printf("private %s: refused %s", port, peer)
		return
	}
	want := []byte(linkHello + id + "\n")
	hello := make([]byte, len(want))
	_ = connection.SetDeadline(time.Now().Add(greetWait))
	if n, _ := io.ReadFull(connection, hello); n == 0 {
		return // it only looked whether the port is open, or never said anything
	}
	if !bytes.Equal(hello, want) {
		log.Printf("private %s: refused an executor with another image", port)
		if bytes.HasPrefix(hello, []byte(linkHello)) {
			_, _ = io.WriteString(connection, linkOther)
		}
		_ = connection.SetDeadline(time.Now().Add(refusedWait))
		_, _ = io.Copy(io.Discard, connection) // until the executor ends it
		return
	}
	backend, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 5*time.Second)
	if err != nil {
		log.Printf("private %s: %v", port, err)
		return
	}
	defer backend.Close()
	if _, err := io.WriteString(connection, linkSame); err != nil {
		return
	}
	_ = connection.SetDeadline(time.Time{})
	pipe(connection, backend)
}

// pipe copies both ways until either side ends.
func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(b, a); done <- struct{}{} }()
	go func() { _, _ = io.Copy(a, b); done <- struct{}{} }()
	<-done
}

func remoteIP(address net.Addr) net.IP {
	switch a := address.(type) {
	case *net.TCPAddr:
		return a.IP
	}
	host, _, err := net.SplitHostPort(address.String())
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}
