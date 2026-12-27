package vault

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
)

func TestFailedImageMarkersAndSearchStripping(t *testing.T) {
	blk := FormatFailedImageMarkdown("img_0_abcd1234", "架构图\n-->\n<script>alert(1)</script>", "https://img.example.com/a.png", false)
	inl := FormatFailedImageMarkdown("img_1_efgh5678", "表格图", "https://img.example.com/b.png", true)
	med := FormatMediaFallbackMarkdown("embed", "m_0_11223344", "哔哩哔哩视频", "Go 演示", "https://player.bilibili.com/player.html?bvid=BV1xx", "../../../../_blobs/aa/bb/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.webp")

	if strings.Contains(blk, "<script>") || strings.Contains(blk, "-->\n<script>") {
		t.Fatalf("expected sanitized alt in block marker, got:\n%s", blk)
	}
	if strings.Contains(inl, "\n") {
		t.Fatalf("inline marker must stay single-line:\n%s", inl)
	}
	// Inside-anchor variant emits plain non-link text (no nested Markdown link).
	inAnchor := FormatFailedImageMarkdown("img_2_cccc9999", "a|b", "https://img.example.com/c.png", true, true)
	if strings.Contains(inAnchor, "](") || strings.Contains(inAnchor, "|") {
		t.Fatalf("inside-anchor inline marker must omit link syntax and escape table pipes:\n%s", inAnchor)
	}
	if IsSafeBlobRelPath("../../../../_blobs/../../etc/passwd") {
		t.Fatal("must reject traversal path in IsSafeBlobRelPath")
	}
	if FormatFailedImageMarkdown("bad", "alt", "javascript:alert(1)", false) != "" {
		t.Fatal("must reject javascript: URL")
	}

	rawMD := strings.Join([]string{
		"---",
		"title: Test",
		"---",
		"",
		"真实正文段落。",
		"",
		blk,
		"",
		"| col1 | col2 |",
		"| --- | --- |",
		"| " + inl + " | ok |",
		"",
		med,
		"",
		"```markdown",
		"<!-- yunge-failed-img:start:fake -->",
		"> **配图未离线保存**：假图 · [查看原图](<https://evil.example.com/x.png>)",
		"<!-- yunge-failed-img:end:fake -->",
		"```",
		"",
	}, "\n")

	anchors := ParseFailedImageAnchors(rawMD)
	if len(anchors) != 2 {
		t.Fatalf("expected 2 real anchors (ignoring fenced code block), got %d: %+v", len(anchors), anchors)
	}
	if anchors[0].ID != "img_0_abcd1234" || anchors[0].Inline {
		t.Fatalf("unexpected first anchor: %+v", anchors[0])
	}
	if anchors[1].ID != "img_1_efgh5678" || !anchors[1].Inline {
		t.Fatalf("unexpected second anchor: %+v", anchors[1])
	}

	mediaBlocks := ParseMediaFallbackBlocks(rawMD)
	if len(mediaBlocks) != 1 || mediaBlocks[0].Kind != "embed" || mediaBlocks[0].Platform != "哔哩哔哩视频" || mediaBlocks[0].PosterRelPath == "" {
		t.Fatalf("unexpected media blocks: %+v", mediaBlocks)
	}

	stripped := StripSystemMarkersForSearch(rawMD)
	for _, banned := range []string{"img_0_abcd1234", "img_1_efgh5678", "哔哩哔哩视频", "https://img.example.com/a.png"} {
		if strings.Contains(stripped, banned) {
			t.Fatalf("expected %q stripped for FTS5, got:\n%s", banned, stripped)
		}
	}
	if !strings.Contains(stripped, "真实正文段落。") || !strings.Contains(stripped, "yunge-failed-img:start:fake") {
		t.Fatalf("expected prose and fenced code block preserved:\n%s", stripped)
	}

	// Replace block and inline anchors independently.
	md2, ok1 := ReplaceFailedImageAnchor(rawMD, "img_0_abcd1234", "架构图", "../../../../_blobs/11/22/one.webp")
	md3, ok2 := ReplaceFailedImageAnchor(md2, "img_1_efgh5678", "表格图", "../../../../_blobs/33/44/two.webp")
	if !ok1 || !ok2 {
		t.Fatalf("expected both replacements to succeed: ok1=%v ok2=%v", ok1, ok2)
	}
	if !strings.Contains(md3, "![架构图](../../../../_blobs/11/22/one.webp)") || !strings.Contains(md3, "| ![表格图](../../../../_blobs/33/44/two.webp) | ok |") {
		t.Fatalf("unexpected replaced markdown:\n%s", md3)
	}
	if !strings.Contains(md3, "yunge-failed-img:start:fake") {
		t.Fatalf("fenced code block must remain untouched:\n%s", md3)
	}
}

func TestSyncArticleMetaPreservesFailedImages(t *testing.T) {
	vaultDir := t.TempDir()
	relDir := ArticleRelDir("tracked", "sync.example.com", "2026-12-27T00:00:00Z", "synchash1", "Sync Meta")
	am := ArticleMeta{
		ID:            "a1",
		SiteKey:       "sync.example.com",
		SiteHost:      "sync.example.com",
		SiteMode:      "tracked",
		OriginalURL:   "https://sync.example.com/p",
		CanonicalURL:  "https://sync.example.com/p",
		URLHash:       "synchash1",
		Title:         "Sync Meta",
		ArchiveStatus: "partial",
		FailedImages: []FailedImageEntry{
			{ID: "img_0_aaaa1111", URL: "https://cdn.example.com/f.png", Alt: "图1", Reason: "下载超时"},
		},
	}
	if _, err := WriteArticleAtomic(vaultDir, "sync-init", relDir, am, "---\ntitle: Sync Meta\n---\n\nbody\n", "<p>body</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	art := meta.Article{
		ID:            "a1",
		VaultRelPath:  relDir,
		IsStarred:     true,
		ReadStatus:    "read",
		ArchiveStatus: "partial",
		ArchiveDetail: "仍有 1 张配图未离线保存",
	}
	if err := SyncArticleMeta(vaultDir, art); err != nil {
		t.Fatalf("sync meta: %v", err)
	}
	got, err := ReadArticleMeta(vaultDir, relDir)
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	if !got.IsStarred || len(got.FailedImages) != 1 || got.FailedImages[0].Reason != "下载超时" {
		t.Fatalf("expected FailedImages preserved across SyncArticleMeta, got %+v", got)
	}
	_ = filepath.Base(relDir)
}
