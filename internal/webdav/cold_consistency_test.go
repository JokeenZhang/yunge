package webdav

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/search"
	"github.com/yunge-org/yunge/internal/vault"
)

// R8 (WebDAV): ModeOverwrite deleting a collection syncs affected hot & cold articles (promoting cold)
// so RebuildIndex does not resurrect the deleted collection.
func TestR8_WebDAVOverwriteDeleteCollectionSyncsColdAndHot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	if err := vault.Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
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

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "wd.test", Host: "wd.test", Title: "WD", BaseURL: "https://wd.test", Mode: "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	col, err := metaDB.CreateCollection(ctx, "ToDeleteByWebDAV", "", 0)
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}

	seed := func(hash, title, pubDate string) meta.Article {
		rel := vault.ArticleRelDir("tracked", site.SiteKey, pubDate, hash, title)
		am := vault.ArticleMeta{
			ID: meta.NewID(), ShortID: meta.DeriveShortID(hash, 0),
			SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked",
			OriginalURL: "https://wd.test/" + hash, CanonicalURL: "https://wd.test/" + hash,
			URLHash: hash, Title: title, PublishedAt: pubDate,
			Collections: []string{col.Name}, ArchiveStatus: "archived",
			CreatedAt: pubDate, UpdatedAt: pubDate,
		}
		if _, err := vault.WriteArticleAtomic(vaultDir, "wd_"+hash, rel, am, "body", "<p>body</p>"); err != nil {
			t.Fatalf("write article: %v", err)
		}
		a, err := metaDB.UpsertArticle(ctx, meta.Article{
			ID: am.ID, ShortID: am.ShortID, SiteID: site.ID,
			OriginalURL: am.OriginalURL, CanonicalURL: am.CanonicalURL,
			URLHash: hash, Title: title, PublishedAt: pubDate,
			ArchiveStatus: "archived", StorageTier: "hot", VaultRelPath: rel,
			CreatedAt: pubDate, UpdatedAt: pubDate,
		})
		if err != nil {
			t.Fatalf("upsert article: %v", err)
		}
		if err := metaDB.AddArticleToCollection(ctx, col.ID, a.ID); err != nil {
			t.Fatalf("link collection: %v", err)
		}
		return a
	}

	coldArt := seed("wdcold0001", "Cold WD", "2022-01-01T00:00:00Z")
	hotArt := seed("wdhot00002", "Hot WD", "2026-12-01T00:00:00Z")
	if _, err := vault.PackCold(ctx, vaultDir, metaDB, 90, false); err != nil {
		t.Fatalf("pack cold: %v", err)
	}
	coldArt, _ = metaDB.GetArticle(ctx, coldArt.ID)
	if !vault.IsColdPath(coldArt.VaultRelPath) {
		t.Fatalf("expected coldArt packed")
	}

	bundle := UserDataBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUserData,
		Collections:   []CollectionEntry{},
	}
	report, err := ImportUserData(ctx, metaDB, vaultDir, bundle, ModeOverwrite)
	if err != nil {
		t.Fatalf("import overwrite: %v", err)
	}
	if report.CollectionsRemoved != 1 {
		t.Fatalf("expected 1 collection removed, got %+v", report)
	}

	gotCold, _ := metaDB.GetArticle(ctx, coldArt.ID)
	if gotCold.StorageTier != "hot" {
		t.Fatalf("expected cold article promoted after WebDAV collection delete, got %+v", gotCold)
	}
	cm, _ := vault.ReadArticleMeta(vaultDir, gotCold.VaultRelPath)
	hm, _ := vault.ReadArticleMeta(vaultDir, hotArt.VaultRelPath)
	if len(cm.Collections) != 0 || len(hm.Collections) != 0 {
		t.Fatalf("expected empty collections in meta.json, cold=%+v hot=%+v", cm.Collections, hm.Collections)
	}

	if _, err := vault.RebuildIndex(ctx, vaultDir, metaDB, searchDB, nil); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	cols, _ := metaDB.ListCollections(ctx)
	if len(cols) != 0 {
		t.Fatalf("expected deleted collection not resurrected after rebuild, got %+v", cols)
	}
}
