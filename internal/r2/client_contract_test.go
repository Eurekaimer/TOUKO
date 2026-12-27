package r2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/domain"
)

type capturedCall struct {
	method    string
	path      string
	remaining time.Duration
}

type captureTransport struct {
	mu    sync.Mutex
	calls []capturedCall
	fn    func(*http.Request) (*http.Response, error)
}

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	remaining := time.Duration(-1)
	if deadline, ok := req.Context().Deadline(); ok {
		remaining = time.Until(deadline)
	}
	c.mu.Lock()
	c.calls = append(c.calls, capturedCall{method: req.Method, path: req.URL.Path, remaining: remaining})
	c.mu.Unlock()
	return c.fn(req)
}

func (c *captureTransport) snapshot() []capturedCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]capturedCall, len(c.calls))
	copy(out, c.calls)
	return out
}

func TestPerOperationTimeoutsAndParentDeadline(t *testing.T) {
	object, repositoryID, sourceID, payload := testObject()
	transport := &captureTransport{fn: func(req *http.Request) (*http.Response, error) {
		header := http.Header{}
		switch req.Method {
		case http.MethodPut:
			header.Set("ETag", strconv.Quote("etag-timeout"))
		case http.MethodHead:
			header.Set("ETag", strconv.Quote("etag-timeout"))
			header.Set("Content-Length", strconv.Itoa(len(payload)))
			header.Set("X-Amz-Meta-Touko-Repository-Id", repositoryID.String())
			header.Set("X-Amz-Meta-Touko-Source-Id", sourceID)
			header.Set("X-Amz-Meta-Touko-Sha256", object.Hash.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     header,
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	}}
	client, err := NewWithClient(testConfig("https://r2.example.test"), testAccessKey, testSecretKey, &http.Client{Transport: transport})
	if err != nil {
		t.Fatalf("NewWithClient: %v", err)
	}

	if _, _, err := client.HeadObject(context.Background(), "images/timeouts.webp"); err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	if _, err := client.PutObject(context.Background(), "images/timeouts.webp", bytes.NewReader(payload), PutOptions{
		Object:       object,
		RepositoryID: repositoryID,
		SourceID:     sourceID,
	}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}

	calls := transport.snapshot()
	if len(calls) != 3 {
		t.Fatalf("HTTP calls = %d, want 3 (HEAD, PUT, verify HEAD): %+v", len(calls), calls)
	}
	if calls[0].method != http.MethodHead || calls[0].remaining <= 59*time.Second || calls[0].remaining > 60*time.Second {
		t.Fatalf("HEAD deadline window = %v, want about 60s", calls[0].remaining)
	}
	if calls[1].method != http.MethodPut || calls[1].remaining <= 4*time.Minute || calls[1].remaining > 5*time.Minute {
		t.Fatalf("PUT deadline window = %v, want about 5m", calls[1].remaining)
	}
	if calls[2].method != http.MethodHead || calls[2].remaining <= 59*time.Second || calls[2].remaining > 60*time.Second {
		t.Fatalf("verify HEAD deadline window = %v, want about 60s", calls[2].remaining)
	}

	parent, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := client.HeadObject(parent, "images/parent.webp"); err != nil {
		t.Fatalf("HeadObject with parent deadline: %v", err)
	}
	calls = transport.snapshot()
	last := calls[len(calls)-1]
	if last.remaining <= time.Second || last.remaining > 2*time.Second {
		t.Fatalf("parent deadline was not preserved: remaining %v, want at most 2s", last.remaining)
	}
}

func TestClientRejectsDisabledConfigAndBadCredentials(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request during constructor failure: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	disabled := testConfig(srv.URL)
	disabled.Enabled = false
	httpConfig := testConfig(srv.URL)
	httpConfig.Endpoint = "http://r2.example.test"

	tests := []struct {
		name   string
		cfg    Config
		client *http.Client
		key    string
		secret string
		want   string
	}{
		{name: "disabled", cfg: disabled, client: srv.Client(), key: testAccessKey, secret: testSecretKey, want: "configuration_invalid"},
		{name: "missing access key", cfg: testConfig(srv.URL), client: srv.Client(), secret: testSecretKey, want: "credentials_missing"},
		{name: "blank secret", cfg: testConfig(srv.URL), client: srv.Client(), key: testAccessKey, secret: " ", want: "credentials_missing"},
		{name: "control in access key", cfg: testConfig(srv.URL), client: srv.Client(), key: "bad\nkey", secret: testSecretKey, want: "credentials_missing"},
		{name: "control in secret", cfg: testConfig(srv.URL), client: srv.Client(), key: testAccessKey, secret: "bad\x00secret", want: "credentials_missing"},
		{name: "non-tls endpoint", cfg: httpConfig, client: srv.Client(), key: testAccessKey, secret: testSecretKey, want: "configuration_invalid"},
		{name: "nil http client", cfg: testConfig(srv.URL), key: testAccessKey, secret: testSecretKey, want: "configuration_invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewWithClient(tt.cfg, tt.key, tt.secret, tt.client)
			if err == nil {
				t.Fatal("NewWithClient succeeded, want error")
			}
			if code := ErrorCode(err); code != tt.want {
				t.Fatalf("ErrorCode = %q, want %q (err=%v)", code, tt.want, err)
			}
			if tt.secret == testSecretKey && strings.Contains(err.Error(), tt.secret) {
				t.Fatalf("error leaked credential: %v", err)
			}
			if tt.key == testAccessKey && tt.secret == testSecretKey && strings.Contains(err.Error(), tt.key) {
				t.Fatalf("error leaked access key: %v", err)
			}
		})
	}
}

func TestOperationsRejectUnsafeKeysBeforeNetwork(t *testing.T) {
	var requests int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	client := newTestClient(t, srv)
	object, repositoryID, sourceID, payload := testObject()

	keys := []string{
		"",
		".",
		"/absolute.webp",
		"../escape.webp",
		"images/../escape.webp",
		"images//double.webp",
		`images\windows.webp`,
		".git/config",
		"images/.TOUKO/metadata.json",
		"images/\x00null.webp",
		"images/\nnewline.webp",
	}
	for _, key := range keys {
		_, _, err := client.HeadObject(context.Background(), key)
		if code := ErrorCode(err); code != "configuration_invalid" {
			t.Fatalf("HeadObject(%q) ErrorCode = %q, want configuration_invalid", key, code)
		}
		_, err = client.PutObject(context.Background(), key, bytes.NewReader(payload), PutOptions{Object: object, RepositoryID: repositoryID, SourceID: sourceID})
		if code := ErrorCode(err); code != "configuration_invalid" {
			t.Fatalf("PutObject(%q) ErrorCode = %q, want configuration_invalid", key, code)
		}
		err = client.DeleteObject(context.Background(), key)
		if code := ErrorCode(err); code != "configuration_invalid" {
			t.Fatalf("DeleteObject(%q) ErrorCode = %q, want configuration_invalid", key, code)
		}
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Fatalf("network requests = %d, want 0 for invalid keys", got)
	}
}

func TestPutObjectValidatesObjectAndCondition(t *testing.T) {
	var requests int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	client := newTestClient(t, srv)
	validObject, repositoryID, sourceID, payload := testObject()

	tests := []struct {
		name  string
		body  io.ReadSeeker
		opts  PutOptions
		check func(*testing.T, error)
	}{
		{name: "nil body", body: nil, opts: PutOptions{Object: validObject, RepositoryID: repositoryID, SourceID: sourceID}, check: wantConfigError},
		{name: "missing hash and blob", body: bytes.NewReader(payload), opts: PutOptions{Object: domain.ContentObject{MIME: validObject.MIME, Ext: validObject.Ext, Size: validObject.Size, Width: 1, Height: 1}, RepositoryID: repositoryID, SourceID: sourceID}, check: wantConfigError},
		{name: "uppercase blob", body: bytes.NewReader(payload), opts: PutOptions{Object: validObject, RepositoryID: repositoryID, SourceID: sourceID, BlobSHA: strings.Repeat("AB", 20)}, check: wantConfigError},
		{name: "short blob", body: bytes.NewReader(payload), opts: PutOptions{Object: validObject, RepositoryID: repositoryID, SourceID: sourceID, BlobSHA: "abc"}, check: wantConfigError},
		{name: "invalid object", body: bytes.NewReader(payload), opts: PutOptions{Object: domain.ContentObject{MIME: "text/plain", Ext: "webp", Size: 10, Width: 1, Height: 1}, RepositoryID: repositoryID, SourceID: sourceID}, check: wantConfigError},
		{name: "zero repository", body: bytes.NewReader(payload), opts: PutOptions{Object: validObject, SourceID: sourceID}, check: wantConfigError},
		{name: "short source id", body: bytes.NewReader(payload), opts: PutOptions{Object: validObject, RepositoryID: repositoryID, SourceID: "abc"}, check: wantConfigError},
		{name: "uppercase source id", body: bytes.NewReader(payload), opts: PutOptions{Object: validObject, RepositoryID: repositoryID, SourceID: strings.Repeat("AB", 32)}, check: wantConfigError},
		{name: "unsafe if match", body: bytes.NewReader(payload), opts: PutOptions{Object: validObject, RepositoryID: repositoryID, SourceID: sourceID, IfMatch: "etag\r\nX-Injected: yes"}, check: wantConfigError},
		{name: "quoted if match", body: bytes.NewReader(payload), opts: PutOptions{Object: validObject, RepositoryID: repositoryID, SourceID: sourceID, IfMatch: `"etag"`}, check: wantConfigError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.PutObject(context.Background(), "images/valid.webp", tt.body, tt.opts)
			if err == nil {
				t.Fatal("PutObject succeeded, want error")
			}
			tt.check(t, err)
		})
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Fatalf("network requests = %d, want 0 for invalid input", got)
	}
}

