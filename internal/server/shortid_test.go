package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestShortIDCanonicalRedirectCleanURLsAndRebuild(t *testing.T) {
	srv, metaDB, searchDB, vaultDir := newTestServer(t, "")
	h := srv.Handler()
	ctx := context.Background()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "short.example.com",
		Host:    "short.example.com",
		Title:   "Short Blog",
		BaseURL: "https://short.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	artID := meta.NewID()
	urlHash := "a1b2c3d4e5f67890"
	rel := vault.ArticleRelDir("tracked", site.SiteKey, "2026-06-01T00:00:00Z", urlHash, "Clean URL Post")
	shortID := meta.DeriveShortID(urlHash, 0)
	if _, err := vault.WriteArticleAtomic(vaultDir, "s1", rel, vault.ArticleMeta{
		ID: artID, ShortID: shortID, SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked",
		OriginalURL: "https://short.example.com/p1", CanonicalURL: "https://short.example.com/p1",
		URLHash: urlHash, Title: "Clean URL Post", ArchiveStatus: "archived",
	}, "---\ntitle: Clean URL Post\n---\n\n测试短链正文。", "<article><p>测试短链正文。</p></article>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID: artID, ShortID: shortID, SiteID: site.ID,
		OriginalURL: "https://short.example.com/p1", CanonicalURL: "https://short.example.com/p1",
		URLHash: urlHash, Title: "Clean URL Post", ArchiveStatus: "archived", VaultRelPath: rel,
	})
	if err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	// Legacy ULID article URL returns 301 to clean short URL without ?back=.
	oldArtRec := httptest.NewRecorder()
	h.ServeHTTP(oldArtRec, httptest.NewRequest(http.MethodGet, "/articles/"+art.ID+"?back=%2Fsites%2F"+site.ID, nil))
	if oldArtRec.Code != http.StatusMovedPermanently || oldArtRec.Header().Get("Location") != "/articles/"+art.ShortID {
		t.Fatalf("expected 301 -> /articles/%s, got %d loc=%q", art.ShortID, oldArtRec.Code, oldArtRec.Header().Get("Location"))
	}

	// Legacy ULID site URL returns 301 to short site URL.
	oldSiteRec := httptest.NewRecorder()
	h.ServeHTTP(oldSiteRec, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"?year=2026", nil))
	if oldSiteRec.Code != http.StatusMovedPermanently || oldSiteRec.Header().Get("Location") != "/sites/"+site.ShortID+"?year=2026" {
		t.Fatalf("expected 301 -> /sites/%s?year=2026, got %d loc=%q", site.ShortID, oldSiteRec.Code, oldSiteRec.Header().Get("Location"))
	}

	// List, site home, search, article, and history pages emit short URLs with zero ?back=.
	for _, path := range []string{"/", "/sites/" + site.ShortID, "/search?q=Clean", "/articles/" + art.ShortID, "/articles/" + art.ShortID + "/history"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d", path, rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, "?back=") || strings.Contains(body, "&back=") || strings.Contains(body, "&amp;back=") {
			t.Fatalf("GET %s leaked back query parameter in HTML", path)
		}
		if path == "/" || path == "/sites/"+site.ShortID {
			if !strings.Contains(body, `/articles/`+art.ShortID) {
				t.Fatalf("GET %s missing short article URL /articles/%s", path, art.ShortID)
			}
		}
	}

	// API accepts both short_id and legacy ULID.
	for _, key := range []string{art.ShortID, art.ID} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/articles/"+key, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"short_id":"`+art.ShortID+`"`) {
			t.Fatalf("GET /api/v1/articles/%s failed: %d %s", key, rec.Code, rec.Body.String())
		}
	}

	// RebuildIndex preserves short_id stably.
	if err := vault.SyncSiteMeta(vaultDir, site, "", ""); err != nil {
		t.Fatalf("sync site.json: %v", err)
	}
	if _, err := vault.RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	rebuiltSite, err := metaDB.GetSite(ctx, site.ShortID)
	if err != nil || rebuiltSite.ID != site.ID {
		t.Fatalf("rebuilt site lookup by short_id failed: %+v err=%v", rebuiltSite, err)
	}
	rebuiltArt, err := metaDB.GetArticle(ctx, art.ShortID)
	if err != nil || rebuiltArt.ID != art.ID {
		t.Fatalf("rebuilt article lookup by short_id failed: %+v err=%v", rebuiltArt, err)
	}

	// Regression: DELETE /api/v1/sites/{short_id} rejects deletion with 409 when active jobs exist.
	sched := queue.NewScheduler(metaDB)
	if _, err := sched.Enqueue(ctx, "discover_site", site.BaseURL, site.ID, "", 80); err != nil {
		t.Fatalf("enqueue active site job: %v", err)
	}
	delSiteRec := httptest.NewRecorder()
	h.ServeHTTP(delSiteRec, httptest.NewRequest(http.MethodDelete, "/api/v1/sites/"+site.ShortID, nil))
	if delSiteRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting site with active job by short_id, got %d body=%s", delSiteRec.Code, delSiteRec.Body.String())
	}

	// Regression: DELETE /api/v1/articles/{short_id} removes both metaDB row and searchDB FTS doc.
	if err := searchDB.Upsert(ctx, search.Document{ArticleID: art.ID, SiteHost: site.Host, Title: art.Title, BodyText: "shortidftsuniqtoken"}); err != nil {
		t.Fatalf("upsert search doc: %v", err)
	}
	delArtRec := httptest.NewRecorder()
	h.ServeHTTP(delArtRec, httptest.NewRequest(http.MethodDelete, "/api/v1/articles/"+art.ShortID, nil))
	if delArtRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/articles/%s failed: %d body=%s", art.ShortID, delArtRec.Code, delArtRec.Body.String())
	}
	if _, err := metaDB.GetArticle(ctx, art.ID); err == nil {
		t.Fatalf("expected deleted article to be absent from metaDB")
	}
	hits, err := searchDB.Query(ctx, "shortidftsuniqtoken", 10)
	if err != nil {
		t.Fatalf("search after delete: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected FTS entry deleted via short_id, still got hits: %+v", hits)
	}
}
