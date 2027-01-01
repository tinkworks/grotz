package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

func join(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// property encodes one platform property as a field of a Platform.
func property(name, value string) []byte {
	return field(1, join(field(1, []byte(name)), field(2, []byte(value))))
}

// testAction encodes an Action as Bazel does, with these properties.
func testAction(properties ...[]byte) []byte {
	digest := join(field(1, []byte(strings.Repeat("a", 64))), testVarintField(2, 10))
	action := join(field(1, digest), field(2, digest), field(6, testVarintField(1, 60)))
	if properties != nil {
		action = append(action, field(10, join(properties...))...)
	}
	return action
}

func digestOf(blob []byte) blobDigest {
	sum := sha256.Sum256(blob)
	return blobDigest{hash: hex.EncodeToString(sum[:]), size: uint64(len(blob))}
}

func (d blobDigest) encode() []byte {
	return join(field(1, []byte(d.hash)), testVarintField(2, d.size))
}

func TestActionTenants(t *testing.T) {
	a := property(tenantProperty, "acme/one")
	other := property("container-image", "docker://x")
	for name, c := range map[string]struct {
		action []byte
		want   []string
		err    bool
	}{
		"no platform":              {testAction(), nil, false},
		"another property":         {testAction(other), nil, false},
		"the tenant":               {testAction(other, a), []string{"acme/one"}, false},
		"the tenant twice":         {testAction(a, a), []string{"acme/one", "acme/one"}, false},
		"two tenants":              {testAction(a, property(tenantProperty, "acme/two")), []string{"acme/one", "acme/two"}, false},
		"no value":                 {testAction(field(1, field(1, []byte(tenantProperty)))), []string{""}, false},
		"value first":              {testAction(field(1, join(field(2, []byte("x/y")), field(1, []byte(tenantProperty))))), []string{"x/y"}, false},
		"another spelling":         {testAction(property("Grotz-Tenant", "acme/one")), nil, false},
		"two platforms":            {append(testAction(a), field(10, other)...), nil, true},
		"two values":               {testAction(field(1, join(field(1, []byte(tenantProperty)), field(2, []byte("a/b")), field(2, []byte("c/d"))))), nil, true},
		"two names":                {testAction(field(1, join(field(1, []byte("x")), field(1, []byte(tenantProperty)), field(2, []byte("a/b"))))), nil, true},
		"a platform that's a flag": {append(testAction(), testVarintField(10, 1)...), nil, true},
		"cut off":                  {testAction(a)[:len(testAction(a))-3], nil, true},
		// Java cuts a tag to 32 bits, and would see a platform here.
		"a tag over 32 bits": {append(append(testAction(), 0xd2, 0x80, 0x80, 0x80, 0x10), field(10, a)[1:]...), nil, true},
		"a group":            {append(testAction(a), 0x5b, 0x5c), nil, true},
		"field 0":            {append(testAction(a), 0x02, 0x00), nil, true},
	} {
		got, err := actionTenants(c.action)
		if (err != nil) != c.err || !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
}

func TestRequestDigest(t *testing.T) {
	d := digestOf(testAction())
	good := d.encode()
	hash := func(s string) []byte { return field(6, join(field(1, []byte(s)), testVarintField(2, 5))) }
	for name, c := range map[string]struct {
		message []byte
		ok      bool
	}{
		"as Bazel sends it":          {join(field(1, []byte("main")), field(6, good), field(8, nil), testVarintField(9, 1)), true},
		"no function":                {field(6, good), true},
		"MD5 with a SHA-256 hash":    {join(field(6, good), testVarintField(9, 3)), false},
		"BLAKE3":                     {join(field(6, good), testVarintField(9, 9)), false},
		"a function over 32 bits":    {join(field(6, good), testVarintField(9, 1<<32|3)), false},
		"two functions":              {join(field(6, good), testVarintField(9, 3), testVarintField(9, 1)), false},
		"a function that is a field": {join(field(6, good), field(9, []byte{3})), false},
		"two digests":                {join(field(6, good), field(6, good)), false},
		"a second hash":              {field(6, join(good, field(1, []byte(strings.Repeat("b", 64))))), false},
		"a second size":              {field(6, join(good, testVarintField(2, 7))), false},
		"no digest":                  {testVarintField(9, 1), false},
		"nothing":                    {nil, false},
		"no size":                    {field(6, field(1, []byte(d.hash))), false},
		"a large size":               {field(6, blobDigest{d.hash, maxAction + 1}.encode()), false},
		"a negative size":            {field(6, blobDigest{d.hash, 1<<64 - 5}.encode()), false},
		"upper case":                 {hash(strings.ToUpper(d.hash)), false},
		"SHA-1":                      {hash(d.hash[:40]), false},
		"a path":                     {hash("../" + d.hash[:61]), false},
		"garbage":                    {[]byte{0xff, 0xff}, false},
	} {
		got, err := requestDigest(c.message, 6, 9)
		if (err == nil) != c.ok || (c.ok && got != d) {
			t.Errorf("%s: got %v, %v", name, got, err)
		}
	}
}

func TestOneMessage(t *testing.T) {
	good := testGrpcFrame([]byte("abc"))
	if m, err := oneMessage(good); err != nil || string(m) != "abc" {
		t.Errorf("got %q, %v", m, err)
	}
	for name, body := range map[string][]byte{
		"nothing": nil, "compressed": {1, 0, 0, 0, 0}, "cut off": good[:6], "two": append(good, good...), "more": append(good, 0),
	} {
		if _, err := oneMessage(body); err == nil {
			t.Errorf("%s is taken", name)
		}
	}
}

func TestBlobOfChecksTheBlob(t *testing.T) {
	blob := testAction()
	d := digestOf(blob)
	response := func(fields ...[]byte) []byte {
		return field(1, join(append([][]byte{field(1, d.encode())}, fields...)...))
	}
	if got, err := blobOf(response(field(2, blob), field(3, nil)), d); err != nil || !bytes.Equal(got, blob) {
		t.Errorf("got %v", err)
	}
	if _, err := blobOf(response(field(3, testVarintField(1, 5))), d); !errors.Is(err, errNoAction) {
		t.Errorf("not found: %v", err)
	}
	for name, message := range map[string][]byte{
		"another blob":    response(field(2, append([]byte("x"), blob[1:]...)), field(3, nil)),
		"a shorter one":   response(field(2, blob[1:])),
		"an error":        response(field(2, blob), field(3, testVarintField(1, 14))),
		"nothing":         nil,
		"two blobs":       append(response(field(2, blob)), response(field(2, blob))...),
		"no data, status": response(field(3, nil)),
	} {
		if _, err := blobOf(message, d); err == nil || errors.Is(err, errNoAction) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// fakeBuildfarm has a CAS, and keeps the calls that reach it.
type fakeBuildfarm struct {
	mu     sync.Mutex
	blobs  map[string][]byte // by hash
	broken bool
	calls  []fakeCall
}

type fakeCall struct {
	path   string
	body   []byte
	header http.Header
}

func (f *fakeBuildfarm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/grpc")
	if r.URL.Path != readBlobsMethod {
		f.calls = append(f.calls, fakeCall{r.URL.Path, body, r.Header.Clone()})
		w.Header().Set("Grpc-Status", "0")
		return
	}
	if f.broken {
		w.Header().Set("Grpc-Status", "14")
		return
	}
	digest := lengthField(body[5:], 2)
	hash := string(lengthField(digest, 1))
	answer := field(3, testVarintField(1, 5))
	if blob, ok := f.blobs[hash]; ok {
		answer = join(field(2, blob), field(3, nil))
	}
	w.Header().Set("Trailer", "Grpc-Status")
	_, _ = w.Write(testGrpcFrame(field(1, join(field(1, digest), answer))))
	w.Header().Set("Grpc-Status", "0")
}

func (f *fakeBuildfarm) put(blob []byte) blobDigest {
	d := digestOf(blob)
	f.blobs[d.hash] = blob
	return d
}

// take returns the calls since the last time.
func (f *fakeBuildfarm) take() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

// serveHTTP2 serves h without TLS and returns its address.
func serveHTTP2(t *testing.T, h http.Handler) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(h)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return listener.Addr().String()
}

// testFront is the whole way of a call, as in serve, in front of a fake Buildfarm. Its call makes one and
// returns the answer's headers, with the trailers.
func testFront(t *testing.T) (*fakeBuildfarm, func(tenant, path string, body []byte, change func(*http.Request)) http.Header) {
	t.Helper()
	backend := &fakeBuildfarm{blobs: map[string][]byte{}}
	address := serveHTTP2(t, backend)
	who := testTenants(t, testRoot, "")
	transport := newTransport()
	next := &namespaces{next: newBuildfarmProxy(address, transport), transport: transport, buildfarm: "http://" + address}
	front := serveHTTP2(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r = who.admit(w, r); r != nil {
			next.ServeHTTP(w, r)
		}
	}))
	client := newTransport()
	t.Cleanup(client.CloseIdleConnections)
	return backend, func(tenant, path string, body []byte, change func(*http.Request)) http.Header {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, "http://"+front+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/grpc")
		r.Header.Set("Te", "trailers")
		if tenant == legacyTenant {
			r.Header.Set(keyHeader, testKey)
		} else {
			r.Header.Set(tenantHeader, tenant)
			r.Header.Set(keyHeader, deriveKey([]byte(testRoot), tenant, 0))
		}
		if change != nil {
			change(r)
		}
		response, err := client.RoundTrip(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, response.Body)
		for name, values := range response.Trailer {
			response.Header[name] = values
		}
		return response.Header
	}
}

func executeBody(d blobDigest) []byte {
	return testGrpcFrame(join(field(6, d.encode()), testVarintField(9, 1)))
}

func updateBody(d blobDigest) []byte {
	return testGrpcFrame(join(field(2, d.encode()), field(3, field(5, []byte("out"))), testVarintField(5, 1)))
}

func TestOnlyTheTenantWritesItsResults(t *testing.T) {
	backend, call := testFront(t)
	actions := map[string]blobDigest{
		"none":    backend.put(testAction(property("os", "linux"))),
		"one":     backend.put(testAction(property(tenantProperty, "acme/one"), property("os", "linux"))),
		"two":     backend.put(testAction(property(tenantProperty, "acme/two"))),
		"both":    backend.put(testAction(property(tenantProperty, "acme/one"), property(tenantProperty, "acme/two"))),
		"twice":   backend.put(testAction(property(tenantProperty, "acme/one"), property(tenantProperty, "acme/one"))),
		"garbage": backend.put([]byte("\xffgarbage")),
		"missing": digestOf([]byte("nobody uploaded this")),
	}
	want := map[string]map[string]string{
		"acme/one":   {"none": "7", "one": "0", "two": "7", "both": "7", "twice": "7", "garbage": "3", "missing": "9"},
		"acme/two":   {"none": "7", "one": "7", "two": "0", "both": "7", "twice": "7", "garbage": "3", "missing": "9"},
		legacyTenant: {"none": "0", "one": "7", "two": "7", "both": "7", "twice": "7", "garbage": "3", "missing": "9"},
	}
	for path, encode := range map[string]func(blobDigest) []byte{executeMethod: executeBody, updateResultMethod: updateBody} {
		for tenant, statuses := range want {
			for name, status := range statuses {
				body := encode(actions[name])
				header := call(tenant, path, body, nil)
				if got := header.Get("Grpc-Status"); got != status {
					t.Errorf("%s by %s of %s: status %s (%s), want %s", path, tenant, name, got, header.Get("Grpc-Message"), status)
				}
				calls := backend.take()
				if status != "0" {
					if len(calls) != 0 {
						t.Errorf("%s by %s of %s was refused and reached Buildfarm", path, tenant, name)
					}
					continue
				}
				if len(calls) != 1 || calls[0].path != path || !bytes.Equal(calls[0].body, body) {
					t.Errorf("%s by %s of %s changed on its way", path, tenant, name)
					continue
				}
				for _, secret := range []string{keyHeader, tenantHeader} {
					if calls[0].header.Get(secret) != "" {
						t.Errorf("%s reached Buildfarm", secret)
					}
				}
			}
		}
	}
}

// Bazel uploads the inputs again only for a PreconditionFailure in which every violation is MISSING.
func TestMissingActionIsUploadedAgain(t *testing.T) {
	_, call := testFront(t)
	d := digestOf([]byte("nobody uploaded this"))
	header := call("acme/one", executeMethod, executeBody(d), nil)
	status, err := base64.RawStdEncoding.DecodeString(header.Get("Grpc-Status-Details-Bin"))
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := varintField(status, 1); code != 9 {
		t.Errorf("code %d", code)
	}
	detail := lengthField(status, 3)
	if got := string(lengthField(detail, 1)); got != "type.googleapis.com/google.rpc.PreconditionFailure" {
		t.Errorf("type %q", got)
	}
	violation := lengthField(lengthField(detail, 2), 1)
	if kind, subject := string(lengthField(violation, 1)), string(lengthField(violation, 2)); kind != "MISSING" || subject != "blobs/"+d.String() {
		t.Errorf("violation %q of %q", kind, subject)
	}
}

func TestWhatCannotBeCheckedIsRefused(t *testing.T) {
	backend, call := testFront(t)
	d := backend.put(testAction(property(tenantProperty, "acme/one")))
	good := executeBody(d)
	compressed := append([]byte{1}, good[1:]...)
	for name, c := range map[string]struct {
		body   []byte
		change func(*http.Request)
		status string
	}{
		"compressed":         {compressed, func(r *http.Request) { r.Header.Set("Grpc-Encoding", "gzip") }, "12"},
		"compressed, unsaid": {compressed, nil, "12"},
		"compressed by HTTP": {good, func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }, "12"},
		"too large":          {testGrpcFrame(make([]byte, maxExecuteRequest+1)), nil, "8"},
		"empty":              {nil, nil, "3"},
		"two messages":       {append(slices.Clone(good), good...), nil, "3"},
		"MD5":                {testGrpcFrame(join(field(6, d.encode()), testVarintField(9, 3))), nil, "3"},
	} {
		if got := call("acme/one", executeMethod, c.body, c.change).Get("Grpc-Status"); got != c.status {
			t.Errorf("%s: status %s, want %s", name, got, c.status)
		}
	}
	// A codec that is named but not used changes nothing.
	if got := call("acme/one", executeMethod, good, func(r *http.Request) { r.Header.Set("Grpc-Encoding", "gzip") }).Get("Grpc-Status"); got != "0" {
		t.Errorf("an uncompressed message of a compressed call: status %s", got)
	}
	backend.take()
	backend.broken = true
	for _, tenant := range []string{"acme/one", legacyTenant} {
		if got := call(tenant, executeMethod, good, nil).Get("Grpc-Status"); got != "14" {
			t.Errorf("%s, with a CAS that doesn't answer: status %s", tenant, got)
		}
	}
	if calls := backend.take(); len(calls) != 0 {
		t.Errorf("%d refused calls reached Buildfarm", len(calls))
	}
}

