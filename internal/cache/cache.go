// Package cache implements the JSON response cache: an in-memory LRU (L1) with
// an optional disk-backed persistent tier (L2). Entries carry SWR metadata and
// are retained past their fresh window so callers can implement stale-if-error.
package cache

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Entry is a cached upstream JSON response.
type Entry struct {
	Key         string `json:"key"`
	Status      int    `json:"status"`
	Body        []byte `json:"body"`
	ContentType string `json:"contentType"`
	ETag        string `json:"etag,omitempty"`
	StoredAt    int64  `json:"storedAt"`
	FreshUntil  int64  `json:"freshUntil"`
	StaleUntil  int64  `json:"staleUntil"`
}

// State describes an entry's freshness relative to now.
type State int

const (
	StateMiss State = iota
	StateFresh
	StateStale
	StateExpired
)

// GetResult is returned by Store.Get.
type GetResult struct {
	Entry  *Entry
	State  State
	Source string // "MEM", "DISK", or ""
}

// Config configures a Store.
type Config struct {
	MemMaxBytes  int64
	DiskDir      string // empty disables the disk tier
	DiskMaxBytes int64
	Now          func() time.Time
}

type memItem struct {
	entry *Entry
	size  int64
}

type diskMeta struct {
	key        string
	hash       string
	size       int64
	lastUsed   int64
	staleUntil int64
}

// Store is a concurrency-safe two-tier cache.
type Store struct {
	mu       sync.Mutex
	mem      map[string]*list.Element
	lru      *list.List
	memBytes int64
	memMax   int64

	diskDir     string
	diskMax     int64
	diskIndex   map[string]*diskMeta // hash -> meta
	diskBytes   int64
	diskEnabled bool

	now func() time.Time
}

// New opens or creates a Store.
func New(cfg Config) (*Store, error) {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	if cfg.MemMaxBytes <= 0 {
		cfg.MemMaxBytes = 256 << 20
	}
	s := &Store{
		mem:       make(map[string]*list.Element),
		lru:       list.New(),
		memMax:    cfg.MemMaxBytes,
		diskDir:   cfg.DiskDir,
		diskMax:   cfg.DiskMaxBytes,
		diskIndex: make(map[string]*diskMeta),
		now:       now,
	}
	if cfg.DiskDir != "" && cfg.DiskMaxBytes > 0 {
		if err := os.MkdirAll(cfg.DiskDir, 0o755); err != nil {
			return nil, err
		}
		s.diskEnabled = true
		s.loadDiskIndex()
	}
	return s, nil
}

func (s *Store) loadDiskIndex() {
	entries, err := os.ReadDir(s.diskDir)
	if err != nil {
		return
	}
	now := s.now().Unix()
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		p := filepath.Join(s.diskDir, de.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var e Entry
		if err := json.Unmarshal(data, &e); err != nil || e.Key == "" {
			continue
		}
		hash := strings.TrimSuffix(de.Name(), ".json")
		info, err := de.Info()
		if err != nil {
			continue
		}
		s.diskIndex[hash] = &diskMeta{
			key:        e.Key,
			hash:       hash,
			size:       info.Size(),
			lastUsed:   now,
			staleUntil: e.StaleUntil,
		}
		s.diskBytes += info.Size()
	}
	s.evictDiskLocked(nil)
}

func stateOf(e *Entry, now int64) State {
	if now < e.FreshUntil {
		return StateFresh
	}
	if now < e.StaleUntil {
		return StateStale
	}
	return StateExpired
}

// Get looks up key in memory, then on disk. Expired entries are still returned
// (with StateExpired) so callers can fall back to them on upstream failure.
func (s *Store) Get(key string) GetResult {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().Unix()
	if el, ok := s.mem[key]; ok {
		s.lru.MoveToFront(el)
		e := el.Value.(*memItem).entry
		return GetResult{Entry: e, State: stateOf(e, now), Source: "MEM"}
	}
	if !s.diskEnabled {
		return GetResult{State: StateMiss}
	}
	hash := hashKey(key)
	meta, ok := s.diskIndex[hash]
	if !ok {
		return GetResult{State: StateMiss}
	}
	p := filepath.Join(s.diskDir, hash+".json")
	data, err := os.ReadFile(p)
	if err != nil {
		delete(s.diskIndex, hash)
		s.diskBytes -= meta.size
		return GetResult{State: StateMiss}
	}
	var e Entry
	if err := json.Unmarshal(data, &e); err != nil || e.Key != key {
		delete(s.diskIndex, hash)
		s.diskBytes -= meta.size
		return GetResult{State: StateMiss}
	}
	meta.lastUsed = now
	s.insertMemLocked(&e)
	return GetResult{Entry: &e, State: stateOf(&e, now), Source: "DISK"}
}

// Put stores an entry in memory and, when persist is true, on disk.
func (s *Store) Put(e *Entry, persist bool) {
	if e == nil || e.Key == "" {
		return
	}
	now := s.now().Unix()
	if e.StoredAt == 0 {
		e.StoredAt = now
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.insertMemLocked(e)

	if !persist || !s.diskEnabled {
		return
	}
	data, err := json.Marshal(e)
	if err != nil {
		return
	}
	if int64(len(data)) > s.diskMax {
		return
	}
	hash := hashKey(e.Key)
	tmp, err := os.CreateTemp(s.diskDir, ".tmp-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return
	}
	finalPath := filepath.Join(s.diskDir, hash+".json")
	if err := os.Rename(tmpName, finalPath); err != nil {
		os.Remove(tmpName)
		return
	}

	if old, ok := s.diskIndex[hash]; ok {
		s.diskBytes -= old.size
	}
	size := int64(len(data))
	s.diskIndex[hash] = &diskMeta{
		key:        e.Key,
		hash:       hash,
		size:       size,
		lastUsed:   now,
		staleUntil: e.StaleUntil,
	}
	s.diskBytes += size
	s.evictDiskLocked(map[string]bool{hash: true})
}

func (s *Store) insertMemLocked(e *Entry) {
	size := int64(len(e.Key) + len(e.Body) + len(e.ContentType) + len(e.ETag) + 128)
	if el, ok := s.mem[e.Key]; ok {
		old := el.Value.(*memItem)
		s.memBytes -= old.size
		old.entry = e
		old.size = size
		s.memBytes += size
		s.lru.MoveToFront(el)
	} else {
		if size > s.memMax {
			return
		}
		el := s.lru.PushFront(&memItem{entry: e, size: size})
		s.mem[e.Key] = el
		s.memBytes += size
	}
	for s.memBytes > s.memMax && s.lru.Len() > 1 {
		back := s.lru.Back()
		item := back.Value.(*memItem)
		s.lru.Remove(back)
		delete(s.mem, item.entry.Key)
		s.memBytes -= item.size
	}
}

func (s *Store) evictDiskLocked(protect map[string]bool) {
	for s.diskBytes > s.diskMax {
		var victim *diskMeta
		for _, m := range s.diskIndex {
			if protect != nil && protect[m.hash] {
				continue
			}
			if victim == nil || m.lastUsed < victim.lastUsed {
				victim = m
			}
		}
		if victim == nil {
			return
		}
		os.Remove(filepath.Join(s.diskDir, victim.hash+".json"))
		delete(s.diskIndex, victim.hash)
		s.diskBytes -= victim.size
	}
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}
