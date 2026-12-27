package ui

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/triage"
)

// SharedAssets caches parsed embedded templates and static file metadata across all tenants.
type SharedAssets struct {
	Templates  map[string]*template.Template
	StaticFS   http.Handler
	StaticSub  fs.FS
	StaticETag string
}

// LoadSharedAssets parses all embedded user, auth, and admin templates once.
func LoadSharedAssets(logger *slog.Logger) (*SharedAssets, error) {
	if logger == nil {
		logger = slog.Default()
	}
	sub, err := fs.Sub(embeddedFS, "static")
	if err != nil {
		return nil, err
	}
	hasher := sha256.New()
	if err := fs.WalkDir(sub, ".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		if raw, rErr := fs.ReadFile(sub, path); rErr == nil {
			hasher.Write([]byte(path))
			hasher.Write(raw)
		}
		return nil
	}); err != nil {
		logger.Warn("compute static etag failed", "err", err)
	}
	assetVer := hex.EncodeToString(hasher.Sum(nil)[:8])
	staticETag := `W/"` + assetVer + `"`

	funcMap := template.FuncMap{
		"assetVersion": func() string { return assetVer },
		"icon":         renderSVGIcon,
		"shortDate": func(raw string) string {
			if len(raw) >= 10 {
				return raw[:10]
			}
			return raw
		},
		"shortDateTime": func(raw string) string {
			if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
				return t.Local().Format("01-02 15:04")
			}
			if t, err := time.Parse(time.RFC3339, raw); err == nil {
				return t.Local().Format("01-02 15:04")
			}
			if len(raw) >= 16 {
				return raw[5:10] + " " + raw[11:16]
			}
			return raw
		},
		"siteInitial": func(title string) string {
			s := strings.TrimSpace(title)
			if s == "" {
				return "?"
			}
			r := []rune(s)
			return strings.ToUpper(string(r[0]))
		},
		"joinCSV": func(vals []string) string {
			return strings.Join(vals, ", ")
		},
		"hasString": func(vals []string, target string) bool {
			for _, v := range vals {
				if v == target {
					return true
				}
			}
			return false
		},
		"readLabel": func(status string) string {
			switch status {
			case "read":
				return "已读"
			case "reading":
				return "阅读中"
			default:
				return "未读"
			}
		},
		"archiveLabel": archiveLabelText,
		"archiveDesc":  archiveDescText,
		"syncBackoffActive": func(summary *meta.SiteSyncSummary) bool {
			if summary == nil || strings.TrimSpace(summary.NextRetryAfter) == "" {
				return false
			}
			for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
				if t, err := time.Parse(layout, strings.TrimSpace(summary.NextRetryAfter)); err == nil {
					return t.After(time.Now())
				}
			}
			return false
		},
		"syncSourceLabel": func(src string) string {
			switch strings.ToLower(strings.TrimSpace(src)) {
			case "auto":
				return "自动追更"
			case "manual":
				return "手动检查"
			default:
				return ""
			}
		},
		"archiveTooltip": func(status, detail string) string {
			if d := strings.TrimSpace(detail); d != "" {
				return archiveLabelText(status) + "：" + d
			}
			return archiveDescText(status)
		},
		"hostDisplayName": func(labels map[string]string, host string) string {
			key := strings.ToLower(strings.TrimSpace(host))
			if labels != nil {
				if name := strings.TrimSpace(labels[key]); name != "" {
					return name
				}
			}
			return host
		},
		"jobTypeLabel": jobTypeLabelText,
		"jobStatusLabel": func(s string) string {
			switch s {
			case "queued":
				return "排队中"
			case "running":
				return "执行中"
			case "retrying":
				return "重试中"
			case "done":
				return "已完成"
			case "dead_letter":
				return "多次失败"
			case "canceled":
				return "已取消"
			default:
				return s
			}
		},
		"jobStatusBadge": func(s string) string {
			switch s {
			case "done":
				return "badge-ok"
			case "dead_letter":
				return "badge-danger"
			case "retrying":
				return "badge-warn"
			default:
				return ""
			}
		},
		"engineLabel": engineLabelText,
		"captureHintLabel": func(h string) string {
			switch strings.ToLower(strings.TrimSpace(h)) {
			case "browser", "extension":
				return engineLabelText(h)
			default:
				return engineLabelText("static")
			}
		},
		"ruleFieldLabel": func(f string) string {
			switch f {
			case "title":
				return "标题"
			case "url":
				return "链接"
			case "body":
				return "正文"
			case "excerpt":
				return "摘要"
			case "author":
				return "作者"
			case "word_count":
				return "字数"
			default:
				return f
			}
		},
		"ruleOpLabel": func(op string) string {
			switch op {
			case "contains":
				return "包含"
			case "regex":
				return "正则匹配"
			case "prefix":
				return "开头是"
			case "lt":
				return "小于"
			case "gt":
				return "大于"
			default:
				return op
			}
		},
		"originLabel":          originLabelText,
		"formatBytes":          FormatBytes,
		"maintTaskTypeLabel":   MaintTaskTypeLabel,
		"maintTaskStatusLabel": MaintTaskStatusLabel,
		"maintTaskStatusBadge": MaintTaskStatusBadge,
		"maintHealthLabel":     MaintHealthLabel,
		"maintHealthBadge":     MaintHealthBadge,
		"triageLabel":          triage.ReasonLabel,
		"redactURL":            logging.RedactURL,
	}

	userPages := []string{
		"list.html", "search.html", "article.html", "history.html", "highlights.html",
		"jobs.html", "sites.html", "site_home.html", "discover.html",
		"import.html", "backup.html", "account.html", "go_missing.html",
	}
	standalonePages := []string{"login.html", "setup.html"}
	adminPages := []string{
		"admin_overview.html", "admin_users.html", "admin_subscriptions.html",
		"admin_jobs.html", "admin_maintenance.html", "admin_account.html",
	}

	tmpls := make(map[string]*template.Template, len(userPages)+len(standalonePages)+len(adminPages))
	for _, p := range userPages {
		t, err := template.New(p).Funcs(funcMap).ParseFS(embeddedFS, "templates/layout.html", "templates/"+p)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p, err)
		}
		tmpls[p] = t
	}
	for _, p := range standalonePages {
		t, err := template.New(p).Funcs(funcMap).ParseFS(embeddedFS, "templates/"+p)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p, err)
		}
		tmpls[p] = t
	}
	for _, p := range adminPages {
		t, err := template.New(p).Funcs(funcMap).ParseFS(embeddedFS, "templates/admin_layout.html", "templates/"+p)
		if err != nil {
			return nil, fmt.Errorf("parse admin template %s: %w", p, err)
		}
		tmpls[p] = t
	}

	return &SharedAssets{
		Templates:  tmpls,
		StaticFS:   http.FileServer(http.FS(sub)),
		StaticSub:  sub,
		StaticETag: staticETag,
	}, nil
}

