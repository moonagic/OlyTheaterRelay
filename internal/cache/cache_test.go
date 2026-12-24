package cache

import (
	"os"
	"testing"
	"time"
)

func TestStoreFreshStaleExpiredAndEviction(t *testing.T) {
	now := time.Unix(1000, 0)
	s, err := New(Config{MemMaxBytes: 1000, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	e := &Entry{Key: "k1", Status: 200, Body: []byte(`{"ok":true}`), ContentType: "application/json", FreshUntil: 1100, StaleUntil: 1200}
	s.Put(e, false)

	got := s.Get("k1")
	if got.State != StateFresh || got.Source != "MEM" {
		t.Fatalf("got %+v", got)
	}
	now = time.Unix(1100, 0)
	if got := s.Get("k1"); got.State != StateStale {
		t.Fatalf("expected stale, got %+v", got.State)
	}
	now = time.Unix(1200, 0)
	if got := s.Get("k1"); got.State != StateExpired || got.Entry == nil {
		t.Fatalf("expected expired entry retained, got %+v", got)
	}

	// LRU eviction: memory cap holds two entries.
	now = time.Unix(1000, 0)
	s2, _ := New(Config{MemMaxBytes: 700, Now: func() time.Time { return now }})
	big := make([]byte, 200)
	s2.Put(&Entry{Key: "a", Body: big, FreshUntil: 2000, StaleUntil: 3000}, false)
	s2.Put(&Entry{Key: "b", Body: big, FreshUntil: 2000, StaleUntil: 3000}, false)
	// touch a so b becomes LRU
	s2.Get("a")
	s2.Put(&Entry{Key: "c", Body: big, FreshUntil: 2000, StaleUntil: 3000}, false)
	if got := s2.Get("b"); got.Entry != nil {
		t.Fatalf("expected b evicted, got %+v", got.Source)
	}
	if got := s2.Get("a"); got.Entry == nil {
		t.Fatal("expected a retained")
	}
	if got := s2.Get("c"); got.Entry == nil {
		t.Fatal("expected c retained")
	}
}

func TestStoreDiskPersistence(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	s, err := New(Config{MemMaxBytes: 1 << 20, DiskDir: dir, DiskMaxBytes: 1 << 20, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	s.Put(&Entry{Key: "persist", Status: 200, Body: []byte(`{"a":1}`), ContentType: "application/json", FreshUntil: 2000, StaleUntil: 3000}, true)
	s.Put(&Entry{Key: "memonly", Status: 200, Body: []byte(`{"b":2}`), ContentType: "application/json", FreshUntil: 2000, StaleUntil: 3000}, false)

	// New store simulating restart: disk index is rebuilt.
	s2, err := New(Config{MemMaxBytes: 1 << 20, DiskDir: dir, DiskMaxBytes: 1 << 20, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	got := s2.Get("persist")
	if got.Entry == nil || got.Source != "DISK" || got.State != StateFresh {
		t.Fatalf("expected DISK fresh hit, got %+v", got)
	}
	// Promoted into memory on second read.
	got = s2.Get("persist")
	if got.Source != "MEM" {
		t.Fatalf("expected MEM after promotion, got %s", got.Source)
	}
	if got := s2.Get("memonly"); got.Entry != nil {
		t.Fatal("expected mem-only entry to be gone after restart")
	}
}

func TestStoreDiskEvictionAndCorruptFiles(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	// Write a corrupt file first; startup must ignore it.
	if err := os.WriteFile(dir+"/deadbeef.json", []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, 400)
	s, err := New(Config{MemMaxBytes: 1 << 20, DiskDir: dir, DiskMaxBytes: 900, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	s.Put(&Entry{Key: "a", Body: body, FreshUntil: 2000, StaleUntil: 3000}, true)
	now = time.Unix(1001, 0)
	s.Put(&Entry{Key: "b", Body: body, FreshUntil: 2000, StaleUntil: 3000}, true)
	now = time.Unix(1002, 0)
	s.Put(&Entry{Key: "c", Body: body, FreshUntil: 2000, StaleUntil: 3000}, true)

	// Disk cap 900 cannot hold all three; oldest should be evicted.
	s2, _ := New(Config{MemMaxBytes: 1 << 20, DiskDir: dir, DiskMaxBytes: 900, Now: clock})
	if got := s2.Get("a"); got.Entry != nil {
		t.Fatal("expected oldest disk entry evicted")
	}
	if got := s2.Get("c"); got.Entry == nil {
		t.Fatal("expected newest disk entry retained")
	}
}
