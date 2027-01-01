package main

// `proxy delegate` is Buildfarm's read-only storage behind the worker's cache: gRPC without TLS on
// loopback, inside the network namespace. It holds no key and no state. What it is asked it asks
// `proxy store` (store.go), and when that doesn't answer, a blob is missing.
//
// Buildfarm 2.18.1 calls two methods of such a storage (GrpcCAS.java), and each has its own trap:
//
//   - FindMissingBlobs, without a deadline and on the thread of the call it is for. If it fails with
//     UNAVAILABLE, so may the worker, and the server then forgets the worker, its only one. So this
//     always answers, and its port is never closed: `proxy listen` opens it, start.sh holds it, and calls
//     wait in it for the moment that a new delegate takes.
//   - ByteStream.Read, whose NOT_FOUND before the first byte is a plain miss. After the first byte the
//     worker tries again from where it was, if the error is one to try again after, such as ABORTED, and
//     by then `proxy store` calls the blob missing.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	delegateAddress = "127.0.0.1:9092" // start.sh has it too
	delegateFdEnv   = "DELEGATE_FD"

	// Larger than Buildfarm can send: a question has the blobs of one call to it.
	maxQuestion = 64 << 20
)

// openDelegate opens the delegate's port in the new network namespace, if there is a store, and lets it
// survive the exec. Without the port there must be no delegate in Buildfarm's settings: start.sh looks for
// DELEGATE_FD.
func openDelegate(environment []string) []string {
	var store bool
	for _, v := range environment {
		store = store || strings.HasPrefix(v, storePidEnv+"=")
	}
	if !store {
		return environment
	}
	listener, err := net.Listen("tcp", delegateAddress)
	if err != nil {
		log.Printf("store: %v; no second tier", err)
		return environment
	}
	file, err := listener.(*net.TCPListener).File()
	listener.Close()
	if err != nil {
		log.Printf("store: %v; no second tier", err)
		return environment
	}
	fd := file.Fd()
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFD, 0); errno != 0 {
		log.Printf("store: %v; no second tier", os.NewSyscallError("fcntl", errno))
		return environment
	}
	openDelegateFile = file
	return append(environment, delegateFdEnv+"="+strconv.Itoa(int(fd)))
}

// Kept, so that the garbage collector doesn't close it before the exec.
var openDelegateFile *os.File

// delegateMain is `proxy delegate`. It never ends by itself.
func delegateMain() error {
	fd, err := strconv.Atoi(os.Getenv(delegateFdEnv))
	if err != nil {
		return errors.New(delegateFdEnv + " is missing: start this through `proxy listen`")
	}
	listener, err := net.FileListener(os.NewFile(uintptr(fd), "delegate"))
	if err != nil {
		return err
	}
	return newDelegateServer(newDelegate(storeSocket)).Serve(listener)
}

func newDelegateServer(handler http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	protocols.SetHTTP1(true) // for the metrics
	return &http.Server{
		Handler:   handler,
		Protocols: protocols,
		// Buildfarm sends everything over one connection.
		HTTP2: &http.HTTP2Config{MaxConcurrentStreams: 1 << 16, MaxReadFrameSize: 1 << 20},
	}
}

type delegate struct {
	store *http.Client
	// How long to wait for an answer, longer than the store's own limits; only a store that hangs takes it.
	question, read, idle time.Duration
	// For telling the store about a blob.
	notice time.Duration
	// For so long after its start, a read from an offset on is taken for one that the last delegate died in.
	started time.Time
	young   time.Duration
	// After that, don't ask again for a while.
	pause     time.Duration
	downUntil atomic.Int64

	storeErrors, cut, unsupported atomic.Int64
}

func newDelegate(socket string) *delegate {
	return &delegate{
		store: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", socket)
			},
			MaxIdleConnsPerHost: 256,
			DisableCompression:  true,
		}},
		question: 5 * time.Second,
		read:     20 * time.Second,
		idle:     20 * time.Second,
		notice:   time.Second,
		started:  time.Now(),
		young:    10 * time.Second,
		pause:    5 * time.Second,
	}
}

func (g *delegate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.passSaved(w, r) {
		return
	}
	switch r.URL.Path {
	case "/build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs":
		g.findMissing(w, r)
	case "/google.bytestream.ByteStream/Read":
		g.readBlob(w, r)
	case "/metrics":
		g.metrics(w, r)
	default:
		g.unsupported.Add(1)
		refuse(w, r, "12", "not a method of this storage", http.StatusNotFound)
	}
}

var errPaused = errors.New("the store didn't answer a moment ago")

