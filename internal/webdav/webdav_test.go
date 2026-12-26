package webdav

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
)

func openTestMetaDB(t *testing.T) (*meta.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, filepath.Join(dir, "vault")
}

func TestWebDAVClientLifecycleAndRedaction(t *testing.T) {
	var mu sync.Mutex
	dirs := map[string]bool{"/": true}
	files := map[string][]byte{}
	secret := "super-secret-dav-pass"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "alice" || pass != secret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(http.StatusMultiStatus)
		case "MKCOL":
			p := strings.TrimRight(r.URL.Path, "/")
			if dirs[p] {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			dirs[p] = true
			w.WriteHeader(http.StatusCreated)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			files[r.URL.Path] = body
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			data, exists := files[r.URL.Path]
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Endpoint:        srv.URL,
		Username:        "alice",
		Password:        secret,
		RemoteDir:       "/backups/yunge",
		AllowPrivateLAN: true,
	}, srv.Client())
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if err := client.Test(context.Background()); err != nil {
		t.Fatalf("test failed: %v", err)
	}
	if err := client.EnsureDir(context.Background()); err != nil {
		t.Fatalf("ensure dir failed: %v", err)
	}
	if err := client.PutFile(context.Background(), UserDataFileName, []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("put file failed: %v", err)
	}
	got, err := client.GetFile(context.Background(), UserDataFileName)
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("get file mismatch: %q err=%v", got, err)
	}
	if _, err := client.GetFile(context.Background(), UIPrefsFileName); !errors.Is(err, ErrRemoteNotFound) {
		t.Fatalf("expected ErrRemoteNotFound, got %v", err)
	}

	// Ensure endpoint with embedded credentials is rejected.
	if _, err := NewClient(Config{Endpoint: "https://alice:" + secret + "@dav.example.com"}, nil); err == nil {
		t.Fatal("expected embedded credentials in endpoint to be rejected")
	}

	// Ensure sanitizeErr strips password.
	sanitized := client.sanitizeErr(errors.New("dial failed with token " + secret))
	if strings.Contains(sanitized.Error(), secret) {
		t.Fatalf("password leaked in sanitized error: %v", sanitized)
	}
}

