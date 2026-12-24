package triage

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
)

func TestBuiltinRulesAboutAndSponsored(t *testing.T) {
	rules := meta.BuiltinTriageRules()

	tests := []struct {
		name       string
		in         Input
		wantMatch  bool
		wantReason string
	}{
		{
			name:       "about url path",
			in:         Input{URL: "https://blog.example.com/about-me/", Title: "Alice", Body: "Hello"},
			wantMatch:  true,
			wantReason: "about_page",
		},
		{
			name:       "self intro title",
			in:         Input{URL: "https://blog.example.com/p/123", Title: "自我介绍", Body: "Hi"},
			wantMatch:  true,
			wantReason: "about_page",
		},
		{
			name:       "explicit sponsored title",
			in:         Input{URL: "https://blog.example.com/posts/cloud", Title: "【推广】某云服务器深度体验", Body: "正文内容"},
			wantMatch:  true,
			wantReason: "sponsored",
		},
		{
			name:       "explicit sponsored body",
			in:         Input{URL: "https://blog.example.com/posts/tool", Title: "效率工具", Body: "本文为品牌合作推广，以下是体验。"},
			wantMatch:  true,
			wantReason: "sponsored",
		},
		{
			name:      "promo combo body does not match with default disabled rule",
			in:        Input{URL: "https://blog.example.com/posts/deal", Title: "好物分享", Body: "使用专属折扣优惠码 ABC，点击下方链接下单即可。"},
			wantMatch: false,
		},
		{
			name:      "normal tech review with single keyword",
			in:        Input{URL: "https://blog.example.com/posts/go-gc", Title: "Go GC 调优指南", Body: "某云厂商最近有优惠，不过本文只讨论内存分配与三色标记算法。"},
			wantMatch: false,
		},
		{
			name:      "normal post mentioning about in path",
			in:        Input{URL: "https://blog.example.com/posts/all-about-sqlite", Title: "All About SQLite WAL", Body: "SQLite write-ahead logging internals."},
			wantMatch: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Evaluate(rules, tc.in)
			if ok != tc.wantMatch {
				t.Fatalf("match=%v want %v (got=%+v)", ok, tc.wantMatch, got)
			}
			if tc.wantMatch && got.Reason != tc.wantReason {
				t.Fatalf("reason=%q want %q", got.Reason, tc.wantReason)
			}
		})
	}

	// Verify promo combo rule is still present and works when explicitly enabled.
	foundCombo := false
	for i := range rules {
		if rules[i].ID == "builtin-sponsored-promo-combo" {
			foundCombo = true
			if rules[i].Enabled {
				t.Fatalf("expected builtin-sponsored-promo-combo disabled by default")
			}
			rules[i].Enabled = true
		}
	}
	if !foundCombo {
		t.Fatalf("missing builtin-sponsored-promo-combo rule")
	}
	got, ok := Evaluate(rules, Input{URL: "https://blog.example.com/posts/deal", Title: "好物分享", Body: "使用专属折扣优惠码 ABC，点击下方链接下单即可。"})
	if !ok || got.Reason != "sponsored" {
		t.Fatalf("expected enabled promo combo rule to match sponsored, got ok=%v res=%+v", ok, got)
	}
}