// ask sends a request to the store. The error is for the store itself: no answer, or not in time.
func (g *delegate) ask(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	if time.Now().UnixNano() < g.downUntil.Load() {
		return nil, errPaused
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://store"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	return g.store.Do(request)
}

// down notes that the store failed, unless it was the caller that left, or the store wasn't asked: that
// must not make the pause longer.
func (g *delegate) down(caller context.Context, err error) {
	if caller.Err() != nil || errors.Is(err, errPaused) {
		return
	}
	g.storeErrors.Add(1)
	now := time.Now()
	if was := g.downUntil.Swap(now.Add(g.pause).UnixNano()); now.UnixNano()-was > int64(time.Minute) {
		log.Printf("delegate: the store doesn't answer, so its blobs are missing: %v", err)
	}
}

func (g *delegate) findMissing(w http.ResponseWriter, r *http.Request) {
	message, err := readMessage(r.Body, maxQuestion)
	if err != nil {
		refuse(w, r, "13", "malformed request", http.StatusBadRequest)
		return
	}
	// FindMissingBlobsRequest: blob_digests is 2, digest_function 3 (0 is not set, 1 SHA-256).
	var raw [][]byte
	err = eachField(message, func(field uint64, value []byte) error {
		if field == 2 {
			raw = append(raw, value)
		}
		return nil
	})
	if err != nil {
		refuse(w, r, "13", "malformed request", http.StatusBadRequest)
		return
	}
	function, _ := varintField(message, 3)
	answer := g.missing(r.Context(), raw, function <= 1)
	var response []byte
	for i, value := range raw {
		if answer[i] != 0 { // FindMissingBlobsResponse.missing_blob_digests is 2
			response = binary.AppendUvarint(append(response, 2<<3|2), uint64(len(value)))
			response = append(response, value...)
		}
	}
	w.Header().Set("Content-Type", "application/grpc")
	_, _ = w.Write(append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(response))), response...))
	w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
}

// missing has a byte for each digest, 0 only if the store said that it is there.
func (g *delegate) missing(caller context.Context, raw [][]byte, supported bool) []byte {
	answer := bytes.Repeat([]byte{1}, len(raw))
	if !supported || len(raw) == 0 {
		return answer
	}
	question := make([]byte, 0, len(raw)*digestSize)
	var asked []int
	for i, value := range raw { // Digest: hash is 1, size_bytes 2
		hash, ok := parseHash(string(lengthField(value, 1)))
		size, _ := varintField(value, 2)
		if ok && size > 0 && size <= maxBlob {
			question = binary.BigEndian.AppendUint64(append(question, hash[:]...), size)
			asked = append(asked, i)
		}
	}
	if len(asked) == 0 {
		return answer
	}
	ctx, cancel := context.WithTimeout(caller, g.question)
	defer cancel()
	response, err := g.ask(ctx, http.MethodPost, "/missing", question)
	if err != nil {
		g.down(caller, err)
		return answer
	}
	defer response.Body.Close()
	got, err := io.ReadAll(io.LimitReader(response.Body, int64(len(asked))+1))
	if err == nil && (response.StatusCode != http.StatusOK || len(got) != len(asked)) {
		err = fmt.Errorf("HTTP %d, %d bytes for %d blobs", response.StatusCode, len(got), len(asked))
	}
	if err != nil {
		g.down(caller, err)
		return answer
	}
	for n, i := range asked {
		answer[i] = got[n]
	}
	return answer
}

