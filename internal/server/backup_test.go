package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/webdav"
)

func TestBackupWebDAVConfigAndUIPrefsSingleUser(t *testing.T) {
	srv, metaDB, _, _ := newTestServer(t, "")
	h := srv.Handler()
	ctx := context.Background()

	// Seed a group so export produces meaningful user data.
	if _, err := metaDB.CreateSiteGroup(ctx, "架构", "🏗️", 1); err != nil {
		t.Fatalf("create group: %v", err)
	}

	// Save WebDAV config with password -> GET must never echo password.
	saveReq := httptest.NewRequest(http.MethodPut, "/api/v1/backup/webdav/config", bytes.NewBufferString(`{
		"endpoint":"https://dav.example.com/dav",
		"username":"alice",
		"password":"secret-password-123",
		"remote_dir":"/yunge-bak",
		"allow_private_lan":false
	}`))
	saveRec := httptest.NewRecorder()
	h.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("save webdav config failed: %d %s", saveRec.Code, saveRec.Body.String())
	}
	if strings.Contains(saveRec.Body.String(), "secret-password-123") || !strings.Contains(saveRec.Body.String(), `"has_password":true`) {
		t.Fatalf("expected password redacted with has_password=true: %s", saveRec.Body.String())
	}

	// Saving again with blank password preserves existing password.
	saveBlank := httptest.NewRequest(http.MethodPut, "/api/v1/backup/webdav/config", bytes.NewBufferString(`{
		"endpoint":"https://dav.example.com/dav",
		"username":"alice2",
		"password":"",
		"remote_dir":"/yunge-bak"
	}`))
	blankRec := httptest.NewRecorder()
	h.ServeHTTP(blankRec, saveBlank)
	if blankRec.Code != http.StatusOK || !strings.Contains(blankRec.Body.String(), `"has_password":true`) {
		t.Fatalf("blank password should preserve existing secret: %d %s", blankRec.Code, blankRec.Body.String())
	}

	// Explicit clear_password removes it.
	clearReq := httptest.NewRequest(http.MethodPut, "/api/v1/backup/webdav/config", bytes.NewBufferString(`{
		"endpoint":"https://dav.example.com/dav",
		"username":"alice2",
		"clear_password":true
	}`))
	clearRec := httptest.NewRecorder()
	h.ServeHTTP(clearRec, clearReq)
	if clearRec.Code != http.StatusOK || !strings.Contains(clearRec.Body.String(), `"has_password":false`) {
		t.Fatalf("clear_password should remove secret: %d %s", clearRec.Code, clearRec.Body.String())
	}

	// Backup UI page renders cleanly without leaking password.
	pageRec := httptest.NewRecorder()
	h.ServeHTTP(pageRec, httptest.NewRequest(http.MethodGet, "/backup", nil))
	if pageRec.Code != http.StatusOK || !strings.Contains(pageRec.Body.String(), "yunge-user-data.json") || !strings.Contains(pageRec.Body.String(), "yunge-ui-prefs.json") {
		t.Fatalf("backup page render failed: %d", pageRec.Code)
	}

	// PUT desktop + web prefs, then merge web theme only -> desktop preserved.
	put1 := httptest.NewRequest(http.MethodPut, "/api/v1/preferences/ui", bytes.NewBufferString(`{
		"mode":"overwrite",
		"web":{"theme":"dark","sidebar_width":320,"reader_list_width":360,"font_size":"lg","list_view":"card"},
		"desktop":{"window_height":800}
	}`))
	r1 := httptest.NewRecorder()
	h.ServeHTTP(r1, put1)
	if r1.Code != http.StatusOK {
		t.Fatalf("put ui prefs failed: %d %s", r1.Code, r1.Body.String())
	}
	put2 := httptest.NewRequest(http.MethodPut, "/api/v1/preferences/ui", bytes.NewBufferString(`{
		"mode":"merge",
		"web":{"theme":"light"}
	}`))
	r2 := httptest.NewRecorder()
	h.ServeHTTP(r2, put2)
	if r2.Code != http.StatusOK {
		t.Fatalf("merge ui prefs failed: %d %s", r2.Code, r2.Body.String())
	}
	var prefs webdav.UIPrefsBundle
	if err := json.Unmarshal(r2.Body.Bytes(), &prefs); err != nil {
		t.Fatalf("decode ui prefs: %v", err)
	}
	if prefs.Web.Theme != "light" || prefs.Web.SidebarWidth != 320 || prefs.Web.ReaderListWidth != 360 || prefs.Desktop["window_height"] != float64(800) {
		t.Fatalf("unexpected merged ui prefs: %+v", prefs)
	}

	// Export user data JSON and verify kind & separation (no webdav password).
	expRec := httptest.NewRecorder()
	h.ServeHTTP(expRec, httptest.NewRequest(http.MethodGet, "/api/v1/backup/export/user-data", nil))
	if expRec.Code != http.StatusOK || !strings.Contains(expRec.Body.String(), `"kind": "yunge-user-data"`) {
		t.Fatalf("export user data failed: %d %s", expRec.Code, expRec.Body.String())
	}
	if strings.Contains(expRec.Body.String(), "secret-password-123") || strings.Contains(expRec.Body.String(), "dav.example.com") {
		t.Fatalf("user data export leaked WebDAV settings: %s", expRec.Body.String())
	}
}

