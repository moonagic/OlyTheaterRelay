// Package imagecache implements the disk-backed image cache with a byte cap
// and least-recently-used eviction.
package imagecache

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type item struct {
	size     int64
	lastUsed int64
}

// Cache stores images under dir/{size}/{file}.
type Cache struct {
	mu       sync.Mutex
	dir      string
	maxBytes int64
	index    map[string]*item // "size/file" -> item
	total    int64
	now      func() time.Time
}

// New creates a Cache and indexes any existing files.
func New(dir string, maxBytes int64, now func() time.Time) (*Cache, error) {
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	c := &Cache{
		dir:      dir,
		maxBytes: maxBytes,
		index:    make(map[string]*item),
		now:      now,
	}
	c.scan()
	return c, nil
}

func (c *Cache) scan() {
	sizes, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	now := c.now().Unix()
	for _, sd := range sizes {
		if !sd.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(c.dir, sd.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || strings.HasPrefix(f.Name(), ".tmp-") {
				continue
			}
			info, err := f.Info()
			if err != nil {
				continue
			}
			key := sd.Name() + "/" + f.Name()
			c.index[key] = &item{size: info.Size(), lastUsed: now}
			c.total += info.Size()
		}
	}
}

func (c *Cache) path(key string) string {
	return filepath.Join(c.dir, filepath.FromSlash(key))
}

// Get returns the on-disk path for size/file and marks it recently used.
func (c *Cache) Get(size, file string) (string, bool) {
	key := size + "/" + file
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.index[key]
	if !ok {
		return "", false
	}
	p := c.path(key)
	if _, err := os.Stat(p); err != nil {
		delete(c.index, key)
		c.total -= it.size
		return "", false
	}
	it.lastUsed = c.now().Unix()
	return p, true
}

// TempFile creates a temporary file on the cache filesystem for streaming a
// download before committing it atomically.
func (c *Cache) TempFile() (*os.File, error) {
	return os.CreateTemp(c.dir, ".tmp-*")
}

// Commit moves a fully downloaded temp file into the cache. Files larger than
// the cache cap are discarded without error.
func (c *Cache) Commit(size, file, tmpPath string, sizeBytes int64) error {
	if sizeBytes > c.maxBytes {
		os.Remove(tmpPath)
		return nil
	}
	key := size + "/" + file
	dst := c.path(key)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		os.Remove(tmpPath)
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.index[key]; ok {
		c.total -= old.size
	}
	c.index[key] = &item{size: sizeBytes, lastUsed: c.now().Unix()}
	c.total += sizeBytes
	c.evictLocked(key)
	return nil
}

// PutBytes stores data directly (used by tests and small helpers).
func (c *Cache) PutBytes(size, file string, data []byte) error {
	tmp, err := c.TempFile()
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	return c.Commit(size, file, name, int64(len(data)))
}

func (c *Cache) evictLocked(protect string) {
	for c.total > c.maxBytes {
		var victimKey string
		var victim *item
		for k, it := range c.index {
			if k == protect {
				continue
			}
			if victim == nil || it.lastUsed < victim.lastUsed {
				victimKey, victim = k, it
			}
		}
		if victim == nil {
			return
		}
		os.Remove(c.path(victimKey))
		delete(c.index, victimKey)
		c.total -= victim.size
	}
}
