package server

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/itsmunim/kheya/internal/config"
)

func validReleaseManifestJSON(location string) string {
	return fmt.Sprintf(`{"version":1,"location":%q}`, location)
}

func expireReleaseState(t *testing.T, s *Server, host string) {
	t.Helper()
	site := s.Snapshot().Lookup(host)
	if site == nil {
		t.Fatalf("site for %s not found", host)
	}
	state := s.releaseState(site)
	state.mu.Lock()
	state.expires = time.Time{}
	state.mu.Unlock()
}

func TestReleaseManifestRouting(t *testing.T) {
	store := newFakeStore()
	store.set("bkt", "site/index.html", "legacy-home", nil)
	store.set("bkt", "site/root-only.txt", "legacy-only", nil)
	store.set("bkt", "site/.kheya/_manifest.json", validReleaseManifestJSON("rollouts/r2"), nil)
	store.set("bkt", "site/rollouts/r2/index.html", "r2-home", nil)
	store.set("bkt", "site/rollouts/r2/index.html.br", "r2-home-br", nil)
	store.set("bkt", "site/rollouts/r2/app.html", "r2-spa", nil)
	store.set("bkt", "site/rollouts/r2/404.html", "r2-404", nil)
	store.set("bkt", "site/rollouts/r2/assets/app.js", "r2-js", nil)
	store.set("bkt", "site/rollouts/r2/data.txt", "0123456789", nil)
	store.set("bkt", "site/rollouts/r1/index.html", "r1-home", nil)
	s, _ := newTestServer(t, basicCfg, store, nil)

	cases := []struct {
		name   string
		method string
		target string
		hdrs   map[string]string
		status int
		body   string
		enc    string
	}{
		{"root uses pointer", "GET", "/", nil, 200, "r2-home", ""},
		{"asset uses pointer", "GET", "/assets/app.js", nil, 200, "r2-js", ""},
		{"spa fallback uses pointer", "GET", "/dashboard", nil, 200, "r2-spa", ""},
		{"custom 404 uses pointer", "GET", "/assets/missing.js", nil, 404, "r2-404", ""},
		{"range uses pointer", "GET", "/data.txt", map[string]string{"Range": "bytes=2-4"}, 206, "234", ""},
		{"precompressed uses pointer", "GET", "/", map[string]string{"Accept-Encoding": "br"}, 200, "r2-home-br", "br"},
		{"head uses pointer", "HEAD", "/", nil, 200, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doReq(s, tc.method, "docs.test", tc.target, tc.hdrs)
			if rec.Code != tc.status || rec.Body.String() != tc.body || rec.Header().Get("Content-Encoding") != tc.enc {
				t.Fatalf("got %d %q enc=%q, want %d %q enc=%q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Encoding"), tc.status, tc.body, tc.enc)
			}
		})
	}

	// Files from the legacy root are no longer reachable while a pointer exists.
	rec := doReq(s, "GET", "docs.test", "/root-only.txt", nil)
	if rec.Code != 404 || rec.Body.String() != "r2-404" {
		t.Fatalf("legacy root file leaked through pointer: %d %q", rec.Code, rec.Body.String())
	}
}

func TestReleaseManifestLegacyFallbackAndReservedPaths(t *testing.T) {
	store := newFakeStore()
	store.set("bkt", "site/index.html", "legacy-home", nil)
	store.set("bkt", "site/.kheya/_manifest.json", validReleaseManifestJSON("rollouts/r1"), nil)
	s, _ := newTestServer(t, basicCfg, store, nil)

	for _, target := range []string{"/.kheya", "/.kheya/", "/.kheya/_manifest.json", "/.kheya/other"} {
		before := store.callCount()
		rec := doReq(s, "GET", "docs.test", target, nil)
		if rec.Code != 404 || rec.Body.String() != "not found\n" {
			t.Fatalf("reserved path %s = %d %q", target, rec.Code, rec.Body.String())
		}
		if store.callCount() != before {
			t.Fatalf("reserved path %s reached storage", target)
		}
	}

	legacyStore := newFakeStore()
	legacyStore.set("bkt", "site/index.html", "legacy-home", nil)
	legacy, _ := newTestServer(t, basicCfg, legacyStore, nil)
	for i := 0; i < 2; i++ {
		rec := doReq(legacy, "GET", "docs.test", "/", nil)
		if rec.Code != 200 || rec.Body.String() != "legacy-home" {
			t.Fatalf("legacy request %d = %d %q", i, rec.Code, rec.Body.String())
		}
	}
	if legacyStore.manifestCallCount() != 1 {
		t.Fatalf("manifest lookups not cached: calls=%d", legacyStore.manifestCallCount())
	}
}

