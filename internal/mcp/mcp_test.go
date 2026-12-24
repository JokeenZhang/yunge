package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/buildinfo"
	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/globalsearch"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/vault"
)

type testEnv struct {
	srv      *Server
	metaDB   *meta.DB
	searchDB *search.DB
	vaultDir string
	site     meta.Site
	art      meta.Article
	col      meta.Collection
}

func setupTestEnv(t *testing.T, readOnly bool) testEnv {
	t.Helper()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := vault.Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	searchDB, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	t.Cleanup(func() {
		_ = searchDB.Close()
		_ = metaDB.Close()
	})

	ctx := context.Background()
	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "mcp.example.com",
		Host:    "mcp.example.com",
		Title:   "MCP Blog",
		BaseURL: "https://mcp.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	col, err := metaDB.CreateCollection(ctx, "MCP Notes", "Protocol docs", 0)
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}

	canon, urlHash, err := capture.CanonicalizeURL("https://mcp.example.com/posts/hello")
	if err != nil {
		t.Fatalf("canonicalize url: %v", err)
	}
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-02-01T00:00:00Z", urlHash[:8], "Hello MCP")
	artID := meta.NewID()
	am := vault.ArticleMeta{
		ID:            artID,
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteMode:      "tracked",
		OriginalURL:   canon,
		CanonicalURL:  canon,
		URLHash:       urlHash,
		Title:         "Hello MCP",
		Author:        "Ada",
		Excerpt:       "Pure Go MCP server",
		ArchiveStatus: "archived",
	}
	md := "---\ntitle: Hello MCP\n---\n\nLine one\nLine two updated\n"
	if _, err := vault.WriteArticleAtomic(vaultDir, "s1", relDir, am, md, "<article><p>Hello MCP</p></article>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            artID,
		SiteID:        site.ID,
		OriginalURL:   canon,
		CanonicalURL:  canon,
		URLHash:       urlHash,
		Title:         am.Title,
		Author:        am.Author,
		Excerpt:       am.Excerpt,
		ArchiveStatus: "archived",
		VaultRelPath:  relDir,
		FTSIndexed:    true,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	if err := metaDB.SetArticleTags(ctx, art.ID, []string{"mcp", "golang"}); err != nil {
		t.Fatalf("set tags: %v", err)
	}
	if err := metaDB.AddArticleToCollection(ctx, col.ID, art.ID); err != nil {
		t.Fatalf("add collection: %v", err)
	}
	if err := searchDB.Upsert(ctx, search.Document{
		ArticleID: art.ID,
		SiteHost:  site.Host,
		Title:     art.Title,
		Author:    art.Author,
		TagsText:  "mcp golang",
		BodyText:  "Line one Line two updated",
	}); err != nil {
		t.Fatalf("fts upsert: %v", err)
	}

	// Seed revision #1 for diff and restore tests.
	snap := vault.RevisionSnapshot{
		ID:            meta.NewID(),
		RevNo:         1,
		Title:         "Hello MCP v1",
		WordCount:     3,
		CaptureEngine: "static",
		SnapshotFile:  "rev_0001_init.json",
		CapturedAt:    meta.NowRFC3339(),
		CreatedAt:     meta.NowRFC3339(),
		ArticleMD:     "---\ntitle: Hello MCP v1\n---\n\nLine one\nLine two old\n",
		CleanHTML:     "<article><p>Old</p></article>",
	}
	snapFile, err := vault.WriteRevisionSnapshot(vaultDir, relDir, snap)
	if err != nil {
		t.Fatalf("write revision snapshot: %v", err)
	}
	if err := metaDB.InsertArticleRevision(ctx, meta.ArticleRevision{
		ID:            snap.ID,
		ArticleID:     art.ID,
		RevNo:         1,
		Title:         snap.Title,
		WordCount:     snap.WordCount,
		BodySHA256:    "rev1hash",
		CaptureEngine: "static",
		SnapshotFile:  snapFile,
		CapturedAt:    snap.CapturedAt,
		CreatedAt:     snap.CreatedAt,
	}, nil); err != nil {
		t.Fatalf("insert revision row: %v", err)
	}

	sched := queue.NewScheduler(metaDB)
	store := media.NewStore(vaultDir, metaDB, media.NewTranscoder("missing", "missing", nil), nil)
	pipeline := capture.NewPipeline(vaultDir, metaDB, store, "", "YungeTest/1.0", nil)
	runner := queue.NewRunner(sched, pipeline, metaDB, searchDB, vaultDir, 1, nil)
	srv := New(Deps{
		MetaDB:       metaDB,
		SearchDB:     searchDB,
		GlobalSearch: globalsearch.New(metaDB, searchDB, nil),
		Scheduler:    sched,
		Runner:       runner,
		Pipeline:     pipeline,
		VaultDir:     vaultDir,
		ReadOnly:     readOnly,
	})
	return testEnv{
		srv:      srv,
		metaDB:   metaDB,
		searchDB: searchDB,
		vaultDir: vaultDir,
		site:     site,
		art:      art,
		col:      col,
	}
}

