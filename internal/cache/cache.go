package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

var (
	ErrTooLarge = errors.New("object exceeds cache size limit")
	ErrClosed   = errors.New("cache writer is closed")
)

type Cache struct {
	dir            string
	maxBytes       int64
	maxObjectBytes int64
	mu             sync.Mutex
}

type Entry struct {
	Header http.Header `json:"header"`
	Size   int64       `json:"size"`
	Stored time.Time   `json:"stored"`
}

type Writer struct {
	cache  *Cache
	key    string
	header http.Header
	file   *os.File
	tmp    string
	size   int64
	closed bool
}

func New(dir string, maxBytes, maxObjectBytes int64) (*Cache, error) {
	if dir == "" {
		return nil, errors.New("cache directory is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		maxBytes = 64 << 20
	}
	if maxObjectBytes <= 0 {
		maxObjectBytes = 1 << 20
	}
	return &Cache{dir: dir, maxBytes: maxBytes, maxObjectBytes: maxObjectBytes}, nil
}

func (c *Cache) MaxObjectBytes() int64 { return c.maxObjectBytes }

func (c *Cache) paths(key string) (body, meta string) {
	sum := sha256.Sum256([]byte(key))
	base := hex.EncodeToString(sum[:])
	return filepath.Join(c.dir, base+".body"), filepath.Join(c.dir, base+".json")
}

func (c *Cache) Open(key string, ttl time.Duration, now time.Time) (*Entry, io.ReadCloser, bool) {
	if ttl <= 0 {
		return nil, nil, false
	}
	bodyPath, metaPath := c.paths(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, nil, false
	}
	var entry Entry
	if err := json.Unmarshal(metaBytes, &entry); err != nil || entry.Size < 0 || entry.Stored.IsZero() {
		c.removeLocked(bodyPath, metaPath)
		return nil, nil, false
	}
	if !now.Before(entry.Stored.Add(ttl)) {
		c.removeLocked(bodyPath, metaPath)
		return nil, nil, false
	}
	info, err := os.Stat(bodyPath)
	if err != nil || info.Size() != entry.Size {
		c.removeLocked(bodyPath, metaPath)
		return nil, nil, false
	}
	f, err := os.Open(bodyPath)
	if err != nil {
		c.removeLocked(bodyPath, metaPath)
		return nil, nil, false
	}
	_ = os.Chtimes(bodyPath, now, now)
	return &entry, f, true
}

func (c *Cache) Begin(key string, header http.Header) (*Writer, error) {
	tmp, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		return nil, err
	}
	h := make(http.Header, len(header))
	for k, v := range header {
		h[k] = append([]string(nil), v...)
	}
	return &Writer{
		cache:  c,
		key:    key,
		header: h,
		file:   tmp,
		tmp:    tmp.Name(),
	}, nil
}

func (w *Writer) Write(p []byte) (int, error) {
	if w.closed {
		return 0, ErrClosed
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *Writer) Commit() error {
	if w.closed {
		return ErrClosed
	}
	w.closed = true
	closeErr := w.file.Close()
	if closeErr != nil {
		_ = os.Remove(w.tmp)
		return closeErr
	}
	if w.size > w.cache.maxObjectBytes {
		_ = os.Remove(w.tmp)
		return ErrTooLarge
	}
	bodyPath, metaPath := w.cache.paths(w.key)
	metaBytes, err := json.Marshal(Entry{Header: w.header, Size: w.size, Stored: time.Now()})
	if err != nil {
		_ = os.Remove(w.tmp)
		return err
	}
	metaTmp, err := os.CreateTemp(w.cache.dir, ".meta-*")
	if err != nil {
		_ = os.Remove(w.tmp)
		return err
	}
	metaTmpName := metaTmp.Name()
	if _, err := metaTmp.Write(metaBytes); err != nil {
		metaTmp.Close()
		_ = os.Remove(metaTmpName)
		_ = os.Remove(w.tmp)
		return err
	}
	if err := metaTmp.Close(); err != nil {
		_ = os.Remove(metaTmpName)
		_ = os.Remove(w.tmp)
		return err
	}
	w.cache.mu.Lock()
	defer w.cache.mu.Unlock()
	if err := os.Rename(metaTmpName, metaPath); err != nil {
		_ = os.Remove(metaTmpName)
		_ = os.Remove(w.tmp)
		return err
	}
	if err := os.Rename(w.tmp, bodyPath); err != nil {
		_ = os.Remove(metaPath)
		_ = os.Remove(w.tmp)
		return err
	}
	w.cache.evictLocked()
	return nil
}

func (w *Writer) Abort() {
	if w.closed {
		return
	}
	w.closed = true
	_ = w.file.Close()
	_ = os.Remove(w.tmp)
}

func (c *Cache) removeLocked(bodyPath, metaPath string) {
	_ = os.Remove(bodyPath)
	_ = os.Remove(metaPath)
}

type evictEntry struct {
	body  string
	meta  string
	size  int64
	mtime time.Time
}

func (c *Cache) evictLocked() {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	var items []evictEntry
	var total int64
	for _, de := range entries {
		if de.IsDir() || filepath.Ext(de.Name()) != ".body" {
			continue
		}
		bodyPath := filepath.Join(c.dir, de.Name())
		info, err := de.Info()
		if err != nil {
			continue
		}
		metaPath := filepath.Join(c.dir, de.Name()[:len(de.Name())-len(".body")]+".json")
		items = append(items, evictEntry{body: bodyPath, meta: metaPath, size: info.Size(), mtime: info.ModTime()})
		total += info.Size()
	}
	if total <= c.maxBytes {
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mtime.Before(items[j].mtime) })
	for _, item := range items {
		if total <= c.maxBytes {
			break
		}
		c.removeLocked(item.body, item.meta)
		total -= item.size
	}
}
