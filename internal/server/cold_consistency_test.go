package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
)

func seedColdArticleForWS(t *testing.T, ctx context.Context, vaultDir string, metaDB *meta.DB, host, urlHash, title string) meta.Article {
	t.Helper()
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: host, Host: host, Title: host, BaseURL: "https://" + host, Mode: "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site %s: %v", host, err)
	}
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2022-01-15T00:00:00Z", urlHash, title)
	artID := meta.NewID()
	am := vault.ArticleMeta{
		ID:            artID,
		ShortID:       meta.DeriveShortID(urlHash, 0),
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteBaseURL:   site.BaseURL,
		SiteMode:      "tracked",
		OriginalURL:   "https://" + host + "/post",
		CanonicalURL:  "https://" + host + "/post",
		URLHash:       urlHash,
		Title:         title,
		PublishedAt:   "2022-01-15T00:00:00Z",
		ArchiveStatus: "archived",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		CreatedAt:     "2022-01-15T00:00:00Z",
		UpdatedAt:     "2022-01-15T00:00:00Z",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "srv_seed_"+urlHash, relDir, am, "# "+title+"\n\nquoted highlight text here", "<p>quoted highlight text here</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID: artID, ShortID: am.ShortID, SiteID: site.ID, OriginalURL: am.OriginalURL, CanonicalURL: am.CanonicalURL,
		URLHash: urlHash, Title: title, PublishedAt: am.PublishedAt, ArchiveStatus: "archived",
		StorageTier: "hot", VaultRelPath: relDir, CreatedAt: am.CreatedAt, UpdatedAt: am.UpdatedAt,
	}); err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	if _, err := vault.PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold: %v", err)
	}
	cold, err := metaDB.GetArticle(ctx, artID)
	if err != nil || !vault.IsColdPath(cold.VaultRelPath) {
		t.Fatalf("expected cold article, got %+v err=%v", cold, err)
	}
	return cold
}

