package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/itsmunim/kheya/internal/cache"
	"github.com/itsmunim/kheya/internal/config"
	"github.com/itsmunim/kheya/internal/metrics"
)

func benchServer(b *testing.B, cfgJSON string, store *fakeStore, c *cache.Cache) *Server {
	b.Helper()
	snap, err := config.Parse([]byte(cfgJSON))
	if err != nil {
		b.Fatal(err)
	}
	srv, err := New(Options{
		Snapshot: snap,
		Store:    store,
		Cache:    c,
		Metrics:  metrics.New("bench", "bench"),
	})
	if err != nil {
		b.Fatal(err)
	}
	return srv
}

func benchRequest(srv *Server, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Host = "docs.test"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func BenchmarkObjectSizes(b *testing.B) {
	cfg := `{"storage":{"endpoint":"http://x"},"sites":[{"id":"docs","hosts":["docs.test"],"bucket":"bkt","prefix":"site"}]}`
	for _, size := range []int{1 << 10, 100 << 10, 1 << 20, 10 << 20} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			store := newFakeStore()
			store.set("bkt", "site/blob.bin", strings.Repeat("x", size), http.Header{"Content-Type": {"application/octet-stream"}})
			srv := benchServer(b, cfg, store, nil)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rec := benchRequest(srv, "GET", "/blob.bin", nil)
				if rec.Code != 200 || rec.Body.Len() != size {
					b.Fatalf("code=%d len=%d", rec.Code, rec.Body.Len())
				}
			}
		})
	}
}

func BenchmarkCacheHitSmall(b *testing.B) {
	dir := b.TempDir()
	cfg := `{"storage":{"endpoint":"http://x"},"cache":{"dir":"` + dir + `","ttl":"1m"},"sites":[{"id":"docs","hosts":["docs.test"],"bucket":"bkt","prefix":"site"}]}`
	store := newFakeStore()
	store.set("bkt", "site/index.html", strings.Repeat("x", 1<<10), http.Header{"Content-Type": {"text/html"}})
	c, err := cache.New(dir, 1<<20, 1<<20)
	if err != nil {
		b.Fatal(err)
	}
	srv := benchServer(b, cfg, store, c)
	if rec := benchRequest(srv, "GET", "/", nil); rec.Code != 200 {
		b.Fatal(rec.Code)
	}
	b.SetBytes(1 << 10)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := benchRequest(srv, "GET", "/", nil)
		if rec.Code != 200 || rec.Body.Len() != 1<<10 {
			b.Fatalf("code=%d len=%d", rec.Code, rec.Body.Len())
		}
	}
}

func BenchmarkRangeRequest(b *testing.B) {
	cfg := `{"storage":{"endpoint":"http://x"},"sites":[{"id":"docs","hosts":["docs.test"],"bucket":"bkt","prefix":"site"}]}`
	store := newFakeStore()
	store.set("bkt", "site/blob.bin", strings.Repeat("x", 1<<20), http.Header{"Content-Type": {"application/octet-stream"}})
	srv := benchServer(b, cfg, store, nil)
	h := map[string]string{"Range": "bytes=0-1023"}
	b.SetBytes(1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := benchRequest(srv, "GET", "/blob.bin", h)
		if rec.Code != 206 || rec.Body.Len() != 1024 {
			b.Fatalf("code=%d len=%d", rec.Code, rec.Body.Len())
		}
	}
}

func BenchmarkCacheMissSmall(b *testing.B) {
	dir := b.TempDir()
	cfg := `{"storage":{"endpoint":"http://x"},"cache":{"dir":"` + dir + `","ttl":"1m","maxObjectBytes":1},"sites":[{"id":"docs","hosts":["docs.test"],"bucket":"bkt","prefix":"site"}]}`
	store := newFakeStore()
	store.set("bkt", "site/index.html", strings.Repeat("x", 1<<10), http.Header{"Content-Type": {"text/html"}})
	c, err := cache.New(dir, 1<<20, 1<<20)
	if err != nil {
		b.Fatal(err)
	}
	srv := benchServer(b, cfg, store, c)
	b.SetBytes(1 << 10)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := benchRequest(srv, "GET", "/", nil)
		if rec.Code != 200 || rec.Body.Len() != 1<<10 {
			b.Fatalf("code=%d len=%d", rec.Code, rec.Body.Len())
		}
	}
}

func BenchmarkConcurrentStreams(b *testing.B) {
	cfg := `{"storage":{"endpoint":"http://x"},"sites":[{"id":"docs","hosts":["docs.test"],"bucket":"bkt","prefix":"site"}]}`
	store := newFakeStore()
	store.set("bkt", "site/blob.bin", strings.Repeat("x", 100<<10), http.Header{"Content-Type": {"application/octet-stream"}})
	srv := benchServer(b, cfg, store, nil)
	b.SetBytes(100 << 10)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rec := benchRequest(srv, "GET", "/blob.bin", nil)
			if rec.Code != 200 {
				b.Fatalf("code=%d", rec.Code)
			}
		}
	})
}
