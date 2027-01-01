package main

// The namespaces of the action cache (#70). Buildfarm has one action cache, looked up by the digest of an
// Action. An Action's platform is part of it, so an Action with the property grotz-tenant=owner/repo has a
// digest no other tenant's has. This checks that whoever writes a result owns the Action it is for:
// Execute and UpdateActionResult name an Action by its digest, and the proxy reads that Action from
// Buildfarm's CAS and looks at its property before it lets the call through. The Action is checked
// against the digest, so it doesn't matter what the CAS says, or who stored it.
//
// What can't be read or decoded is refused. Reads aren't checked: see "What is and isn't isolated" in the
// README.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"
)

const (
	tenantProperty = "grotz-tenant"

	reapi              = "/build.bazel.remote.execution.v2."
	executeMethod      = reapi + "Execution/Execute"
	updateResultMethod = reapi + "ActionCache/UpdateActionResult"
	readBlobsMethod    = reapi + "ContentAddressableStorage/BatchReadBlobs"

	// An ExecuteRequest is a digest and a few flags. An UpdateActionResult can have a small action's
	// output in it: as much as grpc-java takes by default.
	maxExecuteRequest = 64 << 10
	maxUpdateRequest  = 4 << 20
	// An Action is two digests and a platform.
	maxAction       = 1 << 20
	actionReadLimit = 30 * time.Second
)

// tenantMethods are the calls Bazel makes (9.3.3: GrpcCacheClient, ByteStreamUploader, GrpcRemoteExecutor,
// RemoteServerCapabilities). Buildfarm has more, and a tenant gets none of them: Operations lists and cancels
// everybody's actions, OperationQueue and WorkerProfile are for its workers, and Fetch downloads for the
// caller. Bazel doesn't use GetTree or the Batch calls, and SplitBlob and SpliceBlob only with an
// experimental flag.
var tenantMethods = map[string]bool{
	reapi + "Capabilities/GetCapabilities":               true,
	reapi + "ActionCache/GetActionResult":                true,
	updateResultMethod:                                   true,
	reapi + "ContentAddressableStorage/FindMissingBlobs": true,
	executeMethod:                                    true,
	reapi + "Execution/WaitExecution":                true,
	"/google.bytestream.ByteStream/Read":             true,
	"/google.bytestream.ByteStream/Write":            true,
	"/google.bytestream.ByteStream/QueryWriteStatus": true,
}

// namespaces lets through what the caller's tenant may do. It is there only with GROTZ_ROOT.
type namespaces struct {
	next      http.Handler
	transport http.RoundTripper
	buildfarm string // http://host:port
}

func (n *namespaces) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tenant := tenantOf(r.Context())
	// A path in another spelling is another method, or none, to Buildfarm.
	if tenant != legacyTenant &&
		(r.Method != http.MethodPost || !tenantMethods[r.URL.Path] || r.URL.RawPath != "" || r.URL.RawQuery != "") {
		refuseUnread(w, r, "7", "a tenant's key can't call this", http.StatusForbidden)
		return
	}
	var limit int
	var digestField, functionField uint64
	switch r.URL.Path {
	case executeMethod:
		limit, digestField, functionField = maxExecuteRequest, 6, 9
	case updateResultMethod:
		limit, digestField, functionField = maxUpdateRequest, 2, 5
	default:
		n.next.ServeHTTP(w, r)
		return
	}
	// One message, then the end: a unary request. It goes on to Buildfarm byte for byte.
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+5+1))
	if err != nil {
		refuse(w, r, "14", "the request could not be read", http.StatusBadRequest)
		return
	}
	if len(body) > limit+5 {
		refuseUnread(w, r, "8", fmt.Sprintf("the request is larger than %d bytes", limit), http.StatusRequestEntityTooLarge)
		return
	}
	if len(body) > 0 && body[0] == 1 || r.Header.Get("Content-Encoding") != "" {
		refuse(w, r, "12", "compressed requests are not supported here", http.StatusUnsupportedMediaType)
		return
	}
	message, err := oneMessage(body)
	if err != nil {
		refuse(w, r, "3", "the request is malformed", http.StatusBadRequest)
		return
	}
	digest, err := requestDigest(message, digestField, functionField)
	if err != nil {
		refuse(w, r, "3", "action_digest: "+err.Error(), http.StatusBadRequest)
		return
	}
	action, err := n.readAction(r.Context(), digest)
	if errors.Is(err, errNoAction) {
		refuseMissing(w, r, digest)
		return
	}
	if err != nil {
		if r.Context().Err() == nil {
			log.Printf("reading an action: %v", err)
		}
		// Bazel tries again.
		refuse(w, r, "14", "the action could not be read from the cache", http.StatusBadGateway)
		return
	}
	owners, err := actionTenants(action)
	if err != nil {
		refuse(w, r, "3", "the action is malformed", http.StatusBadRequest)
		return
	}
	if !mayWrite(tenant, owners) {
		refuse(w, r, "7", denial(tenant), http.StatusForbidden)
		return
	}
	checked := *r
	checked.Body = io.NopCloser(bytes.NewReader(body))
	n.next.ServeHTTP(w, &checked)
}

