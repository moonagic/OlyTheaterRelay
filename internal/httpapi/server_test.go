package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"olytheaterrelay/internal/auth"
	"olytheaterrelay/internal/cache"
	"olytheaterrelay/internal/canonical"
	"olytheaterrelay/internal/imagecache"
	"olytheaterrelay/internal/ratelimit"
	"olytheaterrelay/internal/relay"
	"olytheaterrelay/internal/upstream"
)

var (
	testSecret = []byte("{{SECRET_6m4n2c5x}}")
	nonceSeq   atomic.Int64
)

func nextNonce() string {
	n := nonceSeq.Add(1)
	return fmt.Sprintf("7f4c9a12-3b6e-4d8a-9c21-%012x", n)
}

type envOptions struct {
	apiLimit        int
	imgLimit        int
	maxURL          int
	upstreamTimeout time.Duration
}

type testEnv struct {
	handler  http.Handler
	now      *time.Time
	clientID string
}

func newEnv(t *testing.T, upstreamHandler http.HandlerFunc, opt envOptions) *testEnv {
	t.Helper()
	upSrv := httptest.NewServer(upstreamHandler)
	t.Cleanup(upSrv.Close)

	now := time.Unix(1798115000, 0)
	clock := func() time.Time { return now }

	store, err := cache.New(cache.Config{MemMaxBytes: 1 << 20, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	timeout := opt.upstreamTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	up := upstream.New(upSrv.URL, upSrv.URL+"/t/p", "test-token", timeout)
	relaySvc := relay.New(relay.Config{
		Cache:           store,
		Upstream:        up,
		Now:             clock,
		PersistEnabled:  true,
		UpstreamTimeout: timeout,
	})
	imgCache, err := imagecache.New(t.TempDir(), 1<<20, clock)
	if err != nil {
		t.Fatal(err)
	}
	authn := auth.New(auth.Config{
		Keys:           []auth.Key{{ID: "v1", Secret: testSecret}},
		MaxSkewSeconds: 60,
		Now:            clock,
	})
	apiLimit := opt.apiLimit
	if apiLimit == 0 {
		apiLimit = 1000
	}
	imgLimit := opt.imgLimit
	if imgLimit == 0 {
		imgLimit = 1000
	}
	srv := New(Config{
		MaxURLLength: opt.maxURL,
		Now:          clock,
		Auth:         authn,
		APILimiter:   ratelimit.New(apiLimit, 60, clock),
		IMGLimiter:   ratelimit.New(imgLimit, 60, clock),
		Relay:        relaySvc,
		ImageCache:   imgCache,
		Upstream:     up,
	})
	return &testEnv{
		handler:  srv.Handler(),
		now:      &now,
		clientID: "2c1a9f00-1122-4333-8444-5566778899aa",
	}
}

func (e *testEnv) sign(r *http.Request, ts time.Time, nonce string) {
	if nonce == "" {
		nonce = nextNonce()
	}
	tsStr := strconv.FormatInt(ts.Unix(), 10)
	pairs, _ := canonical.ParseRawQuery(r.URL.RawQuery)
	sig := auth.Sign(testSecret, auth.CanonicalString(r.Method, r.URL.EscapedPath(), canonical.SignatureQuery(pairs), tsStr, nonce, e.clientID))
	r.Header.Set(auth.HeaderKeyID, "v1")
	r.Header.Set(auth.HeaderTimestamp, tsStr)
	r.Header.Set(auth.HeaderNonce, nonce)
	r.Header.Set(auth.HeaderClientID, e.clientID)
	r.Header.Set(auth.HeaderSignature, sig)
}

func (e *testEnv) get(target string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	e.sign(r, *e.now, "")
	return e.do(r)
}

func (e *testEnv) do(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, r)
	return w
}

type errorEnvelope struct {
	Error struct {
		Code       string `json:"code"`
		Message    string `json:"message"`
		ServerTime int64  `json:"serverTime"`
	} `json:"error"`
}

func decodeError(t *testing.T, w *httptest.ResponseRecorder) errorEnvelope {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid error JSON %q: %v", w.Body.String(), err)
	}
	return env
}