func TestCustomRuleHostScopeAndOperators(t *testing.T) {
	rules := []meta.TriageRule{
		{
			ID:        "custom-weekly",
			Name:      "周报归档",
			Category:  "custom",
			Enabled:   true,
			Priority:  30,
			ScopeHost: "news.example.com",
			MatchMode: "all",
			Action:    "mark_low_value",
			Conditions: []meta.TriageCondition{
				{Field: "url", Operator: "prefix", Value: "/weekly/"},
				{Field: "word_count", Operator: "lt", Value: "500"},
			},
		},
		{
			ID:        "disabled-rule",
			Name:      "禁用规则",
			Category:  "custom",
			Enabled:   false,
			Priority:  5,
			MatchMode: "any",
			Action:    "mark_low_value",
			Conditions: []meta.TriageCondition{
				{Field: "title", Operator: "contains", Value: "Go"},
			},
		},
	}

	res, ok := Evaluate(rules, Input{
		URL:       "https://sub.news.example.com/weekly/2026-01",
		Host:      "sub.news.example.com",
		Title:     "Go 周报 #1",
		WordCount: 300,
	})
	if !ok || res.Reason != "周报归档" {
		t.Fatalf("expected custom rule match, got ok=%v res=%+v", ok, res)
	}

	// Fails word_count condition.
	if _, ok := Evaluate(rules, Input{
		URL:       "https://news.example.com/weekly/2026-02",
		Host:      "news.example.com",
		Title:     "长文周报",
		WordCount: 1200,
	}); ok {
		t.Fatalf("expected no match when word_count >= 500")
	}

	// Fails scope_host condition.
	if _, ok := Evaluate(rules, Input{
		URL:       "https://other.example.org/weekly/2026-02",
		Host:      "other.example.org",
		Title:     "其他站周报",
		WordCount: 200,
	}); ok {
		t.Fatalf("expected no match outside scope_host")
	}
}

func TestValidateRule(t *testing.T) {
	badRegex := meta.TriageRule{
		Name:       "bad",
		MatchMode:  "any",
		Action:     "mark_low_value",
		Conditions: []meta.TriageCondition{{Field: "title", Operator: "regex", Value: "[unclosed"}},
	}
	if err := ValidateRule(badRegex); err == nil {
		t.Fatalf("expected invalid regex error")
	}

	badWordCount := meta.TriageRule{
		Name:       "bad-wc",
		MatchMode:  "any",
		Action:     "mark_low_value",
		Conditions: []meta.TriageCondition{{Field: "word_count", Operator: "contains", Value: "100"}},
	}
	if err := ValidateRule(badWordCount); err == nil {
		t.Fatalf("expected unsupported operator error for word_count")
	}

	valid := meta.TriageRule{
		Name:       "短文",
		MatchMode:  "any",
		Action:     "mark_low_value",
		Conditions: []meta.TriageCondition{{Field: "word_count", Operator: "lt", Value: "300"}},
	}
	if err := ValidateRule(valid); err != nil {
		t.Fatalf("expected valid rule, got %v", err)
	}
}