// mayWrite: a tenant's Action names the tenant exactly once, and a legacy one names none.
func mayWrite(tenant string, owners []string) bool {
	if tenant == legacyTenant {
		return len(owners) == 0
	}
	return len(owners) == 1 && owners[0] == tenant
}

func denial(tenant string) string {
	if tenant == legacyTenant {
		return "this action's platform has the property " + tenantProperty + ", so it needs that tenant's key"
	}
	return "this action's platform must have the property " + tenantProperty + "=" + tenant +
		", once: set it in the exec_properties of the execution platform"
}

var (
	errNoAction   = errors.New("the action is not in the cache")
	errDuplicate  = errors.New("a field is there twice")
	errNotSHA256  = errors.New("only SHA-256 is supported")
	errDigestSize = errors.New("not the size of an action")
)

// blobDigest is a SHA-256 digest whose form has been checked.
type blobDigest struct {
	hash string
	size uint64
}

func (d blobDigest) String() string { return d.hash + "/" + strconv.FormatUint(d.size, 10) }

// protoField is one field of a protocol buffer: bytes for wire type 2, number for wire type 0.
type protoField struct {
	id     uint64
	wire   uint64
	number uint64
	bytes  []byte
}

// strictFields calls f with every field. eachField is for what is only recorded. Here Buildfarm must read
// the same as this does, so whatever Java's decoder could take for something else is an error: it cuts tags
// to 32 bits, and it skips groups.
func strictFields(data []byte, f func(protoField) error) error {
	for len(data) > 0 {
		tag, n := uvarint(data)
		if n == 0 || tag > 1<<32-1 || tag>>3 == 0 {
			return errMalformed
		}
		data = data[n:]
		field := protoField{id: tag >> 3, wire: tag & 7}
		switch field.wire {
		case 0:
			if field.number, n = uvarint(data); n == 0 {
				return errMalformed
			}
			data = data[n:]
		case 1, 5:
			size := 8
			if field.wire == 5 {
				size = 4
			}
			if len(data) < size {
				return errMalformed
			}
			data = data[size:]
		case 2:
			size, n := uvarint(data)
			if n == 0 || size > uint64(len(data)-n) {
				return errMalformed
			}
			field.bytes = data[n : n+int(size)]
			data = data[n+int(size):]
		default:
			return errMalformed
		}
		if err := f(field); err != nil {
			return err
		}
	}
	return nil
}

// pick returns the fields asked for, by their number, each with the wire type it must have. Of a field
// that is there twice, a decoder takes the last or merges both, so that is an error.
func pick(data []byte, wires map[uint64]uint64) (map[uint64]protoField, error) {
	found := map[uint64]protoField{}
	err := strictFields(data, func(f protoField) error {
		wire, wanted := wires[f.id]
		if !wanted {
			return nil
		}
		if f.wire != wire {
			return errMalformed
		}
		if _, twice := found[f.id]; twice {
			return errDuplicate
		}
		found[f.id] = f
		return nil
	})
	return found, err
}

// requestDigest returns the action digest of an ExecuteRequest or an UpdateActionResultRequest.
func requestDigest(message []byte, digestField, functionField uint64) (blobDigest, error) {
	request, err := pick(message, map[uint64]uint64{digestField: 2, functionField: 0})
	if err != nil {
		return blobDigest{}, err
	}
	// 0 is none, and then Buildfarm goes by the hash's length. Buildfarm believes what is said here
	// without a look at the hash, and some functions share SHA-256's keys.
	if function := request[functionField].number; function > 1 {
		return blobDigest{}, errNotSHA256
	}
	digest, err := pick(request[digestField].bytes, map[uint64]uint64{1: 2, 2: 0})
	if err != nil {
		return blobDigest{}, err
	}
	d := blobDigest{hash: string(digest[1].bytes), size: digest[2].number}
	if len(d.hash) != 2*sha256.Size {
		return blobDigest{}, errNotSHA256
	}
	for _, c := range []byte(d.hash) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return blobDigest{}, errNotSHA256
		}
	}
	if d.size == 0 || d.size > maxAction {
		return blobDigest{}, errDigestSize
	}
	return d, nil
}

