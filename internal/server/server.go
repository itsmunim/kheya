package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/itsmunim/kheya/internal/cache"
	"github.com/itsmunim/kheya/internal/config"
	"github.com/itsmunim/kheya/internal/metrics"
	"github.com/itsmunim/kheya/internal/storage"
)

type Options struct {
	Snapshot *config.Snapshot
	Store    storage.Store
	Cache    *cache.Cache
	Metrics  *metrics.Metrics
	Logger   *slog.Logger
	Loader   func(context.Context) (*config.Snapshot, error)
}

type Server struct {
	snap            atomic.Pointer[config.Snapshot]
	store           storage.Store
	cache           *cache.Cache
	metrics         *metrics.Metrics
	logger          *slog.Logger
	loader          func(context.Context) (*config.Snapshot, error)
	sem             chan struct{}
	defaultCacheTTL atomic.Int64
	bufPool         sync.Pool
	releasesMu      sync.Mutex
	releases        map[releaseKey]*releaseState
	releaseTTL      time.Duration
}

func New(opts Options) (*Server, error) {
	if opts.Snapshot == nil {
		return nil, errors.New("snapshot is required")
	}
	if opts.Store == nil {
		return nil, errors.New("store is required")
	}
	if opts.Metrics == nil {
		opts.Metrics = metrics.New("dev", "none")
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Server{
		store:      opts.Store,
		cache:      opts.Cache,
		metrics:    opts.Metrics,
		logger:     opts.Logger,
		loader:     opts.Loader,
		releases:   make(map[releaseKey]*releaseState),
		releaseTTL: defaultReleaseManifestTTL,
	}
	if n := opts.Snapshot.Config.MaxConcurrentUpstreams; n > 0 {
		s.sem = make(chan struct{}, n)
	}
	s.defaultCacheTTL.Store(int64(opts.Snapshot.Config.Cache.TTL.Duration()))
	s.snap.Store(opts.Snapshot)
	s.bufPool = sync.Pool{New: func() any {
		b := make([]byte, 32*1024)
		return &b
	}}
	return s, nil
}

func (s *Server) Snapshot() *config.Snapshot { return s.snap.Load() }

func (s *Server) Reload(ctx context.Context) error {
	if s.loader == nil {
		err := errors.New("config reload is not configured")
		s.metrics.Reload(false)
		s.logger.Error("config reload failed", "error", err.Error())
		return err
	}
	snap, err := s.loader(ctx)
	if err != nil {
		s.metrics.Reload(false)
		s.logger.Error("config reload failed", "error", err.Error())
		return err
	}
	s.snap.Store(snap)
	s.defaultCacheTTL.Store(int64(snap.Config.Cache.TTL.Duration()))
	s.metrics.Reload(true)
	s.logger.Info("config reloaded", "sites", len(snap.Config.Sites))
	return nil
}

type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *recorder) WriteHeader(status int) {
	if r.status != 0 {
		return
	}
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &recorder{ResponseWriter: w}
	reqID := requestID(r)
	rec.Header().Set("X-Request-ID", reqID)
	var site *config.Site
	defer func() {
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		s.metrics.ObserveRequest(r.Method, status)
		s.metrics.AddBytes(rec.bytes)
		attrs := []any{
			"method", r.Method,
			"host", r.Host,
			"path", r.URL.Path,
			"status", status,
			"bytes", rec.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
			"request_id", reqID,
		}
		if site != nil {
			attrs = append(attrs, "site", site.ID)
		}
		s.logger.Info("request", attrs...)
	}()

	switch r.URL.Path {
	case "/healthz", "/readyz", "/metrics":
		s.serveInternal(rec, r)
		return
	}

	site = s.snap.Load().Lookup(r.Host)
	if site == nil {
		writePlain(rec, r, http.StatusNotFound, "not found\n")
		return
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
	case http.MethodOptions:
		if !site.CORS {
			s.methodNotAllowed(rec, r, site)
			return
		}
		clean, ok := cleanRequestPath(r)
		if !ok {
			writePlain(rec, r, http.StatusBadRequest, "bad request\n")
			return
		}
		s.handlePreflight(rec, site, clean)
		return
	default:
		s.methodNotAllowed(rec, r, site)
		return
	}

	if site.Auth != nil && site.Auth.Type == "forward" {
		if strings.TrimSpace(r.Header.Get(site.Auth.Header)) == "" {
			rec.Header().Set("WWW-Authenticate", "ForwardAuth")
			writePlain(rec, r, http.StatusUnauthorized, "unauthorized\n")
			return
		}
	}
	if site.CORS {
		rec.Header().Set("Access-Control-Allow-Origin", "*")
		rec.Header().Set("Access-Control-Expose-Headers", "ETag, Content-Length, Content-Range, Accept-Ranges, Last-Modified")
	}

	clean, ok := cleanRequestPath(r)
	if !ok {
		writePlain(rec, r, http.StatusBadRequest, "bad request\n")
		return
	}
	if isReservedSitePath(clean) {
		applySiteHeaders(rec.Header(), site, clean)
		writePlain(rec, r, http.StatusNotFound, "not found\n")
		return
	}
	if target, ok := site.Redirects[clean]; ok {
		applySiteHeaders(rec.Header(), site, clean)
		http.Redirect(rec, r, target, http.StatusMovedPermanently)
		return
	}
	root, err := s.releaseRoot(r.Context(), site)
	if err != nil {
		s.handleUpstreamError(rec, r, site, clean, err)
		return
	}
	opts := storage.Options{
		Range:             r.Header.Get("Range"),
		IfMatch:           r.Header.Get("If-Match"),
		IfNoneMatch:       r.Header.Get("If-None-Match"),
		IfModifiedSince:   r.Header.Get("If-Modified-Since"),
		IfUnmodifiedSince: r.Header.Get("If-Unmodified-Since"),
	}
	s.servePath(rec, r, site, clean, opts, r.Header.Get("If-Range"), root)
}

