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
	funcMap := template.FuncMap{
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
		"archiveLabel": func(status string) string {
			switch status {
			case "archived":
				return "已归档"
			case "partial":
				return "部分缺图"
			case "needs_manual":
				return "抓取不完整"
			case "failed":
				return "失败"
			default:
				return "待处理"
			}
		},
		"archiveDesc": func(status string) string {
			switch status {
			case "archived":
				return "已完整归档：正文通过质量检测，配图全部或无图正常保存"
			case "partial":
				return "部分缺图：正文通过质量检测，但有少量（≤50%）配图下载失败，可尝试重抓"
			case "needs_manual":
				return "抓取不完整：未通过自动质量门禁（如反爬拦截词、SPA空壳、正文不足200字或超半数图片失败），建议用浏览器模式重抓或插件剪藏"
			case "failed":
				return "抓取失败：请求异常或解析失败，可查看队列或重试"
			default:
				return "待处理：尚未完成抓取"
			}
		},
		"originLabel": func(status string) string {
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
		},
		"formatBytes": func(b int64) string {
			if b < 1024 {
				return fmt.Sprintf("%d B", b)
			}
			if b < 1024*1024 {
				return fmt.Sprintf("%.1f KB", float64(b)/1024)
			}
			return fmt.Sprintf("%.1f MB", float64(b)/(1024*1024))
		},
		"triageLabel": triage.ReasonLabel,
		"redactURL":   logging.RedactURL,
	}

	userPages := []string{
		"list.html", "search.html", "article.html", "history.html",
		"jobs.html", "sites.html", "site_home.html", "discover.html",
		"import.html", "backup.html", "account.html", "go_missing.html",
	}
	standalonePages := []string{"login.html", "setup.html"}
	adminPages := []string{
		"admin_overview.html", "admin_users.html", "admin_subscriptions.html",
		"admin_jobs.html", "admin_account.html",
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
	staticETag := `W/"` + hex.EncodeToString(hasher.Sum(nil)[:8]) + `"`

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

// RenderUser executes a user template inside the standard layout shell.
func (a *SharedAssets) RenderUser(w http.ResponseWriter, name string, data map[string]any, logger *slog.Logger) {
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