func wantConfigError(t *testing.T, err error) {
	t.Helper()
	if code := ErrorCode(err); code != "configuration_invalid" {
		t.Fatalf("ErrorCode = %q, want configuration_invalid (err=%v)", code, err)
	}
}

func TestPutObjectRejectsReadBackMismatch(t *testing.T) {
	tests := []struct {
		name          string
		missingObject bool
		hash          string
	}{
		{name: "metadata mismatch", hash: strings.Repeat("0", 64)},
		{name: "object missing after put", missingObject: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			object, repositoryID, sourceID, payload := testObject()
			var puts int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPut:
					atomic.AddInt32(&puts, 1)
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("ETag", strconv.Quote("etag-returned"))
					w.WriteHeader(http.StatusOK)
				case http.MethodHead:
					if isBucketPath(r.URL.Path) {
						w.WriteHeader(http.StatusOK)
						return
					}
					if tt.missingObject {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.Header().Set("ETag", strconv.Quote("etag-returned"))
					w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
					w.Header().Set("X-Amz-Meta-Touko-Repository-Id", repositoryID.String())
					w.Header().Set("X-Amz-Meta-Touko-Source-Id", sourceID)
					w.Header().Set("X-Amz-Meta-Touko-Sha256", tt.hash)
					w.WriteHeader(http.StatusOK)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			etag, err := client.PutObject(context.Background(), "images/readback.webp", bytes.NewReader(payload), PutOptions{
				Object:       object,
				RepositoryID: repositoryID,
				SourceID:     sourceID,
			})
			if err == nil {
				t.Fatal("PutObject accepted an unverified read-back")
			}
			if etag != "" {
				t.Fatalf("etag = %q, want empty on failure", etag)
			}
			if code := ErrorCode(err); code != "object_conflict" {
				t.Fatalf("ErrorCode = %q, want object_conflict (err=%v)", code, err)
			}
			if got := atomic.LoadInt32(&puts); got != 1 {
				t.Fatalf("PUT attempts = %d, want 1", got)
			}
		})
	}
}

