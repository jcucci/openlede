package auth

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHashAndVerifyPasswordArgon2idPHC(t *testing.T) {
	// Fast params for unit testing while still exercising real Argon2id + random 16-byte salt.
	params := Argon2Params{
		Memory:      8 * 1024,
		Iterations:  1,
		Parallelism: 1,
		SaltLength:  16,
		KeyLength:   32,
	}

	h1, err := HashPasswordWithParams("correct-horse-battery-staple", params)
	if err != nil {
		t.Fatalf("HashPassword #1: %v", err)
	}
	h2, err := HashPasswordWithParams("correct-horse-battery-staple", params)
	if err != nil {
		t.Fatalf("HashPassword #2: %v", err)
	}

	if !strings.HasPrefix(h1, "$argon2id$v=19$m=8192,t=1,p=1$") {
		t.Fatalf("unexpected PHC format: %q", h1)
	}
	if h1 == h2 {
		t.Fatalf("expected unique random salt per hash, got identical hashes: %q", h1)
	}
	if strings.Contains(h1, "correct-horse-battery-staple") {
		t.Fatalf("hash must never contain plaintext password")
	}

	// Verify unique 16-byte salts.
	parts1 := strings.Split(h1, "$")
	parts2 := strings.Split(h2, "$")
	if len(parts1) != 6 || len(parts2) != 6 {
		t.Fatalf("expected 6 PHC segments, got %d and %d", len(parts1), len(parts2))
	}
	if parts1[4] == parts2[4] {
		t.Fatalf("expected distinct random salts, both got %q", parts1[4])
	}

	ok, err := VerifyPassword("correct-horse-battery-staple", h1)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword valid password: ok=%v err=%v", ok, err)
	}
	ok, err = VerifyPassword("wrong-password", h1)
	if err != nil || ok {
		t.Fatalf("VerifyPassword wrong password: expected (false, nil), got (%v, %v)", ok, err)
	}
	ok, err = VerifyPassword("", h1)
	if err != nil || ok {
		t.Fatalf("VerifyPassword empty password: expected (false, nil), got (%v, %v)", ok, err)
	}

	// Verify default production parameters hash and verify cleanly.
	prodHash, err := HashPassword("my-family-passphrase")
	if err != nil {
		t.Fatalf("HashPassword default params: %v", err)
	}
	if !strings.HasPrefix(prodHash, "$argon2id$v=19$m=65536,t=3,p=1$") {
		t.Fatalf("unexpected default PHC prefix: %q", prodHash)
	}
	if ok, err := VerifyPassword("my-family-passphrase", prodHash); err != nil || !ok {
		t.Fatalf("VerifyPassword default params failed: ok=%v err=%v", ok, err)
	}

	// Malformed hashes are rejected.
	for _, bad := range []string{
		"",
		"plaintext",
		"$bcrypt$v=19$m=8192,t=1,p=1$abc$def",
		"$argon2id$v=18$m=8192,t=1,p=1$aaaaaaaaaaaaaaaaaaaaaa$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"$argon2id$v=19$m=999999999,t=1,p=1$aaaaaaaaaaaaaaaaaaaaaa$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"$argon2id$v=19$m=8192,t=1,p=1$short$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	} {
		if ok, err := VerifyPassword("anything123", bad); ok || err == nil {
			t.Errorf("expected error for malformed hash %q, got ok=%v err=%v", bad, ok, err)
		}
	}

	// Short passwords rejected.
	if _, err := HashPassword("short"); !errors.Is(err, ErrInvalidPassword) {
		t.Errorf("expected ErrInvalidPassword for short password, got %v", err)
	}
}

func TestNormalizeUsername(t *testing.T) {
	got, err := NormalizeUsername("  Alice.Smith_1@Home  ")
	if err != nil || got != "alice.smith_1@home" {
		t.Fatalf("NormalizeUsername valid: got (%q, %v)", got, err)
	}
	for _, bad := range []string{"", "   ", "-leading", "has space", "bad/slash", strings.Repeat("a", 65)} {
		if _, err := NormalizeUsername(bad); !errors.Is(err, ErrInvalidUsername) {
			t.Errorf("expected ErrInvalidUsername for %q, got %v", bad, err)
		}
	}
}

func TestGenerateSessionToken(t *testing.T) {
	raw1, hash1, err := GenerateSessionToken()
	if err != nil {
		t.Fatalf("GenerateSessionToken #1: %v", err)
	}
	raw2, hash2, err := GenerateSessionToken()
	if err != nil {
		t.Fatalf("GenerateSessionToken #2: %v", err)
	}
	if len(raw1) < 40 {
		t.Fatalf("expected >= 32 bytes base64url token, got len=%d (%q)", len(raw1), raw1)
	}
	if len(hash1) != 64 {
		t.Fatalf("expected 64-char SHA-256 hex digest, got len=%d (%q)", len(hash1), hash1)
	}
	if raw1 == raw2 || hash1 == hash2 {
		t.Fatalf("expected distinct random session tokens")
	}
	if HashSessionToken(raw1) != hash1 {
		t.Fatalf("HashSessionToken mismatch")
	}
	if hash1 == raw1 {
		t.Fatalf("hash must not equal raw token")
	}
}