func TestHealthPortalAndAssets(t *testing.T) {
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) { t.Fatal("upstream must not be called") }, envOptions{})

	w := env.get("/health")
	if w.Code != 200 {
		t.Fatalf("health status = %d", w.Code)
	}
	var h map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if h["status"] != "ok" || int64(h["ts"].(float64)) != env.now.Unix() {
		t.Fatalf("unexpected health body: %v", h)
	}
	if w.Header().Get("X-Oly-Server-Time") != strconv.FormatInt(env.now.Unix(), 10) {
		t.Fatalf("missing server time header: %v", w.Header())
	}
	if w.Header().Get("X-Oly-Request-Id") == "" || w.Header().Get("X-Oly-Cache") != relay.CacheBypass {
		t.Fatalf("missing diagnostic headers: %v", w.Header())
	}

	w = env.get("/")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "OlyTheaterRelay") ||
		!strings.Contains(w.Body.String(), "This product uses the TMDB API") {
		t.Fatalf("portal response invalid: code=%d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("portal content type = %q", ct)
	}

	w = env.get("/assets/style.css")
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("css asset failed: code=%d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	w = env.get("/assets/app.js")
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("js asset failed: code=%d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	w = env.get("/assets/../server.go")
	if w.Code != 404 {
		t.Fatalf("unexpected asset should 404, got %d", w.Code)
	}
}

func TestMethodAndPathWhitelist(t *testing.T) {
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) { t.Fatal("upstream must not be called") }, envOptions{maxURL: 64})

	r := httptest.NewRequest(http.MethodPost, "/v1/tmdb/configuration", nil)
	w := env.do(r)
	if w.Code != 405 || w.Header().Get("Allow") != "GET" {
		t.Fatalf("POST should 405, got %d allow=%q", w.Code, w.Header().Get("Allow"))
	}

	w = env.get("/v1/unknown")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("unknown path should 403, got %d %s", w.Code, w.Body.String())
	}

	w = env.get("/v1/tmdb/movie/abc")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("invalid id should 403, got %d %s", w.Code, w.Body.String())
	}

	w = env.get("/v1/img/original/abcdefghij1234.jpg")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("original size should 403, got %d %s", w.Code, w.Body.String())
	}
	w = env.get("/v1/img/w342/../abcdefghij1234.jpg")
	if w.Code != 403 {
		t.Fatalf("traversal image path should 403, got %d", w.Code)
	}

	w = env.get("/v1/tmdb/movie/693134?query=" + strings.Repeat("a", 80))
	if w.Code != 414 || decodeError(t, w).Error.Code != CodeURLTooLong {
		t.Fatalf("long URL should 414, got %d %s", w.Code, w.Body.String())
	}
}

func TestAuthErrors(t *testing.T) {
	var calls atomic.Int32
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte(`{"ok":true}`))
	}, envOptions{})

	// Missing auth headers.
	r := httptest.NewRequest(http.MethodGet, "/v1/tmdb/configuration", nil)
	w := env.do(r)
	if w.Code != 401 || decodeError(t, w).Error.Code != auth.CodeInvalidSignature {
		t.Fatalf("missing auth should 401, got %d %s", w.Code, w.Body.String())
	}

	// Expired timestamp returns serverTime.
	r = httptest.NewRequest(http.MethodGet, "/v1/tmdb/configuration", nil)
	env.sign(r, env.now.Add(-61*time.Second), "")
	w = env.do(r)
	e := decodeError(t, w)
	if w.Code != 401 || e.Error.Code != auth.CodeTimestampExpired || e.Error.ServerTime != env.now.Unix() {
		t.Fatalf("expired timestamp: %d %+v", w.Code, e)
	}
	if w.Header().Get("X-Oly-Server-Time") != strconv.FormatInt(env.now.Unix(), 10) {
		t.Fatal("missing X-Oly-Server-Time on auth error")
	}

	// Replay: same nonce twice.
	nonce := nextNonce()
	r = httptest.NewRequest(http.MethodGet, "/v1/tmdb/configuration", nil)
	env.sign(r, *env.now, nonce)
	w = env.do(r)
	if w.Code != 200 {
		t.Fatalf("first signed request failed: %d %s", w.Code, w.Body.String())
	}
	r = httptest.NewRequest(http.MethodGet, "/v1/tmdb/configuration", nil)
	env.sign(r, *env.now, nonce)
	w = env.do(r)
	if w.Code != 401 || decodeError(t, w).Error.Code != auth.CodeNonceReplayed {
		t.Fatalf("replay should 401, got %d %s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d", calls.Load())
	}
}

