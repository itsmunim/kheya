package cache

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCacheHitExpiryAndCorruption(t *testing.T) {
	dir := t.TempDir()
	c, err := New(dir, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New("", 0, 0); err == nil {
		t.Fatal("expected empty dir error")
	}
	fileDir := filepath.Join(dir, "file")
	if err := os.WriteFile(fileDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(fileDir, 0, 0); err == nil {
		t.Fatal("expected mkdir on file error")
	}

	header := http.Header{"Content-Type": {"text/plain"}, "X-Multi": {"a", "b"}}
	w, err := c.Begin("site/k", header)
	if err != nil {
		t.Fatal(err)
	}
	header.Set("Content-Type", "mutated")
	if _, err := io.WriteString(w, "hello"); err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); !errors.Is(err, ErrClosed) {
		t.Fatalf("second commit = %v", err)
	}
	if _, err := w.Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after commit = %v", err)
	}
	w.Abort()

	now := time.Now().Add(time.Second)
	entry, rc, ok := c.Open("site/k", time.Minute, now)
	if !ok {
		t.Fatal("expected cache hit")
	}
	if entry.Header.Get("Content-Type") != "text/plain" || len(entry.Header.Values("X-Multi")) != 2 || entry.Size != 5 {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	body, _ := io.ReadAll(rc)
	rc.Close()
	if string(body) != "hello" {
		t.Fatalf("body = %q", body)
	}
	if _, _, ok := c.Open("site/k", time.Minute, now.Add(2*time.Minute)); ok {
		t.Fatal("expected expiry miss")
	}
	if _, _, ok := c.Open("site/k", 0, now); ok {
		t.Fatal("expected zero ttl miss")
	}
	if _, _, ok := c.Open("other", time.Minute, now); ok {
		t.Fatal("expected missing key miss")
	}

	bodyPath, metaPath := c.paths("bad")
	if err := os.WriteFile(bodyPath, []byte("xx"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c.Open("bad", time.Minute, now); ok {
		t.Fatal("expected corrupt meta miss")
	}
	if _, err := os.Stat(bodyPath); !os.IsNotExist(err) {
		t.Fatal("corrupt body not removed")
	}

	if err := os.WriteFile(metaPath, []byte(`{"header":{},"size":3,"stored":"`+now.Format(time.RFC3339Nano)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c.Open("bad", time.Minute, now); ok {
		t.Fatal("expected missing body miss")
	}
	if err := os.WriteFile(bodyPath, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, []byte(`{"header":{},"size":4,"stored":"`+now.Format(time.RFC3339Nano)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c.Open("bad", time.Minute, now); ok {
		t.Fatal("expected size mismatch miss")
	}
	if err := os.WriteFile(metaPath, []byte(`{"header":{},"size":-1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c.Open("bad", time.Minute, now); ok {
		t.Fatal("expected invalid entry miss")
	}
}

func TestCacheTooLargeAndErrors(t *testing.T) {
	dir := t.TempDir()
	c, err := New(dir, 100, 4)
	if err != nil {
		t.Fatal(err)
	}
	w, err := c.Begin("big", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("12345"))
	if err := w.Commit(); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v, want ErrTooLarge", err)
	}
	if _, _, ok := c.Open("big", time.Minute, time.Now()); ok {
		t.Fatal("too large object cached")
	}

	w, err = c.Begin("abort", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("x"))
	w.Abort()
	w.Abort()
	if w.tmp != "" {
		if _, err := os.Stat(w.tmp); !os.IsNotExist(err) {
			t.Fatal("aborted temp file remains")
		}
	}

	goneDir := filepath.Join(t.TempDir(), "cache")
	cGone, err := New(goneDir, 100, 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}
	if _, err := cGone.Begin("x", nil); err == nil {
		t.Fatal("expected Begin error when dir missing")
	}

	w, err = c.Begin("writeerr", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("expected write error on closed file")
	}
	if err := w.Commit(); err == nil {
		t.Fatal("expected commit close error")
	}

	removedDir := filepath.Join(t.TempDir(), "gone")
	c2, _ := New(removedDir, 100, 4)
	w2, err := c2.Begin("x", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w2.Write([]byte("a"))
	if err := os.RemoveAll(removedDir); err != nil {
		t.Fatal(err)
	}
	if err := w2.Commit(); err == nil {
		t.Fatal("expected commit error when dir removed")
	}
}

func TestCacheEviction(t *testing.T) {
	dir := t.TempDir()
	c, err := New(dir, 5, 10)
	if err != nil {
		t.Fatal(err)
	}
	commit := func(key, body string) {
		w, err := c.Begin(key, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, body)
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	commit("one", "aaa")
	bodyPath, _ := c.paths("one")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(bodyPath, old, old); err != nil {
		t.Fatal(err)
	}
	commit("two", "bbb")
	now := time.Now().Add(time.Second)
	if _, _, ok := c.Open("one", time.Minute, now); ok {
		t.Fatal("old entry should be evicted")
	}
	if _, _, ok := c.Open("two", time.Minute, now); !ok {
		t.Fatal("new entry should remain")
	}

	c3, err := New(t.TempDir(), 2, 10)
	if err != nil {
		t.Fatal(err)
	}
	w, err := c3.Begin("oversize-total", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, "abc")
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c3.Open("oversize-total", time.Minute, now); ok {
		t.Fatal("entry larger than maxBytes should be evicted")
	}

	// Exercise read-dir failure branch without asserting on internal behavior.
	brokenDir := filepath.Join(t.TempDir(), "broken")
	cb, _ := New(brokenDir, 1, 10)
	w, _ = cb.Begin("x", nil)
	_, _ = io.WriteString(w, "abc")
	cb.mu.Lock()
	cb.evictLocked()
	cb.mu.Unlock()
	_ = os.RemoveAll(brokenDir)
	cb.mu.Lock()
	cb.evictLocked()
	cb.mu.Unlock()
}