func TestPutObjectDoesNotRetryServerErrors(t *testing.T) {
	object, repositoryID, sourceID, payload := testObject()
	var puts int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		atomic.AddInt32(&puts, 1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.PutObject(context.Background(), "images/retry.webp", bytes.NewReader(payload), PutOptions{
		Object:       object,
		RepositoryID: repositoryID,
		SourceID:     sourceID,
	})
	if code := ErrorCode(err); code != "network" {
		t.Fatalf("ErrorCode = %q, want network (err=%v)", code, err)
	}
	if got := atomic.LoadInt32(&puts); got != 1 {
		t.Fatalf("PUT attempts = %d, want 1 (RetryMaxAttempts=1)", got)
	}
}

func TestErrorContract(t *testing.T) {
	cause := errors.New("inner-sentinel-cause")
	err := &Error{Op: "put", Key: "images/a\nb.webp", Code: "object_conflict", HTTPStatus: http.StatusConflict, Cause: cause}
	message := err.Error()
	for _, want := range []string{"r2", "put", "object_conflict", "409"} {
		if !strings.Contains(message, want) {
			t.Fatalf("Error() = %q, want %q", message, want)
		}
	}
	if strings.Contains(message, "inner-sentinel-cause") {
		t.Fatalf("Error() leaked Cause: %q", message)
	}
	if strings.Contains(message, "\n") {
		t.Fatalf("Error() emitted a raw newline: %q", message)
	}
	if !errors.Is(err, cause) {
		t.Fatal("errors.Is did not unwrap Cause")
	}
	if code := ErrorCode(err); code != "object_conflict" {
		t.Fatalf("ErrorCode = %q, want object_conflict", code)
	}
	if code := ErrorCode(fmt.Errorf("wrapped: %w", err)); code != "object_conflict" {
		t.Fatalf("ErrorCode(wrapped) = %q, want object_conflict", code)
	}
	if code := ErrorCode(&Error{Code: ""}); code != "network" {
		t.Fatalf("ErrorCode(empty) = %q, want network", code)
	}
	if code := ErrorCode(errors.New("unknown")); code != "network" {
		t.Fatalf("ErrorCode(unknown) = %q, want network", code)
	}
	if code := ErrorCode(nil); code != "" {
		t.Fatalf("ErrorCode(nil) = %q, want empty", code)
	}
}

func TestR2MissingObjectProbeSharesOperationDeadline(t *testing.T) {
	var deadlines []time.Time
	transport := &captureTransport{fn: func(req *http.Request) (*http.Response, error) {
		deadline, _ := req.Context().Deadline()
		deadlines = append(deadlines, deadline)
		status := http.StatusNotFound
		if isBucketPath(req.URL.Path) {
			status = http.StatusOK
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	}}
	client, err := NewWithClient(testConfig("https://r2.example.test"), testAccessKey, testSecretKey, &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	_, exists, err := client.HeadObject(t.Context(), "images/missing.webp")
	if err != nil || exists {
		t.Fatal(exists, err)
	}
	if len(deadlines) != 2 || !deadlines[0].Equal(deadlines[1]) {
		t.Fatalf("bucket probe extended HEAD deadline: %v", deadlines)
	}
}
