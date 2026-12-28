package metrics

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestMetricsRender(t *testing.T) {
	m := New("1.2.3", "abc\"def\n\\")
	m.ObserveRequest("GET", 200)
	m.ObserveRequest("GET", 200)
	m.ObserveRequest("POST", 405)
	m.ObserveRequest("HEAD", 0)
	m.AddBytes(10)
	m.AddBytes(0)
	m.AddBytes(-5)
	m.CacheHit()
	m.CacheMiss()
	m.CacheMiss()
	m.ObserveUpstream(2*time.Second, "success")
	m.ObserveUpstream(-time.Second, "bogus")
	m.ObserveUpstream(time.Second, "not_found")
	m.StreamStart()
	m.Reload(true)
	m.Reload(false)

	var b strings.Builder
	if _, err := m.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		`kheya_build_info{commit="abc\"def\n\\",version="1.2.3"} 1`,
		`kheya_requests_total{method="GET",status="200"} 2`,
		`kheya_requests_total{method="OTHER",status="405"} 1`,
		`kheya_requests_total{method="HEAD",status="500"} 1`,
		`kheya_bytes_served_total 10`,
		`kheya_cache_hits_total 1`,
		`kheya_cache_misses_total 2`,
		`kheya_upstream_requests_total{result="error"} 1`,
		`kheya_upstream_requests_total{result="not_found"} 1`,
		`kheya_upstream_requests_total{result="success"} 1`,
		`kheya_upstream_errors_total 2`,
		`kheya_upstream_duration_seconds_sum 3`,
		`kheya_upstream_duration_seconds_count 3`,
		`kheya_config_reloads_total{result="failure"} 1`,
		`kheya_config_reloads_total{result="success"} 1`,
		`kheya_config_last_reload_success 0`,
		`kheya_active_streams 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "# TYPE kheya_requests_total counter") {
		t.Fatal("missing HELP/TYPE")
	}
}

func TestMetricsWriteError(t *testing.T) {
	m := New("", "")
	if _, err := m.WriteTo(errWriter{}); err == nil {
		t.Fatal("expected write error")
	}
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

var _ io.Writer = errWriter{}
