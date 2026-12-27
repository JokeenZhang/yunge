package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/auth"
)

func TestAdminMaintenanceRBACAndPrivacyAndDeleteGuard(t *testing.T) {
	srv, sysDB, tenants, _, _ := newTestMultiUserServer(t)
	defer tenants.Close()
	defer func() { _ = sysDB.Close() }()
	defer srv.maint.Shutdown(context.Background())

	ctx := context.Background()
	adminHash, _ := auth.HashPassword("adminpass123")
	adminUser, err := sysDB.CreateAdmin(ctx, "admin", "Admin", adminHash)
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	userHash, _ := auth.HashPassword("userpass123")
	alice, err := sysDB.CreateUser(ctx, "alice", "Alice", userHash)
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}

	// Mint admin session, admin readonly PAT, admin full PAT, and normal user session.
	admSess, _ := auth.GenerateSessionToken()
	_ = sysDB.CreateSession(ctx, auth.HashToken(admSess), adminUser.ID, time.Hour, "test", "127.0.0.1")

	admRoRaw, admRoPre, admRoHash, _ := auth.GenerateAPIToken()
	_, _ = sysDB.CreateAPIToken(ctx, adminUser.ID, "adm-ro", admRoHash, admRoPre, auth.ScopeReadOnly)

	admFullRaw, admFullPre, admFullHash, _ := auth.GenerateAPIToken()
	_, _ = sysDB.CreateAPIToken(ctx, adminUser.ID, "adm-full", admFullHash, admFullPre, auth.ScopeFull)

	aliceSess, _ := auth.GenerateSessionToken()
	_ = sysDB.CreateSession(ctx, auth.HashToken(aliceSess), alice.ID, time.Hour, "test", "127.0.0.1")

	h := srv.Handler()

	// 1. Anonymous and normal user blocked from admin maintenance endpoints.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/overview", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 anon overview, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/overview", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: aliceSess})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 normal user overview, got %d", rec.Code)
	}

	// 2. Admin readonly PAT allowed GET, denied ALL POST (including verify and dry_run).
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/overview", nil)
	req.Header.Set("Authorization", "Bearer "+admRoRaw)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 readonly admin GET overview, got %d", rec.Code)
	}

	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/v1/admin/maintenance/tasks", `{"user_id":"` + alice.ID + `","task_type":"verify"}`},
		{"/api/v1/admin/maintenance/tasks", `{"user_id":"` + alice.ID + `","task_type":"cleanup","dry_run":true,"grace_hours":24}`},
		{"/api/v1/admin/maintenance/verify-all", `{}`},
	} {
		req = httptest.NewRequest(http.MethodPost, tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("Authorization", "Bearer "+admRoRaw)
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 readonly admin POST %s, got %d", tc.path, rec.Code)
		}
	}

	// 3. Full admin PAT rejects out-of-range params with 400.
	badBody, _ := json.Marshal(map[string]any{"user_id": alice.ID, "task_type": "pack_cold", "dry_run": true, "older_days": 1})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/tasks", bytes.NewReader(badBody))
	req.Header.Set("Authorization", "Bearer "+admFullRaw)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for older_days=1, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 4. Holding BeginExclusive makes normal user endpoints return 503 + Retry-After: 30,
	//    and blocks DELETE user with 409 Conflict without deleting the account.
	endExcl, err := tenants.BeginExclusive(context.Background(), alice.ID)
	if err != nil {
		t.Fatalf("BeginExclusive: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/articles", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: aliceSess})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "30" {
		t.Fatalf("expected 503 + Retry-After: 30 during maintenance, got %d Retry-After=%q", rec.Code, rec.Header().Get("Retry-After"))
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/users/"+alice.ID+"?delete_data=1", nil)
	req.Header.Set("Authorization", "Bearer "+admFullRaw)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict deleting user under maintenance, got %d", rec.Code)
	}
	if _, gErr := sysDB.GetUserByID(ctx, alice.ID); gErr != nil {
		t.Fatalf("alice account must still exist after blocked delete: %v", gErr)
	}
	endExcl()

	// 5. Admin maintenance UI renders cleanly with Chinese title and nav.
	req = httptest.NewRequest(http.MethodGet, "/admin/maintenance", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: admSess})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 /admin/maintenance, got %d", rec.Code)
	}
	html := rec.Body.String()
	if !strings.Contains(html, "存储维护 · 芸阁管理后台") || !strings.Contains(html, "admin-maintenance-root") {
		t.Fatalf("unexpected /admin/maintenance HTML response")
	}
}