func callToolJSON(t *testing.T, srv *Server, name string, args map[string]any) (toolResult, map[string]any) {
	t.Helper()
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatalf("marshal call: %v", err)
	}
	resp, ok := srv.HandleMessage(context.Background(), frame)
	if !ok || resp == nil || resp.Error != nil {
		t.Fatalf("tool %s RPC failed: ok=%v resp=%+v", name, ok, resp)
	}
	b, _ := json.Marshal(resp.Result)
	var tr toolResult
	if err := json.Unmarshal(b, &tr); err != nil {
		t.Fatalf("unmarshal toolResult: %v", err)
	}
	var payload map[string]any
	if !tr.IsError && len(tr.Content) > 0 {
		_ = json.Unmarshal([]byte(tr.Content[0].Text), &payload)
	}
	return tr, payload
}

func TestMCPProtocolReadToolsAndResources(t *testing.T) {
	env := setupTestEnv(t, false)
	ctx := context.Background()

	// Initialize handshake negotiates supported version.
	initResp, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`))
	if !ok || initResp.Error != nil {
		t.Fatalf("initialize failed: %+v", initResp)
	}
	initJSON, _ := json.Marshal(initResp.Result)
	if !strings.Contains(string(initJSON), `"2024-11-05"`) {
		t.Fatalf("expected negotiated protocolVersion 2024-11-05, got %s", initJSON)
	}
	if !strings.Contains(string(initJSON), `"version":"`+buildinfo.Version+`"`) {
		t.Fatalf("expected serverInfo.version %q, got %s", buildinfo.Version, initJSON)
	}

	// Notification produces no response.
	if resp, hasResp := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); hasResp || resp != nil {
		t.Fatalf("expected no response for notification, got %+v", resp)
	}

	// Ping & invalid JSON & unknown method.
	if resp, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)); !ok || resp.Error != nil {
		t.Fatalf("ping failed: %+v", resp)
	}
	if resp, ok := env.srv.HandleMessage(ctx, []byte(`{bad json`)); !ok || resp.Error == nil || resp.Error.Code != errCodeParseError {
		t.Fatalf("expected parse error -32700, got %+v", resp)
	}
	if resp, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":3,"method":"does/not/exist"}`)); !ok || resp.Error == nil || resp.Error.Code != errCodeMethodNotFound {
		t.Fatalf("expected method not found -32601, got %+v", resp)
	}
	if resp, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"unknown_tool","arguments":{}}}`)); !ok || resp.Error == nil || resp.Error.Code != errCodeInvalidParams {
		t.Fatalf("expected invalid params -32602 for unknown tool, got %+v", resp)
	}

	// All 14 tools visible when readOnly=false.
	listResp, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`))
	if !ok || listResp.Error != nil {
		t.Fatalf("tools/list failed: %+v", listResp)
	}
	listMap := listResp.Result.(map[string]any)
	tools := listMap["tools"].([]map[string]any)
	if len(tools) != 14 {
		t.Fatalf("expected 13 tools when readWrite, got %d", len(tools))
	}

	// Exercise all 9 read-only tools.
	tr, data := callToolJSON(t, env.srv, "yunge_search", map[string]any{"query": "MCP"})
	if tr.IsError || data["counts"].(map[string]any)["articles"].(float64) != 1 {
		t.Fatalf("yunge_search unexpected: tr=%+v data=%+v", tr, data)
	}

	tr, data = callToolJSON(t, env.srv, "yunge_get_article", map[string]any{"url": "https://mcp.example.com/posts/hello?utm_source=x", "max_chars": 15, "include_revisions": true})
	if tr.IsError || data["truncated"] != true || len(data["revisions"].([]any)) != 1 {
		t.Fatalf("yunge_get_article unexpected: tr=%+v data=%+v", tr, data)
	}

	tr, data = callToolJSON(t, env.srv, "yunge_list_articles", map[string]any{"author": "ada"})
	if tr.IsError || len(data["items"].([]any)) != 1 {
		t.Fatalf("yunge_list_articles unexpected: tr=%+v data=%+v", tr, data)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"yunge_list_sites", map[string]any{"mode": "tracked"}},
		{"yunge_list_sites", map[string]any{"monitored": true}},
		{"yunge_list_authors", map[string]any{"query": "ad"}},
		{"yunge_list_collections", map[string]any{}},
		{"yunge_list_tags", map[string]any{}},
	} {
		tr, data = callToolJSON(t, env.srv, tc.name, tc.args)
		if tr.IsError {
			t.Fatalf("%s unexpected error: tr=%+v data=%+v", tc.name, tr, data)
		}
		isMonitoredFilter := tc.name == "yunge_list_sites" && tc.args["monitored"] == true
		if isMonitoredFilter {
			if len(data["items"].([]any)) != 0 {
				t.Fatalf("expected 0 monitored sites in mcp test env, got %+v", data)
			}
			continue
		}
		if len(data["items"].([]any)) != 1 && tc.name != "yunge_list_tags" {
			t.Fatalf("%s unexpected: tr=%+v data=%+v", tc.name, tr, data)
		}
	}

	// Positive assertion: enabling watch_enabled makes yunge_list_sites(monitored=true) return the tracked site.
	watchOn := true
	if _, err := env.metaDB.UpdateSite(ctx, env.site.ID, meta.SitePatch{WatchEnabled: &watchOn}); err != nil {
		t.Fatalf("enable watch_enabled: %v", err)
	}
	tr, data = callToolJSON(t, env.srv, "yunge_list_sites", map[string]any{"monitored": true})
	if tr.IsError || len(data["items"].([]any)) != 1 {
		t.Fatalf("expected 1 monitored site after enabling watch_enabled: tr=%+v data=%+v", tr, data)
	}
	watchOff := false
	if _, err := env.metaDB.UpdateSite(ctx, env.site.ID, meta.SitePatch{WatchEnabled: &watchOff}); err != nil {
		t.Fatalf("restore watch_enabled: %v", err)
	}

	tr, data = callToolJSON(t, env.srv, "yunge_get_revisions", map[string]any{"article_id": env.art.ID})
	if tr.IsError || len(data["items"].([]any)) != 1 {
		t.Fatalf("yunge_get_revisions unexpected: tr=%+v data=%+v", tr, data)
	}

	tr, data = callToolJSON(t, env.srv, "yunge_diff_revisions", map[string]any{"article_id": env.art.ID, "from": "1", "to": "current"})
	if tr.IsError || data["from_title"] != "Hello MCP v1" {
		t.Fatalf("yunge_diff_revisions unexpected: tr=%+v data=%+v", tr, data)
	}

	// Resources list, templates, read, and traversal rejection.
	resList, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":5,"method":"resources/list"}`))
	if !ok || resList.Error != nil || !strings.Contains(mustJSON(resList.Result), "yunge://sites") {
		t.Fatalf("resources/list failed: %+v", resList)
	}
	tplList, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":6,"method":"resources/templates/list"}`))
	if !ok || tplList.Error != nil || !strings.Contains(mustJSON(tplList.Result), "yunge://articles/{id}") {
		t.Fatalf("resources/templates/list failed: %+v", tplList)
	}
	readSites, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":7,"method":"resources/read","params":{"uri":"yunge://sites"}}`))
	if !ok || readSites.Error != nil || !strings.Contains(mustJSON(readSites.Result), "MCP Blog") {
		t.Fatalf("read sites failed: %+v", readSites)
	}
	readArt, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":8,"method":"resources/read","params":{"uri":"yunge://articles/`+env.art.ID+`"}}`))
	if !ok || readArt.Error != nil || !strings.Contains(mustJSON(readArt.Result), "Line two updated") {
		t.Fatalf("read article failed: %+v", readArt)
	}
	badURI, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":9,"method":"resources/read","params":{"uri":"yunge://articles/../meta.sqlite"}}`))
	if !ok || badURI.Error == nil || badURI.Error.Code != errCodeInvalidParams {
		t.Fatalf("expected invalid params for traversal URI, got %+v", badURI)
	}
}

