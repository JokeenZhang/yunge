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
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/connectors"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestExternalJumpResolveSiYuanSyncAndRebuild(t *testing.T) {
	// Mock SiYuan kernel API for active pull testing.
	sySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/system/version":
			_, _ = w.Write([]byte(`{"code":0,"data":"3.1.2"}`))
		case "/api/export/exportMdContent":
			_, _ = w.Write([]byte(`{"code":0,"data":{"content":"主动拉取的思源批注"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sySrv.Close()

	srv, metaDB, searchDB, vaultDir := newTestServer(t, "")
	h := srv.Handler()
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "jump.example.com",
		Host:    "jump.example.com",
		Title:   "Jump Blog",
		BaseURL: "https://jump.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	canon, _, _ := capture.CanonicalizeURL("https://jump.example.com/posts/hello/")
	urlHash := capture.URLHash(canon)
	rel := vault.ArticleRelDir("tracked", site.SiteKey, "2026-08-01T00:00:00Z", urlHash, "Jump Target")
	artID := meta.NewID()
	shortID := meta.DeriveShortID(urlHash, 0)
	if _, err := vault.WriteArticleAtomic(vaultDir, "jmp1", rel, vault.ArticleMeta{
		ID: artID, ShortID: shortID, SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked",
		OriginalURL: canon, CanonicalURL: canon, URLHash: urlHash, Title: "Jump Target", ArchiveStatus: "archived",
	}, "---\ntitle: Jump Target\n---\n\n外链测试正文。", "<article><p>外链测试正文。</p></article>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID: artID, ShortID: shortID, SiteID: site.ID, OriginalURL: canon, CanonicalURL: canon,
		URLHash: urlHash, Title: "Jump Target", ArchiveStatus: "archived", VaultRelPath: rel,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	// GET /go/{short_id} -> 302 to canonical /articles/{short_id}.
	goIDRec := httptest.NewRecorder()
	h.ServeHTTP(goIDRec, httptest.NewRequest(http.MethodGet, "/go/"+art.PublicID(), nil))
	if goIDRec.Code != http.StatusFound || goIDRec.Header().Get("Location") != "/articles/"+art.PublicID() {
		t.Fatalf("GET /go/%s unexpected: %d loc=%q", art.PublicID(), goIDRec.Code, goIDRec.Header().Get("Location"))
	}

	// GET /go?url=... matches even without trailing slash -> 302 to /articles/{short_id}.
	goURLRec := httptest.NewRecorder()
	h.ServeHTTP(goURLRec, httptest.NewRequest(http.MethodGet, "/go?url="+url.QueryEscape("https://jump.example.com/posts/hello"), nil))
	if goURLRec.Code != http.StatusFound || goURLRec.Header().Get("Location") != "/articles/"+art.PublicID() {
		t.Fatalf("GET /go?url= trailing-slash match failed: %d loc=%q", goURLRec.Code, goURLRec.Header().Get("Location"))
	}

	// GET /go?url=<unarchived> renders capture prompt with 404.
	missRec := httptest.NewRecorder()
	h.ServeHTTP(missRec, httptest.NewRequest(http.MethodGet, "/go?url="+url.QueryEscape("https://other.example.com/new"), nil))
	if missRec.Code != http.StatusNotFound || !strings.Contains(missRec.Body.String(), "一键剪藏此网页到芸阁") {
		t.Fatalf("unarchived /go unexpected: code=%d", missRec.Code)
	}

	// GET /go?url=javascript:... is rejected with 400.
	jsRec := httptest.NewRecorder()
	h.ServeHTTP(jsRec, httptest.NewRequest(http.MethodGet, "/go?url="+url.QueryEscape("javascript:alert(1)"), nil))
	if jsRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on javascript: /go, got %d", jsRec.Code)
	}

	// GET /api/v1/resolve and batch POST /api/v1/resolve.
	resRec := httptest.NewRecorder()
	h.ServeHTTP(resRec, httptest.NewRequest(http.MethodGet, "/api/v1/resolve?url="+url.QueryEscape("https://jump.example.com/posts/hello"), nil))
	if resRec.Code != http.StatusOK || !strings.Contains(resRec.Body.String(), `"archived":true`) || !strings.Contains(resRec.Body.String(), `"short_id":"`+art.ShortID+`"`) {
		t.Fatalf("GET /api/v1/resolve failed: %d body=%s", resRec.Code, resRec.Body.String())
	}
	batchBody, _ := json.Marshal(map[string]any{"urls": []string{"https://jump.example.com/posts/hello", "https://miss.example.com/x"}})
	batchRec := httptest.NewRecorder()
	batchReq := httptest.NewRequest(http.MethodPost, "/api/v1/resolve", bytes.NewReader(batchBody))
	batchReq.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(batchRec, batchReq)
	if batchRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/resolve failed: %d body=%s", batchRec.Code, batchRec.Body.String())
	}
	var batchOut struct {
		Items []struct {
			Archived bool   `json:"archived"`
			ShortID  string `json:"short_id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(batchRec.Body.Bytes(), &batchOut); err != nil || len(batchOut.Items) != 2 || !batchOut.Items[0].Archived || batchOut.Items[1].Archived {
		t.Fatalf("unexpected batch resolve output: %+v err=%v", batchOut, err)
	}

	// Batch >100 URLs rejected with 400.
	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = "https://example.com/"
	}
	tooManyBody, _ := json.Marshal(map[string]any{"urls": tooMany})
	tooManyRec := httptest.NewRecorder()
	h.ServeHTTP(tooManyRec, httptest.NewRequest(http.MethodPost, "/api/v1/resolve", bytes.NewReader(tooManyBody)))
	if tooManyRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >100 urls, got %d", tooManyRec.Code)
	}

	// Passive push sync-note stores siyuan_block_id + merged note in DB and meta.json.
	blockID := "20261223144307-mt893b2"
	pushBody, _ := json.Marshal(map[string]any{
		"source":          "push",
		"mode":            "merge",
		"siyuan_block_id": blockID,
		"note":            "思源推送的第一条批注",
	})
	pushRec := httptest.NewRecorder()
	h.ServeHTTP(pushRec, httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+art.PublicID()+"/sync-note", bytes.NewReader(pushBody)))
	if pushRec.Code != http.StatusOK || !strings.Contains(pushRec.Body.String(), "思源推送的第一条批注") {
		t.Fatalf("POST sync-note push failed: %d body=%s", pushRec.Code, pushRec.Body.String())
	}
	metaRaw, err := os.ReadFile(filepath.Join(vaultDir, filepath.FromSlash(rel), "meta.json"))
	if err != nil || !strings.Contains(string(metaRaw), blockID) {
		t.Fatalf("meta.json missing siyuan_block_id: %s err=%v", string(metaRaw), err)
	}

	// RebuildIndex restores siyuan_block_id.
	if _, err := vault.RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	rebuilt, err := metaDB.GetArticle(ctx, art.PublicID())
	if err != nil || rebuilt.SiYuanBlockID != blockID {
		t.Fatalf("rebuilt article missing siyuan_block_id: %+v err=%v", rebuilt, err)
	}

	// Article page exposes copy buttons and siyuan://blocks/<id> link.
	artPageRec := httptest.NewRecorder()
	h.ServeHTTP(artPageRec, httptest.NewRequest(http.MethodGet, "/articles/"+art.PublicID(), nil))
	artBody := artPageRec.Body.String()
	for _, want := range []string{"data-copy-text", "复制思源/Linkding 外链", "siyuan://blocks/" + blockID} {
		if !strings.Contains(artBody, want) {
			t.Fatalf("article page missing %q", want)
		}
	}

	// Active pull sync-note from mocked SiYuan endpoint replaces synced block idempotently.
	if _, err := connectors.SaveSiYuanConfigUpdate(ctx, metaDB, connectors.SiYuanConfigUpdate{
		Endpoint:        sySrv.URL,
		APIToken:        "tok",
		AllowPrivateLAN: true,
	}); err != nil {
		t.Fatalf("save siyuan config: %v", err)
	}
	pullBody, _ := json.Marshal(map[string]any{"source": "siyuan", "mode": "merge"})
	pullRec := httptest.NewRecorder()
	h.ServeHTTP(pullRec, httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+art.PublicID()+"/sync-note", bytes.NewReader(pullBody)))
	if pullRec.Code != http.StatusOK || !strings.Contains(pullRec.Body.String(), "主动拉取的思源批注") || strings.Contains(pullRec.Body.String(), "思源推送的第一条批注") {
		t.Fatalf("POST sync-note pull failed: %d body=%s", pullRec.Code, pullRec.Body.String())
	}

	// /backup displays SiYuan integration config and external jump kit hints.
	srv.SetPublicBaseURL("https://yunge.example.com")
	resPubRec := httptest.NewRecorder()
	h.ServeHTTP(resPubRec, httptest.NewRequest(http.MethodGet, "/api/v1/resolve?url="+url.QueryEscape("https://jump.example.com/posts/hello"), nil))
	if resPubRec.Code != http.StatusOK || !strings.Contains(resPubRec.Body.String(), `"article_url":"https://yunge.example.com/articles/`+art.PublicID()+`"`) {
		t.Fatalf("expected public base URL in resolve output: %d body=%s", resPubRec.Code, resPubRec.Body.String())
	}
	backupRec := httptest.NewRecorder()
	h.ServeHTTP(backupRec, httptest.NewRequest(http.MethodGet, "/backup", nil))
	if backupRec.Code != http.StatusOK || !strings.Contains(backupRec.Body.String(), "思源笔记联动配置") || !strings.Contains(backupRec.Body.String(), "https://yunge.example.com/api/v1/resolve") {
		t.Fatalf("/backup missing SiYuan or jump kit section: %d", backupRec.Code)
	}

	// UpsertArticle conflict must preserve existing non-empty siyuan_block_id even if incoming is non-empty.
	conflictArt, err := metaDB.UpsertArticle(ctx, meta.Article{
		SiteID: site.ID, OriginalURL: canon, CanonicalURL: canon, URLHash: urlHash,
		Title: "Jump Target", ArchiveStatus: "archived", VaultRelPath: rel,
		SiYuanBlockID: "20261224000000-other1",
	})
	if err != nil || conflictArt.SiYuanBlockID != blockID {
		t.Fatalf("expected existing siyuan_block_id %q preserved on conflict, got %q err=%v", blockID, conflictArt.SiYuanBlockID, err)
	}

	// Whitespace-only siyuan_block_id on push sync-note must NOT clear existing binding.
	wsPushBody, _ := json.Marshal(map[string]any{"source": "push", "mode": "merge", "siyuan_block_id": "   ", "note": "保留绑定"})
	wsPushRec := httptest.NewRecorder()
	h.ServeHTTP(wsPushRec, httptest.NewRequest(http.MethodPost, "/api/v1/articles/"+art.PublicID()+"/sync-note", bytes.NewReader(wsPushBody)))
	if wsPushRec.Code != http.StatusOK || !strings.Contains(wsPushRec.Body.String(), `"siyuan_block_id":"`+blockID+`"`) {
		t.Fatalf("whitespace siyuan_block_id cleared existing binding: %d body=%s", wsPushRec.Code, wsPushRec.Body.String())
	}

	// API SiYuan config PUT/GET and test endpoint.
	syCfgBody, _ := json.Marshal(map[string]any{"endpoint": sySrv.URL, "api_token": "tok2", "allow_private_lan": true})
	syPutReq := httptest.NewRequest(http.MethodPut, "/api/v1/integrations/siyuan/config", bytes.NewReader(syCfgBody))
	syPutRec := httptest.NewRecorder()
	h.ServeHTTP(syPutRec, syPutReq)
	if syPutRec.Code != http.StatusOK || !strings.Contains(syPutRec.Body.String(), `"has_token":true`) || strings.Contains(syPutRec.Body.String(), "tok2") {
		t.Fatalf("PUT siyuan config failed or leaked token: %d body=%s", syPutRec.Code, syPutRec.Body.String())
	}
	syGetRec := httptest.NewRecorder()
	h.ServeHTTP(syGetRec, httptest.NewRequest(http.MethodGet, "/api/v1/integrations/siyuan/config", nil))
	if syGetRec.Code != http.StatusOK || !strings.Contains(syGetRec.Body.String(), `"has_token":true`) {
		t.Fatalf("GET siyuan config failed: %d body=%s", syGetRec.Code, syGetRec.Body.String())
	}
	syTestRec := httptest.NewRecorder()
	h.ServeHTTP(syTestRec, httptest.NewRequest(http.MethodPost, "/api/v1/integrations/siyuan/test", nil))
	if syTestRec.Code != http.StatusOK || !strings.Contains(syTestRec.Body.String(), `"version":"3.1.2"`) {
		t.Fatalf("POST siyuan test failed: %d body=%s", syTestRec.Code, syTestRec.Body.String())
	}

	// UI POST /backup/siyuan/config, /backup/siyuan/test, and /articles/{id}/sync-siyuan.
	uiCfgReq := httptest.NewRequest(http.MethodPost, "/backup/siyuan/config", strings.NewReader(url.Values{
		"endpoint": {sySrv.URL}, "api_token": {"ui-tok"}, "allow_private_lan": {"1"},
	}.Encode()))
	uiCfgReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uiCfgRec := httptest.NewRecorder()
	h.ServeHTTP(uiCfgRec, uiCfgReq)
	if uiCfgRec.Code != http.StatusSeeOther || !strings.Contains(uiCfgRec.Header().Get("Location"), "#siyuan") {
		t.Fatalf("UI save siyuan config failed: %d loc=%q", uiCfgRec.Code, uiCfgRec.Header().Get("Location"))
	}
	uiTestRec := httptest.NewRecorder()
	h.ServeHTTP(uiTestRec, httptest.NewRequest(http.MethodPost, "/backup/siyuan/test", nil))
	if uiTestRec.Code != http.StatusSeeOther || !strings.Contains(uiTestRec.Header().Get("Location"), url.QueryEscape("3.1.2")) {
		t.Fatalf("UI test siyuan failed: %d loc=%q", uiTestRec.Code, uiTestRec.Header().Get("Location"))
	}
	uiSyncReq := httptest.NewRequest(http.MethodPost, "/articles/"+art.PublicID()+"/sync-siyuan", strings.NewReader(url.Values{
		"siyuan_block_id": {blockID}, "mode": {"merge"},
	}.Encode()))
	uiSyncReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uiSyncRec := httptest.NewRecorder()
	h.ServeHTTP(uiSyncRec, uiSyncReq)
	if uiSyncRec.Code != http.StatusSeeOther || !strings.Contains(uiSyncRec.Header().Get("Location"), "/articles/"+art.PublicID()+"?msg=") {
		t.Fatalf("UI sync-siyuan failed: %d loc=%q", uiSyncRec.Code, uiSyncRec.Header().Get("Location"))
	}
}
