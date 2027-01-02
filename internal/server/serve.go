package server

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/itsmunim/kheya/internal/cache"
	"github.com/itsmunim/kheya/internal/config"
	"github.com/itsmunim/kheya/internal/storage"
)

type candidate struct {
	path     string
	encoding string
	typePath string
}

func cleanRequestPath(r *http.Request) (string, bool) {
	raw := strings.ToLower(r.URL.EscapedPath())
	for _, bad := range []string{"%2f", "%5c", "%00", "%2e"} {
		if strings.Contains(raw, bad) {
			return "", false
		}
	}
	p := r.URL.Path
	if p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return "", false
		}
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		cleaned = "/"
	}
	if !strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	if cleaned != "/" && strings.HasSuffix(p, "/") {
		cleaned += "/"
	}
	return cleaned, true
}

func objectKey(site *config.Site, rel string) string {
	return objectKeyForRelease(site, "", rel)
}

func objectKeyForRelease(site *config.Site, root, rel string) string {
	parts := make([]string, 0, 3)
	if site.Prefix != "" {
		parts = append(parts, site.Prefix)
	}
	if root != "" {
		parts = append(parts, strings.Trim(root, "/"))
	}
	if rel = strings.TrimPrefix(rel, "/"); rel != "" {
		parts = append(parts, rel)
	}
	return strings.Join(parts, "/")
}

func buildCandidates(site *config.Site, clean string, accepted []string) []candidate {
	rel := strings.TrimPrefix(clean, "/")
	var bases []string
	switch {
	case rel == "":
		bases = []string{site.Index}
	case strings.HasSuffix(rel, "/"):
		bases = []string{rel + site.Index}
	default:
		bases = []string{rel}
		if !strings.Contains(path.Base(rel), ".") {
			bases = append(bases, rel+"/"+site.Index)
		}
	}
	var out []candidate
	for _, base := range bases {
		out = append(out, variants(base, accepted)...)
	}
	return out
}

func buildCandidatesForFile(file string, accepted []string) []candidate {
	return variants(strings.TrimPrefix(file, "/"), accepted)
}

func variants(base string, accepted []string) []candidate {
	out := make([]candidate, 0, len(accepted)+1)
	for _, enc := range accepted {
		ext := ".gz"
		if enc == "br" {
			ext = ".br"
		}
		out = append(out, candidate{path: base + ext, encoding: enc, typePath: base})
	}
	out = append(out, candidate{path: base, typePath: base})
	return out
}

func acceptedEncodings(header string) []string {
	if strings.TrimSpace(header) == "" {
		return nil
	}
	qs := map[string]float64{}
	starQ := 0.0
	starSet := false
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(part, ";")
		name := strings.ToLower(strings.TrimSpace(fields[0]))
		if name == "" {
			continue
		}
		q := 1.0
		for _, param := range fields[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) == 2 && strings.ToLower(strings.TrimSpace(kv[0])) == "q" {
				v, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64)
				if err != nil || v < 0 || v > 1 {
					q = 0
				} else {
					q = v
				}
			}
		}
		switch name {
		case "*":
			starQ = q
			starSet = true
		case "br", "gzip":
			if prev, ok := qs[name]; !ok || q > prev {
				qs[name] = q
			}
		}
	}
	if starSet {
		if _, ok := qs["br"]; !ok {
			qs["br"] = starQ
		}
		if _, ok := qs["gzip"]; !ok {
			qs["gzip"] = starQ
		}
	}
	type pref struct {
		name string
		q    float64
	}
	prefs := make([]pref, 0, 2)
	for _, name := range []string{"br", "gzip"} {
		if q, ok := qs[name]; ok && q > 0 {
			prefs = append(prefs, pref{name: name, q: q})
		}
	}
	sort.SliceStable(prefs, func(i, j int) bool { return prefs[i].q > prefs[j].q })
	out := make([]string, len(prefs))
	for i, p := range prefs {
		out[i] = p.name
	}
	return out
}