func TestRescanLibraryManualLockAndAutoRestore(t *testing.T) {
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

	site, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "rescan.example.com",
		Host:    "rescan.example.com",
		Title:   "Rescan Blog",
		BaseURL: "https://rescan.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	writeArt := func(slug, title, body, triageStatus, triageReason, triageSource string) meta.Article {
		rel := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-01T00:00:00Z", slug, title)
		id := meta.NewID()
		am := vault.ArticleMeta{
			ID:            id,
			SiteKey:       site.SiteKey,
			SiteHost:      site.Host,
			SiteMode:      "tracked",
			OriginalURL:   "https://rescan.example.com/" + slug,
			CanonicalURL:  "https://rescan.example.com/" + slug,
			URLHash:       slug,
			Title:         title,
			TriageStatus:  triageStatus,
			TriageReason:  triageReason,
			TriageSource:  triageSource,
			ArchiveStatus: "archived",
		}
		if _, err := vault.WriteArticleAtomic(vaultDir, slug, rel, am, "---\ntitle: "+title+"\n---\n\n"+body+"\n", "<p>"+body+"</p>"); err != nil {
			t.Fatalf("write %s: %v", slug, err)
		}
		art, err := metaDB.UpsertArticle(ctx, meta.Article{
			ID:            id,
			SiteID:        site.ID,
			OriginalURL:   am.OriginalURL,
			CanonicalURL:  am.CanonicalURL,
			URLHash:       slug,
			Title:         title,
			TriageStatus:  triageStatus,
			TriageReason:  triageReason,
			TriageSource:  triageSource,
			ArchiveStatus: "archived",
			VaultRelPath:  rel,
		})
		if err != nil {
			t.Fatalf("upsert %s: %v", slug, err)
		}
		return art
	}

	// Custom rule flags titles containing "水文".
	rule, err := metaDB.CreateTriageRule(ctx, meta.TriageRule{
		Name:       "水文过滤",
		Enabled:    true,
		MatchMode:  "any",
		Conditions: []meta.TriageCondition{{Field: "title", Operator: "contains", Value: "水文"}},
	})
	if err != nil {
		t.Fatalf("create rule: %v", err)
	}

	autoArt := writeArt("auto1", "今日水文分享", "普通内容", StatusNormal, "", "")
	manualArt := writeArt("manual1", "手工保留水文", "普通内容", StatusNormal, "", SourceManual)

	// Apply rescan: marks autoArt low_value, leaves manualArt locked as normal.
	res1, err := RescanLibrary(ctx, metaDB, vaultDir, false, nil)
	if err != nil {
		t.Fatalf("rescan apply 1: %v", err)
	}
	if res1.NewlyLowValue != 1 || res1.RestoredNormal != 0 {
		t.Fatalf("unexpected rescan 1 stats: %+v", res1)
	}
	a1, _ := metaDB.GetArticle(ctx, autoArt.ID)
	m1, _ := metaDB.GetArticle(ctx, manualArt.ID)
	if a1.TriageStatus != StatusLowValue || a1.TriageSource != SourceAuto {
		t.Fatalf("expected autoArt marked low_value(auto), got %+v", a1)
	}
	if m1.TriageStatus != StatusNormal || m1.TriageSource != SourceManual {
		t.Fatalf("manual lock was overwritten by rescan: %+v", m1)
	}

	// Disable the rule and rescan: autoArt MUST revert to normal and sync meta.json.
	off := false
	if _, err := metaDB.UpdateTriageRule(ctx, rule.ID, meta.TriageRulePatch{Enabled: &off}); err != nil {
		t.Fatalf("disable rule: %v", err)
	}
	res2, err := RescanLibrary(ctx, metaDB, vaultDir, false, nil)
	if err != nil {
		t.Fatalf("rescan apply 2: %v", err)
	}
	if res2.RestoredNormal != 1 || res2.NewlyLowValue != 0 {
		t.Fatalf("expected 1 auto restored to normal, got %+v", res2)
	}
	a2, _ := metaDB.GetArticle(ctx, autoArt.ID)
	if a2.TriageStatus != StatusNormal || a2.TriageReason != "" {
		t.Fatalf("expected autoArt restored to normal, got %+v", a2)
	}
	amDisk, err := vault.ReadArticleMeta(vaultDir, a2.VaultRelPath)
	if err != nil || amDisk.TriageStatus != StatusNormal || amDisk.TriageReason != "" {
		t.Fatalf("meta.json not synced on auto restore: %+v err=%v", amDisk, err)
	}
}

