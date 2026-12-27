package server

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
)

func TestSingleUserOPMLAndMonitoredFiltering(t *testing.T) {
	srv, metaDB, _, _ := newTestServer(t, "")
	h := srv.Handler()
	ctx := context.Background()

	grp, err := metaDB.CreateSiteGroup(ctx, "Systems", "", 0)
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	if _, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey:     "sync.example.com",
		Host:        "sync.example.com",
		GroupID:     grp.ID,
		Title:       "Sync Blogger",
		BaseURL:     "https://sync.example.com",
		Mode:        "tracked",
		SyncEnabled: true,
		Config:      meta.SiteConfig{RSSURL: "https://sync.example.com/rss.xml"},
	}); err != nil {
		t.Fatalf("upsert sync site: %v", err)
	}
	if _, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey:      "watch.example.com",
		Host:         "watch.example.com",
		Title:        "Watch Blogger",
		BaseURL:      "https://watch.example.com",
		Mode:         "tracked",
		WatchEnabled: true,
	}); err != nil {
		t.Fatalf("upsert watch site: %v", err)
	}
	if _, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey: "paused.example.com",
		Host:    "paused.example.com",
		Title:   "Paused Blogger",
		BaseURL: "https://paused.example.com",
		Mode:    "tracked",
	}); err != nil {
		t.Fatalf("upsert paused site: %v", err)
	}
	if _, err := metaDB.UpsertSite(ctx, meta.Site{
		SiteKey:     "adhoc.example.com",
		Host:        "adhoc.example.com",
		Title:       "Adhoc Host",
		BaseURL:     "https://adhoc.example.com",
		Mode:        "adhoc",
		SyncEnabled: true,
	}); err != nil {
		t.Fatalf("upsert adhoc site: %v", err)
	}

	// GET /api/v1/sites?monitored=1 returns only Sync & Watch tracked bloggers.
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/api/v1/sites?monitored=1", nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/sites?monitored=1 failed: %d body=%s", listRec.Code, listRec.Body.String())
	}
	var listOut struct {
		Items []meta.Site `json:"items"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listOut); err != nil {
		t.Fatalf("decode sites json: %v", err)
	}
	if len(listOut.Items) != 2 {
		t.Fatalf("expected 2 monitored sites, got %d: %+v", len(listOut.Items), listOut.Items)
	}

	// Single-user GET /api/v1/sites/opml includes all tracked bloggers, excludes adhoc.
	allRec := httptest.NewRecorder()
	h.ServeHTTP(allRec, httptest.NewRequest(http.MethodGet, "/api/v1/sites/opml", nil))
	if allRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/sites/opml failed: %d", allRec.Code)
	}
	allBody := allRec.Body.String()
	var doc struct {
		Version string `xml:"version,attr"`
	}
	if err := xml.Unmarshal(allRec.Body.Bytes(), &doc); err != nil || doc.Version != "2.0" {
		t.Fatalf("invalid OPML 2.0 XML: %v body=%s", err, allBody)
	}
	for _, want := range []string{"Sync Blogger", "Watch Blogger", "Paused Blogger", "https://sync.example.com/rss.xml"} {
		if !strings.Contains(allBody, want) {
			t.Fatalf("all OPML missing %q: %s", want, allBody)
		}
	}
	if strings.Contains(allBody, "Adhoc Host") {
		t.Fatalf("all OPML must exclude adhoc site: %s", allBody)
	}

	// GET /api/v1/sites/opml?monitored=1, ?monitored=true and GET /manage/opml/export?monitored=1 exclude paused blogger.
	for _, path := range []string{"/api/v1/sites/opml?monitored=1", "/api/v1/sites/opml?monitored=true", "/manage/opml/export?monitored=1"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d", path, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Disposition"), "yunge-monitored-subscriptions.opml") {
			t.Fatalf("GET %s unexpected Content-Disposition: %q", path, rec.Header().Get("Content-Disposition"))
		}
		body := rec.Body.String()
		if !strings.Contains(body, "<title>芸阁监控中追踪站点") {
			t.Fatalf("GET %s missing monitored OPML head title: %s", path, body)
		}
		if !strings.Contains(body, "Sync Blogger") || !strings.Contains(body, "Watch Blogger") || strings.Contains(body, "Paused Blogger") || strings.Contains(body, "Adhoc Host") {
			t.Fatalf("GET %s unexpected OPML contents: %s", path, body)
		}
	}

	// /manage page displays both OPML export buttons with accurate counts.
	manageRec := httptest.NewRecorder()
	h.ServeHTTP(manageRec, httptest.NewRequest(http.MethodGet, "/manage", nil))
	if manageRec.Code != http.StatusOK {
		t.Fatalf("GET /manage failed: %d", manageRec.Code)
	}
	manageBody := manageRec.Body.String()
	for _, want := range []string{
		`<span>导出监控中 OPML</span><span class="nav-count">2</span>`,
		`<span>导出全部追踪站点 OPML</span><span class="nav-count">3</span>`,
		"/manage/opml/export?monitored=1",
		"订阅源：https://sync.example.com/rss.xml",
	} {
		if !strings.Contains(manageBody, want) {
			t.Fatalf("GET /manage missing %q", want)
		}
	}
}