func TestTenantsCallOnlyWhatBazelNeeds(t *testing.T) {
	backend, call := testFront(t)
	for path := range tenantMethods {
		if path == executeMethod || path == updateResultMethod {
			continue
		}
		if got := call("acme/one", path, testGrpcFrame(nil), nil).Get("Grpc-Status"); got != "0" {
			t.Errorf("%s: status %s", path, got)
		}
	}
	backend.take()
	for _, path := range []string{
		"/google.longrunning.Operations/ListOperations",
		"/google.longrunning.Operations/CancelOperation",
		"/google.longrunning.Operations/DeleteOperation",
		"/build.buildfarm.v1test.OperationQueue/Status",
		"/build.buildfarm.v1test.WorkerProfile/GetWorkerProfile",
		"/build.bazel.remote.asset.v1.Fetch/FetchBlob",
		"/google.devtools.build.v1.PublishBuildEvent/PublishBuildToolEventStream",
		"/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo",
		"/grpc.health.v1.Health/Check",
		reapi + "ContentAddressableStorage/BatchUpdateBlobs",
		reapi + "ContentAddressableStorage/SpliceBlob",
		reapi + "ActionCache/GetActionResult/",
		"/" + reapi + "ActionCache/UpdateActionResult",
		reapi + "ActionCache/%55pdateActionResult",
		reapi + "Execution/Execute?x=y",
		"/",
	} {
		if got := call("acme/one", path, testGrpcFrame(nil), nil).Get("Grpc-Status"); got != "7" {
			t.Errorf("%s: status %s", path, got)
		}
		if calls := backend.take(); len(calls) != 0 {
			t.Errorf("%s reached Buildfarm", path)
		}
	}
	if got := call("acme/one", reapi+"ActionCache/GetActionResult", nil, func(r *http.Request) { r.Method = http.MethodPut }).Get("Grpc-Status"); got != "7" {
		t.Errorf("PUT: status %s", got)
	}
	// The shared key calls what it did, but not the checked methods by another spelling.
	if got := call(legacyTenant, "/google.longrunning.Operations/ListOperations", testGrpcFrame(nil), nil).Get("Grpc-Status"); got != "0" {
		t.Errorf("legacy: status %s", got)
	}
	backend.take()
	theirs := backend.put(testAction(property(tenantProperty, "acme/one")))
	for _, path := range []string{reapi + "ActionCache/%55pdateActionResult", updateResultMethod + "?x=y"} {
		if got := call(legacyTenant, path, updateBody(theirs), nil).Get("Grpc-Status"); got != "7" {
			t.Errorf("legacy, %s: status %s", path, got)
		}
	}
	if calls := backend.take(); len(calls) != 0 {
		t.Errorf("%d refused calls reached Buildfarm", len(calls))
	}
}

