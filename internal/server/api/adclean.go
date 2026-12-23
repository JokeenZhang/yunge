package api

import (
	"errors"
	"net/http"

	"github.com/yunge-org/yunge/internal/adclean"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
)

func (h *Handler) syncAdCleanVault(r *http.Request) error {
	defaultOn, err := h.metaDB.GetAdCleanDefaultEnabled(r.Context())
	if err != nil {
		return err
	}
	rules, err := h.metaDB.ListAdCleanRules(r.Context())
	if err != nil {
		return err
	}
	return vault.SyncAdCleanState(h.vaultDir, defaultOn, rules)
}

// ListAdCleanRules handles GET /api/v1/adclean/rules returning rules and global default toggle.
func (h *Handler) ListAdCleanRules(w http.ResponseWriter, r *http.Request) {
	defaultOn, err := h.metaDB.GetAdCleanDefaultEnabled(r.Context())
	if err != nil {
		h.logger.Error("read ad_clean_default_enabled failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed reading ad clean default state")
		return
	}
	rules, err := h.metaDB.ListAdCleanRules(r.Context())
	if err != nil {
		h.logger.Error("list ad_clean rules failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed listing ad clean rules")
		return
	}
	if rules == nil {
		rules = []meta.AdCleanRule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"default_enabled": defaultOn,
		"items":           rules,
	})
}

// SetAdCleanDefault handles POST /api/v1/adclean/default updating the global body ad-cleaning switch.
func (h *Handler) SetAdCleanDefault(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.metaDB.SetAdCleanDefaultEnabled(r.Context(), req.Enabled); err != nil {
		h.logger.Error("set ad_clean_default_enabled failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed updating default toggle")
		return
	}
	if err := h.syncAdCleanVault(r); err != nil {
		h.logger.Error("sync ad_clean_rules.json failed", "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing ad_clean_rules.json")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"default_enabled": req.Enabled})
}

// CreateAdCleanRule handles POST /api/v1/adclean/rules creating a custom rule and syncing vault/ad_clean_rules.json.
func (h *Handler) CreateAdCleanRule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string `json:"name"`
		ScopeHost string `json:"scope_host"`
		MatchType string `json:"match_type"`
		Pattern   string `json:"pattern"`
		Priority  int    `json:"priority"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := adclean.ValidateRule(req.MatchType, req.Pattern); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := h.metaDB.CreateAdCleanRule(r.Context(), meta.AdCleanRule{
		Name:      req.Name,
		Enabled:   true,
		Priority:  req.Priority,
		ScopeHost: req.ScopeHost,
		MatchType: req.MatchType,
		Pattern:   req.Pattern,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.syncAdCleanVault(r); err != nil {
		h.logger.Error("sync ad_clean_rules.json failed", "err", err)
		writeError(w, http.StatusInternalServerError, "created rule but failed syncing ad_clean_rules.json")
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

// UpdateAdCleanRule handles PATCH /api/v1/adclean/rules/{id}.
func (h *Handler) UpdateAdCleanRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name      *string `json:"name"`
		Enabled   *bool   `json:"enabled"`
		Priority  *int    `json:"priority"`
		ScopeHost *string `json:"scope_host"`
		MatchType *string `json:"match_type"`
		Pattern   *string `json:"pattern"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.MatchType != nil || req.Pattern != nil {
		cur, gErr := h.metaDB.GetAdCleanRule(r.Context(), id)
		if errors.Is(gErr, meta.ErrNotFound) {
			writeError(w, http.StatusNotFound, "ad clean rule not found")
			return
		}
		if gErr != nil {
			writeError(w, http.StatusInternalServerError, "failed loading rule")
			return
		}
		mt, pat := cur.MatchType, cur.Pattern
		if req.MatchType != nil {
			mt = *req.MatchType
		}
		if req.Pattern != nil {
			pat = *req.Pattern
		}
		if err := adclean.ValidateRule(mt, pat); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	updated, err := h.metaDB.UpdateAdCleanRule(r.Context(), id, meta.AdCleanRulePatch{
		Name:      req.Name,
		Enabled:   req.Enabled,
		Priority:  req.Priority,
		ScopeHost: req.ScopeHost,
		MatchType: req.MatchType,
		Pattern:   req.Pattern,
	})
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "ad clean rule not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.syncAdCleanVault(r); err != nil {
		h.logger.Error("sync ad_clean_rules.json failed", "err", err)
		writeError(w, http.StatusInternalServerError, "updated rule but failed syncing ad_clean_rules.json")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// DeleteAdCleanRule handles DELETE /api/v1/adclean/rules/{id}.
func (h *Handler) DeleteAdCleanRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.metaDB.DeleteAdCleanRule(r.Context(), id); errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "ad clean rule not found")
		return
	} else if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.syncAdCleanVault(r); err != nil {
		h.logger.Error("sync ad_clean_rules.json failed", "err", err)
		writeError(w, http.StatusInternalServerError, "deleted rule but failed syncing ad_clean_rules.json")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
