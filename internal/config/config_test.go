package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDurationJSON(t *testing.T) {
	b, err := json.Marshal(Duration(1500 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `"1.5s"` {
		t.Fatalf("got %s", b)
	}
	var d Duration
	if err := json.Unmarshal([]byte(`"2m"`), &d); err != nil {
		t.Fatal(err)
	}
	if d.Duration() != 2*time.Minute {
		t.Fatalf("got %v", d)
	}
	if err := json.Unmarshal([]byte("null"), &d); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`123`), &d); err == nil {
		t.Fatal("expected error for numeric duration")
	}
	if err := json.Unmarshal([]byte(`"bad"`), &d); err == nil {
		t.Fatal("expected error for invalid duration")
	}
}

func minimalJSON(extra string) string {
	return `{"storage":{"endpoint":"https://example.invalid"},"sites":[{
		"id":"docs","hosts":["docs.example.com"],"bucket":"b"` + extra + `}]}`
}

func TestParseDefaultsAndLookup(t *testing.T) {
	snap, err := Parse([]byte(minimalJSON(`, "prefix": "/proj/docs/", "index": "/home.html",
		"spaFallback": "/index.html", "notFoundObject": "/404.html",
		"auth": {"type":"forward"}`)))
	if err != nil {
		t.Fatal(err)
	}
	cfg := snap.Config
	if cfg.Listen != ":8080" || cfg.Storage.Region != "auto" || !cfg.Storage.UsePathStyle() {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if cfg.ShutdownTimeout.Duration() != 10*time.Second || cfg.ReadHeaderTimeout.Duration() != 5*time.Second || cfg.IdleTimeout.Duration() != time.Minute {
		t.Fatalf("timeouts not defaulted: %+v", cfg)
	}
	site := snap.Config.Sites[0]
	if site.Prefix != "proj/docs" || site.Index != "home.html" || site.SPAFallback != "index.html" || site.NotFoundObject != "404.html" {
		t.Fatalf("site not normalized: %+v", site)
	}
	if site.Auth == nil || site.Auth.Header != "X-Forwarded-User" {
		t.Fatalf("auth not normalized: %+v", site.Auth)
	}

	site2 := &Site{ID: "two", Hosts: []string{"*.example.com", "*.deep.example.com", "exact.example.com"}, Bucket: "b2"}
	cfg.Sites = append(cfg.Sites, *site2)
	cfg.Sites[1].Auth = &Auth{Type: "none"}
	snap, err = Compile(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		host string
		want *Site
	}{
		{"DOCS.EXAMPLE.COM:8080", snap.exact["docs.example.com"]},
		{"docs.example.com.", snap.exact["docs.example.com"]},
		{"other.example.com", snap.wildcard["example.com"]},
		{"a.b.deep.example.com", snap.wildcard["deep.example.com"]},
		{"exact.example.com", snap.exact["exact.example.com"]},
		{"unknown.test", nil},
		{"", nil},
		{"[::1]:80", nil},
	}
	for _, tc := range tests {
		if got := snap.Lookup(tc.host); got != tc.want {
			t.Errorf("Lookup(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name string
		data string
	}{
		{"invalid json", `{`},
		{"unknown field", `{"unknown":1,"sites":[]}`},
		{"trailing data", minimalJSON("") + `{}`},
		{"no sites", `{"storage":{},"sites":[]}`},
		{"negative max concurrent", `{"maxConcurrentUpstreams":-1,"sites":[{"id":"a","hosts":["a"],"bucket":"b"}]}`},
		{"negative cache", `{"cache":{"ttl":"-1s"},"sites":[{"id":"a","hosts":["a"],"bucket":"b"}]}`},
		{"env mismatch", `{"storage":{"accessKeyEnv":"K"},"sites":[{"id":"a","hosts":["a"],"bucket":"b"}]}`},
		{"missing id", `{"sites":[{"hosts":["a"],"bucket":"b"}]}`},
		{"missing hosts", `{"sites":[{"id":"a","bucket":"b"}]}`},
		{"bad host", `{"sites":[{"id":"a","hosts":["http://a"],"bucket":"b"}]}`},
		{"bad wildcard", `{"sites":[{"id":"a","hosts":["*"],"bucket":"b"}]}`},
		{"bad wildcard inner", `{"sites":[{"id":"a","hosts":["a.*.com"],"bucket":"b"}]}`},
		{"missing bucket", `{"sites":[{"id":"a","hosts":["a"]}]}`},
		{"bad prefix", `{"sites":[{"id":"a","hosts":["a"],"bucket":"b","prefix":"../x"}]}`},
		{"bad index", `{"sites":[{"id":"a","hosts":["a"],"bucket":"b","index":"a/../b"}]}`},
		{"bad spa", `{"sites":[{"id":"a","hosts":["a"],"bucket":"b","spaFallback":".."}]}`},
		{"bad 404", `{"sites":[{"id":"a","hosts":["a"],"bucket":"b","notFoundObject":"a\\b"}]}`},
		{"bad header pattern", `{"sites":[{"id":"a","hosts":["a"],"bucket":"b","headers":{"x":{}}}]}`},
		{"empty header name", `{"sites":[{"id":"a","hosts":["a"],"bucket":"b","headers":{"/":{"":"v"}}}]}`},
		{"bad redirect", `{"sites":[{"id":"a","hosts":["a"],"bucket":"b","redirects":{"old":"/new"}}]}`},
		{"empty redirect target", `{"sites":[{"id":"a","hosts":["a"],"bucket":"b","redirects":{"/old":""}}]}`},
		{"bad auth", `{"sites":[{"id":"a","hosts":["a"],"bucket":"b","auth":{"type":"basic"}}]}`},
		{"negative site cache", `{"sites":[{"id":"a","hosts":["a"],"bucket":"b","cacheTtl":"-1s"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.data)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestCompileAmbiguity(t *testing.T) {
	if _, err := Compile(nil); err == nil {
		t.Fatal("expected nil error")
	}
	base := func(sites ...Site) *Config {
		return &Config{Storage: StorageConfig{Endpoint: "x"}, Sites: sites}
	}
	if _, err := Compile(base(
		Site{ID: "a", Hosts: []string{"x.com"}, Bucket: "b"},
		Site{ID: "a", Hosts: []string{"y.com"}, Bucket: "b"},
	)); err == nil {
		t.Fatal("expected duplicate id error")
	}
	if _, err := Compile(base(
		Site{ID: "a", Hosts: []string{"x.com"}, Bucket: "b"},
		Site{ID: "b", Hosts: []string{"X.COM"}, Bucket: "b"},
	)); err == nil {
		t.Fatal("expected duplicate host error")
	}
	if _, err := Compile(base(
		Site{ID: "a", Hosts: []string{"*.x.com"}, Bucket: "b"},
		Site{ID: "b", Hosts: []string{"*.X.com"}, Bucket: "b"},
	)); err == nil {
		t.Fatal("expected duplicate wildcard error")
	}
	if _, err := Compile(base(
		Site{ID: "a", Hosts: []string{"x.com", "x.com"}, Bucket: "b"},
	)); err != nil {
		t.Fatalf("same site duplicate host should be fine: %v", err)
	}
}

func TestCacheDefaults(t *testing.T) {
	snap, err := Parse([]byte(`{"cache":{"dir":"/tmp/c"},"sites":[{"id":"a","hosts":["a"],"bucket":"b"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	c := snap.Config.Cache
	if c.TTL.Duration() != time.Minute || c.MaxBytes != 64<<20 || c.MaxObjectBytes != 1<<20 {
		t.Fatalf("unexpected cache defaults: %+v", c)
	}
	snap, err = Parse([]byte(`{"storage":{"accessKeyEnv":"K","secretKeyEnv":"S","pathStyle":false},"sites":[{"id":"a","hosts":["a"],"bucket":"b","auth":{"type":""}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Config.Storage.UsePathStyle() {
		t.Fatal("expected virtual hosted style")
	}
	if snap.Config.Sites[0].Auth.Type != "none" {
		t.Fatalf("auth type not defaulted: %+v", snap.Config.Sites[0].Auth)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(minimalJSON("")), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := Load(context.Background(), path, nil)
	if err != nil || snap.Lookup("docs.example.com") == nil {
		t.Fatalf("Load(file) = %v, %v", snap, err)
	}
	if _, err := Load(context.Background(), filepath.Join(dir, "missing"), nil); err == nil {
		t.Fatal("expected missing file error")
	}

	body := minimalJSON("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = io.WriteString(w, body)
		case "/bad":
			http.Error(w, "nope", http.StatusForbidden)
		case "/fail":
			hj, ok := w.(http.Hijacker)
			if ok {
				conn, _, _ := hj.Hijack()
				conn.Close()
			}
		default:
			_, _ = io.WriteString(w, "{")
		}
	}))
	defer srv.Close()

	for _, path := range []string{"/ok", "/bad", "/fail", "/parse"} {
		snap, err := Load(context.Background(), srv.URL+path, srv.Client())
		if path == "/ok" {
			if err != nil || snap == nil {
				t.Fatalf("Load(http ok) = %v, %v", snap, err)
			}
		} else if err == nil {
			t.Fatalf("Load(http %s) expected error", path)
		}
	}
	if _, err := Load(context.Background(), "http://bad host\x7f", nil); err == nil {
		t.Fatal("expected request creation error")
	}
	if _, err := Load(context.Background(), srv.URL+"/ok", nil); err != nil {
		t.Fatalf("Load with nil client failed: %v", err)
	}

	var r io.Reader = strings.NewReader(minimalJSON(""))
	data, err := readLimited(r)
	if err != nil || len(data) == 0 {
		t.Fatalf("readLimited = %v", err)
	}
	if _, err := readLimited(errReader{}); err == nil {
		t.Fatal("expected read error")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestLargeConfigLookup(t *testing.T) {
	const n = 100000
	sites := make([]Site, n)
	for i := range sites {
		sites[i] = Site{
			ID:     fmt.Sprintf("site-%d", i),
			Hosts:  []string{fmt.Sprintf("site-%d.example.com", i)},
			Bucket: "shared",
			Prefix: fmt.Sprintf("sites/%d", i),
		}
	}
	start := time.Now()
	snap, err := Compile(&Config{Storage: StorageConfig{Endpoint: "https://example.invalid"}, Sites: sites})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("compiled %d sites in %s", n, time.Since(start))
	for _, i := range []int{0, n / 2, n - 1} {
		host := fmt.Sprintf("site-%d.example.com:443", i)
		site := snap.Lookup(host)
		if site == nil || site.ID != fmt.Sprintf("site-%d", i) {
			t.Fatalf("lookup %q = %+v", host, site)
		}
	}
	if snap.Lookup("missing.example.com") != nil {
		t.Fatal("unknown host matched")
	}
}

func siteJSON(id, host string) string {
	return fmt.Sprintf(`{"id":%q,"hosts":[%q],"bucket":"b"}`, id, host)
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadDirectory(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "config.json"), `{
		"listen": ":9090",
		"storage": {"endpoint": "https://example.invalid"},
		"sites": [{"id": "inline", "hosts": ["inline.example.com"], "bucket": "b"}]
	}`)
	mustWriteFile(t, filepath.Join(dir, "docs.json"), siteJSON("docs", "docs.example.com"))
	mustWriteFile(t, filepath.Join(dir, "blog.json"), siteJSON("blog", "blog.example.com"))
	mustWriteFile(t, filepath.Join(dir, "sites", "extra.json"), siteJSON("extra", "extra.example.com"))

	// Non-JSON, hidden, and unrelated nested files must be ignored.
	mustWriteFile(t, filepath.Join(dir, "notes.md"), "not config")
	mustWriteFile(t, filepath.Join(dir, ".hidden.json"), "{")
	mustWriteFile(t, filepath.Join(dir, "other", "bad.json"), "{")

	snap, err := Load(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Config.Listen != ":9090" || snap.Config.Storage.Endpoint != "https://example.invalid" {
		t.Fatalf("base config not applied: %+v", snap.Config)
	}
	if len(snap.Config.Sites) != 4 {
		t.Fatalf("got %d sites: %+v", len(snap.Config.Sites), snap.Config.Sites)
	}
	for id, host := range map[string]string{
		"inline": "inline.example.com",
		"docs":   "docs.example.com",
		"blog":   "blog.example.com",
		"extra":  "extra.example.com",
	} {
		site := snap.Lookup(host)
		if site == nil || site.ID != id {
			t.Fatalf("Lookup(%q) = %+v, want %q", host, site, id)
		}
	}
	if snap.Lookup("missing.example.com") != nil {
		t.Fatal("unexpected lookup match")
	}

	// Reload-style re-scan picks up edits, additions, and removals.
	mustWriteFile(t, filepath.Join(dir, "blog.json"), siteJSON("blog", "new-blog.example.com"))
	mustWriteFile(t, filepath.Join(dir, "late.json"), siteJSON("late", "late.example.com"))
	if err := os.Remove(filepath.Join(dir, "docs.json")); err != nil {
		t.Fatal(err)
	}
	snap, err = Load(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Lookup("blog.example.com") != nil || snap.Lookup("docs.example.com") != nil {
		t.Fatal("removed/edited host still resolved")
	}
	for id, host := range map[string]string{
		"inline": "inline.example.com",
		"blog":   "new-blog.example.com",
		"extra":  "extra.example.com",
		"late":   "late.example.com",
	} {
		site := snap.Lookup(host)
		if site == nil || site.ID != id {
			t.Fatalf("Lookup(%q) = %+v, want %q", host, site, id)
		}
	}
}

func TestLoadDirectoryWithoutBaseConfig(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "docs.json"), siteJSON("docs", "docs.example.com"))
	snap, err := Load(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Config.Listen != ":8080" || snap.Lookup("docs.example.com") == nil {
		t.Fatalf("unexpected snapshot: %+v", snap.Config)
	}
}

func TestLoadDirectorySymlinkedFiles(t *testing.T) {
	dir := t.TempDir()
	secretDir := filepath.Join(dir, ".data")
	mustWriteFile(t, filepath.Join(secretDir, "config.json"), `{"listen":":9191","storage":{"endpoint":"https://example.invalid"}}`)
	mustWriteFile(t, filepath.Join(secretDir, "docs.json"), siteJSON("docs", "docs.example.com"))
	if err := os.Symlink(filepath.Join(".data", "config.json"), filepath.Join(dir, "config.json")); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}
	if err := os.Symlink(filepath.Join(".data", "docs.json"), filepath.Join(dir, "docs.json")); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}
	snap, err := Load(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Config.Listen != ":9191" || snap.Lookup("docs.example.com") == nil {
		t.Fatalf("unexpected snapshot: %+v", snap.Config)
	}
}

func TestLoadDirectoryErrors(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  string
	}{
		{
			name: "base invalid json",
			setup: func(t *testing.T, dir string) {
				mustWriteFile(t, filepath.Join(dir, "config.json"), "{")
				mustWriteFile(t, filepath.Join(dir, "docs.json"), siteJSON("docs", "docs.example.com"))
			},
			want: "config.json",
		},
		{
			name: "base unknown field",
			setup: func(t *testing.T, dir string) {
				mustWriteFile(t, filepath.Join(dir, "config.json"), `{"unknown":1}`)
				mustWriteFile(t, filepath.Join(dir, "docs.json"), siteJSON("docs", "docs.example.com"))
			},
			want: "config.json",
		},
		{
			name: "base is directory",
			setup: func(t *testing.T, dir string) {
				if err := os.Mkdir(filepath.Join(dir, "config.json"), 0o755); err != nil {
					t.Fatal(err)
				}
				mustWriteFile(t, filepath.Join(dir, "docs.json"), siteJSON("docs", "docs.example.com"))
			},
			want: "config.json",
		},
		{
			name: "site invalid json",
			setup: func(t *testing.T, dir string) {
				mustWriteFile(t, filepath.Join(dir, "bad.json"), "{")
			},
			want: "bad.json",
		},
		{
			name: "site unknown field",
			setup: func(t *testing.T, dir string) {
				mustWriteFile(t, filepath.Join(dir, "bad.json"), `{"id":"a","hosts":["a.example.com"],"bucket":"b","unknown":1}`)
			},
			want: "bad.json",
		},
		{
			name: "site trailing data",
			setup: func(t *testing.T, dir string) {
				mustWriteFile(t, filepath.Join(dir, "bad.json"), siteJSON("a", "a.example.com")+"{}")
			},
			want: "bad.json",
		},
		{
			name: "duplicate id",
			setup: func(t *testing.T, dir string) {
				mustWriteFile(t, filepath.Join(dir, "a.json"), siteJSON("same", "a.example.com"))
				mustWriteFile(t, filepath.Join(dir, "b.json"), siteJSON("same", "b.example.com"))
			},
			want: "duplicate site id",
		},
		{
			name: "ambiguous host",
			setup: func(t *testing.T, dir string) {
				mustWriteFile(t, filepath.Join(dir, "a.json"), siteJSON("a", "same.example.com"))
				mustWriteFile(t, filepath.Join(dir, "sites", "b.json"), siteJSON("b", "SAME.EXAMPLE.COM"))
			},
			want: "ambiguous host",
		},
		{
			name:  "empty directory",
			setup: func(t *testing.T, dir string) {},
			want:  "at least one site",
		},
		{
			name: "dangling site symlink",
			setup: func(t *testing.T, dir string) {
				if err := os.Symlink("missing.json", filepath.Join(dir, "bad.json")); err != nil {
					t.Skipf("symlinks not supported: %v", err)
				}
			},
			want: "bad.json",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(t, dir)
			_, err := Load(context.Background(), dir, nil)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}
