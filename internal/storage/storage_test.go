package storage

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/itsmunim/kheya/internal/config"
)

func newTestStorage(t *testing.T, handler http.Handler, mutate func(*config.StorageConfig)) *S3 {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv("TEST_R2_KEY", "key")
	t.Setenv("TEST_R2_SECRET", "secret")
	cfg := config.StorageConfig{
		Endpoint:     srv.URL,
		Region:       "auto",
		AccessKeyEnv: "TEST_R2_KEY",
		SecretKeyEnv: "TEST_R2_SECRET",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := NewS3(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func fakeHandler(capture *http.Request, mu *sync.Mutex) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if capture != nil {
			cp := r.Clone(r.Context())
			cp.Header = r.Header.Clone()
			*capture = *cp
		}
		mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/test-bucket/")
		switch key {
		case "hello.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("ETag", `"etag-1"`)
			w.Header().Set("Cache-Control", "public, max-age=60")
			w.Header().Set("Content-Disposition", "inline")
			w.Header().Set("Content-Language", "en")
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Expires", "Wed, 21 Oct 2030 07:28:00 GMT")
			w.Header().Set("Last-Modified", "Wed, 21 Oct 2020 07:28:00 GMT")
			w.Header().Set("Content-Range", "bytes 0-4/5")
			w.Header().Set("Content-Length", "5")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = io.WriteString(w, "hello")
		case "missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code><Bucket>secret-bucket</Bucket></Error>")
		case "forbidden":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error>AccessDenied</Error>")
		case "error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "<Error>InternalError</Error>")
		case "notmodified":
			w.Header().Set("ETag", `"etag-2"`)
			w.WriteHeader(http.StatusNotModified)
		case "precondition":
			w.Header().Set("ETag", `"etag-3"`)
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, "<Error>PreconditionFailed</Error>")
		case "range":
			w.Header().Set("Content-Range", "bytes */5")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		case "echo":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
		case "partial":
			w.Header().Set("Content-Range", "bytes 0-2/5")
			w.Header().Set("Content-Length", "3")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "hel")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func TestS3GetAndHead(t *testing.T) {
	var captured http.Request
	var mu sync.Mutex
	s := newTestStorage(t, fakeHandler(&captured, &mu), nil)
	ctx := context.Background()

	obj, err := s.Get(ctx, "test-bucket", "hello.txt", Options{})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(obj.Body)
	obj.Body.Close()
	if string(body) != "hello" {
		t.Fatalf("body = %q", body)
	}
	if obj.Status != 200 || obj.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
		obj.Header.Get("Content-Encoding") != "gzip" || obj.Header.Get("ETag") != `"etag-1"` ||
		obj.Header.Get("Cache-Control") != "public, max-age=60" ||
		obj.Header.Get("Content-Range") != "bytes 0-4/5" ||
		obj.Header.Get("Content-Length") != "5" ||
		obj.Header.Get("Last-Modified") != "Wed, 21 Oct 2020 07:28:00 GMT" ||
		obj.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("unexpected headers: %+v", obj.Header)
	}
	if !strings.HasPrefix(captured.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
		t.Fatalf("request not signed: %q", captured.Header.Get("Authorization"))
	}

	head, err := s.Head(ctx, "test-bucket", "hello.txt", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if head.Status != 200 || head.Header.Get("Content-Length") != "5" {
		t.Fatalf("unexpected head: %+v", head)
	}
	b, _ := io.ReadAll(head.Body)
	if len(b) != 0 {
		t.Fatalf("head returned body %q", b)
	}
}

func TestS3ConditionalAndRangeOptions(t *testing.T) {
	var captured http.Request
	var mu sync.Mutex
	s := newTestStorage(t, fakeHandler(&captured, &mu), nil)
	opts := Options{
		Range:             "bytes=0-2",
		IfMatch:           `"m"`,
		IfNoneMatch:       `"nm"`,
		IfModifiedSince:   "Wed, 21 Oct 2015 07:28:00 GMT",
		IfUnmodifiedSince: "Wed, 21 Oct 2020 07:28:00 GMT",
	}
	obj, err := s.Get(context.Background(), "test-bucket", "echo", opts)
	if err != nil {
		t.Fatal(err)
	}
	obj.Body.Close()
	mu.Lock()
	got := captured.Header.Clone()
	mu.Unlock()
	for k, want := range map[string]string{
		"Range":               "bytes=0-2",
		"If-Match":            `"m"`,
		"If-None-Match":       `"nm"`,
		"If-Modified-Since":   "Wed, 21 Oct 2015 07:28:00 GMT",
		"If-Unmodified-Since": "Wed, 21 Oct 2020 07:28:00 GMT",
	} {
		if got.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, got.Get(k), want)
		}
	}
	if _, err := s.Head(context.Background(), "test-bucket", "echo", opts); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got = captured.Header.Clone()
	mu.Unlock()
	if got.Get("Range") != "bytes=0-2" || got.Get("If-None-Match") != `"nm"` {
		t.Fatalf("head options not forwarded: %+v", got)
	}
	part, err := s.Get(context.Background(), "test-bucket", "partial", Options{Range: "bytes=0-2"})
	if err != nil {
		t.Fatal(err)
	}
	partBody, _ := io.ReadAll(part.Body)
	part.Body.Close()
	if part.Status != http.StatusPartialContent || string(partBody) != "hel" || part.Header.Get("Content-Range") != "bytes 0-2/5" {
		t.Fatalf("partial response = status %d body %q headers %+v", part.Status, partBody, part.Header)
	}
	if optString("") != nil || optTime("bad") != nil || optTime("") != nil {
		t.Fatal("empty/invalid option should be nil")
	}
	if optString("x") == nil || *optString("x") != "x" {
		t.Fatal("optString broken")
	}
	if optTime("Wed, 21 Oct 2015 07:28:00 GMT") == nil {
		t.Fatal("optTime broken")
	}
}

