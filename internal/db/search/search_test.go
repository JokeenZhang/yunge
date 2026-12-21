package search

import (
	"context"
	"path/filepath"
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
}