// Whatever decodes is refused once a second tenant is added: nothing that comes before can hide one.
func FuzzActionTenants(f *testing.F) {
	a := property(tenantProperty, "acme/one")
	f.Add(testAction())
	f.Add(testAction(a))
	f.Add(testAction(a, property(tenantProperty, "acme/two")))
	f.Add(append(testAction(a), field(10, a)...))
	f.Fuzz(func(t *testing.T, action []byte) {
		owners, err := actionTenants(action)
		if err != nil {
			if owners != nil {
				t.Fatal("tenants with an error")
			}
			return
		}
		if mayWrite(legacyTenant, owners) && mayWrite("acme/one", owners) {
			t.Fatal("two tenants may write the same action")
		}
		if mayWrite("acme/one", owners) && !bytes.Contains(action, []byte("acme/one")) {
			t.Fatal("a tenant that isn't there")
		}
		// With a platform of its own, another one merges into it in Java: refused. Without, it is found.
		more, err := actionTenants(append(slices.Clone(action), field(10, property(tenantProperty, "acme/two"))...))
		if err == nil && (mayWrite("acme/one", more) || mayWrite(legacyTenant, more)) {
			t.Fatal("a second platform is hidden")
		}
	})
}

func FuzzRequestDigest(f *testing.F) {
	d := digestOf(testAction())
	f.Add(executeBody(d)[5:])
	f.Add(join(field(6, d.encode()), testVarintField(9, 3)))
	f.Fuzz(func(t *testing.T, message []byte) {
		got, err := requestDigest(message, 6, 9)
		if err != nil {
			return
		}
		if len(got.hash) != 64 || got.size == 0 || got.size > maxAction || !bytes.Contains(message, []byte(got.hash)) {
			t.Fatalf("got %v", got)
		}
	})
}
