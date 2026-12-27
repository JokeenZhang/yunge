package capture

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/security"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestLocalizeExternalImagesMixedAndRecovery(t *testing.T) {
	ctx := context.Background()
	pngData := tinyPNG(t, 30, 120, 160)
	missingFixed := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
		case "/hotlink.png":
			// Reject requests carrying Referer so fallback retry without Referer is exercised.
			if r.Header.Get("Referer") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
		case "/missing.png":
			if !missingFixed {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "loc.example.com",
		Host:    "loc.example.com",
		Title:   "Loc Blog",
		BaseURL: "https://loc.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	okURL := srv.URL + "/ok.png"
	hotlinkURL := srv.URL + "/hotlink.png"
	missingURL := srv.URL + "/missing.png"
	blockedURL := "http://127.0.0.1:1/blocked.png"
	codeSampleURL := "https://code.example.com/do-not-touch.png"

	rawMD := strings.Join([]string{
		"---",
		"title: Localize Test",
		"source_url: https://loc.example.com/post",
		"---",
		"",
		"正文保留不变。",
		"",
		"![ok](" + okURL + ")",
		"![hotlink](" + hotlinkURL + ")",
		"![missing](" + missingURL + ")",
		"![blocked](" + blockedURL + ")",
		"",
		"```markdown",
		"![sample](" + codeSampleURL + ")",
		"```",
		"",
	}, "\n")
	rawClean := `<!doctype html><html><head><title>Localize Test</title></head><body><article><img src="` + okURL + `"><img src="` + hotlinkURL + `"><img src="` + missingURL + `"><img src="` + blockedURL + `"></article></body></html>`

	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-25T10:00:00Z", "lochash1", "Localize Test")
	artID := meta.NewID()
	am := vault.ArticleMeta{
		ID:            artID,
		ShortID:       "loc0123456",
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteTitle:     site.Title,
		SiteMode:      site.Mode,
		OriginalURL:   "https://loc.example.com/post",
		CanonicalURL:  "https://loc.example.com/post",
		URLHash:       "lochash1",
		Title:         "Localize Test",
		WordCount:     300,
		ArchiveStatus: "partial",
		ArchiveDetail: "部分配图下载失败",
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		CreatedAt:     meta.NowRFC3339(),
		UpdatedAt:     meta.NowRFC3339(),
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "loc-init", relDir, am, rawMD, rawClean); err != nil {
		t.Fatalf("write article: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            artID,
		ShortID:       am.ShortID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       am.URLHash,
		Title:         am.Title,
		WordCount:     am.WordCount,
		TriageStatus:  "normal",
		ArchiveStatus: am.ArchiveStatus,
		ArchiveDetail: am.ArchiveDetail,
		CaptureEngine: "static",
		IngestSource:  "manual",
		OriginStatus:  "alive",
		StorageTier:   "hot",
		VaultRelPath:  relDir,
		CreatedAt:     am.CreatedAt,
		UpdatedAt:     am.UpdatedAt,
	}); err != nil {
		t.Fatalf("upsert article: %v", err)
	}

	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	// Use a test client that allows httptest loopback URLs except port 1 (which fails as refused/blocked).
	p.SetHTTPClient(&http.Client{
		Transport: localizeTestTransport{
			base:       srv.Client().Transport,
			blockedURL: blockedURL,
		},
	})

	res1, err := p.LocalizeExternalImages(ctx, artID)
	if err != nil {
		t.Fatalf("first localize failed: %v", err)
	}
	if res1.TotalExternal != 4 || res1.LocalizedCount != 2 || res1.FailedCount != 2 {
		t.Fatalf("unexpected first localize counts: %+v", res1)
	}
	if res1.Article.ArchiveStatus != "partial" || !strings.Contains(res1.Article.ArchiveDetail, "仍有 2 张配图未离线保存") {
		t.Fatalf("expected partial with 2 remaining, got status=%q detail=%q", res1.Article.ArchiveStatus, res1.Article.ArchiveDetail)
	}
	if res1.Article.RevisionCount != 0 {
		t.Fatalf("localizing images must not create redundant revision snapshots, got %d", res1.Article.RevisionCount)
	}

	updatedMD, err := vault.ReadArticleFile(vaultDir, res1.Article.VaultRelPath, "article.md")
	if err != nil {
		t.Fatalf("read updated article.md: %v", err)
	}
	mdStr := string(updatedMD)
	if strings.Contains(mdStr, okURL) || strings.Contains(mdStr, hotlinkURL) {
		t.Fatalf("expected localized URLs replaced in article.md:\n%s", mdStr)
	}
	if !strings.Contains(mdStr, "../../../../_blobs/") {
		t.Fatalf("expected relative _blobs path in article.md:\n%s", mdStr)
	}
	if !strings.Contains(mdStr, missingURL) || !strings.Contains(mdStr, codeSampleURL) || !strings.Contains(mdStr, "正文保留不变。") {
		t.Fatalf("expected failed image, code block sample, and prose preserved in article.md:\n%s", mdStr)
	}
	updatedClean, err := vault.ReadArticleFile(vaultDir, res1.Article.VaultRelPath, "clean.html")
	if err != nil {
		t.Fatalf("read updated clean.html: %v", err)
	}
	cleanStr := string(updatedClean)
	if strings.Contains(cleanStr, okURL) || strings.Contains(cleanStr, hotlinkURL) || !strings.Contains(strings.ToLower(cleanStr), "<!doctype html>") {
		t.Fatalf("unexpected clean.html rewrite:\n%s", cleanStr)
	}

	// Verify failure classification distinguishes SSRF block and 404.
	var saw404, sawSSRF bool
	for _, f := range res1.Failures {
		if strings.Contains(f.Reason, "404") {
			saw404 = true
		}
		if strings.Contains(f.Reason, "安全策略拦截") {
			sawSSRF = true
		}
	}
	if !saw404 || !sawSSRF {
		t.Fatalf("expected both 404 and SSRF block failure reasons, got %+v", res1.Failures)
	}

	// Verify second run after remaining images recover upgrades status to archived and clears archive_detail.
	missingFixed = true
	p.SetHTTPClient(&http.Client{
		Transport: localizeTestTransport{
			base:       srv.Client().Transport,
			rewriteURL: map[string]string{blockedURL: okURL},
		},
	})
	res2, err := p.LocalizeExternalImages(ctx, artID)
	if err != nil {
		t.Fatalf("second localize failed: %v", err)
	}
	if res2.TotalExternal != 2 || res2.LocalizedCount != 2 || res2.FailedCount != 0 {
		t.Fatalf("unexpected second localize counts: %+v", res2)
	}
	if res2.Article.ArchiveStatus != "archived" || res2.Article.ArchiveDetail != "" {
		t.Fatalf("expected archived with empty detail, got status=%q detail=%q", res2.Article.ArchiveStatus, res2.Article.ArchiveDetail)
	}
	am2, err := vault.ReadArticleMeta(vaultDir, res2.Article.VaultRelPath)
	if err != nil || am2.ArchiveStatus != "archived" || am2.ArchiveDetail != "" || len(am2.Blobs) == 0 {
		t.Fatalf("unexpected meta.json after recovery: %+v err=%v", am2, err)
	}
}