func TestMCPWriteToolsVaultSyncAndReadOnlyGate(t *testing.T) {
	env := setupTestEnv(t, false)
	ctx := context.Background()

	// Write tool: yunge_update_article syncs meta.json and resets fts_indexed on note update.
	tr, _ := callToolJSON(t, env.srv, "yunge_update_article", map[string]any{
		"id":        env.art.ID,
		"user_note": "updated via mcp",
		"tags":      []string{"mcp", "sync-check"},
	})
	if tr.IsError {
		t.Fatalf("yunge_update_article failed: %+v", tr)
	}
	metaBytes, err := os.ReadFile(filepath.Join(env.vaultDir, filepath.FromSlash(env.art.VaultRelPath), "meta.json"))
	if err != nil {
		t.Fatalf("read synced meta.json: %v", err)
	}
	if !strings.Contains(string(metaBytes), "updated via mcp") || !strings.Contains(string(metaBytes), "sync-check") {
		t.Fatalf("meta.json missing MCP updates: %s", metaBytes)
	}
	updatedArt, err := env.metaDB.GetArticle(ctx, env.art.ID)
	if err != nil || updatedArt.FTSIndexed {
		t.Fatalf("expected fts_indexed=false after MCP note/tag update, got %+v err=%v", updatedArt, err)
	}

	// Write tool: yunge_capture_url (enqueue).
	tr, data := callToolJSON(t, env.srv, "yunge_capture_url", map[string]any{
		"url":  "https://mcp.example.com/posts/new-item",
		"mode": "enqueue",
	})
	if tr.IsError || data["mode"] != "enqueue" {
		t.Fatalf("yunge_capture_url enqueue failed: tr=%+v data=%+v", tr, data)
	}

	// Write tool: yunge_restore_revision restores revision #1.
	tr, _ = callToolJSON(t, env.srv, "yunge_restore_revision", map[string]any{
		"article_id": env.art.ID,
		"rev_no":     1,
	})
	if tr.IsError {
		t.Fatalf("yunge_restore_revision failed: %+v", tr)
	}
	mdBytes, err := vault.ReadArticleFile(env.vaultDir, env.art.VaultRelPath, "article.md")
	if err != nil || !strings.Contains(string(mdBytes), "Line two old") {
		t.Fatalf("expected restored revision content, got %q err=%v", mdBytes, err)
	}

	// Read-only mode hides write tools and rejects write calls.
	env.srv.SetReadOnly(true)
	listResp, _ := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":10,"method":"tools/list"}`))
	tools := listResp.Result.(map[string]any)["tools"].([]map[string]any)
	if len(tools) != 10 {
		t.Fatalf("expected 10 read-only tools when readOnly=true, got %d", len(tools))
	}
	tr, _ = callToolJSON(t, env.srv, "yunge_update_article", map[string]any{
		"id":        env.art.ID,
		"user_note": "should be rejected",
	})
	if !tr.IsError {
		t.Fatalf("expected write tool rejection in read-only mode")
	}
	checkArt, err := env.metaDB.GetArticle(ctx, env.art.ID)
	if err != nil || checkArt.UserNote == "should be rejected" {
		t.Fatalf("read-only mode mutated article: %+v", checkArt)
	}

	// SyncFTS mode synchronously updates search.sqlite without starting background worker loops.
	env.srv.SetReadOnly(false)
	env.srv.syncFTS = true
	tr, _ = callToolJSON(t, env.srv, "yunge_update_article", map[string]any{
		"id":        env.art.ID,
		"user_note": "syncftsuniquevalue",
	})
	if tr.IsError {
		t.Fatalf("syncFTS update failed: %+v", tr)
	}
	hits, err := env.searchDB.Query(ctx, "syncftsuniquevalue", 5)
	if err != nil || len(hits) != 1 || hits[0].ArticleID != env.art.ID {
		t.Fatalf("expected search.sqlite updated synchronously, got hits=%+v err=%v", hits, err)
	}
}