func doJSONReq(h http.Handler, method, path, bearer string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// R7 & R8 & R6 (HTTP E2E): multi-user same-URL cold isolation, readonly PAT 403, API promotion response,
// corrupt cold idx 500/batch failed, D1=A check-origin no-promote, and collection description/rename/delete sync.
func TestColdStorageConsistencyMultiUserAPIAndCollections(t *testing.T) {
	ctx := context.Background()
	srv, sysDB, mgr, _, _ := newTestMultiUserServer(t)
	h := srv.Handler()

	// Probe server for D1=A check-origin.
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer originSrv.Close()

	setupRec := postForm(h, "/setup", url.Values{
		"username": {"admin"}, "display_name": {"Admin"},
		"password": {"adminpass123"}, "password_confirm": {"adminpass123"},
	})
	adminCookie := findSessionCookie(setupRec)
	if adminCookie == nil {
		t.Fatalf("setup failed")
	}
	postForm(h, "/admin/users", url.Values{"username": {"alice"}, "display_name": {"Alice"}, "password": {"alicepass123"}}, adminCookie)
	postForm(h, "/admin/users", url.Values{"username": {"bob"}, "display_name": {"Bob"}, "password": {"bobpass123"}}, adminCookie)

	aliceUser, _ := sysDB.GetUserByUsername(ctx, "alice")
	bobUser, _ := sysDB.GetUserByUsername(ctx, "bob")

	aliceWS, relA, err := mgr.Acquire(ctx, aliceUser.ID)
	if err != nil {
		t.Fatalf("acquire alice: %v", err)
	}
	defer relA()
	bobWS, relB, err := mgr.Acquire(ctx, bobUser.ID)
	if err != nil {
		t.Fatalf("acquire bob: %v", err)
	}
	defer relB()

	aliceRO, roPre, roHash, _ := auth.GenerateAPIToken()
	if _, err := sysDB.CreateAPIToken(ctx, aliceUser.ID, "ro", roHash, roPre, auth.ScopeReadOnly); err != nil {
		t.Fatalf("create alice RO token: %v", err)
	}
	aliceRW, rwPre, rwHash, _ := auth.GenerateAPIToken()
	if _, err := sysDB.CreateAPIToken(ctx, aliceUser.ID, "rw", rwHash, rwPre, auth.ScopeFull); err != nil {
		t.Fatalf("create alice RW token: %v", err)
	}
	bobRW, bPre, bHash, _ := auth.GenerateAPIToken()
	if _, err := sysDB.CreateAPIToken(ctx, bobUser.ID, "bw", bHash, bPre, auth.ScopeFull); err != nil {
		t.Fatalf("create bob RW token: %v", err)
	}

	// Seed identical URL hash cold articles in both Alice and Bob workspaces.
	const sharedHash = "sharedcold001"
	aliceCold := seedColdArticleForWS(t, ctx, aliceWS.VaultDir, aliceWS.MetaDB, "shared.example.com", sharedHash, "Shared Post")
	bobCold := seedColdArticleForWS(t, ctx, bobWS.VaultDir, bobWS.MetaDB, "shared.example.com", sharedHash, "Shared Post")

	// R7: readonly PAT returns 403 and cold article stays cold.
	if rec := doJSONReq(h, http.MethodPatch, "/api/v1/articles/"+aliceCold.ID, aliceRO, map[string]any{"is_starred": true}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for readonly PAT patch, got %d", rec.Code)
	}
	if rec := doJSONReq(h, http.MethodDelete, "/api/v1/articles/"+aliceCold.ID, aliceRO, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for readonly PAT delete, got %d", rec.Code)
	}
	if checkA, _ := aliceWS.MetaDB.GetArticle(ctx, aliceCold.ID); checkA.StorageTier != "cold" {
		t.Fatalf("readonly PAT must not promote cold article")
	}

	// R7: cross-tenant write/delete returns 404.
	if rec := doJSONReq(h, http.MethodDelete, "/api/v1/articles/"+aliceCold.ID, bobRW, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant delete, got %d", rec.Code)
	}

	// D1=A: API check-origin on cold article does NOT promote.
	aliceWS.Pipeline.SetHTTPClient(originSrv.Client())
	_, _ = aliceWS.MetaDB.WritePool().ExecContext(ctx, `UPDATE articles SET original_url = ? WHERE id = ?`, originSrv.URL+"/p", aliceCold.ID)
	if rec := doJSONReq(h, http.MethodPost, "/api/v1/articles/"+aliceCold.ID+"/check-origin", aliceRW, nil); rec.Code != http.StatusOK {
		t.Fatalf("check-origin failed: %d %s", rec.Code, rec.Body.String())
	}
	if checkA, _ := aliceWS.MetaDB.GetArticle(ctx, aliceCold.ID); checkA.StorageTier != "cold" {
		t.Fatalf("D1=A violated: check-origin promoted cold article: %+v", checkA)
	}

	// R7: Concurrent PATCH promotes both Alice's and Bob's same-URL cold articles without lock collision.
	var wg sync.WaitGroup
	var patchRecA, patchRecB *httptest.ResponseRecorder
	wg.Add(2)
	go func() {
		defer wg.Done()
		patchRecA = doJSONReq(h, http.MethodPatch, "/api/v1/articles/"+aliceCold.ID, aliceRW, map[string]any{"user_note": "alice cold note"})
	}()
	go func() {
		defer wg.Done()
		patchRecB = doJSONReq(h, http.MethodPatch, "/api/v1/articles/"+bobCold.ID, bobRW, map[string]any{"user_note": "bob cold note"})
	}()
	wg.Wait()
	if patchRecA.Code != http.StatusOK || patchRecB.Code != http.StatusOK {
		t.Fatalf("concurrent multi-user PATCH failed: alice=%d(%s) bob=%d(%s)", patchRecA.Code, patchRecA.Body.String(), patchRecB.Code, patchRecB.Body.String())
	}
	var patchedA, patchedB meta.Article
	if err := json.Unmarshal(patchRecA.Body.Bytes(), &patchedA); err != nil {
		t.Fatalf("decode alice patched: %v", err)
	}
	if err := json.Unmarshal(patchRecB.Body.Bytes(), &patchedB); err != nil {
		t.Fatalf("decode bob patched: %v", err)
	}
	if patchedA.StorageTier != "hot" || vault.IsColdPath(patchedA.VaultRelPath) || patchedA.UserNote != "alice cold note" {
		t.Fatalf("expected alice PATCH response hot with note, got %+v", patchedA)
	}
	if patchedB.StorageTier != "hot" || vault.IsColdPath(patchedB.VaultRelPath) || patchedB.UserNote != "bob cold note" {
		t.Fatalf("expected bob PATCH response hot with note, got %+v", patchedB)
	}

	// R8: Collection description-only edit skips cold promotion; rename & delete promote and sync.
	colCold := seedColdArticleForWS(t, ctx, bobWS.VaultDir, bobWS.MetaDB, "col.example.com", "colcoldhash01", "Col Post")
	col, _ := bobWS.MetaDB.CreateCollection(ctx, "InitialCol", "old desc", 0)
	_ = bobWS.MetaDB.AddArticleToCollection(ctx, col.ID, colCold.ID)
	// Sync collection name into cold pack by promoting once? Better: check fresh cold article with InitialCol already inside.
	colCold, _ = bobWS.MetaDB.GetArticle(ctx, colCold.ID)
	if _, err := vault.SyncArticleMetaWithDB(ctx, bobWS.VaultDir, bobWS.MetaDB, colCold); err != nil {
		t.Fatalf("sync initial col: %v", err)
	}
	if _, err := vault.PackCold(ctx, bobWS.VaultDir, bobWS.MetaDB, 90, false); err != nil {
		t.Fatalf("repack colCold: %v", err)
	}
	colCold, _ = bobWS.MetaDB.GetArticle(ctx, colCold.ID)

	// Description-only PATCH -> must stay cold.
	descRec := doJSONReq(h, http.MethodPatch, "/api/v1/collections/"+col.ID, bobRW, map[string]any{"description": "new desc"})
	if descRec.Code != http.StatusOK {
		t.Fatalf("collection desc patch failed: %d", descRec.Code)
	}
	if checkCol, _ := bobWS.MetaDB.GetArticle(ctx, colCold.ID); checkCol.StorageTier != "cold" {
		t.Fatalf("description-only collection edit must NOT promote cold article")
	}

	// Rename PATCH -> must promote and update meta.json.
	renameRec := doJSONReq(h, http.MethodPatch, "/api/v1/collections/"+col.ID, bobRW, map[string]any{"name": "RenamedCol"})
	if renameRec.Code != http.StatusOK {
		t.Fatalf("collection rename failed: %d", renameRec.Code)
	}
	checkCol, _ := bobWS.MetaDB.GetArticle(ctx, colCold.ID)
	if checkCol.StorageTier != "hot" {
		t.Fatalf("collection rename must promote cold article")
	}
	dm, _ := vault.ReadArticleMeta(bobWS.VaultDir, checkCol.VaultRelPath)
	if len(dm.Collections) != 1 || dm.Collections[0] != "RenamedCol" {
		t.Fatalf("expected meta.json collections=[RenamedCol], got %+v", dm.Collections)
	}

	// Delete collection -> removes collection from meta.json and RebuildIndex does not resurrect it.
	if delRec := doJSONReq(h, http.MethodDelete, "/api/v1/collections/"+col.ID, bobRW, nil); delRec.Code != http.StatusNoContent {
		t.Fatalf("collection delete failed: %d", delRec.Code)
	}
	if _, err := vault.RebuildIndex(ctx, bobWS.VaultDir, bobWS.MetaDB, bobWS.SearchDB, nil); err != nil {
		t.Fatalf("rebuild bob: %v", err)
	}
	colsAfter, _ := bobWS.MetaDB.ListCollections(ctx)
	if len(colsAfter) != 0 {
		t.Fatalf("expected deleted collection not resurrected, got %+v", colsAfter)
	}

	// R6: Corrupt cold .vpack.idx causes DELETE to return 500 and BatchArticles delete to count failed.
	corruptArt := seedColdArticleForWS(t, ctx, bobWS.VaultDir, bobWS.MetaDB, "bad.example.com", "badcoldhash01", "Bad Post")
	packRel, _, _, _ := vault.ParseColdPath(corruptArt.VaultRelPath)
	_ = os.WriteFile(filepath.Join(bobWS.VaultDir, filepath.FromSlash(packRel+".idx")), []byte("{corrupt"), 0o644)
	if delRec := doJSONReq(h, http.MethodDelete, "/api/v1/articles/"+corruptArt.ID, bobRW, nil); delRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on deleting article with corrupt cold idx, got %d", delRec.Code)
	}
	batchRec := doJSONReq(h, http.MethodPost, "/api/v1/articles/batch", bobRW, map[string]any{
		"action": "delete", "article_ids": []string{corruptArt.ID},
	})
	var bResp struct {
		Failed int `json:"failed"`
	}
	_ = json.Unmarshal(batchRec.Body.Bytes(), &bResp)
	if bResp.Failed != 1 {
		t.Fatalf("expected batch delete failed=1 for corrupt cold idx, got %d body=%s", bResp.Failed, batchRec.Body.String())
	}
}