func TestOrganizeRuleValidationEvaluationAndRescan(t *testing.T) {
	// Validation: requires at least one action.
	if err := ValidateOrganizeRule(meta.OrganizeRule{
		Name:       "NoAction",
		Conditions: []meta.TriageCondition{{Field: "title", Operator: "contains", Value: "Go"}},
	}); err == nil {
		t.Fatal("expected validation error when no action is set")
	}

	// Evaluation merges all matching rules additively.
	rules := []meta.OrganizeRule{
		{
			ID: "r1", Name: "Go Rule", Enabled: true, Priority: 10, MatchMode: "any",
			Conditions:   []meta.TriageCondition{{Field: "title", Operator: "contains", Value: "Go"}},
			AddTags:      []string{"Go", "后端"},
			CollectionID: "col-a",
		},
		{
			ID: "r2", Name: "Deep Rule", Enabled: true, Priority: 20, MatchMode: "any",
			Conditions:   []meta.TriageCondition{{Field: "word_count", Operator: "gt", Value: "500"}},
			AddTags:      []string{"go", "长文"},
			CollectionID: "col-b",
			MarkStarred:  true,
		},
		{
			ID: "r3", Name: "Disabled", Enabled: false, Priority: 5, MatchMode: "any",
			Conditions: []meta.TriageCondition{{Field: "title", Operator: "contains", Value: "Go"}},
			AddTags:    []string{"Ignored"},
		},
	}
	match, ok := EvaluateOrganize(rules, Input{Title: "Go Runtime Deep Dive", WordCount: 1200})
	if !ok || !match.MarkStarred || len(match.AddTags) != 3 || len(match.CollectionIDs) != 2 {
		t.Fatalf("unexpected merged match: ok=%v match=%+v", ok, match)
	}

	// RescanOrganizeLibrary: dry-run makes no writes; apply adds tags/valid collection/star and skips missing collection.
	ctx := context.Background()
	dir := t.TempDir()
	vaultDir := filepath.Join(dir, "vault")
	metaDB, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = metaDB.Close() }()

	col, err := metaDB.CreateCollection(ctx, "Go 精选", "", 0)
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	site, _ := metaDB.UpsertSite(ctx, meta.Site{SiteKey: "org.example.com", Host: "org.example.com", Title: "Org", BaseURL: "https://org.example.com", Mode: "tracked"})
	rel := vault.ArticleRelDir("tracked", site.SiteKey, "2026-12-01T00:00:00Z", "org1", "Go Article")
	id := meta.NewID()
	am := vault.ArticleMeta{ID: id, SiteKey: site.SiteKey, SiteHost: site.Host, SiteMode: "tracked", OriginalURL: "https://org.example.com/1", CanonicalURL: "https://org.example.com/1", URLHash: "org1", Title: "Go Article", ArchiveStatus: "archived"}
	if _, err := vault.WriteArticleAtomic(vaultDir, "org1", rel, am, "---\ntitle: Go Article\n---\n\nRust and Go.\n", "<p>Rust and Go.</p>"); err != nil {
		t.Fatalf("write article: %v", err)
	}
	if _, err := metaDB.UpsertArticle(ctx, meta.Article{ID: id, SiteID: site.ID, OriginalURL: am.OriginalURL, CanonicalURL: am.CanonicalURL, URLHash: "org1", Title: am.Title, WordCount: 800, ArchiveStatus: "archived", VaultRelPath: rel}); err != nil {
		t.Fatalf("upsert article: %v", err)
	}
	_, _ = metaDB.CreateOrganizeRule(ctx, meta.OrganizeRule{
		Name: "Valid Col", Enabled: true, Priority: 10, MatchMode: "any",
		Conditions: []meta.TriageCondition{{Field: "title", Operator: "contains", Value: "Go"}},
		AddTags: []string{"Go"}, CollectionID: col.ID, MarkStarred: true,
	})
	_, _ = metaDB.CreateOrganizeRule(ctx, meta.OrganizeRule{
		Name: "Missing Col", Enabled: true, Priority: 20, MatchMode: "any",
		Conditions: []meta.TriageCondition{{Field: "body", Operator: "contains", Value: "Rust"}},
		AddTags: []string{"Rust"}, CollectionID: "deleted-col-id",
	})

	dry, err := RescanOrganizeLibrary(ctx, metaDB, vaultDir, true, nil)
	if err != nil || dry.Changed != 1 || dry.TagsAdded != 2 || dry.CollectionsAdded != 1 || dry.StarredCount != 1 {
		t.Fatalf("unexpected dry-run result: %+v err=%v", dry, err)
	}
	before, _ := metaDB.GetArticle(ctx, id)
	if before.IsStarred || len(before.Tags) != 0 {
		t.Fatalf("dry-run mutated article: %+v", before)
	}

	applied, err := RescanOrganizeLibrary(ctx, metaDB, vaultDir, false, nil)
	if err != nil || applied.Changed != 1 {
		t.Fatalf("unexpected apply result: %+v err=%v", applied, err)
	}
	after, _ := metaDB.GetArticle(ctx, id)
	if !after.IsStarred || len(after.Tags) != 2 || len(after.CollectionIDs) != 1 || after.CollectionIDs[0] != col.ID {
		t.Fatalf("unexpected article after apply: %+v", after)
	}
	diskMeta, err := vault.ReadArticleMeta(vaultDir, rel)
	if err != nil || !diskMeta.IsStarred || len(diskMeta.Tags) != 2 || len(diskMeta.Collections) != 1 {
		t.Fatalf("meta.json not synced after organize rescan: %+v err=%v", diskMeta, err)
	}
}
