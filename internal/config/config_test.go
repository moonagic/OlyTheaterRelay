package config

import (
	"os"
	"path/filepath"
	"testing"
)

func lookupFrom(m map[string]string) LookupFunc {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestFromLookupDefaultsAndRequired(t *testing.T) {
	_, err := FromLookup(lookupFrom(map[string]string{}))
	if err == nil {
		t.Fatal("expected error when required secrets missing")
	}

	cfg, err := FromLookup(lookupFrom(map[string]string{
		"TMDB_READ_ACCESS_TOKEN": "tok",
		"SIGNING_SECRET_CURRENT": "sec",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":8787" || cfg.DataDir != "./data" || cfg.SigningKeyIDCurrent != "v1" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.MaxTimestampSkewSeconds != 60 || cfg.RateLimitAPI != 120 || cfg.RateLimitIMG != 300 {
		t.Fatalf("unexpected numeric defaults: %+v", cfg)
	}
	if cfg.KVCacheEnabled != true || cfg.ImageCacheMaxBytes != 2<<30 {
		t.Fatalf("unexpected cache defaults: %+v", cfg)
	}

	cfg, err = FromLookup(lookupFrom(map[string]string{
		"TMDB_READ_ACCESS_TOKEN":  "tok",
		"SIGNING_SECRET_CURRENT":  "sec",
		"SIGNING_SECRET_PREVIOUS": "old",
		"KV_CACHE_ENABLED":        "false",
		"TRUST_PROXY":             "true",
		"RATE_LIMIT_API":          "50",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SigningKeyIDPrevious != "v0" || cfg.KVCacheEnabled || !cfg.TrustProxy || cfg.RateLimitAPI != 50 {
		t.Fatalf("unexpected overrides: %+v", cfg)
	}

	if _, err := FromLookup(lookupFrom(map[string]string{
		"TMDB_READ_ACCESS_TOKEN":  "tok",
		"SIGNING_SECRET_CURRENT":  "sec",
		"SIGNING_SECRET_PREVIOUS": "old",
		"SIGNING_KEY_ID_PREVIOUS": "v1",
	})); err == nil {
		t.Fatal("expected error when previous key id equals current")
	}
}

func TestLoadEnvFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".env")
	content := "# comment\nexport FOO_TEST=\"bar baz\"\nQUOTED_TEST='single'\nPLAIN_TEST=plain\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAIN_TEST", "preexisting")
	if err := LoadEnvFile(p); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("FOO_TEST"); got != "bar baz" {
		t.Fatalf("FOO_TEST = %q", got)
	}
	if got := os.Getenv("QUOTED_TEST"); got != "single" {
		t.Fatalf("QUOTED_TEST = %q", got)
	}
	if got := os.Getenv("PLAIN_TEST"); got != "preexisting" {
		t.Fatalf("PLAIN_TEST must not be overridden, got %q", got)
	}
	if err := LoadEnvFile(filepath.Join(dir, "missing.env")); err != nil {
		t.Fatalf("missing file should be ignored: %v", err)
	}
}
