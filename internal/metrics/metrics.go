package metrics

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Metrics struct {
	mu                 sync.Mutex
	version            string
	commit             string
	requests           map[requestKey]uint64
	bytesServed        uint64
	cacheHits          uint64
	cacheMisses        uint64
	upstreamResults    map[string]uint64
	upstreamErrors     uint64
	upstreamDurationNs uint64
	upstreamCount      uint64
	reloadResults      map[string]uint64
	lastReloadOK       bool
	activeStreams      atomic.Int64
}

type requestKey struct {
	method string
	status string
}

func New(version, commit string) *Metrics {
	return &Metrics{
		version:         version,
		commit:          commit,
		requests:        make(map[requestKey]uint64),
		upstreamResults: make(map[string]uint64),
		reloadResults:   make(map[string]uint64),
		lastReloadOK:    true,
	}
}

func NormalizeMethod(method string) string {
	switch method {
	case "GET", "HEAD", "OPTIONS":
		return method
	default:
		return "OTHER"
	}
}

func (m *Metrics) ObserveRequest(method string, status int) {
	if status <= 0 {
		status = 500
	}
	method = NormalizeMethod(method)
	statusStr := strconv.Itoa(status)
	m.mu.Lock()
	m.requests[requestKey{method: method, status: statusStr}]++
	m.mu.Unlock()
}

func (m *Metrics) AddBytes(n int64) {
	if n <= 0 {
		return
	}
	m.mu.Lock()
	m.bytesServed += uint64(n)
	m.mu.Unlock()
}

func (m *Metrics) CacheHit() {
	m.mu.Lock()
	m.cacheHits++
	m.mu.Unlock()
}

func (m *Metrics) CacheMiss() {
	m.mu.Lock()
	m.cacheMisses++
	m.mu.Unlock()
}

func (m *Metrics) ObserveUpstream(d time.Duration, result string) {
	switch result {
	case "success", "not_found", "error":
	default:
		result = "error"
	}
	if d < 0 {
		d = 0
	}
	m.mu.Lock()
	m.upstreamResults[result]++
	if result != "success" {
		m.upstreamErrors++
	}
	m.upstreamDurationNs += uint64(d.Nanoseconds())
	m.upstreamCount++
	m.mu.Unlock()
}

func (m *Metrics) StreamStart() { m.activeStreams.Add(1) }
func (m *Metrics) StreamEnd()   { m.activeStreams.Add(-1) }

func (m *Metrics) Reload(ok bool) {
	result := "success"
	if !ok {
		result = "failure"
	}
	m.mu.Lock()
	m.reloadResults[result]++
	m.lastReloadOK = ok
	m.mu.Unlock()
}

func (m *Metrics) WriteTo(w io.Writer) (int64, error) {
	m.mu.Lock()
	var b strings.Builder
	writeMetric(&b, "kheya_build_info", "gauge", "Build information.", map[string]string{
		"version": m.version,
		"commit":  m.commit,
	}, 1)

	reqKeys := make([]requestKey, 0, len(m.requests))
	for k := range m.requests {
		reqKeys = append(reqKeys, k)
	}
	sort.Slice(reqKeys, func(i, j int) bool {
		if reqKeys[i].method != reqKeys[j].method {
			return reqKeys[i].method < reqKeys[j].method
		}
		return reqKeys[i].status < reqKeys[j].status
	})
	b.WriteString("# HELP kheya_requests_total HTTP requests by method and status.\n# TYPE kheya_requests_total counter\n")
	for _, k := range reqKeys {
		fmt.Fprintf(&b, "kheya_requests_total{method=\"%s\",status=\"%s\"} %d\n", escapeLabel(k.method), escapeLabel(k.status), m.requests[k])
	}

	writeMetric(&b, "kheya_bytes_served_total", "counter", "Response body bytes served.", nil, m.bytesServed)
	writeMetric(&b, "kheya_cache_hits_total", "counter", "Local-disk cache hits.", nil, m.cacheHits)
	writeMetric(&b, "kheya_cache_misses_total", "counter", "Local-disk cache misses.", nil, m.cacheMisses)

	upKeys := make([]string, 0, len(m.upstreamResults))
	for k := range m.upstreamResults {
		upKeys = append(upKeys, k)
	}
	sort.Strings(upKeys)
	b.WriteString("# HELP kheya_upstream_requests_total Upstream storage requests by result.\n# TYPE kheya_upstream_requests_total counter\n")
	for _, k := range upKeys {
		fmt.Fprintf(&b, "kheya_upstream_requests_total{result=\"%s\"} %d\n", escapeLabel(k), m.upstreamResults[k])
	}
	writeMetric(&b, "kheya_upstream_errors_total", "counter", "Upstream storage errors.", nil, m.upstreamErrors)
	writeMetric(&b, "kheya_upstream_duration_seconds_sum", "counter", "Cumulative upstream storage latency in seconds.", nil, float64(m.upstreamDurationNs)/1e9)
	writeMetric(&b, "kheya_upstream_duration_seconds_count", "counter", "Upstream storage request latency observations.", nil, m.upstreamCount)

	reloadKeys := make([]string, 0, len(m.reloadResults))
	for k := range m.reloadResults {
		reloadKeys = append(reloadKeys, k)
	}
	sort.Strings(reloadKeys)
	b.WriteString("# HELP kheya_config_reloads_total Configuration reload attempts by result.\n# TYPE kheya_config_reloads_total counter\n")
	for _, k := range reloadKeys {
		fmt.Fprintf(&b, "kheya_config_reloads_total{result=\"%s\"} %d\n", escapeLabel(k), m.reloadResults[k])
	}
	lastOK := 0
	if m.lastReloadOK {
		lastOK = 1
	}
	writeMetric(&b, "kheya_config_last_reload_success", "gauge", "Whether the last config load or reload succeeded.", nil, lastOK)
	m.mu.Unlock()

	writeMetric(&b, "kheya_active_streams", "gauge", "Active upstream response streams.", nil, m.activeStreams.Load())
	n, err := io.WriteString(w, b.String())
	return int64(n), err
}

func writeMetric(b *strings.Builder, name, typ, help string, labels map[string]string, value any) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
	fmt.Fprintf(b, "%s", name)
	if len(labels) > 0 {
		keys := make([]string, 0, len(labels))
		for k := range labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(b, "%s=\"%s\"", k, escapeLabel(labels[k]))
		}
		b.WriteByte('}')
	}
	switch v := value.(type) {
	case int:
		fmt.Fprintf(b, " %d\n", v)
	case int64:
		fmt.Fprintf(b, " %d\n", v)
	case uint64:
		fmt.Fprintf(b, " %d\n", v)
	case float64:
		fmt.Fprintf(b, " %s\n", strconv.FormatFloat(v, 'g', -1, 64))
	default:
		fmt.Fprintf(b, " %v\n", v)
	}
}

func escapeLabel(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}
