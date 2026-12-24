package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
	"github.com/yunge-org/yunge/internal/webdav"
)

// GetCrawlPreferences handles GET /api/v1/preferences/crawl.
func (h *Handler) GetCrawlPreferences(w http.ResponseWriter, r *http.Request) {
	prefs, err := h.metaDB.GetCrawlPrefs(r.Context())
	if err != nil {
		h.logger.Error("read crawl preferences failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed reading crawl preferences")
		return
	}
	writeJSON(w, http.StatusOK, prefs)
}

// UpdateCrawlPreferences handles PUT /api/v1/preferences/crawl.
func (h *Handler) UpdateCrawlPreferences(w http.ResponseWriter, r *http.Request) {
	var req meta.CrawlPrefs
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := meta.ValidateCrawlPrefs(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if h.vaultDir != "" {
		if err := vault.SyncCrawlPrefs(h.vaultDir, req); err != nil {
			h.logger.Error("sync crawl_prefs.json failed", "err", err)
			writeError(w, http.StatusInternalServerError, "failed syncing crawl_prefs.json")
			return
		}
	}
	if err := h.metaDB.SetCrawlPrefs(r.Context(), req); err != nil {
		h.logger.Error("save crawl preferences failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed saving crawl preferences")
		return
	}
	if h.scheduler != nil {
		if err := h.scheduler.SetMaxConcurrentSites(r.Context(), req.MaxConcurrentSites); err != nil {
			h.logger.Error("update scheduler max_concurrent_sites failed", "err", err)
			writeError(w, http.StatusInternalServerError, "failed updating scheduler quota")
			return
		}
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	userID := ""
	if h.scheduler != nil {
		userID = h.scheduler.ScopeUserID()
	}
	h.logger.Info("crawl concurrency preference updated", "user_id", userID, "max_concurrent_sites", req.MaxConcurrentSites)
	writeJSON(w, http.StatusOK, req)
}

// GetUIPreferences handles GET /api/v1/preferences/ui.
func (h *Handler) GetUIPreferences(w http.ResponseWriter, r *http.Request) {
	prefs, err := webdav.ExportUIPrefs(r.Context(), h.metaDB)
	if err != nil {
		h.logger.Error("read ui preferences failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed reading ui preferences")
		return
	}
	writeJSON(w, http.StatusOK, prefs)
}

// UpdateUIPreferences handles PUT /api/v1/preferences/ui.
func (h *Handler) UpdateUIPreferences(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode    string            `json:"mode"`
		Web     webdav.WebUIPrefs `json:"web"`
		Desktop map[string]any    `json:"desktop"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mode := req.Mode
	if strings.TrimSpace(mode) == "" {
		mode = webdav.ModeMerge
	}
	updated, err := webdav.ImportUIPrefs(r.Context(), h.metaDB, h.vaultDir, webdav.UIPrefsBundle{
		SchemaVersion: webdav.SchemaVersion,
		Kind:          webdav.KindUIPrefs,
		Web:           req.Web,
		Desktop:       req.Desktop,
	}, mode)
	if err != nil {
		if errors.Is(err, webdav.ErrInvalidBackup) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.logger.Error("update ui preferences failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed saving ui preferences")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// GetWebDAVConfig handles GET /api/v1/backup/webdav/config without exposing saved passwords.
func (h *Handler) GetWebDAVConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := webdav.LoadConfig(r.Context(), h.metaDB)
	if err != nil {
		h.logger.Error("load webdav config failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed loading webdav config")
		return
	}
	writeJSON(w, http.StatusOK, cfg.Redacted())
}

// UpdateWebDAVConfig handles PUT /api/v1/backup/webdav/config.
func (h *Handler) UpdateWebDAVConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Endpoint        string `json:"endpoint"`
		Username        string `json:"username"`
		Password        string `json:"password"`
		ClearPassword   bool   `json:"clear_password"`
		RemoteDir       string `json:"remote_dir"`
		AllowPrivateLAN bool   `json:"allow_private_lan"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := webdav.SaveConfigUpdate(r.Context(), h.metaDB, webdav.ConfigUpdate{
		Endpoint:        req.Endpoint,
		Username:        req.Username,
		Password:        req.Password,
		ClearPassword:   req.ClearPassword,
		RemoteDir:       req.RemoteDir,
		AllowPrivateLAN: req.AllowPrivateLAN,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, saved.Redacted())
}

// TestWebDAV handles POST /api/v1/backup/webdav/test.
func (h *Handler) TestWebDAV(w http.ResponseWriter, r *http.Request) {
	cfg, err := webdav.LoadConfig(r.Context(), h.metaDB)
	if err != nil {
		h.logger.Error("load webdav config for test failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed loading webdav config")
		return
	}
	client, err := webdav.NewClient(cfg, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := client.Test(r.Context()); err != nil {
		if recErr := webdav.RecordStatus(r.Context(), h.metaDB, "", "", err.Error(), false); recErr != nil {
			h.logger.Warn("record webdav test error failed", "err", recErr)
		}
		h.logger.Warn("webdav connectivity test failed", "endpoint", cfg.Endpoint, "err", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if recErr := webdav.RecordStatus(r.Context(), h.metaDB, "", "", "", true); recErr != nil {
		h.logger.Warn("clear webdav test error failed", "err", recErr)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ExportWebDAV handles POST /api/v1/backup/webdav/export uploading separated JSON backups.
func (h *Handler) ExportWebDAV(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope string `json:"scope"`
	}
	if r.Body != nil {
		if err := decodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	uploaded, exportedAt, err := webdav.ExportToWebDAV(r.Context(), h.metaDB, req.Scope, nil)
	if err != nil {
		if errors.Is(err, webdav.ErrInvalidBackup) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.logger.Warn("webdav backup export failed", "scope", req.Scope, "err", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	h.logger.Info("webdav backup exported", "scope", req.Scope, "files", uploaded)
	writeJSON(w, http.StatusOK, map[string]any{"uploaded": uploaded, "exported_at": exportedAt})
}

// ImportWebDAV handles POST /api/v1/backup/webdav/import pulling and applying separated JSON backups.
func (h *Handler) ImportWebDAV(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope string `json:"scope"`
		Mode  string `json:"mode"`
	}
	if r.Body != nil {
		if err := decodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	res, err := webdav.ImportFromWebDAV(r.Context(), h.metaDB, h.vaultDir, req.Scope, req.Mode, nil)
	if err != nil {
		if errors.Is(err, webdav.ErrInvalidBackup) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.logger.Warn("webdav backup import failed", "scope", req.Scope, "mode", req.Mode, "err", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if res.UserData != nil {
		if err := h.syncCrawlPrefsToScheduler(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "imported backup but failed syncing crawl preferences to scheduler")
			return
		}
	}
	h.logger.Info("webdav backup imported", "scope", res.Scope, "mode", res.Mode)
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) syncCrawlPrefsToScheduler(ctx context.Context) error {
	if h.scheduler == nil {
		return nil
	}
	prefs, err := h.metaDB.GetCrawlPrefs(ctx)
	if err != nil {
		h.logger.Warn("read crawl prefs after import failed", "err", err)
		return err
	}
	if err := h.scheduler.SetMaxConcurrentSites(ctx, prefs.MaxConcurrentSites); err != nil {
		h.logger.Warn("sync crawl prefs to scheduler failed", "max_concurrent_sites", prefs.MaxConcurrentSites, "err", err)
		return err
	}
	if h.runner != nil {
		h.runner.NotifyAllJobs()
	}
	return nil
}

// ExportUserDataFile handles GET /api/v1/backup/export/user-data downloading yunge-user-data.json.
func (h *Handler) ExportUserDataFile(w http.ResponseWriter, r *http.Request) {
	bundle, err := webdav.ExportUserData(r.Context(), h.metaDB)
	if err != nil {
		h.logger.Error("export user data file failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed exporting user data")
		return
	}
	raw, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		h.logger.Error("encode user data file failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed encoding user data")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+webdav.UserDataFileName+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(raw, '\n'))
}

// ExportUIPrefsFile handles GET /api/v1/backup/export/ui-prefs downloading yunge-ui-prefs.json.
func (h *Handler) ExportUIPrefsFile(w http.ResponseWriter, r *http.Request) {
	bundle, err := webdav.ExportUIPrefs(r.Context(), h.metaDB)
	if err != nil {
		h.logger.Error("export ui prefs file failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed exporting ui prefs")
		return
	}
	raw, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		h.logger.Error("encode ui prefs file failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed encoding ui prefs")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+webdav.UIPrefsFileName+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(raw, '\n'))
}

// ImportUserDataFile handles POST /api/v1/backup/import/user-data?mode=merge|overwrite.
func (h *Handler) ImportUserDataFile(w http.ResponseWriter, r *http.Request) {
	mode, err := webdav.NormalizeImportMode(r.URL.Query().Get("mode"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, err := readBackupBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	bundle, err := webdav.ParseUserData(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rep, err := webdav.ImportUserData(r.Context(), h.metaDB, h.vaultDir, bundle, mode)
	if err != nil {
		if errors.Is(err, webdav.ErrInvalidBackup) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.logger.Error("import user data file failed", "mode", mode, "err", err)
		writeError(w, http.StatusInternalServerError, "failed importing user data")
		return
	}
	if err := h.syncCrawlPrefsToScheduler(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "imported backup but failed syncing crawl preferences to scheduler")
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// ImportUIPrefsFile handles POST /api/v1/backup/import/ui-prefs?mode=merge|overwrite.
func (h *Handler) ImportUIPrefsFile(w http.ResponseWriter, r *http.Request) {
	mode, err := webdav.NormalizeImportMode(r.URL.Query().Get("mode"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, err := readBackupBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	bundle, err := webdav.ParseUIPrefs(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	prefs, err := webdav.ImportUIPrefs(r.Context(), h.metaDB, h.vaultDir, bundle, mode)
	if err != nil {
		if errors.Is(err, webdav.ErrInvalidBackup) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.logger.Error("import ui prefs file failed", "mode", mode, "err", err)
		writeError(w, http.StatusInternalServerError, "failed importing ui prefs")
		return
	}
	writeJSON(w, http.StatusOK, prefs)
}

func readBackupBody(r *http.Request) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, webdav.MaxBackupBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > webdav.MaxBackupBytes {
		return nil, errors.New("backup payload exceeds 5 MB limit")
	}
	return raw, nil
}
