package search

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestFTS5TrigramSearchAndSafety(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "search.sqlite"))
	if err != nil {
		t.Fatalf("open search db: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	docs := []Document{
		{
			ArticleID: "art-1",
			SiteHost:  "blog.example.com",
			Title:     "深入理解 SQLite 并发与 WAL 模式",
			Author:    "Alice",
			TagsText:  "database sqlite",
			BodyText:  "本文介绍 SQLite 在 NAS 环境下的 WAL 持久化机制与双连接池实践。",
		},
		{
			ArticleID: "art-2",
			SiteHost:  "notes.example.org",
			Title:     "Go Memory Management with GOMEMLIMIT",
			Author:    "Bob",
			TagsText:  "golang performance",
			BodyText:  "Setting GOMEMLIMIT keeps Docker container RSS predictable under bursts.",
		},
	}
	for _, doc := range docs {
		if err := db.Upsert(ctx, doc); err != nil {
			t.Fatalf("upsert %s: %v", doc.ArticleID, err)
		}
	}

	// Queries shorter than 3 runes return empty without error (caller falls back to LIKE).
	shortHits, err := db.Query(ctx, "Go", 10)
	if err != nil {
		t.Fatalf("short query error: %v", err)
	}
	if len(shortHits) != 0 {
		t.Fatalf("expected 0 hits for <3 rune query, got %d", len(shortHits))
	}

	// Chinese trigram search (>= 3 runes).
	zhHits, err := db.Query(ctx, "持久化", 10)
	if err != nil {
		t.Fatalf("zh query: %v", err)
	}
	if len(zhHits) != 1 || zhHits[0].ArticleID != "art-1" {
		t.Fatalf("unexpected zh hits: %+v", zhHits)
	}

	// Case-insensitive English trigram search.
	enHits, err := db.Query(ctx, "gomemlimit", 10)
	if err != nil {
		t.Fatalf("en query: %v", err)
	}
	if len(enHits) != 1 || enHits[0].ArticleID != "art-2" {
		t.Fatalf("unexpected en hits: %+v", enHits)
	}

	// Special FTS5 syntax characters must not cause query errors.
	if _, err := db.Query(ctx, `"unclosed AND OR * (sqlite)`, 10); err != nil {
		t.Fatalf("special char query failed: %v", err)
	}

	// Site-scoped QueryPage restricts hits strictly to matching site_host and reports total count.
	siteHits, total, err := db.QueryPage(ctx, "sqlite", "blog.example.com", 10, 0)
	if err != nil || total != 1 || len(siteHits) != 1 || siteHits[0].ArticleID != "art-1" {
		t.Fatalf("unexpected site-scoped query: hits=%+v total=%d err=%v", siteHits, total, err)
	}
	noneHits, noneTotal, err := db.QueryPage(ctx, "sqlite", "notes.example.org", 10, 0)
	if err != nil || noneTotal != 0 || len(noneHits) != 0 {
		t.Fatalf("expected 0 hits on other host, got hits=%+v total=%d err=%v", noneHits, noneTotal, err)
	}

	// Two-stage QueryIDs + FetchSnippets returns snippets only for requested rowids.
	if emptyIDs, err := db.QueryIDs(ctx, "Go", "", 10); err != nil || len(emptyIDs) != 0 {
		t.Fatalf("expected empty QueryIDs for <3 rune query, got %+v err=%v", emptyIDs, err)
	}
	idHits, err := db.QueryIDs(ctx, "sqlite", "", 10)
	if err != nil || len(idHits) != 1 || idHits[0].ArticleID != "art-1" {
		t.Fatalf("unexpected QueryIDs result: %+v err=%v", idHits, err)
	}
	if emptySnips, err := db.FetchSnippets(ctx, "sqlite", nil); err != nil || len(emptySnips) != 0 {
		t.Fatalf("expected empty FetchSnippets for nil rowids, got %+v err=%v", emptySnips, err)
	}
	snips, err := db.FetchSnippets(ctx, "sqlite", []int64{idHits[0].RowID, idHits[0].RowID})
	if err != nil || !strings.Contains(snips["art-1"], "<mark>") {
		t.Fatalf("expected <mark> snippet from FetchSnippets, got %+v err=%v", snips, err)
	}
}
