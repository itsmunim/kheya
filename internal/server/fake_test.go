package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/itsmunim/kheya/internal/config"
	"github.com/itsmunim/kheya/internal/metrics"
	"github.com/itsmunim/kheya/internal/storage"
)

type fakeObject struct {
	body    string
	header  http.Header
	status  int
	delay   time.Duration
	getErr  error
	headErr error
	reader  func() io.ReadCloser
	closed  *atomic.Bool
}

type fakeCall struct {
	head   bool
	bucket string
	key    string
	opts   storage.Options
}

type fakeStore struct {
	mu      sync.Mutex
	objects map[string]*fakeObject
	calls   []fakeCall
	active  atomic.Int32
	max     atomic.Int32
}

func newFakeStore() *fakeStore {
	return &fakeStore{objects: map[string]*fakeObject{}}
}

func (f *fakeStore) set(bucket, key, body string, header http.Header) *fakeObject {
	if header == nil {
		header = http.Header{}
	}
	obj := &fakeObject{body: body, header: header}
	f.mu.Lock()
	f.objects[bucket+"/"+key] = obj
	f.mu.Unlock()
	return obj
}

func (f *fakeStore) setObj(bucket, key string, obj *fakeObject) *fakeObject {
	if obj.header == nil {
		obj.header = http.Header{}
	}
	f.mu.Lock()
	f.objects[bucket+"/"+key] = obj
	f.mu.Unlock()
	return obj
}

func (f *fakeStore) callsCopy() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

func (f *fakeStore) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeStore) objectCallsCopy() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeCall, 0, len(f.calls))
	for _, call := range f.calls {
		if call.key == releaseManifestKey || strings.HasSuffix(call.key, "/"+releaseManifestKey) {
			continue
		}
		out = append(out, call)
	}
	return out
}

func (f *fakeStore) objectCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, call := range f.calls {
		if call.key == releaseManifestKey || strings.HasSuffix(call.key, "/"+releaseManifestKey) {
			continue
		}
		n++
	}
	return n
}

func (f *fakeStore) manifestCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, call := range f.calls {
		if call.key == releaseManifestKey || strings.HasSuffix(call.key, "/"+releaseManifestKey) {
			n++
		}
	}
	return n
}

func (f *fakeStore) Get(ctx context.Context, bucket, key string, opts storage.Options) (*storage.Object, error) {
	return f.do(ctx, bucket, key, opts, false)
}

func (f *fakeStore) Head(ctx context.Context, bucket, key string, opts storage.Options) (*storage.Object, error) {
	return f.do(ctx, bucket, key, opts, true)
}

func (f *fakeStore) do(ctx context.Context, bucket, key string, opts storage.Options, head bool) (*storage.Object, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{head: head, bucket: bucket, key: key, opts: opts})
	obj := f.objects[bucket+"/"+key]
	f.mu.Unlock()
	if obj == nil {
		return nil, storage.ErrNotFound
	}
	if obj.delay > 0 {
		active := f.active.Add(1)
		for {
			cur := f.max.Load()
			if active <= cur || f.max.CompareAndSwap(cur, active) {
				break
			}
		}
		defer f.active.Add(-1)
		timer := time.NewTimer(obj.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if head {
		if obj.headErr != nil {
			return nil, obj.headErr
		}
	} else if obj.getErr != nil {
		return nil, obj.getErr
	}
	header := make(http.Header, len(obj.header))
	for k, v := range obj.header {
		for _, vv := range v {
			header.Add(k, vv)
		}
	}
	if obj.status != 0 && obj.status != http.StatusOK {
		return &storage.Object{Status: obj.status, Body: http.NoBody, Header: header}, nil
	}
	if header.Get("Content-Length") == "" {
		header.Set("Content-Length", strconv.Itoa(len(obj.body)))
	}
	etag := header.Get("ETag")
	if opts.IfNoneMatch != "" && etagMatches(opts.IfNoneMatch, etag) {
		header.Del("Content-Length")
		return &storage.Object{Status: http.StatusNotModified, Body: http.NoBody, Header: header}, nil
	}
	if opts.IfMatch != "" && !etagMatches(opts.IfMatch, etag) {
		header.Del("Content-Length")
		return &storage.Object{Status: http.StatusPreconditionFailed, Body: http.NoBody, Header: header}, nil
	}
	if opts.IfModifiedSince != "" {
		if ims, err := http.ParseTime(opts.IfModifiedSince); err == nil {
			if lm, err := http.ParseTime(header.Get("Last-Modified")); err == nil && !lm.After(ims) {
				header.Del("Content-Length")
				return &storage.Object{Status: http.StatusNotModified, Body: http.NoBody, Header: header}, nil
			}
		}
	}
	if opts.IfUnmodifiedSince != "" {
		if ius, err := http.ParseTime(opts.IfUnmodifiedSince); err == nil {
			if lm, err := http.ParseTime(header.Get("Last-Modified")); err == nil && lm.After(ius) {
				header.Del("Content-Length")
				return &storage.Object{Status: http.StatusPreconditionFailed, Body: http.NoBody, Header: header}, nil
			}
		}
	}
	body := obj.body
	status := http.StatusOK
	if opts.Range != "" {
		start, end, ok := parseByteRange(opts.Range, len(body))
		if !ok {
			header.Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
			header.Del("Content-Length")
			return &storage.Object{Status: http.StatusRequestedRangeNotSatisfiable, Body: http.NoBody, Header: header}, nil
		}
		body = body[start : end+1]
		status = http.StatusPartialContent
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(obj.body)))
		header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	if head {
		return &storage.Object{Status: status, Body: http.NoBody, Header: header}, nil
	}
	var rc io.ReadCloser
	if obj.reader != nil {
		rc = obj.reader()
	} else {
		rc = io.NopCloser(strings.NewReader(body))
	}
	rc = &trackedBody{ReadCloser: rc, closed: obj.closed}
	return &storage.Object{Status: status, Body: rc, Header: header}, nil
}

type trackedBody struct {
	io.ReadCloser
	closed *atomic.Bool
}

func (t *trackedBody) Close() error {
	if t.closed != nil {
		t.closed.Store(true)
	}
	return t.ReadCloser.Close()
}

func parseByteRange(s string, total int) (int, int, bool) {
	if !strings.HasPrefix(s, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(s, "bytes=")
	if strings.Contains(spec, ",") {
		return 0, 0, false
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 || parts[0] == "" {
		return 0, 0, false
	}
	start, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	end := total - 1
	if parts[1] != "" {
		end, err = strconv.Atoi(parts[1])
		if err != nil {
			return 0, 0, false
		}
	}
	if start < 0 || end < start || start >= total {
		return 0, 0, false
	}
	if end >= total {
		end = total - 1
	}
	return start, end, true
}

func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || p == etag {
			return true
		}
	}
	return false
}

func newTestServer(t *testing.T, cfgJSON string, store storage.Store, mutate func(*Options)) (*Server, *metrics.Metrics) {
	t.Helper()
	snap, err := config.Parse([]byte(cfgJSON))
	if err != nil {
		t.Fatal(err)
	}
	m := metrics.New("test", "abc123")
	opts := Options{Snapshot: snap, Store: store, Metrics: m}
	if mutate != nil {
		mutate(&opts)
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return srv, m
}

func doReq(s *Server, method, host, target string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Host = host
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func metricsText(m *metrics.Metrics) string {
	var b strings.Builder
	_, _ = m.WriteTo(&b)
	return b.String()
}
