package main

// What a new machine must show before it gets calls (#95): that it runs an action, that the action's output gets to
// the bucket, and that it can read it from there. It goes around the key check, straight to Buildfarm.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	testLimit         = 3 * time.Minute
	updateBlobsMethod = "/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchUpdateBlobs"
	readBlobMethod    = "/google.bytestream.ByteStream/Read"
)

// selfTest gets its output from nowhere but the bucket: the text is new each time, and the delegate only reads there.
func selfTest(ctx context.Context, transport http.RoundTripper, buildfarm, delegate string, files *savedFiles) error {
	if files == nil {
		return errors.New("there is no bucket (R2_*)")
	}
	var random [16]byte
	_, _ = rand.Read(random[:])
	text := []byte("grotz " + hex.EncodeToString(random[:]))
	want := sha256.Sum256(text)

	// Command: arguments (1), output_paths (7).
	var command []byte
	for _, argument := range []string{"/bin/sh", "-c", "printf %s \"$1\" > out", "sh", string(text)} {
		command = appendBytes(command, 1, []byte(argument))
	}
	command = appendBytes(command, 7, []byte("out"))
	// Action: command_digest (1), input_root_digest (2), do_not_cache (7).
	action := appendBytes(nil, 1, digestField(command))
	action = appendBytes(action, 2, digestField(nil))
	action = appendNumber(action, 7, 1)
	// BatchUpdateBlobsRequest: requests (2), each with digest (1) and data (2).
	var blobs []byte
	for _, blob := range [][]byte{command, action} {
		blobs = appendBytes(blobs, 2, appendBytes(appendBytes(nil, 1, digestField(blob)), 2, blob))
	}
	answer, err := callGrpc(ctx, transport, buildfarm+updateBlobsMethod, blobs)
	if err != nil {
		return fmt.Errorf("storing an action: %w", err)
	}
	for _, message := range answer { // responses (1), each with a status (2), with a code (1)
		err := eachField(message, func(field uint64, value []byte) error {
			if code, _ := varintField(lengthField(value, 2), 1); field == 1 && code != 0 {
				return fmt.Errorf("storing an action: status %d", code)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	// ExecuteRequest: skip_cache_lookup (3), action_digest (6).
	answer, err = callGrpc(ctx, transport, buildfarm+executeMethod, appendBytes(appendNumber(nil, 3, 1), 6, digestField(action)))
	if err != nil {
		return fmt.Errorf("running an action: %w", err)
	}
	if len(answer) == 0 {
		return errors.New("running an action: no answer")
	}
	last := answer[len(answer)-1]
	response := lengthField(lengthField(last, 5), 2)
	result := lengthField(response, 1)
	if code, _ := varintField(lengthField(response, 3), 1); code != 0 || result == nil {
		return fmt.Errorf("running an action: status %d: %.200q", code, lengthField(lengthField(response, 3), 2))
	}
	if code, _ := varintField(result, 4); code != 0 {
		return fmt.Errorf("the action ended with %d", code)
	}
	output := lengthField(lengthField(result, 2), 2)
	if string(lengthField(output, 1)) != hex.EncodeToString(want[:]) {
		return errors.New("the action's output is wrong")
	}

	waiting, err := files.ofResult(ctx, result)
	for ; err != nil || len(waiting) > 0; waiting, err = files.waiting(ctx, digestRecord(want, len(text)), true) {
		select {
		case <-ctx.Done():
			return fmt.Errorf("the output didn't get to the bucket (%v)", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
	// ReadRequest: resource_name (1). ReadResponse: data (10).
	name := fmt.Sprintf("blobs/%x/%d", want, len(text))
	answer, err = callGrpc(ctx, transport, delegate+readBlobMethod, appendBytes(nil, 1, []byte(name)))
	if err != nil {
		return fmt.Errorf("reading the output from the bucket: %w", err)
	}
	var got []byte
	for _, message := range answer {
		got = append(got, lengthField(message, 10)...)
	}
	if !bytes.Equal(got, text) {
		return errors.New("the bucket has another output than the action's")
	}
	return nil
}

// digestField is a Digest: hash (1), size_bytes (2).
func digestField(blob []byte) []byte {
	return appendNumber(appendBytes(nil, 1, fmt.Appendf(nil, "%x", sha256.Sum256(blob))), 2, uint64(len(blob)))
}

func digestRecord(hash [sha256.Size]byte, size int) []byte {
	return binary.BigEndian.AppendUint64(hash[:], uint64(size))
}

// callGrpc makes a call with one message and returns those of the answer.
func callGrpc(ctx context.Context, transport http.RoundTripper, url string, message []byte) ([][]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(grpcFrame(message)))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/grpc")
	request.Header.Set("Te", "trailers")
	response, err := transport.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var messages [][]byte
	for {
		message, err := readMessage(response.Body, maxResultFrame)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	status := response.Trailer.Get("Grpc-Status")
	said := response.Trailer.Get("Grpc-Message")
	if status == "" {
		status, said = response.Header.Get("Grpc-Status"), response.Header.Get("Grpc-Message")
	}
	if status != "0" {
		return nil, fmt.Errorf("HTTP status %d, gRPC status %q: %.200q", response.StatusCode, status, said)
	}
	return messages, nil
}