func TestUserDataExportImportMergeAndOverwrite(t *testing.T) {
	ctx := context.Background()
	srcDB, _ := openTestMetaDB(t)
	g, err := srcDB.CreateSiteGroup(ctx, "Go 博客", "🐹", 1)
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	site, err := srcDB.UpsertSite(ctx, meta.Site{
		SiteKey:            "go.example.com",
		Host:               "go.example.com",
		GroupID:            g.ID,
		Title:              "Go Example",
		BaseURL:            "https://go.example.com",
		Mode:               "tracked",
		SyncEnabled:        true,
		WatchEnabled:       true,
		WatchIntervalHours: 12,
	})
	if err != nil {
		t.Fatalf("upsert site: %v", err)
	}
	_ = site
	if _, err := srcDB.CreateCollection(ctx, "系统设计", "架构合集", 2); err != nil {
		t.Fatalf("create collection: %v", err)
	}
	if _, err := srcDB.CreateAdCleanRule(ctx, meta.AdCleanRule{
		Name:      "自定义横幅",
		Enabled:   true,
		MatchType: "css",
		Pattern:   ".custom-ad",
	}); err != nil {
		t.Fatalf("create ad rule: %v", err)
	}
	if err := srcDB.SetAdCleanDefaultEnabled(ctx, false); err != nil {
		t.Fatalf("set ad clean default: %v", err)
	}

	bundle, err := ExportUserData(ctx, srcDB)
	if err != nil {
		t.Fatalf("export user data: %v", err)
	}
	raw, _ := json.Marshal(bundle)
	parsed, err := ParseUserData(raw)
	if err != nil {
		t.Fatalf("parse user data: %v", err)
	}

	dstDB, dstVault := openTestMetaDB(t)
	// Add pre-existing local group/collection/site with an article.
	if _, err := dstDB.CreateSiteGroup(ctx, "本地旧组", "", 9); err != nil {
		t.Fatalf("create local group: %v", err)
	}
	if _, err := dstDB.CreateCollection(ctx, "本地合集", "", 9); err != nil {
		t.Fatalf("create local collection: %v", err)
	}
	localSite, err := dstDB.UpsertSite(ctx, meta.Site{
		SiteKey: "keep-article.example.com",
		Host:    "keep-article.example.com",
		Title:   "Keep Me",
		BaseURL: "https://keep-article.example.com",
		Mode:    "tracked",
	})
	if err != nil {
		t.Fatalf("upsert local site: %v", err)
	}
	if _, err := dstDB.UpsertArticle(ctx, meta.Article{
		SiteID:        localSite.ID,
		OriginalURL:   "https://keep-article.example.com/post-1",
		CanonicalURL:  "https://keep-article.example.com/post-1",
		URLHash:       "deadbeef01",
		Title:         "Must Not Be Deleted",
		ArchiveStatus: "archived",
	}); err != nil {
		t.Fatalf("upsert local article: %v", err)
	}

	// Merge keeps local entries.
	if _, err := ImportUserData(ctx, dstDB, dstVault, parsed, ModeMerge); err != nil {
		t.Fatalf("merge import failed: %v", err)
	}
	groups, _ := dstDB.ListSiteGroups(ctx)
	if len(groups) != 2 {
		t.Fatalf("expected 2 groups after merge, got %d", len(groups))
	}

	// Overwrite removes stale group/collection and disables absent site sync without deleting articles.
	report, err := ImportUserData(ctx, dstDB, dstVault, parsed, ModeOverwrite)
	if err != nil {
		t.Fatalf("overwrite import failed: %v", err)
	}
	if report.GroupsRemoved != 1 || report.CollectionsRemoved != 1 || report.SitesDisabled != 1 {
		t.Fatalf("unexpected overwrite report: %+v", report)
	}
	artPage, err := dstDB.ListArticles(ctx, meta.ArticleFilter{Limit: 10})
	if err != nil || len(artPage.Items) != 1 || artPage.Items[0].Title != "Must Not Be Deleted" {
		t.Fatalf("overwrite deleted archived article: %+v err=%v", artPage.Items, err)
	}
	defaultOn, _ := dstDB.GetAdCleanDefaultEnabled(ctx)
	if defaultOn {
		t.Fatal("expected ad clean default toggle to be restored to false")
	}
	if _, err := os.Stat(filepath.Join(dstVault, "ad_clean_rules.json")); err != nil {
		t.Fatalf("expected ad_clean_rules.json synced to vault: %v", err)
	}
}