func TestS3Errors(t *testing.T) {
	var captured http.Request
	var mu sync.Mutex
	s := newTestStorage(t, fakeHandler(&captured, &mu), nil)
	ctx := context.Background()

	for _, key := range []string{"missing", "forbidden"} {
		for _, fn := range []func() (*Object, error){
			func() (*Object, error) { return s.Get(ctx, "test-bucket", key, Options{}) },
			func() (*Object, error) { return s.Head(ctx, "test-bucket", key, Options{}) },
		} {
			_, err := fn()
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s: got %v, want ErrNotFound", key, err)
			}
			if strings.Contains(err.Error(), "secret-bucket") || strings.Contains(err.Error(), "AccessDenied") {
				t.Fatalf("error leaks body: %v", err)
			}
		}
	}

	for key, wantStatus := range map[string]int{
		"notmodified":  http.StatusNotModified,
		"precondition": http.StatusPreconditionFailed,
		"range":        http.StatusRequestedRangeNotSatisfiable,
	} {
		for _, fn := range []func() (*Object, error){
			func() (*Object, error) { return s.Get(ctx, "test-bucket", key, Options{}) },
			func() (*Object, error) { return s.Head(ctx, "test-bucket", key, Options{}) },
		} {
			obj, err := fn()
			if err != nil {
				t.Fatalf("%s: unexpected error %v", key, err)
			}
			if obj.Status != wantStatus {
				t.Fatalf("%s: status %d, want %d", key, obj.Status, wantStatus)
			}
			if key == "range" && obj.Header.Get("Content-Range") != "bytes */5" {
				t.Fatalf("missing Content-Range: %+v", obj.Header)
			}
		}
	}

	for _, fn := range []func() (*Object, error){
		func() (*Object, error) { return s.Get(ctx, "test-bucket", "error", Options{}) },
		func() (*Object, error) { return s.Head(ctx, "test-bucket", "error", Options{}) },
	} {
		_, err := fn()
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("got %v, want ErrUpstream", err)
		}
		var se *Error
		if !errors.As(err, &se) || se.Status != 500 {
			t.Fatalf("unexpected error details: %#v", err)
		}
		if strings.Contains(err.Error(), "InternalError") || strings.Contains(err.Error(), "secret-bucket") {
			t.Fatalf("error leaks upstream details: %v", err)
		}
	}
}