func TestReleaseManifestInvalidAndUpstreamErrors(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
		getErr   error
	}{
		{name: "invalid json", manifest: `not-json`},
		{name: "unsupported version", manifest: `{"version":2,"location":"rollouts/r1"}`},
		{name: "missing version", manifest: `{"location":"rollouts/r1"}`},
		{name: "empty location", manifest: validReleaseManifestJSON("")},
		{name: "absolute location", manifest: validReleaseManifestJSON("/rollouts/r1")},
		{name: "traversal location", manifest: validReleaseManifestJSON("../outside")},
		{name: "nested traversal", manifest: validReleaseManifestJSON("rollouts/../outside")},
		{name: "invalid previous location", manifest: `{"version":1,"location":"rollouts/r1","previousLocations":["../bad"]}`},
		{name: "storage error", getErr: errors.New("boom secret")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.set("bkt", "site/index.html", "legacy-home", nil)
			if tc.getErr != nil {
				store.setObj("bkt", "site/.kheya/_manifest.json", &fakeObject{getErr: tc.getErr})
			} else {
				store.set("bkt", "site/.kheya/_manifest.json", tc.manifest, nil)
			}
			s, _ := newTestServer(t, basicCfg, store, nil)
			rec := doReq(s, "GET", "docs.test", "/", nil)
			if rec.Code != 502 || rec.Body.String() != "bad gateway\n" {
				t.Fatalf("got %d %q, want 502 bad gateway", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "legacy") {
				t.Fatalf("error leaked content: %q", rec.Body.String())
			}
		})
	}
}

func TestReleaseManifestCacheRefreshAndLastKnownGood(t *testing.T) {
	store := newFakeStore()
	manifestObj := store.set("bkt", "site/.kheya/_manifest.json", validReleaseManifestJSON("rollouts/r1"), nil)
	store.set("bkt", "site/rollouts/r1/index.html", "r1", nil)
	store.set("bkt", "site/rollouts/r2/index.html", "r2", nil)
	store.set("bkt", "site/rollouts/r3/index.html", "r3", nil)
	s, _ := newTestServer(t, basicCfg, store, nil)
	s.releaseTTL = time.Hour

	for i := 0; i < 2; i++ {
		if rec := doReq(s, "GET", "docs.test", "/", nil); rec.Code != 200 || rec.Body.String() != "r1" {
			t.Fatalf("cached request %d = %d %q", i, rec.Code, rec.Body.String())
		}
	}
	if store.manifestCallCount() != 1 {
		t.Fatalf("manifest was not cached: calls=%d", store.manifestCallCount())
	}

	// A cached pointer still wins over the new manifest until its TTL expires.
	store.set("bkt", "site/.kheya/_manifest.json", validReleaseManifestJSON("rollouts/r2"), nil)
	if rec := doReq(s, "GET", "docs.test", "/", nil); rec.Code != 200 || rec.Body.String() != "r1" {
		t.Fatalf("unexpected refresh before expiry: %d %q", rec.Code, rec.Body.String())
	}
	expireReleaseState(t, s, "docs.test")
	if rec := doReq(s, "GET", "docs.test", "/", nil); rec.Code != 200 || rec.Body.String() != "r2" {
		t.Fatalf("refresh after expiry = %d %q", rec.Code, rec.Body.String())
	}

	// Refresh storage failures keep the last known pointer.
	store.set("bkt", "site/.kheya/_manifest.json", validReleaseManifestJSON("rollouts/r3"), nil)
	expireReleaseState(t, s, "docs.test")
	if rec := doReq(s, "GET", "docs.test", "/", nil); rec.Code != 200 || rec.Body.String() != "r3" {
		t.Fatalf("refresh to r3 = %d %q", rec.Code, rec.Body.String())
	}
	manifestObj.getErr = errors.New("upstream down")
	expireReleaseState(t, s, "docs.test")
	if rec := doReq(s, "GET", "docs.test", "/", nil); rec.Code != 200 || rec.Body.String() != "r3" {
		t.Fatalf("stale fallback = %d %q", rec.Code, rec.Body.String())
	}
	// A malformed refresh also keeps the last known pointer.
	manifestObj.getErr = nil
	store.set("bkt", "site/.kheya/_manifest.json", `{"version":1,"location":"../bad"}`, nil)
	expireReleaseState(t, s, "docs.test")
	if rec := doReq(s, "GET", "docs.test", "/", nil); rec.Code != 200 || rec.Body.String() != "r3" {
		t.Fatalf("invalid refresh fallback = %d %q", rec.Code, rec.Body.String())
	}
}