func TestLocalizeExternalImagesPromotesColdAndPreservesRevisions(t *testing.T) {
	ctx := context.Background()
	pngData := tinyPNG(t, 50, 90, 120)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngData)
	}))
	defer srv.Close()

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "coldloc.example.com",
		Host:    "coldloc.example.com",
		Title:   "Cold Loc",
		BaseURL: "https://coldloc.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	imgURL := srv.URL + "/cold.png"
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2024-01-01T00:00:00Z", "coldloch1", "Cold Loc Art")
	artID := meta.NewID()
	am := vault.ArticleMeta{
		ID:            artID,
		ShortID:       "cloc012345",
		SiteKey:       site.SiteKey,
		SiteHost:      site.Host,
		SiteMode:      "tracked",
		OriginalURL:   "https://coldloc.example.com/p",
		CanonicalURL:  "https://coldloc.example.com/p",
		URLHash:       "coldloch1",
		Title:         "Cold Loc Art",
		PublishedAt:   "2024-01-01T00:00:00Z",
		WordCount:     300,
		ArchiveStatus: "partial",
		ArchiveDetail: "部分缺图",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "cloc-init", relDir, am, "---\ntitle: Cold Loc Art\n---\n\n![c]("+imgURL+")\n", `<p><img src="`+imgURL+`"></p>`); err != nil {
		t.Fatalf("write article: %v", err)
	}
	snapFile, err := vault.WriteRevisionSnapshot(vaultDir, relDir, vault.RevisionSnapshot{
		ID:            "clocrev1",
		RevNo:         1,
		Title:         "Cold Loc Old",
		CaptureEngine: "static",
		ArticleMD:     "---\ntitle: Cold Loc Old\n---\n\nold\n",
		CleanHTML:     "<p>old</p>",
	})
	if err != nil {
		t.Fatalf("write rev snapshot: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID:            artID,
		ShortID:       am.ShortID,
		SiteID:        site.ID,
		OriginalURL:   am.OriginalURL,
		CanonicalURL:  am.CanonicalURL,
		URLHash:       am.URLHash,
		Title:         am.Title,
		PublishedAt:   am.PublishedAt,
		WordCount:     am.WordCount,
		TriageStatus:  "normal",
		ArchiveStatus: "partial",
		ArchiveDetail: am.ArchiveDetail,
		VaultRelPath:  relDir,
	}); err != nil {
		t.Fatalf("upsert cold art: %v", err)
	}
	if err := metaDB.InsertArticleRevision(ctx, meta.ArticleRevision{
		ID:            "clocrev1",
		ArticleID:     artID,
		RevNo:         1,
		Title:         "Cold Loc Old",
		CaptureEngine: "static",
		SnapshotFile:  snapFile,
	}, nil); err != nil {
		t.Fatalf("insert rev row: %v", err)
	}
	if _, err := vault.PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold: %v", err)
	}

	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())
	res, err := p.LocalizeExternalImages(ctx, artID)
	if err != nil {
		t.Fatalf("localize cold article: %v", err)
	}
	if !res.PromotedToHot || res.Article.StorageTier != "hot" || res.LocalizedCount != 1 || res.Article.ArchiveStatus != "archived" {
		t.Fatalf("unexpected cold localize result: %+v", res)
	}
	snaps, err := vault.ListRevisionSnapshots(vaultDir, res.Article.VaultRelPath)
	if err != nil || len(snaps) != 1 || snaps[0].RevNo != 1 {
		t.Fatalf("expected cold revision migrated to hot dir, got %+v err=%v", snaps, err)
	}
}