func TestTrustedProxiesAndClientIP(t *testing.T) {
	if _, err := ParseTrustedProxies([]string{"127.0.0.1"}); err == nil {
		t.Fatalf("expected error for bare IP without CIDR mask")
	}
	if _, err := ParseTrustedProxies([]string{"not-a-cidr"}); err == nil {
		t.Fatalf("expected error for invalid CIDR")
	}

	tp, err := ParseTrustedProxies([]string{"127.0.0.1/32", "172.16.0.0/12", "::1/128"})
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}
	if !tp.ContainsRemoteAddr("127.0.0.1:45678") {
		t.Errorf("expected loopback IPv4 trusted")
	}
	if !tp.ContainsRemoteAddr("[::1]:45678") {
		t.Errorf("expected loopback IPv6 trusted")
	}
	if !tp.ContainsRemoteAddr("[::ffff:172.18.0.5]:9999") {
		t.Errorf("expected IPv4-mapped IPv6 in 172.16.0.0/12 trusted")
	}
	if tp.ContainsRemoteAddr("192.168.1.50:12345") {
		t.Errorf("expected LAN IP untrusted")
	}

	// Trusted proxy honors X-Forwarded-For (rightmost untrusted hop) and X-Forwarded-Proto.
	reqTrusted := httptest.NewRequest(http.MethodGet, "/", nil)
	reqTrusted.RemoteAddr = "172.18.0.2:5555"
	reqTrusted.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.9, 172.18.0.1")
	reqTrusted.Header.Set("X-Forwarded-Proto", "https")
	if got := tp.ClientIP(reqTrusted); got != "203.0.113.9" {
		t.Errorf("expected rightmost untrusted XFF 203.0.113.9, got %q", got)
	}
	if !tp.IsForwardedHTTPS(reqTrusted) {
		t.Errorf("expected IsForwardedHTTPS=true from trusted proxy")
	}

	// Untrusted client cannot spoof X-Forwarded-For or X-Forwarded-Proto.
	reqUntrusted := httptest.NewRequest(http.MethodGet, "/", nil)
	reqUntrusted.RemoteAddr = "198.51.100.20:4321"
	reqUntrusted.Header.Set("X-Forwarded-For", "127.0.0.1")
	reqUntrusted.Header.Set("X-Forwarded-Proto", "https")
	if got := tp.ClientIP(reqUntrusted); got != "198.51.100.20" {
		t.Errorf("expected spoofed XFF ignored, got %q", got)
	}
	if tp.IsForwardedHTTPS(reqUntrusted) {
		t.Errorf("expected spoofed X-Forwarded-Proto ignored from untrusted IP")
	}

	reqTLS := httptest.NewRequest(http.MethodGet, "/", nil)
	reqTLS.TLS = &tls.ConnectionState{}
	if reqTLS.TLS == nil {
		t.Fatal("expected TLS state")
	}
}

func TestLoginRateLimiter(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	lim := &LoginRateLimiter{
		Window:         10 * time.Minute,
		MaxPerIP:       4,
		MaxPerUsername: 2,
		NowFunc:        func() time.Time { return now },
	}

	// Two failures for alice block alice, while bob from same IP is still allowed.
	lim.RecordFailure("10.0.0.5", "Alice")
	if ok, _ := lim.Check("10.0.0.5", "alice"); !ok {
		t.Fatalf("expected 1st failure not yet blocked")
	}
	lim.RecordFailure("10.0.0.5", "alice")
	if ok, wait := lim.Check("10.0.0.5", "alice"); ok || wait <= 0 {
		t.Fatalf("expected alice blocked after 2 failures, got ok=%v wait=%v", ok, wait)
	}
	if ok, _ := lim.Check("10.0.0.5", "bob"); !ok {
		t.Fatalf("expected bob still allowed from same IP")
	}

	// Two more failures for bob hit per-IP limit (4 total) and block charlie too.
	lim.RecordFailure("10.0.0.5", "bob")
	lim.RecordFailure("10.0.0.5", "bob")
	if ok, _ := lim.Check("10.0.0.5", "charlie"); ok {
		t.Fatalf("expected IP 10.0.0.5 blocked after 4 failures")
	}

	// ResetUsername clears username failures.
	lim.ResetUsername("alice")
	if ok, _ := lim.Check("10.0.0.99", "alice"); !ok {
		t.Fatalf("expected alice allowed from fresh IP after reset")
	}

	// Advancing past window expires all failures.
	now = now.Add(11 * time.Minute)
	if ok, _ := lim.Check("10.0.0.5", "charlie"); !ok {
		t.Fatalf("expected IP unblocked after window expiry")
	}
}