func TestReleaseManifestConcurrentRefreshSingleflight(t *testing.T) {
	store := newFakeStore()
	manifestObj := store.set("bkt", "site/.kheya/_manifest.json", validReleaseManifestJSON("rollouts/r1"), nil)
	manifestObj.delay = 100 * time.Millisecond
	store.set("bkt", "site/rollouts/r1/index.html", "r1", nil)
	s, _ := newTestServer(t, basicCfg, store, nil)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := doReq(s, "GET", "docs.test", "/", nil)
			if rec.Code != 200 || rec.Body.String() != "r1" {
				t.Errorf("concurrent request = %d %q", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	if store.manifestCallCount() != 1 {
		t.Fatalf("concurrent refresh did not singleflight: calls=%d", store.manifestCallCount())
	}
}

func TestReleaseLocationValidationAndKeys(t *testing.T) {
	valid := []string{"rollouts/r1", "a", "a/b/c", "a.b-c_d"}
	for _, location := range valid {
		if err := validateReleaseLocation(location); err != nil {
			t.Errorf("validateReleaseLocation(%q) = %v", location, err)
		}
	}
	invalid := []string{
		"", "/rollouts/r1", "rollouts/r1/", ".", "..", "a//b", "a/./b", "a/../b",
		"a\\b", "a\x00b", "a\x7fb", "a?b", "a#b", strings.Repeat("a", maxReleaseLocationLength+1),
	}
	for _, location := range invalid {
		if err := validateReleaseLocation(location); err == nil {
			t.Errorf("validateReleaseLocation(%q) succeeded, want error", location)
		}
	}
	if got := objectKeyForRelease(&config.Site{Prefix: "p"}, "rollouts/r1", "/assets/app.js"); got != "p/rollouts/r1/assets/app.js" {
		t.Fatalf("objectKeyForRelease = %q", got)
	}
	if got := objectKeyForRelease(&config.Site{Prefix: "p"}, "", "/index.html"); got != "p/index.html" {
		t.Fatalf("objectKeyForRelease no root = %q", got)
	}
	if got := objectKeyForRelease(&config.Site{}, "rollouts/r1", "index.html"); got != "rollouts/r1/index.html" {
		t.Fatalf("objectKeyForRelease no prefix = %q", got)
	}
}

func TestReservedSitePath(t *testing.T) {
	for _, p := range []string{"/.kheya", "/.kheya/", "/.kheya/_manifest.json", "/.kheya/nested"} {
		if !isReservedSitePath(p) {
			t.Errorf("isReservedSitePath(%q) = false", p)
		}
	}
	for _, p := range []string{"/", "/.kheya-other", "/assets/.kheya", "/a/.kheya"} {
		if isReservedSitePath(p) {
			t.Errorf("isReservedSitePath(%q) = true", p)
		}
	}
}