func (s *Server) serveInternal(rec *recorder, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		rec.Header().Set("Allow", "GET, HEAD")
		writePlain(rec, r, http.StatusMethodNotAllowed, "method not allowed\n")
		return
	}
	switch r.URL.Path {
	case "/healthz":
		rec.Header().Set("Content-Type", "text/plain; charset=utf-8")
		rec.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(rec, "ok\n")
		}
	case "/readyz":
		rec.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if s.snap.Load() == nil {
			rec.WriteHeader(http.StatusServiceUnavailable)
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(rec, "not ready\n")
			}
			return
		}
		rec.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(rec, "ready\n")
		}
	case "/metrics":
		rec.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if r.Method == http.MethodHead {
			rec.WriteHeader(http.StatusOK)
			return
		}
		_, _ = s.metrics.WriteTo(rec)
	}
}

func (s *Server) methodNotAllowed(rec *recorder, r *http.Request, site *config.Site) {
	allow := "GET, HEAD"
	if site.CORS {
		allow += ", OPTIONS"
	}
	rec.Header().Set("Allow", allow)
	writePlain(rec, r, http.StatusMethodNotAllowed, "method not allowed\n")
}

func (s *Server) handlePreflight(rec *recorder, site *config.Site, clean string) {
	h := rec.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Range, If-None-Match, If-Modified-Since, If-Range, Content-Type")
	h.Set("Access-Control-Max-Age", "86400")
	applySiteHeaders(h, site, clean)
	rec.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUpstreamError(rec *recorder, r *http.Request, site *config.Site, requestPath string, err error) {
	s.logger.Error("upstream error",
		"request_id", rec.Header().Get("X-Request-ID"),
		"site", site.ID,
		"error", err.Error(),
	)
	applySiteHeaders(rec.Header(), site, requestPath)
	writePlain(rec, r, http.StatusBadGateway, "bad gateway\n")
}

func writePlain(w http.ResponseWriter, r *http.Request, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

func requestID(r *http.Request) string {
	if id := strings.TrimSpace(r.Header.Get("X-Request-ID")); validRequestID(id) {
		return id
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return "req-" + time.Now().UTC().Format("20060102150405.000000000")
}

func validRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func applySiteHeaders(h http.Header, site *config.Site, requestPath string) {
	if len(site.Headers) == 0 {
		return
	}
	patterns := make([]string, 0, len(site.Headers))
	for pattern := range site.Headers {
		patterns = append(patterns, pattern)
	}
	sort.Slice(patterns, func(i, j int) bool {
		if len(patterns[i]) != len(patterns[j]) {
			return len(patterns[i]) < len(patterns[j])
		}
		return patterns[i] < patterns[j]
	})
	for _, pattern := range patterns {
		if matchHeaderPattern(pattern, requestPath) {
			for name, value := range site.Headers[pattern] {
				h.Set(name, value)
			}
		}
	}
}

func matchHeaderPattern(pattern, requestPath string) bool {
	if strings.HasSuffix(pattern, "/*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(requestPath, prefix) || requestPath == strings.TrimSuffix(prefix, "/")
	}
	return pattern == requestPath
}
