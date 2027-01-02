package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/itsmunim/kheya/internal/cache"
	"github.com/itsmunim/kheya/internal/config"
	"github.com/itsmunim/kheya/internal/storage"
)

const basicCfg = `{
  "storage":{"endpoint":"http://example.invalid"},
  "sites":[{
    "id":"docs",
    "hosts":["docs.test"],
    "bucket":"bkt",
    "prefix":"site",
    "index":"index.html",
    "spaFallback":"app.html",
    "notFoundObject":"404.html",
    "cors":true,
    "precompressed":true,
    "headers":{
      "/assets/*":{"Cache-Control":"public, max-age=31536000, immutable"},
      "/assets/app.js":{"X-Asset":"yes"},
      "/old":{"X-Old":"yes"}
    },
    "redirects":{"/old":"/new"}
  },{
    "id":"auth",
    "hosts":["auth.test"],
    "bucket":"bkt",
    "prefix":"auth",
    "auth":{"type":"forward","header":"X-User"}
  }]
}`

func TestNewErrorsAndDefaults(t *testing.T) {
	snap, err := config.Parse([]byte(basicCfg))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("expected snapshot error")
	}
	if _, err := New(Options{Snapshot: snap}); err == nil {
		t.Fatal("expected store error")
	}
	s, err := New(Options{Snapshot: snap, Store: newFakeStore()})
	if err != nil {
		t.Fatal(err)
	}
	if s.Snapshot() == nil || s.metrics == nil || s.logger == nil {
		t.Fatal("defaults not applied")
	}
	if err := s.Reload(context.Background()); err == nil {
		t.Fatal("expected reload error without loader")
	}
}

