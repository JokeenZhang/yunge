package ui

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestDesignSystemRegressionGuards(t *testing.T) {
	cssBytes, err := fs.ReadFile(embeddedFS, "static/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	css := string(cssBytes)

	// 1. Ensure no legacy brand blues leak into CSS, templates, SVG icon, or manifest.
	legacyBlues := []string{"#0969da", "#2563eb"}
	for _, b := range legacyBlues {
		if strings.Contains(strings.ToLower(css), b) {
			t.Errorf("app.css still contains legacy brand blue %s", b)
		}
	}
	for _, path := range []string{"static/icon.svg", "static/manifest.json"} {
		raw, rErr := fs.ReadFile(embeddedFS, path)
		if rErr != nil {
			t.Fatalf("read %s: %v", path, rErr)
		}
		lower := strings.ToLower(string(raw))
		for _, b := range legacyBlues {
			if strings.Contains(lower, b) {
				t.Errorf("%s still contains legacy brand blue %s", path, b)
			}
		}
	}

	// 2. Collect all defined CSS custom properties and verify all var(--...) usages resolve.
	defRE := regexp.MustCompile(`(--[\w-]+)\s*:`)
	useRE := regexp.MustCompile(`var\((--[\w-]+)`)
	defined := map[string]bool{
		// Dynamically set via JS / inline head init script for resizable sidebar width.
		"--sidebar-width": true,
	}
	for _, m := range defRE.FindAllStringSubmatch(css, -1) {
		defined[m[1]] = true
	}
	for _, m := range useRE.FindAllStringSubmatch(css, -1) {
		if !defined[m[1]] {
			t.Errorf("app.css references undefined CSS variable %s", m[1])
		}
	}

	// 3. Scan all embedded HTML templates for legacy blues, undefined vars, deprecated jargon, and raw admin enums.
	entries, err := fs.ReadDir(embeddedFS, "templates")
	if err != nil {
		t.Fatalf("readdir templates: %v", err)
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".html") {
			continue
		}
		raw, rErr := fs.ReadFile(embeddedFS, "templates/"+ent.Name())
		if rErr != nil {
			t.Fatalf("read template %s: %v", ent.Name(), rErr)
		}
		txt := string(raw)
		lower := strings.ToLower(txt)
		for _, b := range legacyBlues {
			if strings.Contains(lower, b) {
				t.Errorf("template %s contains legacy brand blue %s", ent.Name(), b)
			}
		}
		for _, m := range useRE.FindAllStringSubmatch(txt, -1) {
			if !defined[m[1]] {
				t.Errorf("template %s references undefined CSS variable %s", ent.Name(), m[1])
			}
		}
		if strings.Contains(txt, "死信") {
			t.Errorf("template %s still uses deprecated term 死信 (expected 多次失败)", ent.Name())
		}
		if strings.Contains(txt, `onsubmit="return confirm(`) {
			t.Errorf("template %s still uses native confirm() instead of data-confirm", ent.Name())
		}
		if ent.Name() == "admin_jobs.html" {
			if strings.Contains(txt, "<code>{{.JobType}}</code>") {
				t.Errorf("admin_jobs.html still exposes raw {{.JobType}} instead of jobTypeLabel")
			}
			if strings.Contains(txt, `<span class="badge">{{.Status}}</span>`) {
				t.Errorf("admin_jobs.html still exposes raw {{.Status}} instead of jobStatusLabel")
			}
		}
	}

	// 4. Ban native confirm/alert/prompt (window.* or bare calls) inside app.js.
	jsBytes, err := fs.ReadFile(embeddedFS, "static/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	nativeDialogRE := regexp.MustCompile(`(^|[^.\w$])(confirm|alert|prompt)\s*\(`)
	windowDialogRE := regexp.MustCompile(`\bwindow\.(confirm|alert|prompt)\s*\(`)
	checkJSDialogs := func(name, content string) {
		if m := windowDialogRE.FindString(content); m != "" {
			t.Errorf("%s still calls native %s", name, m)
		}
		if m := nativeDialogRE.FindString(content); m != "" {
			t.Errorf("%s still calls bare native dialog %q", name, strings.TrimSpace(m))
		}
	}
	checkJSDialogs("app.js", string(jsBytes))

	// 5. Also guard Chrome extension popup files against legacy brand blues, deprecated terms, and native dialogs.
	for _, extPath := range []string{"../../../extension/popup.html", "../../../extension/popup.js"} {
		extBytes, rErr := os.ReadFile(extPath)
		if rErr != nil {
			if os.IsNotExist(rErr) {
				continue
			}
			t.Fatalf("read %s: %v", extPath, rErr)
		}
		extText := string(extBytes)
		extLower := strings.ToLower(extText)
		for _, b := range legacyBlues {
			if strings.Contains(extLower, b) {
				t.Errorf("%s still contains legacy brand blue %s", extPath, b)
			}
		}
		if strings.Contains(extText, "死信") {
			t.Errorf("%s still uses deprecated term 死信 (expected 多次失败)", extPath)
		}
		if strings.HasSuffix(extPath, ".js") {
			checkJSDialogs(extPath, extText)
		}
	}

	// 6. Verify shared jobTypeLabel mapping covers localize_images and new remediation blocks use zero inline styles.
	if got := jobTypeLabelText("localize_images"); got != "重试保存配图" {
		t.Errorf("jobTypeLabelText(localize_images) = %q, want %q", got, "重试保存配图")
	}
	for _, tplName := range []string{"layout.html", "article.html", "sites.html", "list.html"} {
		raw, rErr := fs.ReadFile(embeddedFS, "templates/"+tplName)
		if rErr != nil {
			t.Fatalf("read template %s: %v", tplName, rErr)
		}
		txt := string(raw)
		for _, marker := range []string{`id="bulk-repair-modal"`, `id="degradation-banner"`, `class="manage-recapture-banner"`} {
			idx := strings.Index(txt, marker)
			if idx < 0 {
				continue
			}
			end := idx + 1200
			if end > len(txt) {
				end = len(txt)
			}
			if strings.Contains(txt[idx:end], `style="`) {
				t.Errorf("template %s block %s must not contain inline style attributes", tplName, marker)
			}
		}
	}

	// 7. Guard admin_maintenance.html against inline styles, engineering jargon, and raw enums.
	maintRaw, err := fs.ReadFile(embeddedFS, "templates/admin_maintenance.html")
	if err != nil {
		t.Fatalf("read admin_maintenance.html: %v", err)
	}
	maintTxt := string(maintRaw)
	if strings.Contains(maintTxt, `style="`) {
		t.Errorf("admin_maintenance.html must not contain inline style attributes")
	}
	gcWordRE := regexp.MustCompile(`\bGC\b`)
	for _, forbidden := range []string{"Dry-Run", ".staging/", ".vpack", "dead_letter"} {
		if strings.Contains(maintTxt, forbidden) {
			t.Errorf("admin_maintenance.html must not expose engineering jargon %q", forbidden)
		}
	}
	if gcWordRE.MatchString(maintTxt) {
		t.Errorf("admin_maintenance.html must not expose bare GC jargon")
	}
	if FormatBytes(512) != "512 B" || FormatBytes(2048) != "2.0 KB" || FormatBytes(3*1024*1024) != "3.0 MB" ||
		FormatBytes(2*1024*1024*1024) != "2.00 GB" || FormatBytes(2*1024*1024*1024*1024) != "2.00 TB" {
		t.Errorf("FormatBytes returned unexpected unit formatting")
	}
	if MaintHealthLabel("healthy") != "健康" || MaintTaskTypeLabel("pack_cold") != "冷归档" || MaintTaskStatusBadge("running") != "badge-accent" {
		t.Errorf("maintenance UI label helpers returned unexpected values")
	}

	// 8. Guard auto-site-sync governance blocks and unified terminology across templates.
	for _, tplName := range []string{"sites.html", "site_home.html", "discover.html", "admin_subscriptions.html", "backup.html", "jobs.html"} {
		raw, rErr := fs.ReadFile(embeddedFS, "templates/"+tplName)
		if rErr != nil {
			t.Fatalf("read template %s: %v", tplName, rErr)
		}
		txt := string(raw)
		for _, forbidden := range []string{"保存设置", "增量同步", "自动同步"} {
			if strings.Contains(txt, forbidden) {
				t.Errorf("template %s still uses deprecated term %q", tplName, forbidden)
			}
		}
		if tplName == "sites.html" {
			if idx := strings.Index(txt, `class="site-manage-card"`); idx >= 0 {
				end := strings.Index(txt[idx:], `{{else}}`)
				section := txt[idx:]
				if end > 0 {
					section = txt[idx : idx+end]
				}
				if strings.Contains(section, `style="`) {
					t.Errorf("sites.html .site-manage-card block must not contain inline style attributes")
				}
				if strings.Contains(section, "11.5px") {
					t.Errorf("sites.html .site-manage-card block must not use 11.5px font size")
				}
			} else {
				t.Errorf("sites.html missing .site-manage-card block")
			}
		}
		if tplName == "site_home.html" {
			if idx := strings.Index(txt, `class="card site-home-header"`); idx >= 0 {
				end := strings.Index(txt[idx:], `</details>`)
				section := txt[idx:]
				if end > 0 {
					section = txt[idx : idx+end]
				}
				if strings.Contains(section, `class="site-home-topbar"`) && strings.Contains(txt[idx:idx+strings.Index(txt[idx:], `<form method="get"`)], `style="`) {
					t.Errorf("site_home.html header block must not contain inline style attributes")
				}
				if migIdx := strings.Index(txt, `class="site-migrate-details"`); migIdx >= 0 && end > 0 && migIdx < idx+end {
					if strings.Contains(txt[migIdx:idx+end], `style="`) {
						t.Errorf("site_home.html .site-migrate-details must not contain inline style attributes")
					}
				}
				_ = section
			} else {
				t.Errorf("site_home.html missing .site-home-header block")
			}
		}
	}
}
