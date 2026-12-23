package meta

import (
	"context"
	"path/filepath"
	"testing"
)

func TestShortIDGenerationCollisionAndDualLookup(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Verify format and determinism.
	s1 := DeriveShortID("0123456789abcdef0123456789", 0)
	if !IsValidShortID(s1) || s1 != "0123456789" {
		t.Fatalf("expected hex prefix 0123456789, got %q", s1)
	}
	s2 := DeriveShortID("0123456789abcdef0123456789", 1)
	if !IsValidShortID(s2) || s2 == s1 {
		t.Fatalf("collision retry must produce distinct valid 10-char hex, got %q", s2)
	}
	siteShort := DeriveShortID("tonybai.com", 0)
	if !IsValidShortID(siteShort) {
		t.Fatalf("expected valid 10-char hex for site_key, got %q", siteShort)
	}

	// Create site and verify dual lookup by ULID and short_id.
	site, err := db.UpsertSite(ctx, Site{
		SiteKey: "alpha.example.com",
		Host:    "alpha.example.com",
		Title:   "Alpha",
		BaseURL: "https://alpha.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	if !IsValidShortID(site.ShortID) {
		t.Fatalf("expected valid site short_id, got %q", site.ShortID)
	}
	gotByShort, err := db.GetSite(ctx, site.ShortID)
	if err != nil || gotByShort.ID != site.ID {
		t.Fatalf("GetSite by short_id failed: %+v err=%v", gotByShort, err)
	}

	// Force a 10-char prefix collision between two distinct articles.
	a1, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://alpha.example.com/1",
		CanonicalURL:  "https://alpha.example.com/1",
		URLHash:       "deadbeef001111111111111111111111",
		Title:         "First",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert a1: %v", err)
	}
	a2, err := db.UpsertArticle(ctx, Article{
		SiteID:        site.ID,
		OriginalURL:   "https://alpha.example.com/2",
		CanonicalURL:  "https://alpha.example.com/2",
		URLHash:       "deadbeef002222222222222222222222",
		Title:         "Second",
		ArchiveStatus: "archived",
	})
	if err != nil {
		t.Fatalf("upsert a2: %v", err)
	}
	if !IsValidShortID(a1.ShortID) || !IsValidShortID(a2.ShortID) {
		t.Fatalf("expected valid short_ids: a1=%q a2=%q", a1.ShortID, a2.ShortID)
	}
	if a1.ShortID == a2.ShortID {
		t.Fatalf("collision was not resolved: both got %q", a1.ShortID)
	}

	// Dual lookup and UpdateArticle using short_id.
	starred := true
	upd, err := db.UpdateArticle(ctx, a2.ShortID, ArticlePatch{IsStarred: &starred})
	if err != nil || !upd.IsStarred || upd.ID != a2.ID {
		t.Fatalf("UpdateArticle via short_id failed: %+v err=%v", upd, err)
	}

	// LookupArticleLinksByURLHashes returns ShortID.
	links, err := db.LookupArticleLinksByURLHashes(ctx, []string{a1.URLHash, a2.URLHash})
	if err != nil || links[a1.URLHash].ShortID != a1.ShortID || links[a2.URLHash].ShortID != a2.ShortID {
		t.Fatalf("LookupArticleLinksByURLHashes missing short_id: %+v err=%v", links, err)
	}
}