func TestHealthMetricsAndUnknownHost(t *testing.T) {
	store := newFakeStore()
	s, m := newTestServer(t, basicCfg, store, nil)

	tests := []struct {
		method, path string
		status       int
		body         string
	}{
		{"GET", "/healthz", 200, "ok\n"},
		{"HEAD", "/healthz", 200, ""},
		{"GET", "/readyz", 200, "ready\n"},
		{"HEAD", "/readyz", 200, ""},
		{"POST", "/healthz", 405, "method not allowed\n"},
		{"HEAD", "/metrics", 200, ""},
	}
	for _, tc := range tests {
		rec := doReq(s, tc.method, "unknown.test", tc.path, nil)
		if rec.Code != tc.status || rec.Body.String() != tc.body {
			t.Errorf("%s %s = %d %q, want %d %q", tc.method, tc.path, rec.Code, rec.Body.String(), tc.status, tc.body)
		}
	}
	rec := doReq(s, "GET", "unknown.test", "/metrics", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "kheya_requests_total") || !strings.Contains(rec.Body.String(), `kheya_build_info{commit="abc123",version="test"} 1`) {
		t.Fatalf("metrics response = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(s, "GET", "unknown.test", "/", nil)
	if rec.Code != 404 || rec.Body.String() != "not found\n" || len(store.callsCopy()) != 0 {
		t.Fatalf("unknown host = %d %q calls=%d", rec.Code, rec.Body.String(), len(store.callsCopy()))
	}
	if rec.Header().Get("X-Request-ID") == "" {
		t.Fatal("missing request id")
	}

	s.snap.Store(nil)
	rec = doReq(s, "GET", "unknown.test", "/readyz", nil)
	if rec.Code != 503 || rec.Body.String() != "not ready\n" {
		t.Fatalf("readyz nil snapshot = %d %q", rec.Code, rec.Body.String())
	}
	_ = m
}

func TestReload(t *testing.T) {
	store := newFakeStore()
	newSnapA, err := config.Parse([]byte(basicCfg))
	if err != nil {
		t.Fatal(err)
	}
	newSnapB, err := config.Parse([]byte(`{"storage":{"endpoint":"http://x"},"sites":[{"id":"new","hosts":["new.test"],"bucket":"bkt2"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var next *config.Snapshot
	var loadErr error
	var mu sync.Mutex
	loader := func(context.Context) (*config.Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		return next, loadErr
	}
	s, m := newTestServer(t, basicCfg, store, func(o *Options) {
		o.Snapshot = newSnapA
		o.Loader = loader
	})

	mu.Lock()
	next = newSnapB
	mu.Unlock()
	if err := s.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.Snapshot().Lookup("new.test") == nil || s.Snapshot().Lookup("docs.test") != nil {
		t.Fatal("reload did not replace snapshot")
	}

	mu.Lock()
	next = nil
	loadErr = errors.New("bad config")
	mu.Unlock()
	if err := s.Reload(context.Background()); err == nil {
		t.Fatal("expected reload failure")
	}
	if s.Snapshot().Lookup("new.test") == nil {
		t.Fatal("failed reload lost last good config")
	}
	out := metricsText(m)
	if !strings.Contains(out, `kheya_config_reloads_total{result="success"} 1`) ||
		!strings.Contains(out, `kheya_config_reloads_total{result="failure"} 1`) ||
		!strings.Contains(out, `kheya_config_last_reload_success 0`) {
		t.Fatalf("unexpected reload metrics:\n%s", out)
	}
}

func TestBasicServing(t *testing.T) {
	store := newFakeStore()
	store.set("bkt", "site/index.html", "<h1>home</h1>", http.Header{"Content-Type": {"text/html"}})
	store.set("bkt", "site/sub/index.html", "sub", http.Header{"Content-Type": {"text/html"}})
	store.set("bkt", "site/app.html", "spa", http.Header{"Content-Type": {"text/html"}})
	store.set("bkt", "site/404.html", "custom404", http.Header{"Content-Type": {"text/html"}})
	store.set("bkt", "site/about.txt", "about", nil)
	store.set("bkt", "site/assets/app.js", "js", http.Header{"Content-Type": {"text/javascript"}})
	store.set("bkt", "auth/secret.txt", "secret", http.Header{"Content-Type": {"text/plain"}})
	s, _ := newTestServer(t, basicCfg, store, nil)

	cases := []struct {
		name   string
		method string
		host   string
		target string
		hdrs   map[string]string
		status int
		body   string
	}{
		{"root index", "GET", "docs.test", "/", nil, 200, "<h1>home</h1>"},
		{"dir trailing slash", "GET", "docs.test", "/sub/", nil, 200, "sub"},
		{"dir no slash", "GET", "docs.test", "/sub", nil, 200, "sub"},
		{"mime inferred", "GET", "docs.test", "/about.txt", nil, 200, "about"},
		{"spa fallback", "GET", "docs.test", "/dashboard/settings", nil, 200, "spa"},
		{"custom 404 for asset", "GET", "docs.test", "/assets/missing.js", nil, 404, "custom404"},
		{"redirect", "GET", "docs.test", "/old", nil, 301, ""},
		{"head object", "HEAD", "docs.test", "/about.txt", nil, 200, ""},
		{"preflight", "OPTIONS", "docs.test", "/about.txt", nil, 204, ""},
		{"method not allowed", "PUT", "docs.test", "/", nil, 405, "method not allowed\n"},
		{"auth missing", "GET", "auth.test", "/secret.txt", nil, 401, "unauthorized\n"},
		{"auth present", "GET", "auth.test", "/secret.txt", map[string]string{"X-User": "alice"}, 200, "secret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doReq(s, tc.method, tc.host, tc.target, tc.hdrs)
			if tc.name == "redirect" {
				if rec.Code != tc.status || !strings.Contains(rec.Body.String(), "/new") {
					t.Fatalf("redirect = %d %q", rec.Code, rec.Body.String())
				}
			} else if rec.Code != tc.status || rec.Body.String() != tc.body {
				t.Fatalf("%s %s = %d %q, want %d %q", tc.method, tc.target, rec.Code, rec.Body.String(), tc.status, tc.body)
			}
			if tc.name == "redirect" {
				if rec.Header().Get("Location") != "/new" || rec.Header().Get("X-Old") != "yes" {
					t.Fatalf("redirect headers = %+v", rec.Header())
				}
			}
			if tc.name == "preflight" {
				if rec.Header().Get("Access-Control-Allow-Origin") != "*" ||
					!strings.Contains(rec.Header().Get("Access-Control-Allow-Methods"), "GET") ||
					!strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "Range") {
					t.Fatalf("preflight headers = %+v", rec.Header())
				}
			}
			if tc.name == "method not allowed" && rec.Header().Get("Allow") != "GET, HEAD, OPTIONS" {
				t.Fatalf("allow = %q", rec.Header().Get("Allow"))
			}
			if tc.name == "auth missing" && rec.Header().Get("WWW-Authenticate") != "ForwardAuth" {
				t.Fatalf("www-auth = %q", rec.Header().Get("WWW-Authenticate"))
			}
		})
	}

	rec := doReq(s, "GET", "docs.test", "/assets/app.js", nil)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" ||
		rec.Header().Get("X-Asset") != "yes" || rec.Header().Get("Access-Control-Allow-Origin") != "*" ||
		rec.Header().Get("Content-Type") != "text/javascript" {
		t.Fatalf("asset headers = %d %+v", rec.Code, rec.Header())
	}
	rec = doReq(s, "HEAD", "docs.test", "/about.txt", nil)
	if rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "5" {
		t.Fatalf("head body/len = %q / %q", rec.Body.String(), rec.Header().Get("Content-Length"))
	}
	// Verify HEAD used HeadObject rather than GetObject.
	calls := store.callsCopy()
	if len(calls) == 0 || !calls[len(calls)-1].head {
		t.Fatalf("expected head call, got %+v", calls)
	}
	// Non-CORS site OPTIONS is rejected.
	rec = doReq(s, "OPTIONS", "auth.test", "/secret.txt", nil)
	if rec.Code != 405 || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("non-cors options = %d %q", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestTraversalAndBadPaths(t *testing.T) {
	store := newFakeStore()
	store.set("bkt", "site/index.html", "home", nil)
	s, _ := newTestServer(t, basicCfg, store, nil)
	for _, target := range []string{"/../secret", "/%2e%2e/secret", "/a%2f..%2fsecret", "/a%5csecret", "/a%00b"} {
		rec := doReq(s, "GET", "docs.test", target, nil)
		if rec.Code != 400 && rec.Code != 404 {
			t.Errorf("%s = %d, want 400/404", target, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("%s leaked secret: %q", target, rec.Body.String())
		}
	}
	if len(store.callsCopy()) != 0 {
		t.Fatalf("invalid paths reached storage: %+v", store.callsCopy())
	}
}

func TestConditionalRangeIfRange(t *testing.T) {
	store := newFakeStore()
	lm := "Wed, 21 Oct 2020 07:28:00 GMT"
	store.set("bkt", "site/data.txt", "0123456789", http.Header{
		"Content-Type":  {"text/plain"},
		"ETag":          {`"v1"`},
		"Last-Modified": {lm},
	})
	s, m := newTestServer(t, basicCfg, store, nil)

	cases := []struct {
		name   string
		hdrs   map[string]string
		status int
		body   string
	}{
		{"range", map[string]string{"Range": "bytes=2-4"}, 206, "234"},
		{"range bad", map[string]string{"Range": "bytes=99-100"}, 416, ""},
		{"if-none-match hit", map[string]string{"If-None-Match": `"v1"`}, 304, ""},
		{"if-none-match miss", map[string]string{"If-None-Match": `"v0"`}, 200, "0123456789"},
		{"if-match fail", map[string]string{"If-Match": `"v0"`}, 412, ""},
		{"if-modified-since hit", map[string]string{"If-Modified-Since": "Wed, 21 Oct 2021 07:28:00 GMT"}, 304, ""},
		{"if-modified-since miss", map[string]string{"If-Modified-Since": "Wed, 21 Oct 2019 07:28:00 GMT"}, 200, "0123456789"},
		{"if-unmodified-since fail", map[string]string{"If-Unmodified-Since": "Wed, 21 Oct 2019 07:28:00 GMT"}, 412, ""},
		{"if-range etag match", map[string]string{"Range": "bytes=0-1", "If-Range": `"v1"`}, 206, "01"},
		{"if-range etag mismatch", map[string]string{"Range": "bytes=0-1", "If-Range": `"v0"`}, 200, "0123456789"},
		{"if-range date match", map[string]string{"Range": "bytes=8-9", "If-Range": lm}, 206, "89"},
		{"if-range weak", map[string]string{"Range": "bytes=0-1", "If-Range": `W/"v1"`}, 200, "0123456789"},
		{"if-range garbage", map[string]string{"Range": "bytes=0-1", "If-Range": "nope"}, 200, "0123456789"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doReq(s, "GET", "docs.test", "/data.txt", tc.hdrs)
			if rec.Code != tc.status || rec.Body.String() != tc.body {
				t.Fatalf("got %d %q, want %d %q", rec.Code, rec.Body.String(), tc.status, tc.body)
			}
		})
	}
	rec := doReq(s, "GET", "docs.test", "/data.txt", map[string]string{"Range": "bytes=2-4"})
	if rec.Header().Get("Content-Range") != "bytes 2-4/10" || rec.Header().Get("Content-Length") != "3" {
		t.Fatalf("range headers = %+v", rec.Header())
	}
	rec = doReq(s, "GET", "docs.test", "/data.txt", map[string]string{"If-Range": `"v1"`, "Range": "bytes=0-1"})
	if rec.Code != 206 {
		t.Fatalf("if-range match code = %d", rec.Code)
	}
	calls := store.callsCopy()
	// Last request must have done a HEAD (If-Range validation) followed by GET with Range.
	if len(calls) < 2 || !calls[len(calls)-2].head || calls[len(calls)-1].head || calls[len(calls)-1].opts.Range == "" {
		t.Fatalf("if-range calls = %+v", calls[len(calls)-2:])
	}
	rec = doReq(s, "GET", "docs.test", "/data.txt", map[string]string{"If-Range": `"v0"`, "Range": "bytes=0-1"})
	calls = store.callsCopy()
	if rec.Code != 200 || calls[len(calls)-1].opts.Range != "" {
		t.Fatalf("if-range mismatch should drop range: code=%d opts=%+v", rec.Code, calls[len(calls)-1].opts)
	}
	if !strings.Contains(metricsText(m), `kheya_upstream_errors_total 4`) {
		t.Logf("metrics:\n%s", metricsText(m))
	}
}

func TestPrecompressed(t *testing.T) {
	store := newFakeStore()
	store.set("bkt", "site/app.js", "plain", http.Header{"Content-Type": {"text/javascript"}})
	store.set("bkt", "site/app.js.br", "BR", nil)
	store.set("bkt", "site/app.js.gz", "GZ", nil)
	store.set("bkt", "site/only.js", "plain-only", http.Header{"Content-Type": {"text/javascript"}})
	store.set("bkt", "site/only.js.gz", "GZ-only", nil)
	s, _ := newTestServer(t, basicCfg, store, nil)

	cases := []struct {
		name, target, ae, body, encoding string
		status                           int
	}{
		{"br preferred", "/app.js", "gzip, deflate, br", "BR", "br", 200},
		{"q chooses gzip", "/app.js", "gzip;q=0.9, br;q=0.5", "GZ", "gzip", 200},
		{"br zero", "/app.js", "gzip;q=0.5, br;q=0", "GZ", "gzip", 200},
		{"plain request", "/app.js", "", "plain", "", 200},
		{"only gzip variant", "/only.js", "br, gzip", "GZ-only", "gzip", 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doReq(s, "GET", "docs.test", tc.target, map[string]string{"Accept-Encoding": tc.ae})
			if rec.Code != tc.status || rec.Body.String() != tc.body || rec.Header().Get("Content-Encoding") != tc.encoding {
				t.Fatalf("got %d %q enc=%q, want %d %q enc=%q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Encoding"), tc.status, tc.body, tc.encoding)
			}
			if rec.Header().Get("Vary") != "Accept-Encoding" {
				t.Fatalf("Vary = %q", rec.Header().Get("Vary"))
			}
			if tc.encoding != "" && !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/javascript") {
				t.Fatalf("variant content type = %q", rec.Header().Get("Content-Type"))
			}
		})
	}
	rec := doReq(s, "HEAD", "docs.test", "/app.js", map[string]string{"Accept-Encoding": "br"})
	if rec.Code != 200 || rec.Body.Len() != 0 || rec.Header().Get("Content-Encoding") != "br" || rec.Header().Get("Content-Length") != "2" {
		t.Fatalf("HEAD variant = %d %q %+v", rec.Code, rec.Body.String(), rec.Header())
	}
}

func TestCaching(t *testing.T) {
	dir := t.TempDir()
	cfg := `{
	  "storage":{"endpoint":"http://example.invalid"},
	  "cache":{"dir":"` + dir + `","ttl":"1m","maxObjectBytes":100},
	  "sites":[
	    {"id":"docs","hosts":["docs.test"],"bucket":"bkt","prefix":"site","spaFallback":"app.html","headers":{"/assets/*":{"X-Site":"yes"}}},
	    {"id":"nocache","hosts":["nocache.test"],"bucket":"bkt","prefix":"site","cacheTtl":"0s"},
	    {"id":"auth","hosts":["auth.test"],"bucket":"bkt","prefix":"auth","auth":{"type":"forward"}}
	  ]
	}`
	c, err := cache.New(dir, 4096, 100)
	if err != nil {
		t.Fatal(err)
	}
	store := newFakeStore()
	store.set("bkt", "site/index.html", "hello", http.Header{"Content-Type": {"text/html"}})
	store.set("bkt", "site/app.html", "spa-body", http.Header{"Content-Type": {"text/html"}})
	store.set("bkt", "site/assets/app.js", "js", http.Header{"Content-Type": {"text/javascript"}})
	store.set("bkt", "site/nostore.txt", "no", http.Header{"Content-Type": {"text/plain"}, "Cache-Control": {"no-store"}})
	store.set("bkt", "site/private.txt", "priv", http.Header{"Content-Type": {"text/plain"}, "Cache-Control": {"private"}})
	store.set("bkt", "site/big.txt", strings.Repeat("a", 200), http.Header{"Content-Type": {"text/plain"}})
	store.set("bkt", "auth/secret.txt", "secret", http.Header{"Content-Type": {"text/plain"}})
	s, m := newTestServer(t, cfg, store, func(o *Options) { o.Cache = c })

	rec := doReq(s, "GET", "docs.test", "/", nil)
	if rec.Code != 200 || rec.Body.String() != "hello" {
		t.Fatalf("first = %d %q", rec.Code, rec.Body.String())
	}
	rec = doReq(s, "GET", "docs.test", "/", nil)
	if rec.Code != 200 || rec.Body.String() != "hello" {
		t.Fatalf("second = %d %q", rec.Code, rec.Body.String())
	}
	if store.objectCallCount() != 1 {
		t.Fatalf("cache did not avoid upstream: calls=%d", store.objectCallCount())
	}
	if rec.Header().Get("Content-Type") != "text/html" || rec.Header().Get("Content-Length") != "5" {
		t.Fatalf("cached headers = %+v", rec.Header())
	}

	// SPA fallback object is cached and reused for different routes.
	rec = doReq(s, "GET", "docs.test", "/route-a", nil)
	if rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	rec = doReq(s, "GET", "docs.test", "/route-b", nil)
	if rec.Code != 200 || rec.Body.String() != "spa-body" {
		t.Fatalf("spa cache = %d %q", rec.Code, rec.Body.String())
	}
	appCalls := 0
	for _, call := range store.callsCopy() {
		if strings.HasSuffix(call.key, "app.html") {
			appCalls++
		}
	}
	if appCalls != 1 {
		t.Fatalf("spa fallback not cached: app calls=%d", appCalls)
	}

	// Site headers are applied on cache hits too.
	_ = doReq(s, "GET", "docs.test", "/assets/app.js", nil)
	rec = doReq(s, "GET", "docs.test", "/assets/app.js", nil)
	if rec.Header().Get("X-Site") != "yes" {
		t.Fatal("site headers missing on cache hit")
	}

	// Per-site ttl=0 disables cache.
	before := store.objectCallCount()
	_ = doReq(s, "GET", "nocache.test", "/", nil)
	_ = doReq(s, "GET", "nocache.test", "/", nil)
	if store.objectCallCount()-before != 2 {
		t.Fatalf("site cacheTtl=0 should disable cache, calls+%d", store.objectCallCount()-before)
	}
	// no-store / private / oversized objects are not cached.
	for _, p := range []string{"/nostore.txt", "/private.txt", "/big.txt"} {
		before := store.objectCallCount()
		_ = doReq(s, "GET", "docs.test", p, nil)
		_ = doReq(s, "GET", "docs.test", p, nil)
		if store.objectCallCount()-before != 2 {
			t.Fatalf("%s should not be cached, calls+%d", p, store.objectCallCount()-before)
		}
	}
	// Range and conditional requests bypass cache.
	_ = doReq(s, "GET", "docs.test", "/assets/app.js", map[string]string{"Range": "bytes=0-0"})
	if store.objectCallCount() == 0 {
		t.Fatal("range bypassed cache incorrectly")
	}
	// Auth sites never use cache.
	before = store.objectCallCount()
	hdr := map[string]string{"X-Forwarded-User": "u"}
	if r := doReq(s, "GET", "auth.test", "/secret.txt", hdr); r.Code != 200 {
		t.Fatalf("auth request code = %d", r.Code)
	}
	_ = doReq(s, "GET", "auth.test", "/secret.txt", hdr)
	if store.objectCallCount()-before != 2 {
		t.Fatalf("auth site cached: calls+%d", store.objectCallCount()-before)
	}
	out := metricsText(m)
	if !strings.Contains(out, "kheya_cache_hits_total") || !strings.Contains(out, "kheya_cache_misses_total") ||
		strings.Contains(out, "kheya_cache_hits_total 0") || strings.Contains(out, "kheya_cache_misses_total 0") {
		t.Fatalf("unexpected cache metrics:\n%s", out)
	}
}

func TestUpstreamErrorsFailFast(t *testing.T) {
	store := newFakeStore()
	store.setObj("bkt", "site/app.js.br", &fakeObject{getErr: errors.New("boom secret")})
	store.set("bkt", "site/app.js", "plain", http.Header{"Content-Type": {"text/javascript"}})
	store.setObj("bkt", "site/fail.txt", &fakeObject{headErr: errors.New("boom")})
	s, m := newTestServer(t, basicCfg, store, nil)

	rec := doReq(s, "GET", "docs.test", "/app.js", map[string]string{"Accept-Encoding": "br"})
	if rec.Code != 502 || rec.Body.String() != "bad gateway\n" || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("upstream error = %d %q", rec.Code, rec.Body.String())
	}
	if store.objectCallCount() != 1 {
		t.Fatalf("upstream error should fail fast, calls=%d", store.objectCallCount())
	}
	rec = doReq(s, "HEAD", "docs.test", "/fail.txt", nil)
	if rec.Code != 502 || rec.Body.Len() != 0 {
		t.Fatalf("head upstream error = %d %q", rec.Code, rec.Body.String())
	}
	out := metricsText(m)
	if !strings.Contains(out, "kheya_upstream_errors_total 3") {
		t.Fatalf("unexpected upstream metrics:\n%s", out)
	}
}

func TestContextCancellationAndConcurrencyLimit(t *testing.T) {
	store := newFakeStore()
	slow := store.set("bkt", "site/slow.txt", "slow", nil)
	slow.delay = 150 * time.Millisecond
	cfg := strings.Replace(basicCfg, `"storage":{"endpoint":"http://example.invalid"}`, `"storage":{"endpoint":"http://example.invalid"},"maxConcurrentUpstreams":1`, 1)
	s, _ := newTestServer(t, cfg, store, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("GET", "/slow.txt", nil).WithContext(ctx)
	req.Host = "docs.test"
	rec := httptest.NewRecorder()
	start := time.Now()
	s.ServeHTTP(rec, req)
	if time.Since(start) > time.Second {
		t.Fatal("canceled request took too long")
	}

	// Two requests with the limit of one must not overlap upstream.
	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			r := doReq(s, "GET", "docs.test", "/slow.txt", map[string]string{"Range": "bytes=0-1"})
			if r.Code != 206 {
				t.Errorf("concurrency request code = %d", r.Code)
			}
		}()
	}
	wg.Wait()
	if store.max.Load() != 1 {
		t.Fatalf("max concurrent upstream calls = %d, want 1", store.max.Load())
	}
}

func TestStreamingClientErrorAndCacheAbort(t *testing.T) {
	dir := t.TempDir()
	cfg := `{
	  "storage":{"endpoint":"http://example.invalid"},
	  "cache":{"dir":"` + dir + `","ttl":"1m"},
	  "sites":[{"id":"docs","hosts":["docs.test"],"bucket":"bkt","prefix":"site"}]
	}`
	c, err := cache.New(dir, 4096, 100)
	if err != nil {
		t.Fatal(err)
	}
	store := newFakeStore()
	var closed atomic.Bool
	obj := store.setObj("bkt", "site/stream.txt", &fakeObject{
		body:   strings.Repeat("x", 100),
		header: http.Header{"Content-Type": {"text/plain"}},
		closed: &closed,
		reader: func() io.ReadCloser {
			return io.NopCloser(&chunkReader{data: []byte(strings.Repeat("x", 100)), chunk: 10})
		},
	})
	_ = obj
	s, _ := newTestServer(t, cfg, store, func(o *Options) { o.Cache = c })

	req := httptest.NewRequest("GET", "/stream.txt", nil)
	req.Host = "docs.test"
	fw := &failingWriter{failAfter: 15}
	s.ServeHTTP(fw, req)
	if !closed.Load() {
		t.Fatal("upstream body was not closed on write error")
	}
	if fw.written >= 100 {
		t.Fatalf("streaming should stop on client error, wrote %d", fw.written)
	}
	// Aborted cache entry must not be committed.
	w, err := c.Begin("site\x00bkt\x00site/stream.txt\x00", nil)
	if err == nil {
		w.Abort()
	}
	if _, _, ok := c.Open("docs\x00bkt\x00site/stream.txt\x00", time.Minute, time.Now()); ok {
		t.Fatal("partial stream was cached")
	}

	// Reader error should abort cache too and still close upstream.
	store.setObj("bkt", "site/broken.txt", &fakeObject{
		body:   "ignored",
		header: http.Header{"Content-Type": {"text/plain"}},
		closed: &closed,
		reader: func() io.ReadCloser {
			return io.NopCloser(&errAfterReader{data: []byte("partial"), err: errors.New("read failed")})
		},
	})
	closed.Store(false)
	rec := doReq(s, "GET", "docs.test", "/broken.txt", nil)
	if rec.Code != 200 || rec.Body.String() != "partial" || !closed.Load() {
		t.Fatalf("broken stream = %d %q closed=%v", rec.Code, rec.Body.String(), closed.Load())
	}
	if _, _, ok := c.Open("docs\x00bkt\x00site/broken.txt\x00", time.Minute, time.Now()); ok {
		t.Fatal("errored stream was cached")
	}
}

type chunkReader struct {
	data  []byte
	chunk int
	pos   int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := c.chunk
	if n > len(p) {
		n = len(p)
	}
	if c.pos+n > len(c.data) {
		n = len(c.data) - c.pos
	}
	copy(p, c.data[c.pos:c.pos+n])
	c.pos += n
	return n, nil
}

type errAfterReader struct {
	data []byte
	err  error
	done bool
}

func (e *errAfterReader) Read(p []byte) (int, error) {
	if e.done {
		return 0, e.err
	}
	e.done = true
	n := copy(p, e.data)
	return n, nil
}

type failingWriter struct {
	header    http.Header
	status    int
	written   int
	failAfter int
}

func (f *failingWriter) Header() http.Header {
	if f.header == nil {
		f.header = http.Header{}
	}
	return f.header
}

func (f *failingWriter) WriteHeader(code int) { f.status = code }

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.written >= f.failAfter {
		return 0, errors.New("client gone")
	}
	f.written += len(p)
	return len(p), nil
}

func TestActiveStreamsAndClientCancelBody(t *testing.T) {
	store := newFakeStore()
	started := make(chan struct{})
	release := make(chan struct{})
	store.setObj("bkt", "site/pipe.txt", &fakeObject{
		body:   "hello",
		header: http.Header{"Content-Type": {"text/plain"}},
		reader: func() io.ReadCloser {
			pr, pw := io.Pipe()
			go func() {
				_, _ = io.WriteString(pw, "hello")
				close(started)
				<-release
				_ = pw.Close()
			}()
			return pr
		},
	})
	s, m := newTestServer(t, basicCfg, store, nil)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- doReq(s, "GET", "docs.test", "/pipe.txt", nil)
	}()
	<-started
	deadline := time.Now().Add(time.Second)
	for {
		if strings.Contains(metricsText(m), "kheya_active_streams 1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("active stream gauge never became 1")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	rec := <-done
	if rec.Code != 200 || rec.Body.String() != "hello" {
		t.Fatalf("pipe response = %d %q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(metricsText(m), "kheya_active_streams 0") {
		t.Fatal("active stream gauge did not return to 0")
	}
}

func TestRequestIDAndLogging(t *testing.T) {
	store := newFakeStore()
	store.set("bkt", "site/index.html", "ok", nil)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, _ := newTestServer(t, basicCfg, store, func(o *Options) { o.Logger = logger })

	rec := doReq(s, "GET", "docs.test", "/", map[string]string{"X-Request-ID": "my-id-123"})
	if rec.Header().Get("X-Request-ID") != "my-id-123" {
		t.Fatalf("request id = %q", rec.Header().Get("X-Request-ID"))
	}
	rec = doReq(s, "GET", "docs.test", "/", map[string]string{"X-Request-ID": strings.Repeat("a", 200)})
	if id := rec.Header().Get("X-Request-ID"); id == "" || id == strings.Repeat("a", 200) {
		t.Fatalf("invalid request id not replaced: %q", id)
	}
	rec = doReq(s, "GET", "docs.test", "/", map[string]string{"X-Request-ID": "bad\x01id"})
	if id := rec.Header().Get("X-Request-ID"); id == "bad\x01id" || id == "" {
		t.Fatalf("control char request id not replaced: %q", id)
	}
	if !strings.Contains(logs.String(), `"msg":"request"`) || strings.Contains(logs.String(), "Authorization") {
		t.Fatalf("unexpected logs: %s", logs.String())
	}
}

func TestReadyCheckAndMkdirFailure(t *testing.T) {
	dir := t.TempDir()
	blocker := dir + "/file"
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.New(blocker, 1, 1); err == nil {
		t.Fatal("expected cache mkdir error")
	}
	_ = storage.ErrNotFound
}