func (s *Server) servePath(rec *recorder, r *http.Request, site *config.Site, clean string, opts storage.Options, ifRange, root string) {
	var accepted []string
	if site.Precompressed {
		accepted = acceptedEncodings(r.Header.Get("Accept-Encoding"))
	}
	if s.serveCandidates(rec, r, site, clean, buildCandidates(site, clean, accepted), http.StatusOK, opts, ifRange, root, true) {
		return
	}
	if site.SPAFallback != "" && spaFallbackAllowed(site, clean) {
		if s.serveCandidates(rec, r, site, clean, buildCandidatesForFile(site.SPAFallback, accepted), http.StatusOK, opts, ifRange, root, true) {
			return
		}
	}
	if site.NotFoundObject != "" {
		if s.serveCandidates(rec, r, site, clean, buildCandidatesForFile(site.NotFoundObject, accepted), http.StatusNotFound, storage.Options{}, "", root, false) {
			return
		}
	}
	applySiteHeaders(rec.Header(), site, clean)
	writePlain(rec, r, http.StatusNotFound, "not found\n")
}

func spaFallbackAllowed(site *config.Site, clean string) bool {
	if site.SPAFallbackAssets {
		return true
	}
	return !strings.Contains(path.Base(clean), ".")
}

func (s *Server) siteTTL(site *config.Site) time.Duration {
	if site.CacheTTL != nil {
		return site.CacheTTL.Duration()
	}
	return time.Duration(s.defaultCacheTTL.Load())
}

func (s *Server) serveCandidates(rec *recorder, r *http.Request, site *config.Site, requestPath string, cands []candidate, statusOverride int, opts storage.Options, ifRange, root string, allowCache bool) bool {
	ttl := s.siteTTL(site)
	cacheAllowed := allowCache && r.Method == http.MethodGet && s.cache != nil && ttl > 0 && !hasRequestOptions(opts)
	if site.Auth != nil && site.Auth.Type != "none" {
		cacheAllowed = false
	}
	for _, cand := range cands {
		key := objectKeyForRelease(site, root, cand.path)
		cacheKey := site.ID + "\x00" + site.Bucket + "\x00" + key + "\x00" + cand.encoding
		if cacheAllowed {
			if entry, rc, ok := s.cache.Open(cacheKey, ttl, time.Now()); ok {
				s.metrics.CacheHit()
				s.serveCached(rec, r, site, requestPath, statusOverride, entry, rc)
				return true
			}
			s.metrics.CacheMiss()
		}
		candOpts := opts
		if ifRange != "" && opts.Range != "" {
			headObj, herr := s.callStore(r.Context(), site, key, storage.Options{}, true)
			if herr != nil {
				if errors.Is(herr, storage.ErrNotFound) {
					continue
				}
				s.handleUpstreamError(rec, r, site, requestPath, herr)
				return true
			}
			if !ifRangeMatches(ifRange, headObj.Header) {
				candOpts.Range = ""
			}
			headObj.Body.Close()
		}
		head := r.Method == http.MethodHead
		obj, err := s.callStore(r.Context(), site, key, candOpts, head)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			s.handleUpstreamError(rec, r, site, requestPath, err)
			return true
		}
		if obj.Status != http.StatusOK && obj.Status != http.StatusPartialContent {
			copyHeader(rec.Header(), obj.Header)
			if obj.Header.Get("Content-Encoding") != "" || site.Precompressed {
				setVaryAcceptEncoding(rec.Header())
			}
			applySiteHeaders(rec.Header(), site, requestPath)
			rec.WriteHeader(obj.Status)
			obj.Body.Close()
			return true
		}
		respHeader := make(http.Header)
		copyHeader(respHeader, obj.Header)
		if cand.encoding != "" {
			respHeader.Set("Content-Encoding", cand.encoding)
			respHeader.Set("Content-Type", contentTypeFor(cand.typePath))
			setVaryAcceptEncoding(respHeader)
		} else if respHeader.Get("Content-Type") == "" {
			respHeader.Set("Content-Type", contentTypeFor(cand.typePath))
		}
		if (cand.encoding == "" && respHeader.Get("Content-Encoding") != "") || site.Precompressed {
			setVaryAcceptEncoding(respHeader)
		}
		if respHeader.Get("Accept-Ranges") == "" {
			respHeader.Set("Accept-Ranges", "bytes")
		}

		writeStatus := statusOverride
		if obj.Status == http.StatusPartialContent {
			writeStatus = http.StatusPartialContent
		}
		if head {
			copyHeader(rec.Header(), respHeader)
			applySiteHeaders(rec.Header(), site, requestPath)
			rec.WriteHeader(writeStatus)
			obj.Body.Close()
			return true
		}

		var cacheWriter *cache.Writer
		if cacheAllowed && statusOverride == http.StatusOK && obj.Status == http.StatusOK && s.cacheable(respHeader) {
			if cw, err := s.cache.Begin(cacheKey, respHeader); err == nil {
				cacheWriter = cw
			}
		}
		copyHeader(rec.Header(), respHeader)
		applySiteHeaders(rec.Header(), site, requestPath)
		rec.WriteHeader(writeStatus)
		s.metrics.StreamStart()
		s.streamBody(rec, obj.Body, cacheWriter)
		s.metrics.StreamEnd()
		obj.Body.Close()
		return true
	}
	return false
}