func TestUIPrefsSeparateWebAndDesktopNamespaces(t *testing.T) {
	ctx := context.Background()
	db, vaultDir := openTestMetaDB(t)
	trueVal := true
	initial := UIPrefsBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUIPrefs,
		Web: WebUIPrefs{
			Theme:                "dark",
			SidebarWidth:         300,
			ReaderListWidth:      340,
			FontSize:             "lg",
			ListView:             "card",
			RewriteInternalLinks: &trueVal,
		},
		Desktop: map[string]any{
			"window_width":  1440,
			"window_height": 900,
			"tray_enabled":  true,
		},
	}
	if _, err := ImportUIPrefs(ctx, db, vaultDir, initial, ModeOverwrite); err != nil {
		t.Fatalf("import initial ui prefs: %v", err)
	}
	// Merge web theme only; desktop namespace must stay completely intact.
	merged, err := ImportUIPrefs(ctx, db, vaultDir, UIPrefsBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUIPrefs,
		Web:           WebUIPrefs{Theme: "light", SidebarWidth: 999, ReaderListWidth: 999},
		Desktop:       map[string]any{"shortcut_capture": "Cmd+Shift+Y"},
	}, ModeMerge)
	if err != nil {
		t.Fatalf("merge ui prefs: %v", err)
	}
	if merged.Web.Theme != "light" || merged.Web.FontSize != "lg" || merged.Web.SidebarWidth != 480 || merged.Web.ReaderListWidth != 520 {
		t.Fatalf("unexpected merged web prefs: %+v", merged.Web)
	}
	if merged.Desktop["window_width"] != float64(1440) || merged.Desktop["shortcut_capture"] != "Cmd+Shift+Y" {
		t.Fatalf("desktop namespace was not preserved: %+v", merged.Desktop)
	}
	if _, err := os.Stat(filepath.Join(vaultDir, "ui_prefs.json")); err != nil {
		t.Fatalf("expected vault/ui_prefs.json synced: %v", err)
	}

	// Overwrite with omitted (nil) desktop namespace must keep existing desktop intact.
	ow, err := ImportUIPrefs(ctx, db, vaultDir, UIPrefsBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUIPrefs,
		Web:           WebUIPrefs{Theme: "dark"},
		Desktop:       nil,
	}, ModeOverwrite)
	if err != nil {
		t.Fatalf("overwrite ui prefs with nil desktop: %v", err)
	}
	if ow.Desktop["window_width"] != float64(1440) || ow.Desktop["shortcut_capture"] != "Cmd+Shift+Y" {
		t.Fatalf("overwrite with nil desktop wiped desktop settings: %+v", ow.Desktop)
	}

	// Sepia theme must round-trip cleanly; unknown themes must be dropped by sanitization.
	sepia, err := ImportUIPrefs(ctx, db, vaultDir, UIPrefsBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUIPrefs,
		Web:           WebUIPrefs{Theme: "sepia"},
	}, ModeMerge)
	if err != nil {
		t.Fatalf("merge sepia ui prefs: %v", err)
	}
	if sepia.Web.Theme != "sepia" {
		t.Fatalf("expected sepia theme preserved, got %q", sepia.Web.Theme)
	}
	reloaded, err := ExportUIPrefs(ctx, db)
	if err != nil || reloaded.Web.Theme != "sepia" {
		t.Fatalf("expected exported theme sepia, got %q err=%v", reloaded.Web.Theme, err)
	}
	if sanitized := SanitizeWebUIPrefs(WebUIPrefs{Theme: "neon"}); sanitized.Theme != "" {
		t.Fatalf("expected unknown theme stripped, got %q", sanitized.Theme)
	}
	if autoTheme := SanitizeWebUIPrefs(WebUIPrefs{Theme: "auto"}); autoTheme.Theme != "auto" {
		t.Fatalf("expected auto theme preserved, got %q", autoTheme.Theme)
	}

	// Reader 2.0 typography preferences (xl, serif, wide) round-trip cleanly.
	typo, err := ImportUIPrefs(ctx, db, vaultDir, UIPrefsBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUIPrefs,
		Web: WebUIPrefs{
			FontSize:    "xl",
			FontFamily:  "serif",
			ReaderWidth: "wide",
		},
	}, ModeMerge)
	if err != nil {
		t.Fatalf("merge reader typography prefs: %v", err)
	}
	if typo.Web.FontSize != "xl" || typo.Web.FontFamily != "serif" || typo.Web.ReaderWidth != "wide" {
		t.Fatalf("unexpected reader typography prefs: %+v", typo.Web)
	}
	if bad := SanitizeWebUIPrefs(WebUIPrefs{FontFamily: "comic", ReaderWidth: "huge", FontSize: "xxl"}); bad.FontFamily != "" || bad.ReaderWidth != "" || bad.FontSize != "" {
		t.Fatalf("expected invalid typography prefs stripped: %+v", bad)
	}
	if full := SanitizeWebUIPrefs(WebUIPrefs{ReaderWidth: "full"}); full.ReaderWidth != "full" {
		t.Fatalf("expected full reader_width preserved, got %q", full.ReaderWidth)
	}
}

