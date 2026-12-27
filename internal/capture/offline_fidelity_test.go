package capture

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/media"
	"github.com/yunge-org/yunge/internal/vault"
)

func largeValidPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{R: uint8((x * 7) % 255), G: uint8((y * 13) % 255), B: uint8((x + y) % 255), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestPictureResponsiveSelectionAndNoscript(t *testing.T) {
	// 1. Mobile narrow / dark / AVIF sources must NOT override desktop 2000w <img>.
	html1 := `<html><body><article>
	<picture>
	  <source type="image/avif" srcset="https://cdn.example.com/h.avif 2400w">
	  <source media="(prefers-color-scheme: dark)" srcset="https://cdn.example.com/dark.webp 2400w">
	  <source media="(max-width: 600px)" srcset="https://cdn.example.com/mobile.webp 400w">
	  <img src="https://cdn.example.com/desk.jpg" srcset="https://cdn.example.com/desk-800.jpg 800w, https://cdn.example.com/desk-2000.jpg 2000w" alt="desk">
	</picture>
	<picture>
	  <source media="(max-width: 600px)" srcset="https://cdn.example.com/tiny.webp 300w">
	  <img src="https://cdn.example.com/bare-desktop.jpg" alt="bare">
	</picture>
	<noscript><picture>
	  <source srcset="/ok.webp 1200w, /bad.avif 2400w, /q?format=avif 3000w">
	  <img src="data:image/gif;base64,R0lGODlhAQABAAAAACw=" alt="ns">
	</picture></noscript>
	</article></body></html>`

	pre, err := PreprocessHTML(html1, "https://blog.example.com/post")
	if err != nil {
		t.Fatalf("preprocess: %v", err)
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(pre.HTML))
	if err != nil {
		t.Fatalf("parse preprocessed: %v", err)
	}
	if doc.Find("picture").Length() != 0 {
		t.Fatalf("expected all single-img <picture> unwrapped, html=%s", pre.HTML)
	}
	var srcs []string
	doc.Find("img").Each(func(_ int, s *goquery.Selection) {
		srcs = append(srcs, s.AttrOr("src", ""))
	})
	want := []string{
		"https://cdn.example.com/desk-2000.jpg",
		"https://cdn.example.com/bare-desktop.jpg",
		"https://blog.example.com/ok.webp",
	}
	if len(srcs) != len(want) {
		t.Fatalf("expected %d imgs, got %v", len(want), srcs)
	}
	for i := range want {
		if srcs[i] != want[i] {
			t.Fatalf("img[%d] want %q got %q", i, want[i], srcs[i])
		}
	}
}

func TestBase64RescueAndSecurityFiltering(t *testing.T) {
	goodPNG := largeValidPNG(t, 48, 48)
	if len(goodPNG) < minInlineRasterBytes {
		t.Fatalf("expected test png >= %d bytes, got %d", minInlineRasterBytes, len(goodPNG))
	}
	tinyPNG := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00}
	fakeSVG := []byte(strings.Repeat(" ", 140) + `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)

	goodURI := "data:image/png;charset=utf-8;base64," + base64.StdEncoding.EncodeToString(goodPNG)
	tinyURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG)
	svgURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(fakeSVG)
	bmpURI := "data:image/bmp;base64," + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 300))

	prose := strings.Repeat("这是足够长的技术正文内容用于通过质量门禁校验。", 15)
	rawHTML := fmt.Sprintf(`<html><body><article><h1>Base64 Test</h1><p>%s</p>
	<img src="%s" alt="good">
	<img src="%s" alt="tiny">
	<img src="%s" alt="disguised-svg">
	<img src="%s" alt="bmp">
	</article></body></html>`, prose, goodURI, tinyURI, svgURI, bmpURI)

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	pre, err := PreprocessHTML(rawHTML, "https://b64.example.com/p")
	if err != nil {
		t.Fatalf("preprocess: %v", err)
	}
	if len(pre.InlineImages) != 1 {
		t.Fatalf("expected exactly 1 rescued inline image, got %d", len(pre.InlineImages))
	}
	ext, err := ExtractAndLocalize(context.Background(), pre, "https://b64.example.com/p", meta.SiteConfig{}, nil, media.NewStore(vaultDir, metaDB, nil, nil), "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if len(ext.Blobs) != 1 || ext.Blobs[0].OriginalURL != "inline:data-uri" {
		t.Fatalf("expected 1 blob with OriginalURL=inline:data-uri, got %+v", ext.Blobs)
	}
	if ext.FailedImages != 0 || len(ext.FailedImageEntries) != 0 {
		t.Fatalf("bad/tiny base64 must NOT set FailedImages or lock partial, got count=%d entries=%+v", ext.FailedImages, ext.FailedImageEntries)
	}
	if strings.Contains(ext.ArticleMD, "data:image/") || strings.Contains(ext.CleanHTML, "data:image/") {
		t.Fatalf("expected zero raw data:image/ URIs left in output")
	}
}

func TestMediaAndAllowlistedIframeDegradation(t *testing.T) {
	prose := strings.Repeat("深入分析 Go 编译器与运行时调度机制。", 15)
	rawHTML := fmt.Sprintf(`<html><head><title>Media Post</title></head><body><main><article>
	<h1>Media Post</h1>
	<p>%s</p>
	<video poster="https://dead.invalid/p.jpg" title="演示视频"><source src="/demo.mp4"></video>
	<video src="blob:https://site.test/uuid"></video>
	<iframe src="//player.bilibili.com/player.html?bvid=BV1xx" title="B站演示"></iframe>
	<iframe src="https://evilyoutube.com/embed/1" title="伪造域名"></iframe>
	<iframe width="0" height="0" src="https://www.youtube.com/embed/trk"></iframe>
	</article></main></body></html>`, prose)

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	// Fail poster fetch silently.
	failSrv := httptest.NewServer(http.NotFoundHandler())
	defer failSrv.Close()

	pre, err := PreprocessHTML(rawHTML, "https://site.test/post")
	if err != nil {
		t.Fatalf("preprocess: %v", err)
	}
	ext, err := ExtractAndLocalize(context.Background(), pre, "https://site.test/post", meta.SiteConfig{}, failSrv.Client(), media.NewStore(vaultDir, metaDB, nil, nil), "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if ext.FailedImages != 0 || len(ext.FailedImageEntries) != 0 {
		t.Fatalf("failed video poster must be ignored silently, got %d / %+v", ext.FailedImages, ext.FailedImageEntries)
	}
	if strings.Contains(strings.ToLower(ext.ArticleMD), "<iframe") || strings.Contains(strings.ToLower(ext.CleanHTML), "<iframe") {
		t.Fatalf("no raw <iframe> allowed in outputs")
	}
	for _, mustKeep := range []string{"https://site.test/demo.mp4", "https://player.bilibili.com/player.html?bvid=BV1xx", "哔哩哔哩视频", "B站演示"} {
		if !strings.Contains(ext.ArticleMD, mustKeep) {
			t.Fatalf("expected %q in article.md, got:\n%s", mustKeep, ext.ArticleMD)
		}
	}
	for _, mustDrop := range []string{"evilyoutube.com", "blob:", "youtube.com/embed/trk"} {
		if strings.Contains(ext.ArticleMD, mustDrop) || strings.Contains(ext.CleanHTML, mustDrop) {
			t.Fatalf("expected %q dropped", mustDrop)
		}
	}
	if !strings.Contains(ext.CleanHTML, "prefers-color-scheme: dark") || !strings.Contains(ext.CleanHTML, "沙盒预览禁外跳") {
		t.Fatalf("expected dark CSS and sandbox hint in clean.html")
	}
}

func TestFailedImagesXSSNestingWordCountAndRecovery(t *testing.T) {
	pngData := tinyPNG(t, 20, 120, 200)
	recovered := false
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if !recovered {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngData)
	}))
	defer srv.Close()

	imgURL := srv.URL + "/shared.png"
	rawHTML := fmt.Sprintf(`<html><body><article>
	<p>短正文。</p>
	<a href="https://example.com/big"><img src="%s" alt="图1 --> </figcaption><script>alert(1)</script>"></a>
	<table><tr><td><img src="%s" alt="表图"></td></tr></table>
	<p><img src="%s" alt="独立图"></p>
	</article></body></html>`, imgURL, imgURL, imgURL)

	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	pre, err := PreprocessHTML(rawHTML, "https://x.example.com/p")
	if err != nil {
		t.Fatalf("preprocess: %v", err)
	}
	ext, err := ExtractAndLocalize(context.Background(), pre, "https://x.example.com/p", meta.SiteConfig{ContentSelector: "article"}, srv.Client(), media.NewStore(vaultDir, metaDB, nil, nil), "YungeTest/1.0", nil)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	// WordCount must NOT be inflated by sentinels, so thin_content gate triggers.
	if ext.WordCount >= 200 {
		t.Fatalf("sentinels must not inflate WordCount, got %d (%q)", ext.WordCount, ext.BodyText)
	}
	if issue := CheckQualityGate(rawHTML, ext); issue == nil || issue.Code != "thin_content" {
		t.Fatalf("expected thin_content quality issue, got %+v", issue)
	}
	if strings.Contains(ext.CleanHTML, "<script>") || strings.Contains(ext.ArticleMD, "<script>") {
		t.Fatalf("unexpected unescaped <script>")
	}
	if len(ext.FailedImageEntries) != 3 {
		t.Fatalf("expected 3 failed image entries for 3 occurrences, got %d", len(ext.FailedImageEntries))
	}
	// Confirm clean.html has no nested <a><a>.
	doc, _ := goquery.NewDocumentFromReader(strings.NewReader(ext.CleanHTML))
	if doc.Find("a a").Length() != 0 {
		t.Fatalf("clean.html must not contain nested <a> tags:\n%s", ext.CleanHTML)
	}

	// Persist and verify recovery downloads shared URL only once and restores all 3 anchors.
	site, _ := metaDB.UpsertSite(context.Background(), meta.Site{
		ID: meta.NewID(), SiteKey: "x.example.com", Host: "x.example.com", Title: "X", BaseURL: "https://x.example.com", Mode: "tracked",
	})
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-27T00:00:00Z", "xhash1", "X")
	artID := meta.NewID()
	am := vault.ArticleMeta{
		ID: artID, ShortID: "x012345678", SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked",
		OriginalURL: "https://x.example.com/p", CanonicalURL: "https://x.example.com/p", URLHash: "xhash1",
		Title: "X", WordCount: 300, ArchiveStatus: "partial", FailedImages: ext.FailedImageEntries,
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "x-init", relDir, am, ext.ArticleMD, ext.CleanHTML); err != nil {
		t.Fatalf("write article: %v", err)
	}
	if _, err := metaDB.UpsertArticle(context.Background(), meta.Article{
		ID: artID, ShortID: am.ShortID, SiteID: site.ID, OriginalURL: am.OriginalURL, CanonicalURL: am.CanonicalURL,
		URLHash: am.URLHash, Title: am.Title, WordCount: 300, TriageStatus: "normal", ArchiveStatus: "partial",
		StorageTier: "hot", VaultRelPath: relDir, FTSIndexed: true,
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())
	onArchCalls := 0
	p.SetOnArchived(func() { onArchCalls++ })
	hits = 0
	recovered = true
	res, err := p.LocalizeExternalImages(context.Background(), artID)
	if err != nil {
		t.Fatalf("localize: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected 1 HTTP download for 3 occurrences of identical URL, got %d", hits)
	}
	if res.TotalExternal != 1 || res.LocalizedCount != 1 || res.FailedCount != 0 || res.Article.ArchiveStatus != "archived" {
		t.Fatalf("unexpected recovery result: %+v", res)
	}
	if res.Article.FTSIndexed || onArchCalls != 1 {
		t.Fatalf("expected FTSIndexed=false and onArchived invoked once, got FTSIndexed=%v calls=%d", res.Article.FTSIndexed, onArchCalls)
	}
	gotMeta, _ := vault.ReadArticleMeta(vaultDir, relDir)
	if len(gotMeta.FailedImages) != 0 {
		t.Fatalf("expected FailedImages cleared, got %+v", gotMeta.FailedImages)
	}
	gotMD, _ := vault.ReadArticleFile(vaultDir, relDir, "article.md")
	if strings.Contains(string(gotMD), "yunge-failed-img:start:") || strings.Count(string(gotMD), "../../../../_blobs/") != 3 {
		t.Fatalf("expected all 3 anchors replaced cleanly:\n%s", string(gotMD))
	}
}

func TestLegacyPartialZeroAnchorsNeverFalselyPromotes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	site, _ := metaDB.UpsertSite(ctx, meta.Site{
		ID: meta.NewID(), SiteKey: "leg.example.com", Host: "leg.example.com", Title: "Leg", BaseURL: "https://leg.example.com", Mode: "tracked",
	})
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-27T00:00:00Z", "leghash1", "Leg")
	artID := meta.NewID()
	am := vault.ArticleMeta{
		ID: artID, ShortID: "leg0123456", SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked",
		OriginalURL: "https://leg.example.com/p", CanonicalURL: "https://leg.example.com/p", URLHash: "leghash1",
		Title: "Leg", WordCount: 300, ArchiveStatus: "partial", ArchiveDetail: "部分缺图",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "leg-init", relDir, am, "---\ntitle: Leg\n---\n\nno images left\n", "<p>no images left</p>"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID: artID, ShortID: am.ShortID, SiteID: site.ID, OriginalURL: am.OriginalURL, CanonicalURL: am.CanonicalURL,
		URLHash: am.URLHash, Title: am.Title, WordCount: 300, TriageStatus: "normal", ArchiveStatus: "partial",
		ArchiveDetail: "部分缺图", StorageTier: "hot", VaultRelPath: relDir,
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(http.DefaultClient)
	res, err := p.LocalizeExternalImages(ctx, artID)
	if err != nil {
		t.Fatalf("localize legacy partial: %v", err)
	}
	if res.TotalExternal != 0 || res.Article.ArchiveStatus != "partial" {
		t.Fatalf("legacy partial with 0 recoverable anchors must stay partial, got %+v", res)
	}
}

func TestRestoreRevisionPreservesFailedImagesAndCleanFallback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	site, _ := metaDB.UpsertSite(ctx, meta.Site{
		ID: meta.NewID(), SiteKey: "rev.example.com", Host: "rev.example.com", Title: "Rev", BaseURL: "https://rev.example.com", Mode: "tracked",
	})
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-27T00:00:00Z", "revhash1", "Rev")
	artID := meta.NewID()
	failedAnchor := vault.FormatFailedImageMarkdown("img_0_aaaa1111", "旧图", "https://cdn.example.com/old.png", false)
	rev1MD := "---\ntitle: Rev\n---\n\n" + failedAnchor + "\n"
	rev2MD := "---\ntitle: Rev\n---\n\ncomplete prose without failure\n"

	am := vault.ArticleMeta{
		ID: artID, ShortID: "rev0123456", SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked",
		OriginalURL: "https://rev.example.com/p", CanonicalURL: "https://rev.example.com/p", URLHash: "revhash1",
		Title: "Rev", WordCount: 300, ArchiveStatus: "archived",
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "rev-init", relDir, am, rev2MD, "<p>complete</p>"); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Rev 1: partial with FailedImages.
	snap1, err := vault.WriteRevisionSnapshot(vaultDir, relDir, vault.RevisionSnapshot{
		ID: "r1", RevNo: 1, Title: "Rev", WordCount: 300, CaptureEngine: "static",
		ArchiveStatus: "partial",
		ArchiveDetail: "仍有 1 张配图未离线保存",
		FailedImages:  []vault.FailedImageEntry{{ID: "img_0_aaaa1111", URL: "https://cdn.example.com/old.png", Alt: "旧图", Reason: "下载超时"}},
		ArticleMD:     rev1MD, CleanHTML: "<p>rev1</p>",
	})
	if err != nil {
		t.Fatalf("write rev1: %v", err)
	}
	// Rev 2: legacy clean snapshot (no ArchiveStatus / FailedImages fields).
	snap2, err := vault.WriteRevisionSnapshot(vaultDir, relDir, vault.RevisionSnapshot{
		ID: "r2", RevNo: 2, Title: "Rev", WordCount: 300, CaptureEngine: "static",
		ArticleMD: rev2MD, CleanHTML: "<p>rev2</p>",
	})
	if err != nil {
		t.Fatalf("write rev2: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID: artID, ShortID: am.ShortID, SiteID: site.ID, OriginalURL: am.OriginalURL, CanonicalURL: am.CanonicalURL,
		URLHash: am.URLHash, Title: am.Title, WordCount: 300, TriageStatus: "normal", ArchiveStatus: "archived",
		StorageTier: "hot", VaultRelPath: relDir, RevisionCount: 2,
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	_ = metaDB.InsertArticleRevision(ctx, meta.ArticleRevision{ID: "r1", ArticleID: artID, RevNo: 1, Title: "Rev", SnapshotFile: snap1}, nil)
	_ = metaDB.InsertArticleRevision(ctx, meta.ArticleRevision{ID: "r2", ArticleID: artID, RevNo: 2, Title: "Rev", SnapshotFile: snap2}, nil)

	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	restored1, err := p.RestoreRevision(ctx, artID, 1)
	if err != nil {
		t.Fatalf("restore rev1: %v", err)
	}
	if restored1.ArchiveStatus != "partial" {
		t.Fatalf("expected partial restored from rev1, got %q", restored1.ArchiveStatus)
	}
	m1, _ := vault.ReadArticleMeta(vaultDir, relDir)
	if len(m1.FailedImages) != 1 || m1.FailedImages[0].Reason != "下载超时" {
		t.Fatalf("expected FailedImages restored from rev1, got %+v", m1.FailedImages)
	}

	restored2, err := p.RestoreRevision(ctx, artID, 2)
	if err != nil {
		t.Fatalf("restore rev2: %v", err)
	}
	if restored2.ArchiveStatus != "archived" {
		t.Fatalf("expected clean legacy rev2 to fall back to archived (not inherit partial), got %q", restored2.ArchiveStatus)
	}
	m2, _ := vault.ReadArticleMeta(vaultDir, relDir)
	if len(m2.FailedImages) != 0 {
		t.Fatalf("expected empty FailedImages after restoring clean rev2, got %+v", m2.FailedImages)
	}
}

func TestLocalize65UniqueURLsColdBatchCapRebuildAndGC(t *testing.T) {
	ctx := context.Background()
	pngData := tinyPNG(t, 40, 140, 180)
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
	searchDB, err := search.Open(filepath.Join(dir, "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	defer func() { _ = searchDB.Close() }()

	site, _ := metaDB.UpsertSite(ctx, meta.Site{
		ID: meta.NewID(), SiteKey: "batch65.example.com", Host: "batch65.example.com", Title: "Batch65", BaseURL: "https://batch65.example.com", Mode: "tracked",
	})
	var failed []vault.FailedImageEntry
	var mdLines []string
	mdLines = append(mdLines, "---\ntitle: Batch65\n---\n", "正文保留。")
	var htmlParts []string
	for i := 0; i < 65; i++ {
		id := fmt.Sprintf("img_%d_aaaa%04d", i, i)
		u := fmt.Sprintf("%s/pic-%d.png", srv.URL, i)
		failed = append(failed, vault.FailedImageEntry{ID: id, URL: u, Alt: fmt.Sprintf("图%d", i), Reason: "下载超时"})
		mdLines = append(mdLines, vault.FormatFailedImageMarkdown(id, fmt.Sprintf("图%d", i), u, false))
		htmlParts = append(htmlParts, buildFailedImageCleanHTML(id, fmt.Sprintf("图%d", i), u, false, false, false))
	}
	relDir := vault.ArticleRelDir("tracked", site.SiteKey, "2023-06-01T00:00:00Z", "batch65h", "Batch65")
	artID := meta.NewID()
	am := vault.ArticleMeta{
		ID: artID, ShortID: "b650123456", SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked",
		OriginalURL: "https://batch65.example.com/p", CanonicalURL: "https://batch65.example.com/p", URLHash: "batch65h",
		Title: "Batch65", PublishedAt: "2023-06-01T00:00:00Z", WordCount: 300,
		ArchiveStatus: "partial", ArchiveDetail: "仍有 65 张配图未离线保存", FailedImages: failed,
	}
	if _, err := vault.WriteArticleAtomic(vaultDir, "b65-init", relDir, am, strings.Join(mdLines, "\n\n")+"\n", buildCleanHTMLDoc("Batch65", strings.Join(htmlParts, "\n"))); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{
		ID: artID, ShortID: am.ShortID, SiteID: site.ID, OriginalURL: am.OriginalURL, CanonicalURL: am.CanonicalURL,
		URLHash: am.URLHash, Title: am.Title, PublishedAt: am.PublishedAt, WordCount: 300, TriageStatus: "normal",
		ArchiveStatus: "partial", ArchiveDetail: am.ArchiveDetail, StorageTier: "hot", VaultRelPath: relDir,
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := vault.PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold: %v", err)
	}

	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())

	res1, err := p.LocalizeExternalImages(ctx, artID)
	if err != nil {
		t.Fatalf("batch 1: %v", err)
	}
	if !res1.PromotedToHot || res1.TotalExternal != 60 || res1.LocalizedCount != 60 || res1.RemainingCount != 5 || !res1.Truncated || res1.Article.ArchiveStatus != "partial" {
		t.Fatalf("unexpected batch 1 result: %+v", res1)
	}
	m1, _ := vault.ReadArticleMeta(vaultDir, res1.Article.VaultRelPath)
	if len(m1.FailedImages) != 5 {
		t.Fatalf("expected 5 remaining FailedImages after batch 1, got %d", len(m1.FailedImages))
	}

	res2, err := p.LocalizeExternalImages(ctx, artID)
	if err != nil {
		t.Fatalf("batch 2: %v", err)
	}
	if res2.TotalExternal != 5 || res2.LocalizedCount != 5 || res2.FailedCount != 0 || res2.RemainingCount != 0 || res2.Truncated || res2.Article.ArchiveStatus != "archived" {
		t.Fatalf("unexpected batch 2 result: %+v", res2)
	}

	// Verify RebuildIndex and RunGC preserve all assets cleanly.
	metaDB2, err := meta.Open(filepath.Join(dir, "meta-rebuild.sqlite"))
	if err != nil {
		t.Fatalf("open rebuild db: %v", err)
	}
	defer func() { _ = metaDB2.Close() }()
	if _, err := vault.RebuildIndex(ctx, vaultDir, metaDB2, searchDB, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	gcStats, err := vault.RunGC(ctx, vaultDir, metaDB2, 1, false)
	if err != nil {
		t.Fatalf("run gc: %v", err)
	}
	if gcStats.DeletedFiles != 0 {
		t.Fatalf("expected 0 blobs deleted by GC, got %+v", gcStats)
	}
}

func TestRepeatedFailedImageReasonChangeNoDuplicateRevision(t *testing.T) {
	ctx := context.Background()
	pngStatus := http.StatusGatewayTimeout
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/post":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			prose := strings.Repeat("稳定的技术正文内容，用于校验失败原因变动不触发重复修订。", 12)
			_, _ = fmt.Fprintf(w, `<html><body><article><h1>Reason Stable</h1><p>%s</p><img src="%s/missing.png" alt="示意图"></article></body></html>`, prose, "http://"+r.Host)
		default:
			w.WriteHeader(pngStatus)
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

	p := NewPipeline(vaultDir, metaDB, media.NewStore(vaultDir, metaDB, nil, nil), "", "YungeTest/1.0", nil)
	p.SetHTTPClient(srv.Client())

	r1, err := p.CaptureURL(ctx, srv.URL+"/post", "manual", "")
	if err != nil {
		t.Fatalf("first capture: %v", err)
	}
	// First capture has 1/1 image failed -> QualityIssue(images_failed) only triggers for >= 2 images, so status is partial.
	if r1.Article.ArchiveStatus != "partial" {
		t.Fatalf("expected partial on 1/1 failed image, got %q (%s)", r1.Article.ArchiveStatus, r1.Article.ArchiveDetail)
	}
	m1, _ := vault.ReadArticleMeta(vaultDir, r1.Article.VaultRelPath)
	if len(m1.FailedImages) != 1 {
		t.Fatalf("expected 1 failed image entry, got %+v", m1.FailedImages)
	}
	bodySHA1 := vault.BodySHA256(func() string { b, _ := vault.ReadArticleFile(vaultDir, r1.Article.VaultRelPath, "article.md"); return string(b) }())

	// Second capture returns 404 instead of 504 -> Reason differs, but article.md anchor is identical so BodySHA256 is stable.
	pngStatus = http.StatusNotFound
	r2, err := p.CaptureURL(ctx, srv.URL+"/post", "manual", "")
	if err != nil {
		t.Fatalf("second capture: %v", err)
	}
	bodySHA2 := vault.BodySHA256(func() string { b, _ := vault.ReadArticleFile(vaultDir, r2.Article.VaultRelPath, "article.md"); return string(b) }())
	if bodySHA1 != bodySHA2 {
		t.Fatalf("expected identical BodySHA256 when only transient failure reason changed (got %s vs %s)", bodySHA1, bodySHA2)
	}
	if r2.RevisionCreated || r2.Article.RevisionCount != 0 {
		t.Fatalf("expected no duplicate revision when only transient failure reason changed, got created=%v count=%d", r2.RevisionCreated, r2.Article.RevisionCount)
	}
	md2, _ := vault.ReadArticleFile(vaultDir, r2.Article.VaultRelPath, "article.md")
	if strings.Contains(string(md2), "404") || strings.Contains(string(md2), "超时") {
		t.Fatalf("article.md anchor must not embed transient failure reason:\n%s", string(md2))
	}
	m2, _ := vault.ReadArticleMeta(vaultDir, r2.Article.VaultRelPath)
	if len(m2.FailedImages) != 1 || !strings.Contains(m2.FailedImages[0].Reason, "404") {
		t.Fatalf("expected updated reason in meta.json, got %+v", m2.FailedImages)
	}
}
