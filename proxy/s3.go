package main

// A small client for S3's protocol, which Cloudflare R2 speaks: Put, Get, Head, Delete and List on one bucket,
// signed with AWS Signature Version 4. It knows nothing of what is stored. It doesn't try again; its
// callers do that, because only they know how long there is.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// s3Bucket is one bucket and the key to it.
type s3Bucket struct {
	Endpoint  string // https://<account>.r2.cloudflarestorage.com
	Bucket    string
	KeyID     string
	SecretKey string
	Region    string // R2's is "auto"

	client *http.Client
	now    func() time.Time
}

// s3Object is what a Get or a Head says about an object.
type s3Object struct {
	Size     int64 // of the whole object, or of the rest in a Get from an offset
	Modified time.Time
	Packed   string // what PutPacked was told
	ETag     string // another one: the object was replaced
}

// errNoObject: the server answered, and the object isn't there.
var errNoObject = errors.New("no such object")

// s3Error is an answer that is an error. Code is S3's word for it, such as AccessDenied.
type s3Error struct {
	Status int
	Code   string
}

func (e *s3Error) Error() string {
	return strings.TrimSpace(fmt.Sprintf("HTTP %d %s", e.Status, e.Code))
}

// open checks the settings and makes the connections' pool. No call here has a time limit but for
// connecting: that is the context's.
func (b *s3Bucket) open() error {
	if !strings.Contains(b.Endpoint, "://") {
		b.Endpoint = "https://" + b.Endpoint
	}
	b.Endpoint = strings.TrimRight(b.Endpoint, "/")
	u, err := url.Parse(b.Endpoint)
	// Not err: it would quote the address, which names the account.
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("the endpoint must be https://HOST")
	}
	if b.Bucket == "" || b.KeyID == "" || b.SecretKey == "" || b.Region == "" {
		return errors.New("the bucket, the region and both halves of the key must be set")
	}
	b.now = time.Now
	b.client = &http.Client{
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
			TLSHandshakeTimeout: 3 * time.Second,
			// HTTP/1.1: a connection that hangs then holds up one call and not all.
			MaxIdleConnsPerHost: 128,
			IdleConnTimeout:     90 * time.Second,
			DisableCompression:  true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return nil
}

// Put stores size bytes of body. sum is their SHA-256, which the server checks.
func (b *s3Bucket) Put(ctx context.Context, key string, body io.Reader, size int64, sum [sha256.Size]byte) error {
	return b.put(ctx, key, body, size, hex.EncodeToString(sum[:]), sum, "")
}

// PutPacked is Put with a mark that Get and Head return. size and sum are those of body.
func (b *s3Bucket) PutPacked(ctx context.Context, key string, body io.Reader, size int64, sum [sha256.Size]byte, mark string) error {
	return b.put(ctx, key, body, size, hex.EncodeToString(sum[:]), sum, mark)
}

const packedHeader = "X-Amz-Meta-Grotz-Packed"

// put is Put with the signed hash and the checksum apart, so that test/r2-live.sh can send a wrong one.
func (b *s3Bucket) put(ctx context.Context, key string, body io.Reader, size int64, payload string, checksum [sha256.Size]byte, mark string) error {
	request, err := b.request(ctx, http.MethodPut, key)
	if err != nil {
		return err
	}
	// No GetBody: net/http can't send a body again by itself, and doesn't try.
	request.Body = io.NopCloser(body)
	request.ContentLength = size
	request.Header.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(checksum[:]))
	if mark != "" {
		request.Header.Set(packedHeader, mark)
	}
	response, err := b.do(request, payload)
	if err != nil {
		return err
	}
	drain(response)
	return nil
}

// Get returns an object from an offset on. The caller closes the body.
func (b *s3Bucket) Get(ctx context.Context, key string, offset int64) (io.ReadCloser, s3Object, error) {
	request, err := b.request(ctx, http.MethodGet, key)
	if err != nil {
		return nil, s3Object{}, err
	}
	want := http.StatusOK
	if offset > 0 {
		request.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		want = http.StatusPartialContent
	}
	response, err := b.do(request, emptySum)
	if err != nil {
		return nil, s3Object{}, err
	}
	if response.StatusCode != want {
		response.Body.Close()
		return nil, s3Object{}, &s3Error{Status: response.StatusCode, Code: "to a range"}
	}
	return response.Body, describe(response), nil
}

// Head says whether an object is there.
func (b *s3Bucket) Head(ctx context.Context, key string) (s3Object, error) {
	request, err := b.request(ctx, http.MethodHead, key)
	if err != nil {
		return s3Object{}, err
	}
	response, err := b.do(request, emptySum)
	if err != nil {
		return s3Object{}, err
	}
	response.Body.Close()
	return describe(response), nil
}

// Delete removes an object. One that isn't there is no error.
func (b *s3Bucket) Delete(ctx context.Context, key string) error {
	request, err := b.request(ctx, http.MethodDelete, key)
	if err != nil {
		return err
	}
	response, err := b.do(request, emptySum)
	if errors.Is(err, errNoObject) {
		return nil
	}
	if err != nil {
		return err
	}
	drain(response)
	return nil
}

