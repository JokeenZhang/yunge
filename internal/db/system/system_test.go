package system

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/auth"
)

func openTestSystemDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "system.sqlite"))
	if err != nil {
		t.Fatalf("open system db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestSingleAdminInvariant(t *testing.T) {
	d := openTestSystemDB(t)
	ctx := context.Background()

	hash := "pbkdf2-sha256$600000$aa$bb"
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := "admin" + string(rune('a'+idx))
			_, err := d.CreateAdmin(ctx, name, "Admin", hash)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)

	okCount := 0
	existsCount := 0
	for err := range errs {
		if err == nil {
			okCount++
		} else if errors.Is(err, ErrAdminExists) {
			existsCount++
		} else {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if okCount != 1 || existsCount != 4 {
		t.Fatalf("expected 1 success and 4 ErrAdminExists, got ok=%d exists=%d", okCount, existsCount)
	}
}

func TestSessionAndPasswordRevocation(t *testing.T) {
	d := openTestSystemDB(t)
	ctx := context.Background()

	u, err := d.CreateUser(ctx, "alice", "Alice", "hash-1")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := d.CreateUser(ctx, "ALICE", "Dup", "hash-2"); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("expected ErrUsernameTaken on case-insensitive dup, got %v", err)
	}

	sHash := auth.HashToken("sess-1")
	if err := d.CreateSession(ctx, sHash, u.ID, time.Hour, "ua", "127.0.0.1"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := d.GetSessionWithUser(ctx, sHash); err != nil {
		t.Fatalf("expected valid session, got %v", err)
	}

	// Password reset revokes all sessions.
	if err := d.UpdateUserPassword(ctx, u.ID, "hash-2"); err != nil {
		t.Fatalf("UpdateUserPassword: %v", err)
	}
	if _, err := d.GetSessionWithUser(ctx, sHash); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("expected revoked session after password update, got %v", err)
	}

	// Disabling user revokes new session and rejects resolution.
	sHash2 := auth.HashToken("sess-2")
	if err := d.CreateSession(ctx, sHash2, u.ID, time.Hour, "ua", "127.0.0.1"); err != nil {
		t.Fatalf("CreateSession 2: %v", err)
	}
	if err := d.SetUserDisabled(ctx, u.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}
	if _, err := d.GetSessionWithUser(ctx, sHash2); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("expected invalid session for disabled user, got %v", err)
	}

	// Expired session pruning.
	expHash := auth.HashToken("sess-exp")
	if err := d.CreateSession(ctx, expHash, u.ID, -time.Minute, "ua", "127.0.0.1"); err != nil {
		t.Fatalf("CreateSession expired: %v", err)
	}
	pruned, err := d.PruneExpiredSessions(ctx)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneExpiredSessions: pruned=%d err=%v", pruned, err)
	}
}

func TestAPITokenLifecycle(t *testing.T) {
	d := openTestSystemDB(t)
	ctx := context.Background()

	u, err := d.CreateUser(ctx, "bob", "Bob", "hash-1")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, prefix, hash, err := auth.GenerateAPIToken()
	if err != nil {
		t.Fatalf("GenerateAPIToken: %v", err)
	}
	tk, err := d.CreateAPIToken(ctx, u.ID, "Chrome Ext", hash, prefix, auth.ScopeReadOnly)
	if err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	resolved, err := d.ResolveAPIToken(ctx, hash)
	if err != nil {
		t.Fatalf("ResolveAPIToken: %v", err)
	}
	if resolved.User.ID != u.ID || resolved.Token.Scope != auth.ScopeReadOnly {
		t.Fatalf("unexpected resolved token: %+v", resolved)
	}
	if err := d.RevokeAPIToken(ctx, u.ID, tk.ID); err != nil {
		t.Fatalf("RevokeAPIToken: %v", err)
	}
	if _, err := d.ResolveAPIToken(ctx, hash); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("expected ErrTokenInvalid after revoke, got %v", err)
	}

	// Invalid scope must be rejected (no fail-open to full).
	if _, err := d.CreateAPIToken(ctx, u.ID, "BadScope", auth.HashToken("bad"), "yg_bad", "ro"); err == nil {
		t.Fatalf("expected error for invalid scope")
	}

	// ResetUserPasswordRevokeAll and SetUserDisabled(true) revoke active PATs.
	_, p2, h2, _ := auth.GenerateAPIToken()
	if _, err := d.CreateAPIToken(ctx, u.ID, "Full", h2, p2, auth.ScopeFull); err != nil {
		t.Fatalf("CreateAPIToken full: %v", err)
	}
	if err := d.SetUserDisabled(ctx, u.ID, true); err != nil {
		t.Fatalf("SetUserDisabled(true): %v", err)
	}
	if err := d.SetUserDisabled(ctx, u.ID, false); err != nil {
		t.Fatalf("SetUserDisabled(false): %v", err)
	}
	if _, err := d.ResolveAPIToken(ctx, h2); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("expected PAT to remain revoked after disable->re-enable, got %v", err)
	}

	_, p3, h3, _ := auth.GenerateAPIToken()
	if _, err := d.CreateAPIToken(ctx, u.ID, "Full2", h3, p3, auth.ScopeFull); err != nil {
		t.Fatalf("CreateAPIToken full2: %v", err)
	}
	if err := d.ResetUserPasswordRevokeAll(ctx, u.ID, "hash-reset"); err != nil {
		t.Fatalf("ResetUserPasswordRevokeAll: %v", err)
	}
	if _, err := d.ResolveAPIToken(ctx, h3); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("expected PAT revoked after ResetUserPasswordRevokeAll, got %v", err)
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	d := openTestSystemDB(t)
	ctx := context.Background()

	if _, ok, err := d.GetSetting(ctx, "queue_paused"); err != nil || ok {
		t.Fatalf("expected missing setting, ok=%v err=%v", ok, err)
	}
	if err := d.SetSetting(ctx, "queue_paused", "1"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	v, ok, err := d.GetSetting(ctx, "queue_paused")
	if err != nil || !ok || v != "1" {
		t.Fatalf("GetSetting = (%q, %v, %v); want (1, true, nil)", v, ok, err)
	}
}