func TestTMDBCacheHitAndLanguageBucketing(t *testing.T) {
	var calls atomic.Int32
	var gotPath, gotQuery, gotAuth string
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":693134,"title":"沙丘2"}`))
	}, envOptions{})

	w := env.get("/v1/tmdb/movie/693134?language=zh-Hans-CN&append_to_response=videos,credits&_=rand")
	if w.Code != 200 || w.Header().Get("X-Oly-Cache") != relay.CacheMiss {
		t.Fatalf("first request: %d %s cache=%s", w.Code, w.Body.String(), w.Header().Get("X-Oly-Cache"))
	}
	if gotPath != "/movie/693134" || gotAuth != "Bearer test-token" {
		t.Fatalf("upstream path=%q auth=%q", gotPath, gotAuth)
	}
	if gotQuery != "append_to_response=credits%2Cvideos&language=zh-CN" {
		t.Fatalf("upstream canonical query = %q", gotQuery)
	}
	if !strings.Contains(w.Body.String(), "沙丘2") {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}

	// Different language variant, parameter order and random param -> same cache key.
	w = env.get("/v1/tmdb/movie/693134?language=zh-CN&append_to_response=credits,videos&_=other")
	if w.Code != 200 || w.Header().Get("X-Oly-Cache") != relay.CacheHitMem {
		t.Fatalf("second request should hit cache: %d cache=%s", w.Code, w.Header().Get("X-Oly-Cache"))
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
}

func TestPersonDetailsAndCombinedCredits(t *testing.T) {
	var calls atomic.Int32
	var lastPath, lastQuery string
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/person/17419/combined_credits" {
			w.Write([]byte(`{"id":17419,"cast":[{"id":1396,"media_type":"tv"},{"id":49026,"media_type":"movie"}],"crew":[]}`))
			return
		}
		w.Write([]byte(`{"id":525,"combined_credits":{"cast":[{"id":1,"media_type":"movie"},{"id":2,"media_type":"tv"}],"crew":[]}}`))
	}, envOptions{})

	// Person detail with combined_credits.
	w := env.get("/v1/tmdb/person/17419?language=zh-CN&append_to_response=combined_credits")
	if w.Code != 200 || w.Header().Get("X-Oly-Cache") != relay.CacheMiss {
		t.Fatalf("person 17419 failed: %d cache=%s body=%s", w.Code, w.Header().Get("X-Oly-Cache"), w.Body.String())
	}
	if lastPath != "/person/17419" || lastQuery != "append_to_response=combined_credits&language=zh-CN" {
		t.Fatalf("upstream got path=%q query=%q", lastPath, lastQuery)
	}

	// Person detail with credits,combined_credits -> normalized & cached across order variations.
	w = env.get("/v1/tmdb/person/525?language=zh-CN&append_to_response=credits,combined_credits")
	if w.Code != 200 || w.Header().Get("X-Oly-Cache") != relay.CacheMiss {
		t.Fatalf("person 525 failed: %d cache=%s body=%s", w.Code, w.Header().Get("X-Oly-Cache"), w.Body.String())
	}
	if lastPath != "/person/525" || lastQuery != "append_to_response=combined_credits%2Ccredits&language=zh-CN" {
		t.Fatalf("upstream got path=%q query=%q", lastPath, lastQuery)
	}

	w = env.get("/v1/tmdb/person/525?append_to_response=combined_credits,credits,combined_credits&language=zh-Hans-CN")
	if w.Code != 200 || w.Header().Get("X-Oly-Cache") != relay.CacheHitMem {
		t.Fatalf("person 525 second request should hit cache: %d cache=%s", w.Code, w.Header().Get("X-Oly-Cache"))
	}

	// Dedicated /person/{id}/combined_credits route.
	w = env.get("/v1/tmdb/person/17419/combined_credits?language=zh-CN")
	if w.Code != 200 || w.Header().Get("X-Oly-Cache") != relay.CacheMiss {
		t.Fatalf("person combined_credits failed: %d cache=%s body=%s", w.Code, w.Header().Get("X-Oly-Cache"), w.Body.String())
	}
	if lastPath != "/person/17419/combined_credits" || lastQuery != "language=zh-CN" {
		t.Fatalf("upstream got path=%q query=%q", lastPath, lastQuery)
	}
	if !strings.Contains(w.Body.String(), `"media_type":"tv"`) || !strings.Contains(w.Body.String(), `"media_type":"movie"`) {
		t.Fatalf("unexpected combined_credits body: %s", w.Body.String())
	}

	w = env.get("/v1/tmdb/person/17419/combined_credits?language=zh-Hans")
	if w.Code != 200 || w.Header().Get("X-Oly-Cache") != relay.CacheHitMem {
		t.Fatalf("person combined_credits second request should hit cache: %d cache=%s", w.Code, w.Header().Get("X-Oly-Cache"))
	}
	if calls.Load() != 3 {
		t.Fatalf("upstream calls = %d, want 3", calls.Load())
	}

	// Disallowed person sub-route still returns 403.
	w = env.get("/v1/tmdb/person/17419/unknown")
	if w.Code != 403 || decodeError(t, w).Error.Code != CodePathNotAllowed {
		t.Fatalf("disallowed person sub-route should 403, got %d %s", w.Code, w.Body.String())
	}
}