func TestWebDAVSecurityAndConfigUpdateGuards(t *testing.T) {
	// Blocked even when allow_private_lan=true.
	for _, blocked := range []string{"169.254.169.254", "100.100.100.200", "100.64.0.1", "0.0.0.1", "fe80::1", "224.0.0.1"} {
		if !isAlwaysBlockedMetadataIP(netip.MustParseAddr(blocked)) {
			t.Fatalf("expected %s to always be blocked", blocked)
		}
	}
	// Allowed private NAS addresses when allow_private_lan=true.
	for _, allowed := range []string{"192.168.1.10", "10.0.0.5", "172.16.0.8", "127.0.0.1", "fd00::1"} {
		if isAlwaysBlockedMetadataIP(netip.MustParseAddr(allowed)) {
			t.Fatalf("expected %s to be allowed for private LAN", allowed)
		}
	}

	// HTTPS -> HTTP downgrade must be rejected.
	httpsRoot, _ := http.NewRequest(http.MethodGet, "https://dav.example.com/a", nil)
	httpTarget, _ := http.NewRequest(http.MethodGet, "http://dav.example.com/b", nil)
	httpTarget.Header.Set("Authorization", "Basic abc")
	if err := guardRedirectAuth(httpTarget, []*http.Request{httpsRoot}); !errors.Is(err, ErrInsecureRedirect) {
		t.Fatalf("expected ErrInsecureRedirect, got %v", err)
	}
	// Cross-host HTTPS redirect strips Authorization.
	otherHost, _ := http.NewRequest(http.MethodGet, "https://cdn.example.net/b", nil)
	otherHost.Header.Set("Authorization", "Basic abc")
	if err := guardRedirectAuth(otherHost, []*http.Request{httpsRoot}); err != nil {
		t.Fatalf("unexpected error on cross-host redirect: %v", err)
	}
	if otherHost.Header.Get("Authorization") != "" {
		t.Fatal("expected Authorization header stripped on cross-host redirect")
	}

	// Endpoint origin change with blank password must NOT rebind old password to new host.
	ctx := context.Background()
	db, _ := openTestMetaDB(t)
	if _, err := SaveConfigUpdate(ctx, db, ConfigUpdate{
		Endpoint: "https://dav1.example.com",
		Username: "alice",
		Password: "pw1",
	}); err != nil {
		t.Fatalf("save initial config: %v", err)
	}
	same, err := SaveConfigUpdate(ctx, db, ConfigUpdate{
		Endpoint: "https://dav1.example.com",
		Username: "alice-updated",
		Password: "",
	})
	if err != nil || same.Password != "pw1" {
		t.Fatalf("same-origin blank password should preserve pw1, got %q err=%v", same.Password, err)
	}
	// RecordStatus updates timestamp without overwriting password.
	if err := RecordStatus(ctx, db, "2026-12-24T00:00:00Z", "", "", true); err != nil {
		t.Fatalf("record status: %v", err)
	}
	reloaded, _ := LoadConfig(ctx, db)
	if reloaded.Password != "pw1" || reloaded.LastExportAt != "2026-12-24T00:00:00Z" {
		t.Fatalf("RecordStatus corrupted config: %+v", reloaded)
	}
	changed, err := SaveConfigUpdate(ctx, db, ConfigUpdate{
		Endpoint: "https://dav2.example.com",
		Username: "alice-updated",
		Password: "",
	})
	if err != nil || changed.Password != "" {
		t.Fatalf("origin change must clear saved password, got %q err=%v", changed.Password, err)
	}
	// Verify URL-encoded password redaction.
	c, _ := NewClient(Config{Endpoint: "https://dav.example.com", Password: "p@ss word!"}, nil)
	if strings.Contains(c.sanitizeErr(errors.New(url.QueryEscape("p@ss word!"))).Error(), url.QueryEscape("p@ss word!")) {
		t.Fatal("url-encoded password leaked in sanitizeErr")
	}

	// Merge import with omitted ad_clean.default_enabled must keep existing false setting.
	if err := db.SetAdCleanDefaultEnabled(ctx, false); err != nil {
		t.Fatalf("set ad clean default false: %v", err)
	}
	if _, err := ImportUserData(ctx, db, "", UserDataBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUserData,
		AdClean:       AdCleanBackup{DefaultEnabled: nil, Rules: []meta.AdCleanRule{}},
	}, ModeMerge); err != nil {
		t.Fatalf("merge import nil default_enabled: %v", err)
	}
	defOn, _ := db.GetAdCleanDefaultEnabled(ctx)
	if defOn {
		t.Fatal("merge import with omitted default_enabled must not flip false -> true")
	}

	// OrganizeRules backup export/import round-trip, collection_name remapping, and legacy overwrite safety.
	vaultDir := t.TempDir()
	_, err = db.CreateOrganizeRule(ctx, meta.OrganizeRule{
		ID:          "org-legacy-1",
		Name:        "Legacy Guard Rule",
		Enabled:     true,
		Priority:    10,
		MatchMode:   "any",
		Conditions:  []meta.TriageCondition{{Field: "title", Operator: "contains", Value: "Backup"}},
		AddTags:     []string{"Ops"},
		MarkStarred: true,
	})
	if err != nil {
		t.Fatalf("create organize rule: %v", err)
	}
	// Legacy bundle omitting organize_rules must NOT wipe existing rules in EITHER merge OR overwrite mode.
	for _, m := range []string{ModeMerge, ModeOverwrite} {
		if _, err := ImportUserData(ctx, db, vaultDir, UserDataBundle{
			SchemaVersion: SchemaVersion,
			Kind:          KindUserData,
			OrganizeRules: nil,
		}, m); err != nil {
			t.Fatalf("import legacy bundle (%s): %v", m, err)
		}
		if got, _ := db.ListOrganizeRules(ctx); len(got) != 1 {
			t.Fatalf("legacy %s wiped organize rules: %+v", m, got)
		}
	}

	// Create collection after legacy overwrite tests, then verify cross-DB collection_name remapping.
	srcCol, err := db.CreateCollection(ctx, "Ops 合集", "", 0)
	if err != nil {
		t.Fatalf("create source collection: %v", err)
	}
	if _, err := db.UpdateOrganizeRule(ctx, "org-legacy-1", meta.OrganizeRulePatch{CollectionID: &srcCol.ID}); err != nil {
		t.Fatalf("attach collection to organize rule: %v", err)
	}

	exported, err := ExportUserData(ctx, db)
	if err != nil || len(exported.OrganizeRules) != 1 || exported.OrganizeRules[0].CollectionName != "Ops 合集" {
		t.Fatalf("export organize rules failed: %+v err=%v", exported.OrganizeRules, err)
	}
	db2, _ := openTestMetaDB(t)
	vaultDir2 := t.TempDir()
	rep, err := ImportUserData(ctx, db2, vaultDir2, exported, ModeOverwrite)
	if err != nil || rep.OrganizeImported != 1 {
		t.Fatalf("import organize rules failed: %+v err=%v", rep, err)
	}
	gotRules, err := db2.ListOrganizeRules(ctx)
	if err != nil || len(gotRules) != 1 || gotRules[0].ID != "org-legacy-1" {
		t.Fatalf("restored organize rules mismatch: %+v err=%v", gotRules, err)
	}
	dstCol, err := db2.GetCollection(ctx, gotRules[0].CollectionID)
	if err != nil || dstCol.Name != "Ops 合集" || gotRules[0].CollectionID == srcCol.ID {
		t.Fatalf("expected imported organize rule collection_id remapped to new ULID, rule=%+v col=%+v err=%v", gotRules[0], dstCol, err)
	}
}

