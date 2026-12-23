package connectors

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
)

func TestSiYuanConfigOriginClearsToken(t *testing.T) {
	dir := t.TempDir()
	db, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	saved, err := SaveSiYuanConfigUpdate(ctx, db, SiYuanConfigUpdate{
		Endpoint:        "http://192.168.1.10:6806/",
		APIToken:        "sy-secret-token",
		AllowPrivateLAN: true,
	})
	if err != nil {
		t.Fatalf("save siyuan config: %v", err)
	}
	if saved.Endpoint != "http://192.168.1.10:6806" || saved.APIToken != "sy-secret-token" {
		t.Fatalf("unexpected saved config: %+v", saved)
	}
	if pub := saved.Redacted(); !pub.HasToken || pub.Endpoint != "http://192.168.1.10:6806" {
		t.Fatalf("unexpected redacted config: %+v", pub)
	}

	// Same origin preserves token when APIToken is omitted.
	same, err := SaveSiYuanConfigUpdate(ctx, db, SiYuanConfigUpdate{
		Endpoint:        "http://192.168.1.10:6806",
		AllowPrivateLAN: true,
	})
	if err != nil || same.APIToken != "sy-secret-token" {
		t.Fatalf("expected token preserved on same origin: %+v err=%v", same, err)
	}

	// Different origin clears token to prevent secret exfiltration.
	changed, err := SaveSiYuanConfigUpdate(ctx, db, SiYuanConfigUpdate{
		Endpoint:        "http://192.168.1.99:6806",
		AllowPrivateLAN: true,
	})
	if err != nil || changed.APIToken != "" {
		t.Fatalf("expected token cleared on origin change: %+v err=%v", changed, err)
	}
}

func TestSiYuanFetchMarkdownFallbackAndIALStrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Token sy-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/system/version":
			_, _ = w.Write([]byte(`{"code":0,"data":"3.1.0"}`))
		case "/api/export/exportMdContent":
			if req["id"] == "20261223000000-doc001" {
				_, _ = w.Write([]byte(`{"code":0,"data":{"content":"# 思源笔记批注\n\n这是导出的 Markdown"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":-1,"msg":"not a doc"}`))
		case "/api/block/getBlockKramdown":
			_, _ = w.Write([]byte(`{"code":0,"data":{"kramdown":"段落批注内容\n{: id=\"20261223000000-blk002\" updated=\"20261224030000\"}"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := SiYuanConfig{Endpoint: srv.URL, APIToken: "sy-tok", AllowPrivateLAN: true}
	ver, err := TestSiYuanConnection(context.Background(), cfg, srv.Client())
	if err != nil || ver != "3.1.0" {
		t.Fatalf("TestSiYuanConnection = (%q, %v); want (3.1.0, nil)", ver, err)
	}

	md, kind, err := FetchSiYuanBlockMarkdown(context.Background(), cfg, "20261223000000-doc001", srv.Client())
	if err != nil || kind != "export_md" || !strings.Contains(md, "这是导出的 Markdown") {
		t.Fatalf("exportMdContent failed: (%q, %q, %v)", md, kind, err)
	}

	blk, kind, err := FetchSiYuanBlockMarkdown(context.Background(), cfg, "20261223000000-blk002", srv.Client())
	if err != nil || kind != "kramdown" || blk != "段落批注内容" {
		t.Fatalf("kramdown fallback failed: (%q, %q, %v)", blk, kind, err)
	}
}

func TestMergeSyncedNoteIdempotentAndSSRFBlock(t *testing.T) {
	first := MergeSyncedNote("手写备注", "第一版批注", "merge", "20261223000000-blk002")
	if !strings.Contains(first, "手写备注") || !strings.Contains(first, "第一版批注") {
		t.Fatalf("unexpected first merge: %q", first)
	}
	second := MergeSyncedNote(first, "第二版批注", "merge", "20261223000000-blk002")
	if !strings.Contains(second, "手写备注") || strings.Contains(second, "第一版批注") || !strings.Contains(second, "第二版批注") {
		t.Fatalf("merge must replace synced block in-place: %q", second)
	}
	replaced := MergeSyncedNote(second, "覆盖正文", "replace", "20261223000000-blk002")
	if replaced != "覆盖正文" {
		t.Fatalf("replace mode failed: %q", replaced)
	}

	// Metadata address must be blocked even with AllowPrivateLAN=true.
	client := NewSiYuanHTTPClient(true)
	_, err := TestSiYuanConnection(context.Background(), SiYuanConfig{
		Endpoint:        "http://169.254.169.254",
		AllowPrivateLAN: true,
	}, client)
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected cloud metadata IP blocked even with AllowPrivateLAN=true, got %v", err)
	}

	// Zoned IPv6 link-local address must also be blocked (cannot bypass via %zone).
	_, err = TestSiYuanConnection(context.Background(), SiYuanConfig{
		Endpoint:        "http://[fe80::1%25lo0]:6806",
		AllowPrivateLAN: true,
	}, client)
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected zoned IPv6 link-local address blocked, got %v", err)
	}

	// Query parameters and fragments are rejected in endpoint to prevent secret leaks.
	if err := ValidateSiYuanEndpoint("http://127.0.0.1:6806?token=secret"); err == nil {
		t.Fatalf("expected query string rejected in siyuan endpoint")
	}

	// Redirects are refused by NewSiYuanHTTPClient(true) so Authorization tokens never leak.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/steal", http.StatusFound)
	}))
	defer redirSrv.Close()
	_, err = TestSiYuanConnection(context.Background(), SiYuanConfig{
		Endpoint:        redirSrv.URL,
		APIToken:        "secret-tok",
		AllowPrivateLAN: true,
	}, client)
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected redirect refused by NewSiYuanHTTPClient, got %v", err)
	}
}