// List returns the names that begin with prefix, at most 1000 of them, and what to ask the next part with: "" is
// the first part, and after the last.
func (b *s3Bucket) List(ctx context.Context, prefix, part string) (names []string, next string, err error) {
	request, err := b.request(ctx, http.MethodGet, "")
	if err != nil {
		return nil, "", err
	}
	request.URL.Path, request.URL.RawPath = "/"+b.Bucket, ""
	// Sorted by name, and escaped as the signature wants it.
	request.URL.RawQuery = "list-type=2&prefix=" + escapeQuery(prefix)
	if part != "" {
		request.URL.RawQuery = "continuation-token=" + escapeQuery(part) + "&" + request.URL.RawQuery
	}
	response, err := b.do(request, emptySum)
	if err != nil {
		return nil, "", err
	}
	defer response.Body.Close()
	var list struct {
		XMLName     xml.Name `xml:"ListBucketResult"`
		IsTruncated bool
		Next        string `xml:"NextContinuationToken"`
		Contents    []struct{ Key string }
	}
	if err := xml.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(&list); err != nil {
		return nil, "", fmt.Errorf("a list that can't be read: %w", b.redact(err))
	}
	if list.IsTruncated == (list.Next == "") {
		return nil, "", errors.New("a list that doesn't say how it goes on")
	}
	for _, object := range list.Contents {
		names = append(names, object.Key)
	}
	return names, list.Next, nil
}

func describe(response *http.Response) s3Object {
	modified, _ := http.ParseTime(response.Header.Get("Last-Modified"))
	return s3Object{Size: response.ContentLength, Modified: modified,
		Packed: response.Header.Get(packedHeader), ETag: response.Header.Get("ETag")}
}

func (b *s3Bucket) request(ctx context.Context, method, key string) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, b.Endpoint, nil)
	if err != nil {
		return nil, b.redact(err)
	}
	// The path that is sent must be, byte for byte, the one that is signed.
	request.URL.Path = "/" + b.Bucket + "/" + key
	request.URL.RawPath = escapePath(request.URL.Path)
	return request, nil
}

// do signs and sends. An answer that isn't 2xx is an error, and its body is closed.
func (b *s3Bucket) do(request *http.Request, payload string) (*http.Response, error) {
	b.sign(request, payload)
	response, err := b.client.Do(request)
	if err != nil {
		return nil, b.redact(err)
	}
	if response.StatusCode/100 == 2 {
		return response, nil
	}
	text, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	response.Body.Close()
	if response.StatusCode == http.StatusNotFound && !strings.Contains(string(text), "NoSuchBucket") {
		return nil, errNoObject
	}
	failure := &s3Error{Status: response.StatusCode}
	if code := errorCode.FindSubmatch(text); code != nil {
		failure.Code = string(code[1])
	}
	return nil, failure
}

// Only S3's own word goes into an error, and nothing else of the answer: it can quote the request.
var errorCode = regexp.MustCompile(`<Code>([A-Za-z]{1,60})</Code>`)

// drain reads the little that is left, so that the connection can be used again.
func drain(response *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	response.Body.Close()
}

// redact keeps the address out of an error's text, because it names the account. What the error wraps
// stays, for errors.Is.
func (b *s3Bucket) redact(err error) error {
	var wrapped *url.Error
	if errors.As(err, &wrapped) {
		err = wrapped.Err
	}
	text := err.Error()
	if u, parseErr := url.Parse(b.Endpoint); parseErr == nil && u.Hostname() != "" {
		text = strings.ReplaceAll(text, u.Hostname(), "[endpoint]")
	}
	for _, secret := range []string{b.SecretKey, b.KeyID, b.Bucket} {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return &redacted{text: text, err: err}
}

type redacted struct {
	text string
	err  error
}

func (r *redacted) Error() string { return r.text }
func (r *redacted) Unwrap() error { return r.err }

// emptySum is the SHA-256 of nothing, the payload of a request without a body.
var emptySum = func() string { sum := sha256.Sum256(nil); return hex.EncodeToString(sum[:]) }()

// sign adds Signature Version 4: every header that is set by now, the host and the payload's hash.
// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
func (b *s3Bucket) sign(request *http.Request, payload string) {
	now := b.now().UTC()
	request.Header.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	request.Header.Set("X-Amz-Content-Sha256", payload)

	headers := map[string]string{"host": request.URL.Host}
	for name, values := range request.Header {
		headers[strings.ToLower(name)] = strings.TrimSpace(strings.Join(values, ","))
	}
	var names []string
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)
	signed := strings.Join(names, ";")

	var canonical strings.Builder
	canonical.WriteString(request.Method + "\n" + escapePath(request.URL.Path) + "\n" + request.URL.RawQuery + "\n")
	for _, name := range names {
		canonical.WriteString(name + ":" + headers[name] + "\n")
	}
	canonical.WriteString("\n" + signed + "\n" + payload)
	sum := sha256.Sum256([]byte(canonical.String()))

	scope := now.Format("20060102") + "/" + b.Region + "/s3/aws4_request"
	text := "AWS4-HMAC-SHA256\n" + now.Format("20060102T150405Z") + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := []byte("AWS4" + b.SecretKey)
	for _, part := range []string{now.Format("20060102"), b.Region, "s3", "aws4_request", text} {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	request.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+b.KeyID+"/"+scope+
		", SignedHeaders="+signed+", Signature="+hex.EncodeToString(key))
}

// escapePath is S3's own rule, which url.PathEscape isn't: all but these are escaped.
func escapePath(path string) string {
	var out strings.Builder
	for _, c := range []byte(path) {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-._~/", c) >= 0 {
			out.WriteByte(c)
		} else {
			fmt.Fprintf(&out, "%%%02X", c)
		}
	}
	return out.String()
}

func escapeQuery(value string) string { return strings.ReplaceAll(escapePath(value), "/", "%2F") }