// actionTenants returns every value of grotz-tenant in an Action's own platform: Action.platform (10) ->
// properties (1) -> name (1), value (2). A Command has a platform too, for servers before version 2.2 of the
// API. Buildfarm says it is 2.3 to 2.11 and uses the Command's only if the Action has none, so that one
// doesn't count here: for a tenant, such an action is refused.
func actionTenants(action []byte) ([]string, error) {
	fields, err := pick(action, map[uint64]uint64{10: 2})
	if err != nil {
		return nil, err
	}
	var owners []string
	err = strictFields(fields[10].bytes, func(f protoField) error {
		if f.id != 1 {
			return nil
		}
		if f.wire != 2 {
			return errMalformed
		}
		property, err := pick(f.bytes, map[uint64]uint64{1: 2, 2: 2})
		if err == nil && string(property[1].bytes) == tenantProperty {
			owners = append(owners, string(property[2].bytes))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return owners, nil
}

// oneMessage returns the message of a gRPC body that has exactly one, not compressed.
func oneMessage(body []byte) ([]byte, error) {
	if len(body) < 5 || body[0] != 0 || uint64(binary.BigEndian.Uint32(body[1:5])) != uint64(len(body)-5) {
		return nil, errMalformed
	}
	return body[5:], nil
}

// appendBytes and appendNumber add one field to a protocol buffer.
func appendBytes(to []byte, id uint64, value []byte) []byte {
	to = binary.AppendUvarint(to, id<<3|2)
	to = binary.AppendUvarint(to, uint64(len(value)))
	return append(to, value...)
}

func appendNumber(to []byte, id, value uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(to, id<<3), value)
}

// readAction reads an Action from Buildfarm's CAS and checks that it is the one the digest names.
func (n *namespaces) readAction(ctx context.Context, d blobDigest) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, actionReadLimit)
	defer cancel()
	// BatchReadBlobsRequest: digests (2), digest_function (4).
	digest := appendNumber(appendBytes(nil, 1, []byte(d.hash)), 2, d.size)
	message := appendNumber(appendBytes(nil, 2, digest), 4, 1)
	body := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, n.buildfarm+readBlobsMethod, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/grpc")
	request.Header.Set("Te", "trailers")
	response, err := n.transport.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	const room = 4 << 10 // for what is around the Action
	answer, err := io.ReadAll(io.LimitReader(response.Body, maxAction+room))
	if err != nil {
		return nil, err
	}
	// In the trailers, or in the headers of an answer without a message.
	status := response.Trailer.Get("Grpc-Status")
	if status == "" {
		status = response.Header.Get("Grpc-Status")
	}
	switch status {
	case "0":
	case "5":
		return nil, errNoAction
	default:
		return nil, fmt.Errorf("HTTP status %d, gRPC status %q", response.StatusCode, status)
	}
	if message, err = oneMessage(answer); err != nil {
		return nil, err
	}
	return blobOf(message, d)
}

// blobOf returns the one blob of a BatchReadBlobsResponse: responses (1) -> data (2), status (3) -> code (1).
func blobOf(message []byte, d blobDigest) ([]byte, error) {
	responses, err := pick(message, map[uint64]uint64{1: 2})
	if err != nil {
		return nil, err
	}
	response, err := pick(responses[1].bytes, map[uint64]uint64{2: 2, 3: 2})
	if err != nil {
		return nil, err
	}
	status, err := pick(response[3].bytes, map[uint64]uint64{1: 0})
	if err != nil {
		return nil, err
	}
	switch code := status[1].number; code {
	case 0:
	case 5:
		return nil, errNoAction
	default:
		return nil, fmt.Errorf("the blob's gRPC status is %d", code)
	}
	data := response[2].bytes
	if sum := sha256.Sum256(data); uint64(len(data)) != d.size || hex.EncodeToString(sum[:]) != d.hash {
		return nil, errors.New("the cache answered with another blob")
	}
	return data, nil
}

// refuseMissing says that the Action isn't in the cache, as Buildfarm does in an Operation: a
// PreconditionFailure of type MISSING. Bazel's ExecuteRetrier then uploads the inputs again and retries.
func refuseMissing(w http.ResponseWriter, r *http.Request, d blobDigest) {
	const message = "The action was not found in the CAS."
	violation := appendBytes(nil, 1, []byte("MISSING"))
	violation = appendBytes(violation, 2, []byte("blobs/"+d.String()))
	violation = appendBytes(violation, 3, []byte(message))
	detail := appendBytes(nil, 1, []byte("type.googleapis.com/google.rpc.PreconditionFailure"))
	detail = appendBytes(detail, 2, appendBytes(nil, 1, violation))
	status := appendBytes(appendNumber(nil, 1, 9), 2, []byte(message))
	status = appendBytes(status, 3, detail)
	w.Header().Set("Grpc-Status-Details-Bin", base64.RawStdEncoding.EncodeToString(status))
	refuse(w, r, "9", message, http.StatusPreconditionFailed)
}