// RenderAdmin executes an admin template using the dedicated admin_layout shell with no-store caching.
func (a *SharedAssets) RenderAdmin(w http.ResponseWriter, name string, data map[string]any, logger *slog.Logger) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.Templates[name].ExecuteTemplate(w, "admin_layout", data); err != nil && logger != nil {
		logger.Error("render admin template failed", "template", name, "err", err)
	}
}

// RenderStandalone executes a standalone template (login.html / setup.html) with no-store caching.
func (a *SharedAssets) RenderStandalone(w http.ResponseWriter, name string, data map[string]any, logger *slog.Logger) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.Templates[name].ExecuteTemplate(w, name, data); err != nil && logger != nil {
		logger.Error("render standalone template failed", "template", name, "err", err)
	}
}

// pageKindForTemplate maps a user template filename to its semantic data-page identifier.
func pageKindForTemplate(name string) string {
	switch name {
	case "list.html", "site_home.html":
		return "list"
	case "article.html":
		return "reader"
	case "history.html":
		return "diff"
	case "sites.html":
		return "manage"
	case "highlights.html":
		return "highlights"
	case "jobs.html":
		return "jobs"
	case "search.html":
		return "search"
	default:
		return "other"
	}
}

// RenderUser executes a user template inside the standard layout shell.
func (a *SharedAssets) RenderUser(w http.ResponseWriter, name string, data map[string]any, logger *slog.Logger) {
	if data != nil {
		if _, exists := data["PageKind"]; !exists {
			data["PageKind"] = pageKindForTemplate(name)
		}
	}
	if name == "account.html" {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.Templates[name].ExecuteTemplate(w, "layout", data); err != nil && logger != nil {
		logger.Error("render user template failed", "template", name, "err", err)
	}
}

// ServeManifest serves /manifest.json with conditional ETag caching.
func (a *SharedAssets) ServeManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	raw, err := fs.ReadFile(a.StaticSub, "manifest.json")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600, must-revalidate")
	if a.StaticETag != "" {
		w.Header().Set("ETag", a.StaticETag)
		if match := strings.TrimSpace(r.Header.Get("If-None-Match")); match != "" {
			for _, candidate := range strings.Split(match, ",") {
				if strings.TrimSpace(candidate) == a.StaticETag || strings.TrimSpace(candidate) == "*" {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
	}
	_, _ = w.Write(raw)
}

// ServeStatic serves embedded /static/* assets with nosniff and conditional ETag caching.
func (a *SharedAssets) ServeStatic(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	rel := strings.TrimPrefix(r.URL.Path, "/static/")
	if rel != "" && !strings.Contains(rel, "..") && a.StaticSub != nil {
		if info, err := fs.Stat(a.StaticSub, rel); err == nil && !info.IsDir() {
			w.Header().Set("Cache-Control", "public, max-age=3600, must-revalidate")
			if a.StaticETag != "" {
				w.Header().Set("ETag", a.StaticETag)
				if match := strings.TrimSpace(r.Header.Get("If-None-Match")); match != "" {
					for _, candidate := range strings.Split(match, ",") {
						if strings.TrimSpace(candidate) == a.StaticETag || strings.TrimSpace(candidate) == "*" {
							w.WriteHeader(http.StatusNotModified)
							return
						}
					}
				}
			}
		}
	}
	http.StripPrefix("/static/", a.StaticFS).ServeHTTP(w, r)
}

var svgIconPaths = map[string]string{
	"arrow-left":      `<path d="m12 19-7-7 7-7"/><path d="M19 12H5"/>`,
	"arrow-up":        `<path d="m5 12 7-7 7 7"/><path d="M12 19V5"/>`,
	"sidebar":         `<rect width="18" height="18" x="3" y="3" rx="2"/><path d="M9 3v18"/>`,
	"list":            `<line x1="8" x2="21" y1="6" y2="6"/><line x1="8" x2="21" y1="12" y2="12"/><line x1="8" x2="21" y1="18" y2="18"/><line x1="3" x2="3.01" y1="6" y2="6"/><line x1="3" x2="3.01" y1="12" y2="12"/><line x1="3" x2="3.01" y1="18" y2="18"/>`,
	"toc":             `<line x1="3" x2="21" y1="6" y2="6"/><line x1="9" x2="21" y1="12" y2="12"/><line x1="9" x2="21" y1="18" y2="18"/><line x1="3" x2="5" y1="12" y2="12"/><line x1="3" x2="5" y1="18" y2="18"/>`,
	"fullscreen":      `<path d="M8 3H5a2 2 0 0 0-2 2v3"/><path d="M21 8V5a2 2 0 0 0-2-2h-3"/><path d="M3 16v3a2 2 0 0 0 2 2h3"/><path d="M16 21h3a2 2 0 0 0 2-2v-3"/>`,
	"exit-fullscreen": `<path d="M8 3v3a2 2 0 0 1-2 2H3"/><path d="M21 8h-3a2 2 0 0 1-2-2V3"/><path d="M3 16h3a2 2 0 0 1 2 2v3"/><path d="M16 21v-3a2 2 0 0 1 2-2h3"/>`,
	"star":            `<polygon points="12 2 15.09 8.26 22 9.27 17 14.14 18.18 21.02 12 17.77 5.82 21.02 7 14.14 2 9.27 8.91 8.26 12 2"/>`,
	"star-fill":       `<polygon fill="currentColor" points="12 2 15.09 8.26 22 9.27 17 14.14 18.18 21.02 12 17.77 5.82 21.02 7 14.14 2 9.27 8.91 8.26 12 2"/>`,
	"more":            `<circle cx="12" cy="12" r="1.2" fill="currentColor" stroke="none"/><circle cx="19" cy="12" r="1.2" fill="currentColor" stroke="none"/><circle cx="5" cy="12" r="1.2" fill="currentColor" stroke="none"/>`,
	"tag":             `<path d="M12.586 2.586A2 2 0 0 0 11.172 2H4a2 2 0 0 0-2 2v7.172a2 2 0 0 0 .586 1.414l8.704 8.704a2.426 2.426 0 0 0 3.42 0l6.58-6.58a2.426 2.426 0 0 0 0-3.42z"/><circle cx="7.5" cy="7.5" r="1" fill="currentColor" stroke="none"/>`,
	"folder":          `<path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/>`,
	"eye-off":         `<path d="M10.733 5.076a10.744 10.744 0 0 1 11.205 6.575 1 1 0 0 1 0 .696 10.747 10.747 0 0 1-1.444 2.49"/><path d="M14.084 14.158a3 3 0 0 1-4.242-4.242"/><path d="M17.479 17.499a10.75 10.75 0 0 1-15.417-5.151 1 1 0 0 1 0-.696 10.75 10.75 0 0 1 4.446-5.143"/><path d="m2 2 20 20"/>`,
	"undo":            `<path d="M3 7v6h6"/><path d="M21 17a9 9 0 0 0-9-9 9 9 0 0 0-6 2.3L3 13"/>`,
	"trash":           `<path d="M3 6h18"/><path d="M19 6v14c0 1-1 2-2 2H7c-1 0-2-1-2-2V6"/><path d="M8 6V4c0-1 1-2 2-2h4c1 0 2 1 2 2v2"/>`,
	"settings":        `<circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9c.26.604.852.997 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z"/>`,
	"search":          `<circle cx="11" cy="11" r="8"/><path d="m21 21-4.3-4.3"/>`,
	"plus":            `<path d="M5 12h14"/><path d="M12 5v14"/>`,
	"menu":            `<path d="M4 6h16"/><path d="M4 12h16"/><path d="M4 18h16"/>`,
	"x":               `<path d="M18 6 6 18"/><path d="m6 6 12 12"/>`,
	"history":         `<path d="M3 12a9 9 0 1 0 9-9 9.75 9.75 0 0 0-6.74 2.74L3 8"/><path d="M3 3v5h5"/><path d="M12 7v5l4 2"/>`,
	"save":            `<path d="M15.2 3a2 2 0 0 1 1.4.6l3.8 3.8a2 2 0 0 1 .6 1.4V19a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2z"/><path d="M17 21v-7a1 1 0 0 0-1-1H8a1 1 0 0 0-1 1v7"/><path d="M7 3v4a1 1 0 0 0 1 1h7"/>`,
	"download":        `<path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" x2="12" y1="15" y2="3"/>`,
	"check-square":    `<rect width="18" height="18" x="3" y="3" rx="2"/><path d="m9 12 2 2 4-4"/>`,
	"chevron-left":    `<path d="m15 18-6-6 6-6"/>`,
	"chevron-right":   `<path d="m9 18 6-6-6-6"/>`,
	"chevron-up":      `<path d="m18 15-6-6-6 6"/>`,
	"chevron-down":    `<path d="m6 9 6 6 6-6"/>`,
	"theme":           `<path d="M12 3a6 6 0 0 0 9 9 9 9 0 1 1-9-9Z"/>`,
	"note":            `<path d="M12 20h9"/><path d="M16.376 3.622a1 1 0 0 1 3.002 3.002L7.368 18.635a2 2 0 0 1-.855.506l-2.872.838a.5.5 0 0 1-.62-.62l.838-2.872a2 2 0 0 1 .506-.854z"/>`,
	"refresh":         `<path d="M21 12a9 9 0 1 1-2.64-6.36"/><polyline points="21 3 21 9 15 9"/>`,
	"external":        `<path d="M15 3h6v6"/><path d="M10 14 21 3"/><path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/>`,
	"quote":           `<path d="M16 3a2 2 0 0 0-2 2v6a2 2 0 0 0 2 2 1 1 0 0 1 1 1v1a2 2 0 0 1-2 2 1 1 0 0 0-1 1v2a1 1 0 0 0 1 1 6 6 0 0 0 6-6V5a2 2 0 0 0-2-2z"/><path d="M5 3a2 2 0 0 0-2 2v6a2 2 0 0 0 2 2 1 1 0 0 1 1 1v1a2 2 0 0 1-2 2 1 1 0 0 0-1 1v2a1 1 0 0 0 1 1 6 6 0 0 0 6-6V5a2 2 0 0 0-2-2z"/>`,
	"compass":         `<circle cx="12" cy="12" r="10"/><polygon points="16.24 7.76 14.12 14.12 7.76 16.24 9.88 9.88 16.24 7.76"/>`,
	"layers":          `<path d="m12.83 2.18a2 2 0 0 0-1.66 0L2.6 6.08a1 1 0 0 0 0 1.83l8.58 3.91a2 2 0 0 0 1.66 0l8.58-3.9a1 1 0 0 0 0-1.83Z"/><path d="m22 17.65-9.17 4.16a2 2 0 0 1-1.66 0L2 17.65"/><path d="m22 12.65-9.17 4.16a2 2 0 0 1-1.66 0L2 12.65"/>`,
	"sliders":         `<line x1="4" x2="4" y1="21" y2="14"/><line x1="4" x2="4" y1="10" y2="3"/><line x1="12" x2="12" y1="21" y2="12"/><line x1="12" x2="12" y1="8" y2="3"/><line x1="20" x2="20" y1="21" y2="16"/><line x1="20" x2="20" y1="12" y2="3"/><line x1="2" x2="6" y1="14" y2="14"/><line x1="10" x2="14" y1="8" y2="8"/><line x1="18" x2="22" y1="16" y2="16"/>`,
	"log-out":         `<path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4"/><polyline points="16 17 21 12 16 7"/><line x1="21" x2="9" y1="12" y2="12"/>`,
	"shield":          `<path d="M20 13c0 5-3.5 7.5-7.66 8.95a1 1 0 0 1-.67-.01C7.5 20.5 4 18 4 13V6a1 1 0 0 1 1-1c2 0 4.5-1.2 6.24-2.72a1.17 1.17 0 0 1 1.52 0C14.51 3.81 17 5 19 5a1 1 0 0 1 1 1z"/>`,
	"sparkles":        `<path d="M9.937 15.5A2 2 0 0 0 8.5 14.063l-6.135-1.582a.5.5 0 0 1 0-.962L8.5 9.936A2 2 0 0 0 9.937 8.5l1.582-6.135a.5.5 0 0 1 .963 0L14.063 8.5A2 2 0 0 0 15.5 9.937l6.135 1.581a.5.5 0 0 1 0 .964L15.5 14.063a2 2 0 0 0-1.437 1.437l-1.582 6.135a.5.5 0 0 1-.963 0z"/>`,
	"check":           `<path d="M20 6 9 17l-5-5"/>`,
	"info":            `<circle cx="12" cy="12" r="10"/><path d="M12 16v-4"/><path d="M12 8h.01"/>`,
	"lightbulb":       `<path d="M15 14c.2-1 .7-1.7 1.5-2.5 1-.9 1.5-2.2 1.5-3.5A6 6 0 0 0 6 8c0 1 .2 2.2 1.5 3.5.7.7 1.3 1.5 1.5 2.5"/><path d="M9 18h6"/><path d="M10 22h4"/>`,
	"alert-triangle":  `<path d="m21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3"/><path d="M12 9v4"/><path d="M12 17h.01"/>`,
	"alert-octagon":   `<path d="M12 16h.01"/><path d="M12 8v4"/><path d="M15.312 2a2 2 0 0 1 1.414.586l4.688 4.688A2 2 0 0 1 22 8.688v6.624a2 2 0 0 1-.586 1.414l-4.688 4.688a2 2 0 0 1-1.414.586H8.688a2 2 0 0 1-1.414-.586l-4.688-4.688A2 2 0 0 1 2 15.312V8.688a2 2 0 0 1 .586-1.414l4.688-4.688A2 2 0 0 1 8.688 2z"/>`,
	"arrow-right":     `<path d="M5 12h14"/><path d="m12 5 7 7-7 7"/>`,
	"copy":            `<rect width="14" height="14" x="8" y="8" rx="2" ry="2"/><path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2"/>`,
	"link":            `<path d="M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71"/><path d="M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71"/>`,
	"image-off":       `<line x1="2" x2="22" y1="2" y2="22"/><path d="M10.41 10.41a2 2 0 1 1-2.83-2.83"/><line x1="13.5" x2="6" y1="13.5" y2="21"/><line x1="18" x2="21" y1="12" y2="15"/><path d="M3.59 3.59A1.99 1.99 0 0 0 3 5v14a2 2 0 0 0 2 2h14c.55 0 1.052-.22 1.41-.59"/><path d="M21 15V5a2 2 0 0 0-2-2H9"/>`,
	"video":           `<path d="m16 13 5.223 3.482a.5.5 0 0 0 .777-.416V7.87a.5.5 0 0 0-.752-.432L16 10.5"/><rect x="2" y="6" width="14" height="12" rx="2"/>`,
	"audio":           `<path d="M9 18V5l12-2v13"/><circle cx="6" cy="18" r="3"/><circle cx="18" cy="16" r="3"/>`,
	"wrench":          `<path d="M14.7 6.3a1 1 0 0 0 0 1.4l1.6 1.6a1 1 0 0 0 1.4 0l3.77-3.77a6 6 0 0 1-7.94 7.94l-6.91 6.91a2.12 2.12 0 0 1-3-3l6.91-6.91a6 6 0 0 1 7.94-7.94l-3.76 3.76z"/>`,
}

func jobTypeLabelText(t string) string {
	switch t {
	case "capture_static":
		return "静态抓取"
	case "capture_browser":
		return "浏览器抓取"
	case "discover_site":
		return "整站发现"
	case "check_watch":
		return "变更检测"
	case "check_origin":
		return "存活巡检"
	case "localize_images":
		return "重试保存配图"
	default:
		return t
	}
}

func engineLabelText(e string) string {
	switch strings.ToLower(strings.TrimSpace(e)) {
	case "static":
		return "静态抓取"
	case "browser":
		return "浏览器渲染"
	case "extension":
		return "扩展剪藏"
	default:
		return e
	}
}

func originLabelText(status string) string {
	switch status {
	case "alive":
		return "原站可访问"
	case "redirected":
		return "原站已重定向"
	case "dead_404":
		return "原站已失联 (404)"
	case "dead_dns":
		return "原站域名失效"
	default:
		return "未检测"
	}
}

func archiveLabelText(status string) string {
	switch status {
	case "archived":
		return "已归档"
	case "partial":
		return "部分缺图"
	case "needs_manual":
		return "待处理异常"
	case "failed":
		return "抓取失败"
	default:
		return "待处理"
	}
}

func archiveDescText(status string) string {
	switch status {
	case "archived":
		return "已完整归档：正文通过质量检测，配图完整保存"
	case "partial":
		return "部分缺图：正文通过质量检测，少量（≤ 50%）配图下载失败，可尝试重抓"
	case "needs_manual":
		return "待处理异常：未通过自动质量检测（如反爬拦截、空壳页面或正文不足 200 字），建议使用浏览器渲染或扩展剪藏"
	case "failed":
		return "抓取失败：请求异常或解析失败，可查看队列或重试"
	default:
		return "待处理：尚未完成抓取"
	}
}

func renderSVGIcon(name string) template.HTML {
	body, ok := svgIconPaths[name]
	if !ok {
		return ""
	}
	cls := "ui-icon"
	if name == "star" || name == "star-fill" {
		cls = "ui-icon ui-icon-star"
	}
	return template.HTML(
		`<svg class="` + cls + `" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">` + body + `</svg>`,
	)
}
