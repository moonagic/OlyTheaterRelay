package auth

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"olytheaterrelay/internal/canonical"
)

var (
	secretCurrent  = []byte("test-secret-current-0123456789abcdef")
	secretPrevious = []byte("test-secret-previous-fedcba9876543210")
)

func newTestAuth(now *time.Time) *Authenticator {
	return New(Config{
		Keys: []Key{
			{ID: "v1", Secret: secretCurrent},
			{ID: "v0", Secret: secretPrevious},
		},
		MaxSkewSeconds: 60,
		Now:            func() time.Time { return *now },
	})
}

func signedRequest(t *testing.T, now time.Time, method, target, keyID string, secret []byte, nonce, clientID string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	ts := now.Unix()
	pairs, err := canonical.ParseRawQuery(r.URL.RawQuery)
	if err != nil {
		t.Fatal(err)
	}
	path := r.URL.EscapedPath()
	sig := Sign(secret, CanonicalString(method, path, canonical.SignatureQuery(pairs), tsString(ts), nonce, clientID))
	r.Header.Set(HeaderKeyID, keyID)
	r.Header.Set(HeaderTimestamp, tsString(ts))
	r.Header.Set(HeaderNonce, nonce)
	r.Header.Set(HeaderClientID, clientID)
	r.Header.Set(HeaderSignature, sig)
	return r
}

func tsString(ts int64) string {
	return strconv.FormatInt(ts, 10)
}

func TestVerifySuccessAndReplay(t *testing.T) {
	now := time.Unix(1798115000, 0)
	a := newTestAuth(&now)
	req := signedRequest(t, now, "GET", "/v1/tmdb/movie/693134?language=zh-CN&page=1", "v1", secretCurrent, "7f4c9a12-3b6e-4d8a-9c21-8a1f2e3b4c5d", "2c1a9f00-1122-4333-8444-5566778899aa")
	cid, aerr := a.Verify(req, true)
	if aerr != nil {
		t.Fatalf("unexpected error: %+v", aerr)
	}
	if cid != "2c1a9f00-1122-4333-8444-5566778899aa" {
		t.Fatalf("client id = %q", cid)
	}
	// Replay the same nonce.
	_, aerr = a.Verify(req, true)
	if aerr == nil || aerr.Code != CodeNonceReplayed {
		t.Fatalf("expected replay error, got %+v", aerr)
	}
}

func TestVerifyPreviousKeyAndImageNoNonce(t *testing.T) {
	now := time.Unix(1798115000, 0)
	a := newTestAuth(&now)
	req := signedRequest(t, now, "GET", "/v1/img/w342/abc1234567890.jpg", "v0", secretPrevious, "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d", "2c1a9f00-1122-4333-8444-5566778899aa")
	if _, aerr := a.Verify(req, false); aerr != nil {
		t.Fatalf("unexpected error: %+v", aerr)
	}
	// Image requests skip nonce replay checks.
	if _, aerr := a.Verify(req, false); aerr != nil {
		t.Fatalf("expected repeat without nonce check to pass, got %+v", aerr)
	}
}

func TestVerifyFailures(t *testing.T) {
	now := time.Unix(1798115000, 0)
	a := newTestAuth(&now)
	client := "2c1a9f00-1122-4333-8444-5566778899aa"
	nonce := "7f4c9a12-3b6e-4d8a-9c21-8a1f2e3b4c5d"

	t.Run("missing header", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/v1/tmdb/configuration", nil)
		_, aerr := a.Verify(req, true)
		if aerr == nil || aerr.Code != CodeInvalidSignature {
			t.Fatalf("got %+v", aerr)
		}
	})

	t.Run("tampered path", func(t *testing.T) {
		req := signedRequest(t, now, "GET", "/v1/tmdb/movie/693134", "v1", secretCurrent, nonce, client)
		req.URL.Path = "/v1/tmdb/movie/693135"
		req.URL.RawPath = "/v1/tmdb/movie/693135"
		_, aerr := a.Verify(req, true)
		if aerr == nil || aerr.Code != CodeInvalidSignature {
			t.Fatalf("got %+v", aerr)
		}
	})

	t.Run("tampered query", func(t *testing.T) {
		req := signedRequest(t, now, "GET", "/v1/tmdb/search/multi?query=dune", "v1", secretCurrent, nonce, client)
		req.URL.RawQuery = "query=other"
		_, aerr := a.Verify(req, true)
		if aerr == nil || aerr.Code != CodeInvalidSignature {
			t.Fatalf("got %+v", aerr)
		}
	})

	t.Run("wrong secret", func(t *testing.T) {
		req := signedRequest(t, now, "GET", "/v1/tmdb/configuration", "v1", secretPrevious, nonce, client)
		_, aerr := a.Verify(req, true)
		if aerr == nil || aerr.Code != CodeInvalidSignature {
			t.Fatalf("got %+v", aerr)
		}
	})

	t.Run("unknown key id", func(t *testing.T) {
		req := signedRequest(t, now, "GET", "/v1/tmdb/configuration", "v9", secretCurrent, nonce, client)
		_, aerr := a.Verify(req, true)
		if aerr == nil || aerr.Code != CodeInvalidSignature {
			t.Fatalf("got %+v", aerr)
		}
	})

	t.Run("expired timestamp", func(t *testing.T) {
		old := now.Add(-61 * time.Second)
		req := signedRequest(t, old, "GET", "/v1/tmdb/configuration", "v1", secretCurrent, nonce, client)
		_, aerr := a.Verify(req, true)
		if aerr == nil || aerr.Code != CodeTimestampExpired || aerr.ServerTime != now.Unix() {
			t.Fatalf("got %+v", aerr)
		}
	})

	t.Run("bad nonce format", func(t *testing.T) {
		req := signedRequest(t, now, "GET", "/v1/tmdb/configuration", "v1", secretCurrent, "short", client)
		_, aerr := a.Verify(req, true)
		if aerr == nil || aerr.Code != CodeInvalidSignature {
			t.Fatalf("got %+v", aerr)
		}
	})
}

func TestNonceExpiryAndPerClient(t *testing.T) {
	now := time.Unix(1798115000, 0)
	a := newTestAuth(&now)
	clientA := "2c1a9f00-1122-4333-8444-5566778899aa"
	clientB := "3d2b8e11-2233-4444-8555-6677889900bb"
	nonce := "7f4c9a12-3b6e-4d8a-9c21-8a1f2e3b4c5d"

	reqA := signedRequest(t, now, "GET", "/v1/tmdb/configuration", "v1", secretCurrent, nonce, clientA)
	if _, aerr := a.Verify(reqA, true); aerr != nil {
		t.Fatal(aerr)
	}
	// Same nonce with a different client id is allowed.
	reqB := signedRequest(t, now, "GET", "/v1/tmdb/configuration", "v1", secretCurrent, nonce, clientB)
	if _, aerr := a.Verify(reqB, true); aerr != nil {
		t.Fatal(aerr)
	}
	// After 2 * skew seconds the nonce expires and can be reused.
	now = now.Add(121 * time.Second)
	reqA2 := signedRequest(t, now, "GET", "/v1/tmdb/configuration", "v1", secretCurrent, nonce, clientA)
	if _, aerr := a.Verify(reqA2, true); aerr != nil {
		t.Fatal(aerr)
	}
}