func (s *Server) callStore(ctx context.Context, site *config.Site, key string, opts storage.Options, head bool) (*storage.Object, error) {
	if s.sem != nil {
		select {
		case s.sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-s.sem }()
	}
	start := time.Now()
	var obj *storage.Object
	var err error
	if head {
		obj, err = s.store.Head(ctx, site.Bucket, key, opts)
	} else {
		obj, err = s.store.Get(ctx, site.Bucket, key, opts)
	}
	elapsed := time.Since(start)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			s.metrics.ObserveUpstream(elapsed, "not_found")
		} else {
			s.metrics.ObserveUpstream(elapsed, "error")
		}
		return nil, err
	}
	s.metrics.ObserveUpstream(elapsed, "success")
	return obj, nil
}

func hasRequestOptions(opts storage.Options) bool {
	return opts.Range != "" || opts.IfMatch != "" || opts.IfNoneMatch != "" ||
		opts.IfModifiedSince != "" || opts.IfUnmodifiedSince != ""
}

func (s *Server) cacheable(h http.Header) bool {
	n, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	if err != nil || n < 0 || n > s.cache.MaxObjectBytes() {
		return false
	}
	cc := strings.ToLower(h.Get("Cache-Control"))
	if strings.Contains(cc, "no-store") || strings.Contains(cc, "private") {
		return false
	}
	return true
}

func (s *Server) streamBody(dst io.Writer, body io.Reader, cw *cache.Writer) {
	bufPtr := s.bufPool.Get().(*[]byte)
	defer s.bufPool.Put(bufPtr)
	buf := *bufPtr
	complete := true
	cacheOK := cw != nil
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if cacheOK {
				if _, werr := cw.Write(buf[:n]); werr != nil {
					cw.Abort()
					cacheOK = false
				}
			}
			wn, werr := dst.Write(buf[:n])
			if werr != nil || wn < n {
				complete = false
				break
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				complete = false
			}
			break
		}
	}
	if cw != nil {
		if complete && cacheOK {
			_ = cw.Commit()
		} else {
			cw.Abort()
		}
	}
}

func (s *Server) serveCached(rec *recorder, r *http.Request, site *config.Site, requestPath string, status int, entry *cache.Entry, rc io.ReadCloser) {
	copyHeader(rec.Header(), entry.Header)
	applySiteHeaders(rec.Header(), site, requestPath)
	rec.WriteHeader(status)
	if r.Method != http.MethodHead {
		s.streamBody(rec, rc, nil)
	}
	rc.Close()
}

func copyHeader(dst, src http.Header) {
	for k, vv := range src {
		if len(vv) == 0 {
			continue
		}
		dst[k] = append([]string(nil), vv...)
	}
}

func setVaryAcceptEncoding(h http.Header) {
	v := h.Get("Vary")
	if v == "" {
		h.Set("Vary", "Accept-Encoding")
		return
	}
	for _, part := range strings.Split(v, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "Accept-Encoding") {
			return
		}
	}
	h.Set("Vary", v+", Accept-Encoding")
}

func contentTypeFor(p string) string {
	if ct := mime.TypeByExtension(filepath.Ext(p)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func ifRangeMatches(ifRange string, h http.Header) bool {
	v := strings.TrimSpace(ifRange)
	if v == "" {
		return false
	}
	if strings.HasPrefix(v, "W/") {
		return false
	}
	if strings.HasPrefix(v, `"`) {
		return h.Get("ETag") == v
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return false
	}
	lm, err := http.ParseTime(h.Get("Last-Modified"))
	if err != nil {
		return false
	}
	return lm.UTC().Equal(t.UTC())
}
