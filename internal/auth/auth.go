// Package auth implements HMAC-SHA256 request signature verification with a
// timestamp window and single-use nonce replay protection.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"olytheaterrelay/internal/canonical"
)

const (
	HeaderKeyID     = "X-Oly-Key-Id"
	HeaderTimestamp = "X-Oly-Timestamp"
	HeaderNonce     = "X-Oly-Nonce"
	HeaderClientID  = "X-Oly-Client-Id"
	HeaderSignature = "X-Oly-Signature"
)

// Error codes returned to clients.
const (
	CodeTimestampExpired = "ERR_TIMESTAMP_EXPIRED"
	CodeNonceReplayed    = "ERR_NONCE_REPLAYED"
	CodeInvalidSignature = "ERR_INVALID_SIGNATURE"
)

var (
	clientIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	nonceRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
)

// Key is one signing key version.
type Key struct {
	ID     string
	Secret []byte
}

// Config configures an Authenticator.
type Config struct {
	Keys           []Key
	MaxSkewSeconds int64
	Now            func() time.Time
	NonceMax       int
}

// AuthError is a structured authentication failure.
type AuthError struct {
	Code       string
	Message    string
	ServerTime int64
}

func (e *AuthError) Error() string { return e.Code + ": " + e.Message }

// Authenticator verifies signed requests and guards against nonce replay.
type Authenticator struct {
	keys    map[string][]byte
	maxSkew int64
	now     func() time.Time
	nonces  *NonceGuard
}

// New creates an Authenticator.
func New(cfg Config) *Authenticator {
	keys := make(map[string][]byte, len(cfg.Keys))
	for _, k := range cfg.Keys {
		if k.ID != "" && len(k.Secret) > 0 {
			keys[k.ID] = k.Secret
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	maxSkew := cfg.MaxSkewSeconds
	if maxSkew <= 0 {
		maxSkew = 60
	}
	maxNonce := cfg.NonceMax
	if maxNonce <= 0 {
		maxNonce = 500_000
	}
	return &Authenticator{
		keys:    keys,
		maxSkew: maxSkew,
		now:     now,
		nonces:  &NonceGuard{seen: make(map[string]int64), maxEntries: maxNonce, now: now},
	}
}

// Verify checks a request's signature. When requireNonce is true the nonce is
// recorded and a replay is rejected; when false (image routes) only the
// timestamp window and signature are validated.
func (a *Authenticator) Verify(r *http.Request, requireNonce bool) (string, *AuthError) {
	now := a.now().Unix()

	keyID := r.Header.Get(HeaderKeyID)
	tsStr := r.Header.Get(HeaderTimestamp)
	nonce := r.Header.Get(HeaderNonce)
	clientID := r.Header.Get(HeaderClientID)
	sigStr := r.Header.Get(HeaderSignature)

	if keyID == "" || tsStr == "" || nonce == "" || clientID == "" || sigStr == "" {
		return "", &AuthError{Code: CodeInvalidSignature, Message: "Missing authentication headers", ServerTime: now}
	}
	if !clientIDRe.MatchString(clientID) {
		return "", &AuthError{Code: CodeInvalidSignature, Message: "Invalid client id", ServerTime: now}
	}
	if !nonceRe.MatchString(nonce) {
		return "", &AuthError{Code: CodeInvalidSignature, Message: "Invalid nonce format", ServerTime: now}
	}

	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return "", &AuthError{Code: CodeInvalidSignature, Message: "Invalid timestamp", ServerTime: now}
	}
	diff := now - ts
	if diff < 0 {
		diff = -diff
	}
	if diff > a.maxSkew {
		return "", &AuthError{Code: CodeTimestampExpired, Message: "Request timestamp outside allowed window", ServerTime: now}
	}

	secret, ok := a.keys[keyID]
	if !ok {
		return "", &AuthError{Code: CodeInvalidSignature, Message: "Unknown key id", ServerTime: now}
	}

	pairs, err := canonical.ParseRawQuery(r.URL.RawQuery)
	if err != nil {
		return "", &AuthError{Code: CodeInvalidSignature, Message: "Invalid query encoding", ServerTime: now}
	}
	path := r.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	canonicalStr := CanonicalString(strings.ToUpper(r.Method), path, canonical.SignatureQuery(pairs), tsStr, nonce, clientID)

	sig, err := decodeSignature(sigStr)
	if err != nil {
		return "", &AuthError{Code: CodeInvalidSignature, Message: "Invalid signature encoding", ServerTime: now}
	}
	expected := computeMAC(secret, canonicalStr)
	if !hmac.Equal(expected, sig) {
		return "", &AuthError{Code: CodeInvalidSignature, Message: "Signature mismatch", ServerTime: now}
	}

	if requireNonce {
		if a.nonces.CheckAndStore(clientID+":"+nonce, now, 2*a.maxSkew) {
			return "", &AuthError{Code: CodeNonceReplayed, Message: "Nonce already used", ServerTime: now}
		}
	}
	return clientID, nil
}

// CanonicalString builds the string-to-sign defined in CLIENT_INTEGRATION.md.
func CanonicalString(method, path, sortedQuery, timestamp, nonce, clientID string) string {
	return method + "\n" + path + "\n" + sortedQuery + "\n" + timestamp + "\n" + nonce + "\n" + clientID
}

func computeMAC(secret []byte, payload string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// Sign returns the base64url (unpadded) HMAC-SHA256 signature of payload.
func Sign(secret []byte, payload string) string {
	return base64.RawURLEncoding.EncodeToString(computeMAC(secret, payload))
}

func decodeSignature(s string) ([]byte, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

// NonceGuard is an in-process single-use nonce store with expiry.
type NonceGuard struct {
	mu         sync.Mutex
	seen       map[string]int64 // key -> expiresAt (unix seconds)
	maxEntries int
	ops        int
	now        func() time.Time
}

// CheckAndStore atomically checks whether key was already used and records it.
// It returns true when key is a replay.
func (g *NonceGuard) CheckAndStore(key string, now int64, ttlSeconds int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	if exp, ok := g.seen[key]; ok && exp > now {
		return true
	}
	g.ops++
	if g.ops%512 == 0 || len(g.seen) >= g.maxEntries {
		g.cleanupLocked(now)
	}
	if len(g.seen) >= g.maxEntries {
		// Evict the entry closest to expiry to bound memory.
		var oldestKey string
		var oldestExp int64
		first := true
		for k, exp := range g.seen {
			if first || exp < oldestExp {
				oldestKey, oldestExp, first = k, exp, false
			}
		}
		delete(g.seen, oldestKey)
	}
	g.seen[key] = now + ttlSeconds
	return false
}

func (g *NonceGuard) cleanupLocked(now int64) {
	for k, exp := range g.seen {
		if exp <= now {
			delete(g.seen, k)
		}
	}
}