type localizeTestTransport struct {
	base       http.RoundTripper
	blockedURL string
	rewriteURL map[string]string
}

func (t localizeTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() == t.blockedURL {
		return nil, security.ErrBlockedIP
	}
	if target, ok := t.rewriteURL[r.URL.String()]; ok {
		clone := r.Clone(r.Context())
		u, _ := r.URL.Parse(target)
		clone.URL = u
		clone.Host = u.Host
		r = clone
	}
	rt := t.base
	if rt == nil {
		rt = http.DefaultTransport
	}
	return rt.RoundTrip(r)
}

func TestMarkdownImageDestinationHelpers(t *testing.T) {
	raw := strings.Join([]string{
		"---",
		"cover: https://example.com/fm.png",
		"---",
		"",
		"![wiki](https://example.com/a_(b).png \"Title\") and ![angle](<https://example.com/angle.png>) and ![local](../../../../_blobs/aa/bb/x.png)",
		`<img class="hero" src='https://example.com/html.png' alt="hero">`,
		"```md",
		"![code](https://example.com/in-code.png)",
		"```",
	}, "\n")
	urls, truncated := collectArticleExternalImageURLs(raw, "", 20)
	if len(urls) != 3 || truncated {
		t.Fatalf("expected 3 external URLs (truncated=false), got %+v truncated=%v", urls, truncated)
	}
	urlsCap, truncatedCap := collectArticleExternalImageURLs(raw, "", 2)
	if len(urlsCap) != 2 || !truncatedCap {
		t.Fatalf("expected 2 URLs with truncated=true, got %+v truncated=%v", urlsCap, truncatedCap)
	}
	ampMD := `<img src="https://example.com/p.png?a=1&amp;b=2">`
	ampClean := `<img src="https://example.com/p.png?a=1&amp;b=2">`
	ampURLs, _ := collectArticleExternalImageURLs(ampMD, ampClean, 10)
	if len(ampURLs) != 1 || ampURLs[0] != "https://example.com/p.png?a=1&b=2" {
		t.Fatalf("expected &amp; deduplicated to single decoded URL, got %+v", ampURLs)
	}
	ampRewritten := rewriteMarkdownExternalImages(ampMD, map[string]string{
		"https://example.com/p.png?a=1&b=2": "../../../../_blobs/99/88/amp.webp",
	})
	if !strings.Contains(ampRewritten, "../../../../_blobs/99/88/amp.webp") {
		t.Fatalf("expected &amp; img src rewritten, got %s", ampRewritten)
	}
	out := rewriteMarkdownExternalImages(raw, map[string]string{
		"https://example.com/a_(b).png": "../../../../_blobs/11/22/one.webp",
		"https://example.com/angle.png": "../../../../_blobs/33/44/two.webp",
		"https://example.com/html.png":  "../../../../_blobs/55/66/three.webp",
	})
	for _, want := range []string{
		"cover: https://example.com/fm.png",
		"![wiki](../../../../_blobs/11/22/one.webp \"Title\")",
		"![angle](<../../../../_blobs/33/44/two.webp>)",
		"![local](../../../../_blobs/aa/bb/x.png)",
		`<img class="hero" src='../../../../_blobs/55/66/three.webp' alt="hero">`,
		"![code](https://example.com/in-code.png)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rewritten markdown missing %q:\n%s", want, out)
		}
	}
}