func TestCrawlPrefsAndRateLimitBackupRoundTrip(t *testing.T) {
	ctx := context.Background()
	srcDB, _ := openTestMetaDB(t)
	if err := srcDB.SetCrawlPrefs(ctx, meta.CrawlPrefs{MaxConcurrentSites: 4}); err != nil {
		t.Fatalf("set crawl prefs: %v", err)
	}
	if _, err := srcDB.UpsertSite(ctx, meta.Site{
		ID:      meta.NewID(),
		SiteKey: "fast.example.com",
		Host:    "fast.example.com",
		Title:   "Fast Blog",
		BaseURL: "https://fast.example.com",
		Mode:    "tracked",
		Config:  meta.SiteConfig{RateLimitMS: 800},
	}); err != nil {
		t.Fatalf("upsert site: %v", err)
	}

	bundle, err := ExportUserData(ctx, srcDB)
	if err != nil || bundle.CrawlPrefs == nil || bundle.CrawlPrefs.MaxConcurrentSites != 4 {
		t.Fatalf("export crawl prefs failed: %+v err=%v", bundle.CrawlPrefs, err)
	}
	if len(bundle.Sites) != 1 || bundle.Sites[0].Config.RateLimitMS != 800 {
		t.Fatalf("export site rate_limit_ms failed: %+v", bundle.Sites)
	}

	dstDB, _ := openTestMetaDB(t)
	dstVault := t.TempDir()
	rep, err := ImportUserData(ctx, dstDB, dstVault, bundle, ModeMerge)
	if err != nil || !rep.CrawlPrefsUpdated {
		t.Fatalf("import crawl prefs failed: %+v err=%v", rep, err)
	}
	gotPrefs, err := dstDB.GetCrawlPrefs(ctx)
	if err != nil || gotPrefs.MaxConcurrentSites != 4 {
		t.Fatalf("expected imported max_concurrent_sites=4, got %+v err=%v", gotPrefs, err)
	}
	if _, ok, err := vault.ReadCrawlPrefs(dstVault); err != nil || !ok {
		t.Fatalf("expected vault/crawl_prefs.json synced, ok=%v err=%v", ok, err)
	}
	gotSite, err := dstDB.GetSiteByKey(ctx, "fast.example.com")
	if err != nil || gotSite.Config.RateLimitMS != 800 {
		t.Fatalf("expected imported rate_limit_ms=800, got %+v err=%v", gotSite.Config, err)
	}

	// Overwrite with omitted crawl_prefs resets to default (2).
	if _, err := ImportUserData(ctx, dstDB, dstVault, UserDataBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUserData,
	}, ModeOverwrite); err != nil {
		t.Fatalf("overwrite reset crawl prefs: %v", err)
	}
	resetPrefs, _ := dstDB.GetCrawlPrefs(ctx)
	if resetPrefs.MaxConcurrentSites != meta.DefaultMaxConcurrentSites {
		t.Fatalf("expected overwrite reset to default=2, got %+v", resetPrefs)
	}

	// Reject out-of-range crawl_prefs and rate_limit_ms before mutating DB.
	badCP := meta.CrawlPrefs{MaxConcurrentSites: 9}
	if _, err := ImportUserData(ctx, dstDB, dstVault, UserDataBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUserData,
		CrawlPrefs:    &badCP,
	}, ModeMerge); !errors.Is(err, ErrInvalidBackup) {
		t.Fatalf("expected ErrInvalidBackup for bad crawl_prefs, got %v", err)
	}
	if _, err := ImportUserData(ctx, dstDB, dstVault, UserDataBundle{
		SchemaVersion: SchemaVersion,
		Kind:          KindUserData,
		Sites: []SiteEntry{{
			SiteKey: "bad.example.com",
			Host:    "bad.example.com",
			BaseURL: "https://bad.example.com",
			Mode:    "tracked",
			Config:  meta.SiteConfig{RateLimitMS: 50},
		}},
	}, ModeMerge); !errors.Is(err, ErrInvalidBackup) {
		t.Fatalf("expected ErrInvalidBackup for bad rate_limit_ms, got %v", err)
	}
}