func TestSanitizeToolError(t *testing.T) {
	redacted := sanitizeToolError(errors.New(`fetch failed: https://example.com/a?token=supersecret&x=1`))
	if strings.Contains(redacted, "supersecret") || !strings.Contains(redacted, "redacted") {
		t.Fatalf("expected token redacted, got %q", redacted)
	}
	longCN := strings.Repeat("芸", 500)
	truncated := sanitizeToolError(errors.New(longCN))
	if !utf8.ValidString(truncated) || utf8.RuneCountInString(truncated) != 400 {
		t.Fatalf("expected valid UTF-8 truncated to 400 runes, got valid=%v runes=%d", utf8.ValidString(truncated), utf8.RuneCountInString(truncated))
	}
}

func TestMCPStdioAndHTTPTransports(t *testing.T) {
	env := setupTestEnv(t, true)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := env.srv.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSON-RPC response lines (notification skipped), got %d: %s", len(lines), out.String())
	}

	h := env.srv.HTTPHandler()

	// GET -> 405, DELETE -> 204.
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET /mcp, got %d", getRec.Code)
	}
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/mcp", nil))
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 on DELETE /mcp, got %d", delRec.Code)
	}

	// Notification POST -> 202.
	notifRec := httptest.NewRecorder()
	h.ServeHTTP(notifRec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)))
	if notifRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on notification POST, got %d", notifRec.Code)
	}

	// Invalid JSON POST -> 200 with -32700 error.
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{invalid`)))
	if badRec.Code != http.StatusOK || !strings.Contains(badRec.Body.String(), `-32700`) {
		t.Fatalf("expected 200 with -32700, got %d %s", badRec.Code, badRec.Body.String())
	}

	// Oversized POST (> 2 MiB) -> 413.
	oversized := bytes.Repeat([]byte("a"), int(maxHTTPBodyBytes)+10)
	bigRec := httptest.NewRecorder()
	h.ServeHTTP(bigRec, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(oversized)))
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized POST, got %d", bigRec.Code)
	}
}

func TestMCPListHighlightsReadOnly(t *testing.T) {
	env := setupTestEnv(t, true)
	ctx := context.Background()
	_, err := env.metaDB.CreateArticleHighlight(ctx, env.art.ID, meta.ArticleHighlight{
		Quote: "MCP highlight snippet",
		Color: "teal",
		Note:  "useful quote",
	})
	if err != nil {
		t.Fatalf("create highlight: %v", err)
	}
	res, err := env.srv.toolListHighlights(ctx, json.RawMessage(`{"color":"teal","has_note":true}`))
	if err != nil {
		t.Fatalf("yunge_list_highlights failed: %v", err)
	}
	page, ok := res.(meta.HighlightListPage)
	if !ok || page.Total != 1 || page.Items[0].Quote != "MCP highlight snippet" {
		t.Fatalf("unexpected yunge_list_highlights result: %#v", res)
	}
	// Verify tool is exposed in readonly tools/list.
	resp, ok := env.srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if !ok || !strings.Contains(mustJSON(resp), "yunge_list_highlights") {
		t.Fatalf("expected yunge_list_highlights visible in readonly tools/list")
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