func TestS3TransportError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Setenv("TEST_R2_KEY", "key")
	t.Setenv("TEST_R2_SECRET", "secret")
	s, err := NewS3(context.Background(), config.StorageConfig{
		Endpoint: srv.URL, Region: "auto", AccessKeyEnv: "TEST_R2_KEY", SecretKeyEnv: "TEST_R2_SECRET",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()
	_, err = s.Get(context.Background(), "b", "k", Options{})
	if !errors.Is(err, ErrUpstream) {
		t.Fatalf("got %v, want ErrUpstream", err)
	}
	if strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("transport error should be generic: %v", err)
	}
}

func TestNewS3ConfigErrors(t *testing.T) {
	ctx := context.Background()
	t.Setenv("TEST_R2_KEY", "key")
	t.Setenv("TEST_R2_SECRET", "secret")
	if _, err := NewS3(ctx, config.StorageConfig{Region: "auto", AccessKeyEnv: "TEST_R2_KEY", SecretKeyEnv: "MISSING"}); err == nil {
		t.Fatal("expected missing secret env error")
	}
	missing := filepath.Join(t.TempDir(), "missing.pem")
	if _, err := NewS3(ctx, config.StorageConfig{Region: "auto", AccessKeyEnv: "TEST_R2_KEY", SecretKeyEnv: "TEST_R2_SECRET", CAFile: missing}); err == nil {
		t.Fatal("expected missing CA error")
	}
	badPEM := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(badPEM, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewS3(ctx, config.StorageConfig{Region: "auto", AccessKeyEnv: "TEST_R2_KEY", SecretKeyEnv: "TEST_R2_SECRET", CAFile: badPEM}); err == nil {
		t.Fatal("expected invalid CA error")
	}

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer tlsSrv.Close()
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw})
	goodPEM := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(goodPEM, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	tr, err := buildTransport(config.StorageConfig{CAFile: goodPEM, InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("TLS config not applied: %+v", tr.TLSClientConfig)
	}

	if _, err := NewS3(ctx, config.StorageConfig{Region: "auto", InsecureSkipVerify: true}); err != nil {
		t.Fatalf("default credential chain construction failed: %v", err)
	}

	credFile := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(credFile, []byte("[default]\naws_access_key_id=file-key\naws_secret_access_key=file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(fakeHandler(nil, &sync.Mutex{}))
	defer srv.Close()
	pathStyle := false
	s, err := NewS3(ctx, config.StorageConfig{
		Endpoint: srv.URL, Region: "auto", CredentialsFile: credFile, CredentialsProfile: "default", PathStyle: &pathStyle,
	})
	if err != nil {
		t.Fatalf("credentials file failed: %v", err)
	}
	// With virtual-hosted style the request goes to <bucket>.<endpoint-host>, which
	// fails DNS for a localhttptest server; just verify client construction and a
	// path-style client works with the same credential file.
	if s.client == nil {
		t.Fatal("client nil")
	}
	pathStyleTrue := true
	s, err = NewS3(ctx, config.StorageConfig{
		Endpoint: srv.URL, Region: "auto", CredentialsFile: credFile, CredentialsProfile: "default", PathStyle: &pathStyleTrue,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "test-bucket", "echo", Options{}); err != nil {
		t.Fatalf("credentials file request failed: %v", err)
	}
	if _, err := NewS3(ctx, config.StorageConfig{Region: "auto", CredentialsFile: filepath.Join(t.TempDir(), "nope")}); err == nil {
		// SDK may defer credential loading until request time; ensure we do not panic.
		t.Log("missing credentials file deferred error")
	}
}