func TestTMDBErrorsAndNegativeCache(t *testing.T) {
	var status atomic.Int32
	var calls atomic.Int32
	status.Store(404)
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if st := status.Load(); st == 429 {
			w.Header().Set("Retry-After", "12")
		}
		w.WriteHeader(int(status.Load()))
		w.Write([]byte(`{"status_code":34}`))
	}, envOptions{})

	w := env.get("/v1/tmdb/movie/999")
	if w.Code != 404 || w.Header().Get("X-Oly-Cache") != relay.CacheMiss {
		t.Fatalf("404 miss: %d cache=%s", w.Code, w.Header().Get("X-Oly-Cache"))
	}
	if e := decodeError(t, w); e.Error.Code != CodeNotFound {
		t.Fatalf("expected ERR_NOT_FOUND, got %+v", e)
	}
	w = env.get("/v1/tmdb/movie/999")
	if w.Code != 404 || w.Header().Get("X-Oly-Cache") != relay.CacheHitMem || calls.Load() != 1 {
		t.Fatalf("negative cache: %d cache=%s calls=%d", w.Code, w.Header().Get("X-Oly-Cache"), calls.Load())
	}

	// Upstream 429 -> 429 ERR_RATE_LIMITED + Retry-After.
	status.Store(429)
	w = env.get("/v1/tmdb/movie/1000")
	if w.Code != 429 || w.Header().Get("Retry-After") != "12" {
		t.Fatalf("429: code=%d retry=%q", w.Code, w.Header().Get("Retry-After"))
	}
	if e := decodeError(t, w); e.Error.Code != CodeRateLimited {
		t.Fatalf("expected ERR_RATE_LIMITED, got %+v", e)
	}

	// Upstream 500 -> 502 ERR_UPSTREAM_UNAVAILABLE.
	status.Store(500)
	w = env.get("/v1/tmdb/movie/1001")
	if w.Code != 502 || decodeError(t, w).Error.Code != CodeUpstreamUnavailable {
		t.Fatalf("500: %d %s", w.Code, w.Body.String())
	}
}

func TestRateLimit(t *testing.T) {
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	}, envOptions{apiLimit: 2})

	for i := 0; i < 2; i++ {
		w := env.get("/v1/tmdb/configuration")
		if w.Code != 200 {
			t.Fatalf("request %d should pass, got %d %s", i, w.Code, w.Body.String())
		}
	}
	w := env.get("/v1/tmdb/configuration")
	if w.Code != 429 || decodeError(t, w).Error.Code != CodeRateLimited {
		t.Fatalf("3rd request should be limited, got %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After header")
	}
}

func TestImageProxyCacheAndConditional(t *testing.T) {
	imgBytes := []byte("fake-image-payload-0123456789")
	var calls atomic.Int32
	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/t/p/w342/abcdefghij1234.jpg" {
			w.WriteHeader(404)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(imgBytes)
	}, envOptions{})

	w := env.get("/v1/img/w342/abcdefghij1234.jpg")
	if w.Code != 200 || w.Header().Get("X-Oly-Cache") != relay.CacheMiss {
		t.Fatalf("image miss: %d cache=%s", w.Code, w.Header().Get("X-Oly-Cache"))
	}
	if w.Body.String() != string(imgBytes) {
		t.Fatalf("image body mismatch: %q", w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "public, max-age=2592000, immutable" {
		t.Fatalf("cache-control = %q", w.Header().Get("Cache-Control"))
	}
	if w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("content-type = %q", w.Header().Get("Content-Type"))
	}
	etag := w.Header().Get("ETag")

	// Second request hits the disk cache; images skip nonce replay checks.
	r := httptest.NewRequest(http.MethodGet, "/v1/img/w342/abcdefghij1234.jpg", nil)
	env.sign(r, *env.now, nextNonce())
	w = env.do(r)
	if w.Code != 200 || w.Header().Get("X-Oly-Cache") != relay.CacheHitDisk || calls.Load() != 1 {
		t.Fatalf("image hit: %d cache=%s calls=%d", w.Code, w.Header().Get("X-Oly-Cache"), calls.Load())
	}

	// Conditional request returns 304.
	r = httptest.NewRequest(http.MethodGet, "/v1/img/w342/abcdefghij1234.jpg", nil)
	r.Header.Set("If-None-Match", etag)
	env.sign(r, *env.now, nextNonce())
	w = env.do(r)
	if w.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", w.Code)
	}

	// Missing image on upstream -> 404 JSON.
	w = env.get("/v1/img/w342/zzzzzzzzzz1234.jpg")
	if w.Code != 404 || decodeError(t, w).Error.Code != CodeNotFound {
		t.Fatalf("image 404: %d %s", w.Code, w.Body.String())
	}
}
