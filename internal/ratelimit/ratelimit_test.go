package ratelimit

import (
	"testing"
	"time"
)

func TestLimiterAllowAndReset(t *testing.T) {
	now := time.Unix(1000, 0)
	l := New(2, 60, func() time.Time { return now })

	if ok, _ := l.Allow("ip:1"); !ok {
		t.Fatal("1st should pass")
	}
	if ok, _ := l.Allow("ip:1"); !ok {
		t.Fatal("2nd should pass")
	}
	if ok, retry := l.Allow("ip:1"); ok || retry <= 0 || retry > 60 {
		t.Fatalf("3rd should be denied with retry in 1..60, got ok=%v retry=%d", ok, retry)
	}
	// Other keys are independent.
	if ok, _ := l.Allow("ip:2"); !ok {
		t.Fatal("other key should pass")
	}
	// Window reset.
	now = now.Add(60 * time.Second)
	if ok, _ := l.Allow("ip:1"); !ok {
		t.Fatal("after window reset should pass")
	}
}
