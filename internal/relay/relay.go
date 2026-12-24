// Package relay orchestrates JSON response caching, SWR background refresh,
// request coalescing and upstream error fallback.
package relay

import (
	"context"
	"fmt"
	"sync"
	"time"

	"olytheaterrelay/internal/cache"
	"olytheaterrelay/internal/canonical"
	"olytheaterrelay/internal/upstream"
)

// Error codes surfaced to clients.
const (
	CodeRateLimited         = "ERR_RATE_LIMITED"
	CodeUpstreamUnavailable = "ERR_UPSTREAM_UNAVAILABLE"
	CodeNotFound            = "ERR_NOT_FOUND"
)

// Cache status values for the X-Oly-Cache response header.
const (
	CacheHitMem  = "HIT-MEM"
	CacheHitDisk = "HIT-DISK"
	CacheStale   = "STALE"
	CacheMiss    = "MISS"
	CacheBypass  = "BYPASS"
)

const negativeTTLSeconds = 5 * 60

// ServiceError is a structured upstream/cache failure.
type ServiceError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter int
}

func (e *ServiceError) Error() string { return e.Code + ": " + e.Message }

// Config configures a Service.
type Config struct {
	Cache           *cache.Store
	Upstream        *upstream.Client
	Now             func() time.Time
	PersistEnabled  bool
	UpstreamTimeout time.Duration
}

// Service serves canonical JSON requests.
type Service struct {
	cache           *cache.Store
	upstream        *upstream.Client
	now             func() time.Time
	persistEnabled  bool
	upstreamTimeout time.Duration

	sf         sfGroup
	refreshMu  sync.Mutex
	refreshing map[string]struct{}
}

// New creates a Service.
func New(cfg Config) *Service {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	timeout := cfg.UpstreamTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &Service{
		cache:           cfg.Cache,
		upstream:        cfg.Upstream,
		now:             now,
		persistEnabled:  cfg.PersistEnabled,
		upstreamTimeout: timeout,
		refreshing:      make(map[string]struct{}),
	}
}

// JSONResult is a successful response (possibly a negative 404 entry).
type JSONResult struct {
	Entry       *cache.Entry
	CacheStatus string
}

type fetchOutcome struct {
	entry *cache.Entry
	err   *ServiceError
}

// GetJSON resolves a canonical request through the cache and upstream.
func (s *Service) GetJSON(creq canonical.CanonicalRequest) (*JSONResult, *ServiceError) {
	res := s.cache.Get(creq.CacheKey)
	if res.Entry != nil {
		switch res.State {
		case cache.StateFresh:
			status := CacheHitMem
			if res.Source == "DISK" {
				status = CacheHitDisk
			}
			return &JSONResult{Entry: res.Entry, CacheStatus: status}, nil
		case cache.StateStale:
			s.refreshAsync(creq)
			return &JSONResult{Entry: res.Entry, CacheStatus: CacheStale}, nil
		}
	}

	out := s.sf.Do(creq.CacheKey, func() *fetchOutcome {
		return s.fetchAndStore(creq)
	})
	if out.err == nil {
		return &JSONResult{Entry: out.entry, CacheStatus: CacheMiss}, nil
	}
	// Stale-if-error: fall back to any expired entry we still hold.
	if res.Entry != nil {
		return &JSONResult{Entry: res.Entry, CacheStatus: CacheStale}, nil
	}
	return nil, out.err
}

func (s *Service) refreshAsync(creq canonical.CanonicalRequest) {
	s.refreshMu.Lock()
	if _, busy := s.refreshing[creq.CacheKey]; busy {
		s.refreshMu.Unlock()
		return
	}
	s.refreshing[creq.CacheKey] = struct{}{}
	s.refreshMu.Unlock()

	go func() {
		defer func() {
			s.refreshMu.Lock()
			delete(s.refreshing, creq.CacheKey)
			s.refreshMu.Unlock()
		}()
		s.sf.Do(creq.CacheKey, func() *fetchOutcome {
			return s.fetchAndStore(creq)
		})
	}()
}

func (s *Service) fetchAndStore(creq canonical.CanonicalRequest) *fetchOutcome {
	ctx, cancel := context.WithTimeout(context.Background(), s.upstreamTimeout)
	defer cancel()

	resp, err := s.upstream.FetchJSON(ctx, creq.UpstreamPath, creq.Query)
	if err != nil {
		if upstream.IsTimeout(err) {
			return &fetchOutcome{err: &ServiceError{
				Status:  504,
				Code:    CodeUpstreamUnavailable,
				Message: "Upstream TMDB timed out",
			}}
		}
		return &fetchOutcome{err: &ServiceError{
			Status:  502,
			Code:    CodeUpstreamUnavailable,
			Message: "Upstream TMDB unavailable",
		}}
	}

	now := s.now().Unix()
	switch {
	case resp.Status == 200:
		e := &cache.Entry{
			Key:         creq.CacheKey,
			Status:      200,
			Body:        resp.Body,
			ContentType: resp.ContentType,
			ETag:        resp.ETag,
			StoredAt:    now,
			FreshUntil:  now + creq.Policy.FreshSeconds,
			StaleUntil:  now + creq.Policy.StaleSeconds,
		}
		s.cache.Put(e, creq.Policy.Persist && s.persistEnabled)
		return &fetchOutcome{entry: e}

	case resp.Status == 404:
		e := &cache.Entry{
			Key:         creq.CacheKey,
			Status:      404,
			ContentType: "application/json; charset=utf-8",
			StoredAt:    now,
			FreshUntil:  now + negativeTTLSeconds,
			StaleUntil:  now + negativeTTLSeconds,
		}
		s.cache.Put(e, false)
		return &fetchOutcome{entry: e}

	case resp.Status == 429:
		return &fetchOutcome{err: &ServiceError{
			Status:     429,
			Code:       CodeRateLimited,
			Message:    "Upstream TMDB rate limited",
			RetryAfter: resp.RetryAfter,
		}}

	default:
		return &fetchOutcome{err: &ServiceError{
			Status:  502,
			Code:    CodeUpstreamUnavailable,
			Message: fmt.Sprintf("Upstream TMDB returned status %d", resp.Status),
		}}
	}
}

type sfGroup struct {
	mu sync.Mutex
	m  map[string]*sfCall
}

type sfCall struct {
	wg  sync.WaitGroup
	out *fetchOutcome
}

func (g *sfGroup) Do(key string, fn func() *fetchOutcome) *fetchOutcome {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*sfCall)
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.out
	}
	c := &sfCall{}
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	c.out = fn()
	c.wg.Done()

	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()
	return c.out
}
