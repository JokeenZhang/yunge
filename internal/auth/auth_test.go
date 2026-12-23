package auth

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestHashAndVerifyPassword(t *testing.T) {
	h1, err := HashPassword("strong-pass-123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	h2, err := HashPassword("strong-pass-123")
	if err != nil {
		t.Fatalf("HashPassword second: %v", err)
	}
	if h1 == h2 {
		t.Fatalf("expected unique random salt per hash")
	}
	if !strings.HasPrefix(h1, "pbkdf2-sha256$600000$") {
		t.Fatalf("unexpected encoding prefix: %s", h1)
	}
	if !VerifyPassword("strong-pass-123", h1) {
		t.Fatalf("expected valid password to verify")
	}
	if VerifyPassword("wrong-pass-123", h1) {
		t.Fatalf("expected wrong password to fail verification")
	}
	if VerifyPassword("strong-pass-123", "bad$format") {
		t.Fatalf("expected malformed hash to fail")
	}
	if _, err := HashPassword("short"); err == nil {
		t.Fatalf("expected short password error")
	}
	if _, err := HashPassword(strings.Repeat("a", MaxPasswordLength+1)); err == nil {
		t.Fatalf("expected too-long password error")
	}
}

func TestValidateUsername(t *testing.T) {
	valid := []string{"admin", "alice_1", "bob.smith", "u-01", "A1"}
	for _, u := range valid {
		got, err := ValidateUsername("  " + u + " ")
		if err != nil || got != u {
			t.Fatalf("ValidateUsername(%q) = %q, %v; want %q, nil", u, got, err, u)
		}
	}
	invalid := []string{"", "a", "_bob", "-bob", "alice smith", "用户", strings.Repeat("a", 33)}
	for _, u := range invalid {
		if _, err := ValidateUsername(u); err == nil {
			t.Fatalf("ValidateUsername(%q) expected error", u)
		}
	}
}

func TestTokenGenerationAndHashing(t *testing.T) {
	s1, err := GenerateSessionToken()
	if err != nil || len(s1) != 64 {
		t.Fatalf("GenerateSessionToken: len=%d err=%v", len(s1), err)
	}
	raw, prefix, hash, err := GenerateAPIToken()
	if err != nil {
		t.Fatalf("GenerateAPIToken: %v", err)
	}
	if !strings.HasPrefix(raw, APITokenPrefix) || !strings.HasPrefix(raw, prefix) {
		t.Fatalf("unexpected token/prefix: prefix=%q", prefix)
	}
	if HashToken(raw) != hash {
		t.Fatalf("HashToken mismatch")
	}
}

func TestLoginLimiter(t *testing.T) {
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	lim := NewLoginLimiter(3, 5*time.Minute)
	lim.nowFn = func() time.Time { return now }

	if !lim.Allow("ip:1") {
		t.Fatalf("expected initial allow")
	}
	lim.RecordFailure("ip:1")
	lim.RecordFailure("ip:1")
	if !lim.Allow("ip:1") {
		t.Fatalf("expected allow after 2 failures")
	}
	lim.RecordFailure("ip:1")
	if lim.Allow("ip:1") {
		t.Fatalf("expected deny after 3 failures")
	}
	// Separate key remains unaffected.
	if !lim.Allow("ip:2") {
		t.Fatalf("expected other key allowed")
	}
	// Window expiry restores access.
	now = now.Add(6 * time.Minute)
	if !lim.Allow("ip:1") {
		t.Fatalf("expected allow after window expiry")
	}
	lim.RecordFailure("ip:1")
	lim.RecordFailure("ip:1")
	lim.RecordFailure("ip:1")
	lim.Reset("ip:1")
	if !lim.Allow("ip:1") {
		t.Fatalf("expected allow after reset")
	}
}

func TestPrincipalContext(t *testing.T) {
	ctx := WithPrincipal(context.Background(), Principal{
		UserID:     "u1",
		Username:   "alice",
		Role:       RoleUser,
		TokenScope: ScopeReadOnly,
		AuthMethod: MethodPAT,
	})
	p, ok := PrincipalFromContext(ctx)
	if !ok || p.UserID != "u1" || !p.IsReadOnly() || p.IsAdmin() || p.EffectiveDisplayName() != "alice" {
		t.Fatalf("unexpected principal: ok=%v p=%+v", ok, p)
	}
}
