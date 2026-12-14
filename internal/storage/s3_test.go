package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHashObjectStreamVerifiesEntireBoundedStream(t *testing.T) {
	t.Parallel()
	payload := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("x"), 700)...)
	expected := sha256.Sum256(payload)
	meta, err := hashObjectStream(bytes.NewReader(payload), int64(len(payload)), "opaque-etag")
	if err != nil {
		t.Fatal(err)
	}
	if meta.SHA256 != hex.EncodeToString(expected[:]) || meta.SizeBytes != int64(len(payload)) || meta.DetectedMIME != "image/png" {
		t.Fatalf("unexpected verified metadata: %+v", meta)
	}
	changed := append([]byte(nil), payload...)
	changed[len(changed)-1]++
	other, err := hashObjectStream(bytes.NewReader(changed), int64(len(changed)), "opaque-etag")
	if err != nil || other.SHA256 == meta.SHA256 {
		t.Fatal("hash ignored bytes after the MIME header")
	}
}

func TestHashObjectStreamStopsAfterLimitPlusOne(t *testing.T) {
	t.Parallel()
	reader := &countedReader{Reader: bytes.NewReader(bytes.Repeat([]byte("x"), 4096))}
	_, err := hashObjectStream(reader, 16, "")
	if !errors.Is(err, ErrObjectTooLarge) || reader.read != 17 {
		t.Fatalf("bounded read: err=%v read=%d", err, reader.read)
	}
}

type countedReader struct {
	io.Reader
	read int
}

func (r *countedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += n
	return n, err
}

func TestHashObjectStreamPropagatesReadFailure(t *testing.T) {
	t.Parallel()
	expected := errors.New("source stream failed")
	_, err := hashObjectStream(io.MultiReader(bytes.NewReader(bytes.Repeat([]byte("x"), 600)), failedReader{expected}), 1024, "")
	if !errors.Is(err, expected) {
		t.Fatalf("expected source failure, got %v", err)
	}
}

type failedReader struct{ err error }

func (r failedReader) Read([]byte) (int, error) { return 0, r.err }

func TestS3SignersSeparatePublicAndInternalHostsWithoutNetwork(t *testing.T) {
	t.Parallel()
	var networkCalls atomic.Int32
	store, err := newS3Store(S3Config{
		Endpoint: "http://minio.invalid:9000", PublicEndpoint: "https://browser.invalid:19000",
		AccessKey: "test-access", SecretKey: "test-secret", Bucket: "studio-test", Region: "eu-west-1", UseSSL: true,
	}, denyNetworkTransport{&networkCalls})
	if err != nil {
		t.Fatal(err)
	}
	// Any accidental region probe is intercepted before DNS/network access.
	ctx := context.Background()
	key := "workspaces/test/blobs/object"
	public, err := store.PresignGet(ctx, key, time.Minute)
	if err != nil {
		t.Fatalf("public presigning attempted I/O: %v", err)
	}
	internal, err := store.PresignGetInternal(ctx, key, time.Minute)
	if err != nil {
		t.Fatalf("worker presigning attempted I/O: %v", err)
	}
	put, err := store.PresignPut(ctx, key, time.Minute)
	if err != nil {
		t.Fatalf("worker PUT signing attempted I/O: %v", err)
	}
	for _, tc := range []struct{ name, raw, host, scheme string }{
		{"browser_get", public, "browser.invalid:19000", "https"},
		{"worker_get", internal, "minio.invalid:9000", "http"},
		{"worker_put", put, "minio.invalid:9000", "http"},
	} {
		u, err := url.Parse(tc.raw)
		if err != nil || u.Host != tc.host || u.Scheme != tc.scheme || u.Path != "/studio-test/"+key {
			t.Fatalf("%s signed wrong origin/path: %s", tc.name, tc.raw)
		}
		if !strings.Contains(u.Query().Get("X-Amz-Credential"), "/eu-west-1/s3/aws4_request") || u.Query().Get("X-Amz-SignedHeaders") != "host" {
			t.Fatalf("%s missing signed host/region", tc.name)
		}
	}
	post, err := store.PresignPost(ctx, "workspaces/test/staging/object", 33, time.Minute)
	if err != nil {
		t.Fatalf("POST signing attempted public I/O: %v", err)
	}
	u, err := url.Parse(post.URL)
	if err != nil || u.Host != "browser.invalid:19000" || u.Scheme != "https" ||
		!strings.Contains(post.FormFields["x-amz-credential"], "/eu-west-1/s3/aws4_request") {
		t.Fatal("multipart POST was not signed for the public origin/region")
	}
	if networkCalls.Load() != 0 {
		t.Fatal("signing performed network I/O")
	}
}

