package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/yunge-org/yunge/internal/connectors"
	"github.com/yunge-org/yunge/internal/webdav"
)

// BackupPage renders GET /backup with WebDAV settings, split export/import controls, and UI prefs summary.
func (h *Handler) BackupPage(w http.ResponseWriter, r *http.Request) {
	sidebar, err := h.buildSidebar(r.Context(), "backup", "", "", "")
	if err != nil {
		h.logger.Error("build sidebar for backup page failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	cfg, err := webdav.LoadConfig(r.Context(), h.metaDB)
	if err != nil {
		h.logger.Warn("load webdav config failed", "err", err)
	}
	prefs, err := webdav.ExportUIPrefs(r.Context(), h.metaDB)
	if err != nil {
		h.logger.Warn("load ui prefs failed", "err", err)
	}
	prefsJSON, mErr := json.MarshalIndent(prefs, "", "  ")
	if mErr != nil {
		h.logger.Warn("marshal ui prefs preview failed", "err", mErr)
	}
	siyuanCfg, syErr := connectors.LoadSiYuanConfig(r.Context(), h.metaDB)
	if syErr != nil {
		h.logger.Warn("load siyuan config failed", "err", syErr)
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	h.exec(w, "backup.html", map[string]any{
		"Title":         "配置备份 (WebDAV) — 芸阁",
		"Sidebar":       sidebar,
		"WebDAV":        cfg.Redacted(),
		"SiYuan":        siyuanCfg.Redacted(),
		"PublicBaseURL": h.effectiveBaseURL(r),
		"UIPrefs":       prefs,
		"UIPrefsRaw": string(prefsJSON),
		"Flash":      r.URL.Query().Get("msg"),
		"FlashError": r.URL.Query().Get("err"),
	})
}

// SaveWebDAVConfigSubmit handles POST /backup/webdav/config.
func (h *Handler) SaveWebDAVConfigSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.logger.Warn("ui parse webdav config form failed", "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("请求参数无效"), http.StatusSeeOther)
		return
	}
	if _, err := webdav.SaveConfigUpdate(r.Context(), h.metaDB, webdav.ConfigUpdate{
		Endpoint:        r.FormValue("endpoint"),
		Username:        r.FormValue("username"),
		Password:        r.FormValue("password"),
		ClearPassword:   r.FormValue("clear_password") == "1",
		RemoteDir:       r.FormValue("remote_dir"),
		AllowPrivateLAN: r.FormValue("allow_private_lan") == "1",
	}); err != nil {
		h.logger.Warn("ui save webdav config failed", "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("保存 WebDAV 配置失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/backup?msg="+urlQueryEscape("已保存 WebDAV 配置"), http.StatusSeeOther)
}

// TestWebDAVSubmit handles POST /backup/webdav/test.
func (h *Handler) TestWebDAVSubmit(w http.ResponseWriter, r *http.Request) {
	cfg, err := webdav.LoadConfig(r.Context(), h.metaDB)
	if err != nil {
		h.logger.Error("ui load webdav config for test failed", "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("读取 WebDAV 配置失败"), http.StatusSeeOther)
		return
	}
	client, err := webdav.NewClient(cfg, nil)
	if err != nil {
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("配置无效："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := client.Test(r.Context()); err != nil {
		if recErr := webdav.RecordStatus(r.Context(), h.metaDB, "", "", err.Error(), false); recErr != nil {
			h.logger.Warn("record webdav test error failed", "err", recErr)
		}
		h.logger.Warn("ui webdav test failed", "endpoint", cfg.Endpoint, "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("连接测试失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if recErr := webdav.RecordStatus(r.Context(), h.metaDB, "", "", "", true); recErr != nil {
		h.logger.Warn("clear webdav test error failed", "err", recErr)
	}
	http.Redirect(w, r, "/backup?msg="+urlQueryEscape("WebDAV 连接测试通过"), http.StatusSeeOther)
}

// ExportWebDAVSubmit handles POST /backup/webdav/export.
func (h *Handler) ExportWebDAVSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.logger.Warn("ui parse webdav export form failed", "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("请求参数无效"), http.StatusSeeOther)
		return
	}
	scope := r.FormValue("scope")
	uploaded, _, err := webdav.ExportToWebDAV(r.Context(), h.metaDB, scope, nil)
	if err != nil {
		h.logger.Warn("ui webdav export failed", "scope", scope, "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("导出失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/backup?msg="+urlQueryEscape("已导出至 WebDAV："+strings.Join(uploaded, "、")), http.StatusSeeOther)
}

// ImportWebDAVSubmit handles POST /backup/webdav/import.
func (h *Handler) ImportWebDAVSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.logger.Warn("ui parse webdav import form failed", "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("请求参数无效"), http.StatusSeeOther)
		return
	}
	scope := r.FormValue("scope")
	mode := r.FormValue("mode")
	res, err := webdav.ImportFromWebDAV(r.Context(), h.metaDB, h.vaultDir, scope, mode, nil)
	if err != nil {
		h.logger.Warn("ui webdav import failed", "scope", scope, "mode", mode, "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("导入失败："+err.Error()), http.StatusSeeOther)
		return
	}
	var notes []string
	if res.UserData != nil {
		if err := h.syncCrawlPrefsToScheduler(r.Context()); err != nil {
			http.Redirect(w, r, "/backup?err="+urlQueryEscape("已导入备份，但同步抓取并发槽位失败，请查看服务日志"), http.StatusSeeOther)
			return
		}
		notes = append(notes, fmt.Sprintf("用户数据（分组 %d / 博主 %d / 合集 %d）", res.UserData.GroupsImported, res.UserData.SitesImported, res.UserData.CollectionsImport))
	} else if res.UserDataSkip != "" {
		notes = append(notes, "未找到 "+webdav.UserDataFileName)
	}
	if res.UIPrefs != nil {
		notes = append(notes, "界面偏好（可点击下方「从服务端应用到当前浏览器」）")
	} else if res.UIPrefsSkipped != "" {
		notes = append(notes, "未找到 "+webdav.UIPrefsFileName)
	}
	modeLabel := "合并"
	if res.Mode == webdav.ModeOverwrite {
		modeLabel = "覆盖"
	}
	http.Redirect(w, r, "/backup?msg="+urlQueryEscape("已完成 WebDAV "+modeLabel+"导入："+strings.Join(notes, "；")), http.StatusSeeOther)
}

func readUploadedBackupFile(w http.ResponseWriter, r *http.Request, expectedName string) ([]byte, string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, webdav.MaxBackupBytes+(1<<20))
	if err := r.ParseMultipartForm(webdav.MaxBackupBytes); err != nil {
		return nil, "", fmt.Errorf("解析上传文件失败或超过 5 MB 限制")
	}
	mode, err := webdav.NormalizeImportMode(r.FormValue("mode"))
	if err != nil {
		return nil, "", err
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		return nil, "", fmt.Errorf("请选择 %s 文件", expectedName)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, webdav.MaxBackupBytes+1))
	if err != nil || int64(len(raw)) > webdav.MaxBackupBytes {
		return nil, "", fmt.Errorf("文件读取失败或超过 5 MB 限制")
	}
	return raw, mode, nil
}

// ImportLocalUserDataSubmit handles POST /backup/import/user-data (multipart file upload).
func (h *Handler) ImportLocalUserDataSubmit(w http.ResponseWriter, r *http.Request) {
	raw, mode, err := readUploadedBackupFile(w, r, webdav.UserDataFileName)
	if err != nil {
		http.Redirect(w, r, "/backup?err="+urlQueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	b, err := webdav.ParseUserData(raw)
	if err != nil {
		http.Redirect(w, r, "/backup?err="+urlQueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	rep, err := webdav.ImportUserData(r.Context(), h.metaDB, h.vaultDir, b, mode)
	if err != nil {
		h.logger.Warn("ui local import user data failed", "mode", mode, "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("导入用户数据失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := h.syncCrawlPrefsToScheduler(r.Context()); err != nil {
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("已导入用户数据，但同步抓取并发槽位失败，请查看服务日志"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/backup?msg="+urlQueryEscape(fmt.Sprintf("已导入用户数据（模式 %s：分组 %d / 博主 %d / 合集 %d / 广告规则 %d）", rep.Mode, rep.GroupsImported, rep.SitesImported, rep.CollectionsImport, rep.AdCleanImported)), http.StatusSeeOther)
}

func (h *Handler) syncCrawlPrefsToScheduler(ctx context.Context) error {
	if h.scheduler == nil {
		return nil
	}
	prefs, err := h.metaDB.GetCrawlPrefs(ctx)
	if err != nil {
		h.logger.Warn("ui read crawl prefs after import failed", "err", err)
		return err
	}
	if err := h.scheduler.SetMaxConcurrentSites(ctx, prefs.MaxConcurrentSites); err != nil {
		h.logger.Warn("ui sync crawl prefs to scheduler failed", "max_concurrent_sites", prefs.MaxConcurrentSites, "err", err)
		return err
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	return nil
}

// ImportLocalUIPrefsSubmit handles POST /backup/import/ui-prefs (multipart file upload).
func (h *Handler) ImportLocalUIPrefsSubmit(w http.ResponseWriter, r *http.Request) {
	raw, mode, err := readUploadedBackupFile(w, r, webdav.UIPrefsFileName)
	if err != nil {
		http.Redirect(w, r, "/backup?err="+urlQueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	b, err := webdav.ParseUIPrefs(raw)
	if err != nil {
		http.Redirect(w, r, "/backup?err="+urlQueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if _, err := webdav.ImportUIPrefs(r.Context(), h.metaDB, h.vaultDir, b, mode); err != nil {
		h.logger.Warn("ui local import ui prefs failed", "mode", mode, "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("导入界面偏好失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/backup?msg="+urlQueryEscape("已导入界面偏好，点击「从服务端应用到当前浏览器」即可生效"), http.StatusSeeOther)
}
