package relay

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"olytheaterrelay/internal/cache"
	"olytheaterrelay/internal/canonical"
	"olytheaterrelay/internal/upstream"
)

func testCanonical(t *testing.T, rawQuery string) canonical.CanonicalRequest {
	t.Helper()
	r, ok := canonical.ResolveTMDB("/v1/tmdb/movie/693134")
	if !ok {
		t.Fatal("route not resolved")
	}
	c, err := canonical.Canonicalize(r, "/v1/tmdb/movie/693134", rawQuery)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newService(t *testing.T, handler http.HandlerFunc, now *time.Time, timeout time.Duration) *Service {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	store, err := cache.New(cache.Config{MemMaxBytes: 1 << 20, Now: func() time.Time { return *now }})
	if err != nil {
		t.Fatal(err)
	}
	up := upstream.New(srv.URL, srv.URL, "tok", timeout)
	return New(Config{
		Cache:           store,
		Upstream:        up,
		Now:             func() time.Time { return *now },
		PersistEnabled:  true,
		UpstreamTimeout: timeout,
	})
}

func TestGetJSONHitAndSWRRefresh(t *testing.T) {
	var count atomic.Int32
	now := time.Unix(10000, 0)
	svc := newService(t, func(w http.ResponseWriter, r *http.Request) {
		n := count.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.Write([]byte(`{"v":1}`))
		} else {
			w.Write([]byte(`{"v":2}`))
		}
	}, &now, 2*time.Second)

	creq := testCanonical(t, "")
	res, serr := svc.GetJSON(creq)
	if serr != nil {
		t.Fatal(serr)
	}
	if res.CacheStatus != CacheMiss || string(res.Entry.Body) != `{"v":1}` {
		t.Fatalf("unexpected first result: %+v %s", res.CacheStatus, res.Entry.Body)
	}
	res, _ = svc.GetJSON(creq)
	if res.CacheStatus != CacheHitMem || count.Load() != 1 {
		t.Fatalf("expected HIT-MEM with 1 upstream call, got %s count=%d", res.CacheStatus, count.Load())
	}

	// Move into the stale window (fresh = 24h, stale = 7d12h).
	now = now.Add(25 * time.Hour)
	res, _ = svc.GetJSON(creq)
	if res.CacheStatus != CacheStale || string(res.Entry.Body) != `{"v":1}` {
		t.Fatalf("expected STALE with old body, got %s %s", res.CacheStatus, res.Entry.Body)
	}
	// Wait for background refresh.
	deadline := time.Now().Add(2 * time.Second)
	for count.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if count.Load() != 2 {
		t.Fatalf("expected background refresh, count=%d", count.Load())
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		res, _ = svc.GetJSON(creq)
		if string(res.Entry.Body) == `{"v":2}` {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if string(res.Entry.Body) != `{"v":2}` || res.CacheStatus != CacheHitMem {
		t.Fatalf("expected refreshed HIT-MEM, got %s %s", res.CacheStatus, res.Entry.Body)
	}
}

func TestGetJSONStaleIfErrorAndErrors(t *testing.T) {
	var status atomic.Int32
	var retryAfter atomic.Value
	status.Store(200)
	now := time.Unix(10000, 0)
	svc := newService(t, func(w http.ResponseWriter, r *http.Request) {
		if st := status.Load(); st != 200 {
			if ra, ok := retryAfter.Load().(string); ok {
				w.Header().Set("Retry-After", ra)
			}
			w.WriteHeader(int(st))
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}, &now, 2*time.Second)

	creq := testCanonical(t, "")
	if _, serr := svc.GetJSON(creq); serr != nil {
		t.Fatal(serr)
	}

	// Expire beyond the hard stale window, then fail upstream -> stale-if-error.
	now = now.Add(8 * 24 * time.Hour)
	status.Store(500)
	res, serr := svc.GetJSON(creq)
	if serr != nil {
		t.Fatalf("expected stale-if-error fallback, got %+v", serr)
	}
	if res.CacheStatus != CacheStale || string(res.Entry.Body) != `{"ok":true}` {
		t.Fatalf("unexpected fallback: %+v", res)
	}

	// A cache miss with upstream 500 returns 502.
	other := testCanonical(t, "language=zh-CN")
	_, serr = svc.GetJSON(other)
	if serr == nil || serr.Status != 502 || serr.Code != CodeUpstreamUnavailable {
		t.Fatalf("expected 502, got %+v", serr)
	}

	// Upstream 429 propagates Retry-After.
	status.Store(429)
	retryAfter.Store("9")
	other2 := testCanonical(t, "language=ja-JP")
	_, serr = svc.GetJSON(other2)
	if serr == nil || serr.Status != 429 || serr.Code != CodeRateLimited || serr.RetryAfter != 9 {
		t.Fatalf("expected 429 with retry 9, got %+v", serr)
	}
}

func TestGetJSONNegativeCacheAndTimeout(t *testing.T) {
	var count atomic.Int32
	now := time.Unix(10000, 0)
	svc := newService(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("language") == "ja-JP" {
			time.Sleep(300 * time.Millisecond)
			w.WriteHeader(200)
			return
		}
		count.Add(1)
		w.WriteHeader(404)
		w.Write([]byte(`{"status_code":34}`))
	}, &now, 100*time.Millisecond)

	creq := testCanonical(t, "")
	res, serr := svc.GetJSON(creq)
	if serr != nil {
		t.Fatal(serr)
	}
	if res.Entry.Status != 404 || res.CacheStatus != CacheMiss {
		t.Fatalf("expected 404 MISS, got %+v", res)
	}
	res, _ = svc.GetJSON(creq)
	if res.CacheStatus != CacheHitMem || res.Entry.Status != 404 || count.Load() != 1 {
		t.Fatalf("expected negative cache hit, got %s count=%d", res.CacheStatus, count.Load())
	}

	// Timeout maps to 504.
	slow := testCanonical(t, "language=ja-JP")
	_, serr = svc.GetJSON(slow)
	if serr == nil || serr.Status != 504 || serr.Code != CodeUpstreamUnavailable {
		t.Fatalf("expected 504, got %+v", serr)
	}
}

func TestGetJSONSingleflight(t *testing.T) {
	var count atomic.Int32
	now := time.Unix(10000, 0)
	svc := newService(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		time.Sleep(50 * time.Millisecond)
		w.Write([]byte(`{"ok":true}`))
	}, &now, 2*time.Second)

	creq := testCanonical(t, "")
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, serr := svc.GetJSON(creq)
			if serr != nil || res.Entry == nil {
				t.Errorf("unexpected failure: %+v %+v", res, serr)
			}
		}()
	}
	wg.Wait()
	if count.Load() != 1 {
		t.Fatalf("expected single upstream call, got %d", count.Load())
	}
}
