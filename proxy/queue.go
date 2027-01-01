package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

const (
	executePathSuffix = "Execution/Execute"
	// An Execute response can inline outputs; anything larger than this is not inspected.
	maxSniffFrame = 4 << 20
	// The name the main machine's worker has in buildfarm.yml.
	mainWorker = "127.0.0.1:8981"
)

// queueSniffer reassembles the gRPC response frames of an Execute call and reads from the final
// ExecuteResponse how long the action queued, which worker ran it and for how long. It is
// best-effort and never affects the call.
type queueSniffer struct {
	buf      []byte
	disabled bool
	queueMs  *int64
	worker   string
	execMs   *int64
	// onResponse, if set, gets each ExecuteResponse (usage.go).
	onResponse func(executeResponse []byte)
	heldMs     *int64 // how long the proxy held the call back (admit.go)
}

func newQueueSniffer(path string) *queueSniffer {
	if !strings.HasSuffix(path, executePathSuffix) {
		return nil
	}
	return &queueSniffer{}
}

func (s *queueSniffer) Write(p []byte) {
	if s == nil || s.disabled {
		return
	}
	if len(s.buf)+len(p) > maxSniffFrame+5 {
		s.disabled = true
		s.buf = nil
		return
	}
	s.buf = append(s.buf, p...)
	for len(s.buf) >= 5 {
		if s.buf[0] != 0 {
			s.disabled = true
			s.buf = nil
			return
		}
		size := int(binary.BigEndian.Uint32(s.buf[1:5]))
		if size > maxSniffFrame {
			s.disabled = true
			s.buf = nil
			return
		}
		if len(s.buf) < 5+size {
			return
		}
		s.read(s.buf[5 : 5+size])
		s.buf = s.buf[5+size:]
	}
}

// sniffWriter passes writes through to the response's writer while queueSniffer sees them.
type sniffWriter struct {
	http.ResponseWriter
	sniff *queueSniffer
}

func (w *sniffWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.sniff.Write(p[:n])
	}
	return n, err
}

// setHeld notes how long the call was held back.
func (w *sniffWriter) setHeld(held time.Duration) {
	ms := held.Milliseconds()
	w.sniff.heldMs = &ms
}

func (w *sniffWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// read takes what it can from google.longrunning.Operation.response (5) -> Any.value (2) ->
// ExecuteResponse.result (1) -> ActionResult.execution_metadata (9): worker (1), queued_timestamp
// (2), worker_start_timestamp (3), execution_start_timestamp (7) and
// execution_completed_timestamp (8). A result from the cache (ExecuteResponse.cached_result, 2)
// names the run that made it, so its worker and run time aren't this call's.
func (s *queueSniffer) read(operation []byte) {
	executeResponse := lengthField(lengthField(operation, 5), 2)
	if s.onResponse != nil && executeResponse != nil {
		s.onResponse(executeResponse)
	}
	metadata := lengthField(lengthField(executeResponse, 1), 9)
	if metadata == nil {
		return
	}
	if ms := millisBetween(metadata, 2, 3); ms != nil {
		s.queueMs = ms
	}
	if cached, _ := varintField(executeResponse, 2); cached != 0 {
		return
	}
	if name := lengthField(metadata, 1); len(name) > 0 {
		s.worker = workerName(string(name))
	}
	if ms := millisBetween(metadata, 7, 8); ms != nil {
		s.execMs = ms
	}
}

// workerName is what the history keeps of a worker's name. An executor's holds its app's name,
// which is a secret, so only a short hash of it is kept.
func workerName(name string) string {
	if name == mainWorker {
		return "main"
	}
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:6])
}

// millisBetween is the time from one Timestamp field of data to another, never below zero, or nil
// if either is missing.
func millisBetween(data []byte, from, to uint64) *int64 {
	start, okStart := timestampField(data, from)
	end, okEnd := timestampField(data, to)
	if !okStart || !okEnd {
		return nil
	}
	ms := max((end-start)/int64(1e6), 0)
	return &ms
}

// lengthField returns the last length-delimited field with the given number.
func lengthField(data []byte, want uint64) []byte {
	var out []byte
	_ = eachField(data, func(field uint64, value []byte) error {
		if field == want {
			out = value
		}
		return nil
	})
	return out
}

// varintField returns the varint field with the given number, if present.
func varintField(data []byte, want uint64) (uint64, bool) {
	var value uint64
	found := false
	for len(data) > 0 {
		tag, n := uvarint(data)
		if n == 0 {
			return 0, false
		}
		data = data[n:]
		switch tag & 7 {
		case 0:
			v, m := uvarint(data)
			if m == 0 {
				return 0, false
			}
			if tag>>3 == want {
				value = v
				found = true
			}
			data = data[m:]
		case 1:
			if len(data) < 8 {
				return 0, false
			}
			data = data[8:]
		case 5:
			if len(data) < 4 {
				return 0, false
			}
			data = data[4:]
		case 2:
			size, m := uvarint(data)
			if m == 0 || size > uint64(len(data)-m) {
				return 0, false
			}
			data = data[m+int(size):]
		default:
			return 0, false
		}
	}
	return value, found
}

// timestampField returns a google.protobuf.Timestamp field of data in Unix nanoseconds.
func timestampField(data []byte, want uint64) (int64, bool) {
	timestamp := lengthField(data, want)
	if timestamp == nil {
		return 0, false
	}
	seconds, ok := varintField(timestamp, 1)
	if !ok {
		return 0, false
	}
	nanos, _ := varintField(timestamp, 2)
	return int64(seconds)*int64(1e9) + int64(nanos), true
}