func TestBackupMultiUserIsolationAndReadonlyPAT(t *testing.T) {
	srv, sysDB, _, _, _ := newTestMultiUserServer(t)
	h := srv.Handler()
	ctx := context.Background()

	adminHash, _ := auth.HashPassword("AdminPass123!")
	if _, err := sysDB.CreateAdmin(ctx, "admin", "Admin", adminHash); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	aliceHash, _ := auth.HashPassword("AlicePass123!")
	alice, err := sysDB.CreateUser(ctx, "alice", "Alice", aliceHash)
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bobHash, _ := auth.HashPassword("BobPass123!")
	if _, err := sysDB.CreateUser(ctx, "bob", "Bob", bobHash); err != nil {
		t.Fatalf("create bob: %v", err)
	}

	aliceCookie := findSessionCookie(postForm(h, "/login", url.Values{"username": {"alice"}, "password": {"AlicePass123!"}}))
	bobCookie := findSessionCookie(postForm(h, "/login", url.Values{"username": {"bob"}, "password": {"BobPass123!"}}))
	if aliceCookie == nil || bobCookie == nil {
		t.Fatal("expected session cookies for alice and bob")
	}

	// Alice saves her UI pref.
	aReq := httptest.NewRequest(http.MethodPut, "/api/v1/preferences/ui", bytes.NewBufferString(`{"web":{"theme":"dark","sidebar_width":300}}`))
	aReq.AddCookie(aliceCookie)
	aRec := httptest.NewRecorder()
	h.ServeHTTP(aRec, aReq)
	if aRec.Code != http.StatusOK {
		t.Fatalf("alice put ui prefs: %d %s", aRec.Code, aRec.Body.String())
	}

	// Bob must not see Alice's prefs.
	bReq := httptest.NewRequest(http.MethodGet, "/api/v1/preferences/ui", nil)
	bReq.AddCookie(bobCookie)
	bRec := httptest.NewRecorder()
	h.ServeHTTP(bRec, bReq)
	if bRec.Code != http.StatusOK || strings.Contains(bRec.Body.String(), `"dark"`) {
		t.Fatalf("expected isolated ui prefs for bob: %d %s", bRec.Code, bRec.Body.String())
	}

	// Readonly PAT for Alice can read exports/prefs but cannot mutate config or import.
	roRaw, roPrefix, roHash, err := auth.GenerateAPIToken()
	if err != nil {
		t.Fatalf("generate readonly pat: %v", err)
	}
	if _, err := sysDB.CreateAPIToken(ctx, alice.ID, "ro-backup", roHash, roPrefix, auth.ScopeReadOnly); err != nil {
		t.Fatalf("create readonly pat: %v", err)
	}
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/backup/export/user-data", nil)
	getReq.Header.Set("Authorization", "Bearer "+roRaw)
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("readonly PAT should export user-data: %d", getRec.Code)
	}
	mutReq := httptest.NewRequest(http.MethodPut, "/api/v1/backup/webdav/config", bytes.NewBufferString(`{"endpoint":"https://dav.example.com"}`))
	mutReq.Header.Set("Authorization", "Bearer "+roRaw)
	mutRec := httptest.NewRecorder()
	h.ServeHTTP(mutRec, mutReq)
	if mutRec.Code != http.StatusForbidden {
		t.Fatalf("readonly PAT must get 403 on PUT webdav config, got %d", mutRec.Code)
	}
	impReq := httptest.NewRequest(http.MethodPost, "/api/v1/backup/import/user-data?mode=merge", bytes.NewBufferString(`{}`))
	impReq.Header.Set("Authorization", "Bearer "+roRaw)
	impRec := httptest.NewRecorder()
	h.ServeHTTP(impRec, impReq)
	if impRec.Code != http.StatusForbidden {
		t.Fatalf("readonly PAT must get 403 on POST import user-data, got %d", impRec.Code)
	}
}
