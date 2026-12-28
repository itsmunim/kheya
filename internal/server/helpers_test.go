package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/itsmunim/kheya/internal/config"
)

func TestCleanRequestPathEdges(t *testing.T) {
	mk := func(path, raw string) *http.Request {
		return &http.Request{URL: &url.URL{Path: path, RawPath: raw}}
	}
	cases := []struct {
		name string
		req  *http.Request
		want string
		ok   bool
	}{
		{"empty", mk("", ""), "/", true},
		{"root", mk("/", ""), "/", true},
		{"dot segment", mk("/a/./b", ""), "", false},
		{"dotdot segment", mk("/a/../b", ""), "", false},
		{"encoded slash", mk("/a/b", "/a%2fb"), "", false},
		{"encoded backslash", mk("/a\\b", "/a%5cb"), "", false},
		{"encoded nul", mk("/a\x00", "/a%00"), "", false},
		{"encoded dot", mk("/../a", "/%2e%2e/a"), "", false},
		{"backslash", mk("/a\\b", ""), "", false},
		{"nul", mk("/a\x00b", ""), "", false},
		{"relative", mk("a/b", ""), "", false},
		{"trailing slash kept", mk("/sub/", ""), "/sub/", true},
		{"double slash", mk("/a//b", ""), "/a/b", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := cleanRequestPath(tc.req)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("got %q,%v want %q,%v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestAcceptedEncodings(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"", ""},
		{"identity", ""},
		{"gzip", "gzip"},
		{"br", "br"},
		{"gzip, br", "br,gzip"},
		{"gzip;q=0.9, br;q=0.5", "gzip,br"},
		{"br;q=0, gzip", "gzip"},
		{"br;q=2, gzip;q=bad", ""},
		{"br;q=0.5, br;q=0.8, gzip;q=0.8", "br,gzip"},
		{"*", "br,gzip"},
		{"*;q=0", ""},
		{"*;q=0.5, br;q=0.1", "gzip,br"},
		{", ;q=1, gzip;level=1", "gzip"},
		{"deflate, identity", ""},
	}
	for _, tc := range cases {
		got := acceptedEncodings(tc.header)
		joined := ""
		for i, v := range got {
			if i > 0 {
				joined += ","
			}
			joined += v
		}
		if joined != tc.want {
			t.Errorf("acceptedEncodings(%q) = %q, want %q", tc.header, joined, tc.want)
		}
	}
}

func TestCandidateHelpers(t *testing.T) {
	site := &config.Site{Index: "index.html", Prefix: "p"}
	if got := objectKey(site, "/"); got != "p" {
		t.Fatalf("objectKey root = %q", got)
	}
	noPrefix := &config.Site{}
	if got := objectKey(noPrefix, "/a.txt"); got != "a.txt" {
		t.Fatalf("objectKey no prefix = %q", got)
	}
	if got := objectKey(noPrefix, ""); got != "" {
		t.Fatalf("objectKey empty = %q", got)
	}
	if got := objectKey(site, "a.txt"); got != "p/a.txt" {
		t.Fatalf("objectKey = %q", got)
	}

	got := buildCandidates(site, "/", []string{"br"})
	if len(got) != 2 || got[0].path != "index.html.br" || got[0].encoding != "br" || got[1].path != "index.html" {
		t.Fatalf("root candidates = %+v", got)
	}
	got = buildCandidates(site, "/sub/", nil)
	if len(got) != 1 || got[0].path != "sub/index.html" {
		t.Fatalf("dir candidates = %+v", got)
	}
	got = buildCandidates(site, "/dir", nil)
	if len(got) != 2 || got[0].path != "dir" || got[1].path != "dir/index.html" {
		t.Fatalf("extensionless candidates = %+v", got)
	}
	got = buildCandidates(site, "/a.js", []string{"br", "gzip"})
	if len(got) != 3 || got[0].path != "a.js.br" || got[1].path != "a.js.gz" || got[2].path != "a.js" {
		t.Fatalf("asset candidates = %+v", got)
	}
	if got := buildCandidatesForFile("/404.html", []string{"gzip"}); len(got) != 2 || got[0].path != "404.html.gz" {
		t.Fatalf("file candidates = %+v", got)
	}
}

func TestHeaderAndMiscHelpers(t *testing.T) {
	if !spaFallbackAllowed(&config.Site{SPAFallbackAssets: true}, "/app.js") {
		t.Fatal("SPAFallbackAssets should allow assets")
	}
	if spaFallbackAllowed(&config.Site{}, "/app.js") || !spaFallbackAllowed(&config.Site{}, "/route") {
		t.Fatal("spaFallbackAllowed default behavior wrong")
	}
	if got := contentTypeFor("file.unknownext"); got != "application/octet-stream" {
		t.Fatalf("contentTypeFor unknown = %q", got)
	}
	if got := contentTypeFor("file.txt"); len(got) == 0 {
		t.Fatalf("contentTypeFor txt = %q", got)
	}

	h := make(http.Header)
	copyHeader(h, http.Header{"A": nil, "B": {"1", "2"}})
	if h.Get("A") != "" || len(h.Values("B")) != 2 {
		t.Fatalf("copyHeader = %+v", h)
	}
	setVaryAcceptEncoding(h)
	setVaryAcceptEncoding(h)
	if h.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("vary = %q", h.Get("Vary"))
	}
	h.Set("Vary", "Origin")
	setVaryAcceptEncoding(h)
	if h.Get("Vary") != "Origin, Accept-Encoding" {
		t.Fatalf("vary append = %q", h.Get("Vary"))
	}

	if ifRangeMatches("", h) || ifRangeMatches("not-a-date", h) {
		t.Fatal("invalid if-range should not match")
	}
	if ifRangeMatches("Wed, 21 Oct 2020 07:28:00 GMT", http.Header{"Last-Modified": {"bad"}}) {
		t.Fatal("bad Last-Modified should not match")
	}
	if !ifRangeMatches("Wed, 21 Oct 2020 07:28:00 GMT", http.Header{"Last-Modified": {"Wed, 21 Oct 2020 07:28:00 GMT"}}) {
		t.Fatal("date if-range should match")
	}

	site := &config.Site{Headers: map[string]map[string]string{
		"/assets/*":      {"X-One": "1"},
		"/assets/app.js": {"X-Two": "2"},
	}}
	h = make(http.Header)
	applySiteHeaders(h, site, "/assets/app.js")
	if h.Get("X-One") != "1" || h.Get("X-Two") != "2" {
		t.Fatalf("applySiteHeaders = %+v", h)
	}
	h = make(http.Header)
	applySiteHeaders(h, site, "/assets")
	if h.Get("X-One") != "1" || h.Get("X-Two") != "" {
		t.Fatalf("applySiteHeaders root = %+v", h)
	}
	h = make(http.Header)
	applySiteHeaders(h, &config.Site{}, "/x")
	if len(h) != 0 {
		t.Fatal("empty site headers modified header")
	}
	if !matchHeaderPattern("/exact", "/exact") || matchHeaderPattern("/exact", "/other") {
		t.Fatal("exact pattern matching wrong")
	}
}

func TestRequestIDHelpersAndRecorder(t *testing.T) {
	if validRequestID("") || validRequestID("a\x00b") {
		t.Fatal("invalid request id accepted")
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Request-ID", "  abc  ")
	if got := requestID(req); got != "abc" {
		t.Fatalf("requestID = %q", got)
	}
	req.Header.Set("X-Request-ID", "a\x7fb")
	if got := requestID(req); got == "" || got == "a\x7fb" {
		t.Fatalf("requestID invalid = %q", got)
	}

	rr := httptest.NewRecorder()
	rec := &recorder{ResponseWriter: rr}
	if rec.Unwrap() != rr {
		t.Fatal("Unwrap wrong")
	}
	rec.WriteHeader(201)
	rec.WriteHeader(500)
	_, _ = rec.Write([]byte("x"))
	if rr.Code != 201 || rec.status != 201 || rec.bytes != 1 {
		t.Fatalf("recorder state = %+v rr=%+v", rec, rr)
	}
	rec2 := &recorder{ResponseWriter: httptest.NewRecorder()}
	_, _ = rec2.Write([]byte("x"))
	if rec2.status != 200 {
		t.Fatalf("default status = %d", rec2.status)
	}
}