func TestS3DefaultPublicEndpointAndRegionSignOffline(t *testing.T) {
	t.Parallel()
	var networkCalls atomic.Int32
	store, err := newS3Store(S3Config{
		Endpoint: "http://minio.invalid:9000", Bucket: "studio-test", AccessKey: "test-access", SecretKey: "test-secret",
	}, denyNetworkTransport{&networkCalls})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	public, err := store.PresignGet(ctx, "test", time.Minute)
	if err != nil {
		t.Fatalf("default signer attempted network region lookup: %v", err)
	}
	u, err := url.Parse(public)
	if err != nil || u.Host != "minio.invalid:9000" || !strings.Contains(u.Query().Get("X-Amz-Credential"), "/us-east-1/s3/aws4_request") {
		t.Fatal("default endpoint/region not applied")
	}
	if networkCalls.Load() != 0 {
		t.Fatal("default signer performed network I/O")
	}
}

type denyNetworkTransport struct{ calls *atomic.Int32 }

func (d denyNetworkTransport) RoundTrip(*http.Request) (*http.Response, error) {
	d.calls.Add(1)
	return nil, errors.New("unexpected S3 signer network request")
}

func TestS3ObjectOperationsNeverUsePublicSigner(t *testing.T) {
	t.Parallel()
	var internalCalls, publicCalls atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		internalCalls.Add(1)
		if req.Method != http.MethodHead || req.URL.Path != "/studio-test/test" {
			t.Errorf("unexpected object request: %s %s", req.Method, req.URL.Path)
		}
		w.Header().Set("ETag", `"etag"`)
		w.Header().Set("Content-Length", "33")
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.WriteHeader(http.StatusOK)
	}))
	defer internal.Close()
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		publicCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer public.Close()
	store, err := NewS3Store(S3Config{
		Endpoint: internal.URL, PublicEndpoint: public.URL, Bucket: "studio-test", AccessKey: "test-access", SecretKey: "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PresignGet(context.Background(), "test", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PresignPost(context.Background(), "staging/test", 33, time.Minute); err != nil {
		t.Fatal(err)
	}
	if internalCalls.Load() != 0 || publicCalls.Load() != 0 {
		t.Fatal("signing performed network I/O")
	}
	exists, err := store.Exists(context.Background(), "test")
	if err != nil || !exists || internalCalls.Load() != 1 || publicCalls.Load() != 0 {
		t.Fatalf("object operation used wrong audience: exists=%v err=%v internal=%d public=%d", exists, err, internalCalls.Load(), publicCalls.Load())
	}
}

func TestS3RejectsUnsafeEndpointOrigins(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"file:///tmp", "https://user:private-password@example.invalid", "https://example.invalid/storage", "https://example.invalid?token=private-password"} {
		t.Run(endpoint, func(t *testing.T) {
			t.Parallel()
			_, err := NewS3Store(S3Config{Endpoint: "http://minio.invalid:9000", PublicEndpoint: endpoint, Bucket: "studio-test"})
			if err == nil {
				t.Fatal("unsafe public endpoint accepted")
			}
			if strings.Contains(err.Error(), "private-password") {
				t.Fatal("endpoint validation leaked credentials")
			}
		})
	}
}