func (g *delegate) readBlob(w http.ResponseWriter, r *http.Request) {
	message, err := readMessage(r.Body, 64<<10)
	if err != nil {
		refuse(w, r, "13", "malformed request", http.StatusBadRequest)
		return
	}
	// ReadRequest: resource_name is 1, read_offset 2, read_limit 3.
	name, size, compressed, ok := parseResource(string(lengthField(message, 1)))
	offset, _ := varintField(message, 2)
	limit, _ := varintField(message, 3)
	// A part without the end can't be checked, and Buildfarm asks for none. It does ask for compressed
	// blobs, for a Bazel with --remote_cache_compression, but can't take one: it counts the compressed bytes
	// as if they were the blob's (ReadThroughInputStream). So that Bazel isn't told again that the blob is
	// there, and uploads it, it is missing from now on.
	if ok && compressed {
		g.avoid(r.Context(), name, size, "")
	}
	if !ok || compressed || offset > uint64(size) || limit != 0 && limit < uint64(size)-offset {
		g.unsupported.Add(1)
		refuse(w, r, "5", "not stored in this form", http.StatusNotFound)
		return
	}
	// The worker tries a read that broke off five times more, at once, and then the build fails. A blob that is
	// missing it can do without: if delegates die one after the other, no build has to wait for the last one.
	if offset > 0 && time.Since(g.started) < g.young {
		g.avoid(r.Context(), name, size, "")
		refuse(w, r, "5", "the delegate ended while it sent this", http.StatusNotFound)
		return
	}
	// The timer ends the call to the store when it neither answers nor sends, and not while
	// Buildfarm takes its time.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var late atomic.Bool
	// The store reads what is before the offset too, for the hash.
	timer := time.AfterFunc(g.read+time.Duration(offset/minRate)*time.Second, func() {
		late.Store(true)
		cancel()
	})
	defer timer.Stop()
	response, err := g.ask(ctx, http.MethodGet, fmt.Sprintf("/blob/%s/%d?%d", name, size, offset), nil)
	timer.Stop()
	if err != nil {
		if late.Load() {
			g.avoid(r.Context(), name, size, "late")
		}
		g.down(r.Context(), err)
		refuse(w, r, "5", "the store doesn't answer", http.StatusNotFound)
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		refuse(w, r, "5", "not in the store", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/grpc")
	flusher := http.NewResponseController(w)
	const chunk, room = 128 << 10, 16
	buffer := make([]byte, room+chunk)
	for left := size - int64(offset); left > 0; {
		timer.Reset(g.idle)
		n, err := io.ReadFull(response.Body, buffer[room:room+min(left, chunk)])
		timer.Stop()
		if err != nil {
			g.cut.Add(1)
			if late.Load() {
				g.avoid(r.Context(), name, size, "late")
			}
			w.Header().Set(http.TrailerPrefix+"Grpc-Status", "10")
			w.Header().Set(http.TrailerPrefix+"Grpc-Message", "the store stopped sending")
			return
		}
		left -= int64(n)
		// ReadResponse: data is 10. Its frame goes right before the bytes.
		field := binary.AppendUvarint([]byte{10<<3 | 2}, uint64(n))
		frame := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(field)+n)), field...)
		start := room - len(frame)
		copy(buffer[start:], frame)
		if _, err := w.Write(buffer[start : room+n]); err != nil {
			return
		}
		if err := flusher.Flush(); err != nil {
			return
		}
	}
	w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
}

// avoid tells the store that a blob couldn't be given out, before Buildfarm hears of it. To the store, a
// call that is late looks the same as a caller that left.
func (g *delegate) avoid(caller context.Context, name string, size int64, why string) {
	hash, _ := parseHash(name)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(caller), g.notice)
	defer cancel()
	response, err := g.ask(ctx, http.MethodPost, "/avoid?"+why, binary.BigEndian.AppendUint64(hash[:], uint64(size)))
	if err != nil {
		g.down(context.Background(), err)
		return
	}
	response.Body.Close()
}

// parseResource reads INSTANCE/blobs/HASH/SIZE and INSTANCE/compressed-blobs/zstd/HASH/SIZE. Other hash
// functions have their name before the hash.
func parseResource(resource string) (hash string, size int64, compressed, ok bool) {
	parts := strings.Split(resource, "/")
	if len(parts) < 3 {
		return "", 0, false, false
	}
	compressed = len(parts) > 3 && parts[len(parts)-4] == "compressed-blobs" && parts[len(parts)-3] == "zstd"
	hash = parts[len(parts)-2]
	size, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	_, isHash := parseHash(hash)
	return hash, size, compressed, (compressed || parts[len(parts)-3] == "blobs") && isHash && err == nil && size > 0
}

// readMessage reads the one message of a request.
func readMessage(body io.Reader, most uint32) ([]byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(body, head[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(head[1:])
	if head[0] != 0 || size > most {
		return nil, errMalformed
	}
	message := make([]byte, size)
	_, err := io.ReadFull(body, message)
	return message, err
}

// metrics are the store's counters and this process's own, which start anew when it does.
func (g *delegate) metrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	up := 0
	if request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://store/metrics", nil); err == nil {
		if response, err := g.store.Do(request); err == nil {
			if text, err := io.ReadAll(response.Body); err == nil {
				up = 1
				_, _ = w.Write(text)
			}
			response.Body.Close()
		}
	}
	fmt.Fprintf(w, "# TYPE grotz_store_up gauge\ngrotz_store_up %d\n", up)
	fmt.Fprintf(w, "# TYPE grotz_delegate_store_errors_total counter\ngrotz_delegate_store_errors_total %d\n", g.storeErrors.Load())
	fmt.Fprintf(w, "# TYPE grotz_delegate_cut_reads_total counter\ngrotz_delegate_cut_reads_total %d\n", g.cut.Load())
	fmt.Fprintf(w, "# TYPE grotz_delegate_unsupported_total counter\ngrotz_delegate_unsupported_total %d\n", g.unsupported.Load())
}
