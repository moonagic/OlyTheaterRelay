package imagecache

import (
	"bytes"
	"os"
	"testing"
	"time"
)

func TestImageCachePutGetAndRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1000, 0)
	c, err := New(dir, 1<<20, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("fake-jpeg-bytes")
	if err := c.PutBytes("w342", "abc1234567890.jpg", data); err != nil {
		t.Fatal(err)
	}
	p, ok := c.Get("w342", "abc1234567890.jpg")
	if !ok {
		t.Fatal("expected cache hit")
	}
	got, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("unexpected file content: %v", err)
	}

	// Restart: index rebuilt from disk.
	c2, err := New(dir, 1<<20, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c2.Get("w342", "abc1234567890.jpg"); !ok {
		t.Fatal("expected index rebuilt after restart")
	}
}

func TestImageCacheLRUEviction(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1000, 0)
	c, err := New(dir, 25, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	// Each entry is 10 bytes; cache cap holds two.
	if err := c.PutBytes("w185", "aaaaaaaaaa.jpg", make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	now = time.Unix(1001, 0)
	if err := c.PutBytes("w185", "bbbbbbbbbb.jpg", make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	now = time.Unix(1002, 0)
	// Touch first entry so second becomes LRU.
	if _, ok := c.Get("w185", "aaaaaaaaaa.jpg"); !ok {
		t.Fatal("expected first entry")
	}
	now = time.Unix(1003, 0)
	if err := c.PutBytes("w185", "cccccccccc.jpg", make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Get("w185", "bbbbbbbbbb.jpg"); ok {
		t.Fatal("expected bbb evicted")
	}
	if _, ok := c.Get("w185", "aaaaaaaaaa.jpg"); !ok {
		t.Fatal("expected aaa retained")
	}
	if _, ok := c.Get("w185", "cccccccccc.jpg"); !ok {
		t.Fatal("expected ccc retained")
	}
}

func TestImageCacheOversizedSkipped(t *testing.T) {
	dir := t.TempDir()
	c, err := New(dir, 5, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.PutBytes("w500", "toolarge12345.jpg", make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Get("w500", "toolarge12345.jpg"); ok {
		t.Fatal("oversized image must not be cached")
	}
}
