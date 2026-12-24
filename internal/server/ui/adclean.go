package ui

import (
	"net/http"
	"strings"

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

// ToggleAdCleanDefaultSubmit handles POST /manage/adclean/default.
func (h *Handler) ToggleAdCleanDefaultSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.logger.Warn("ui parse form failed for adclean default", "err", err)
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("请求参数无效"), http.StatusSeeOther)
		return
	}
	enabled := r.FormValue("enabled") == "1"
	if err := h.metaDB.SetAdCleanDefaultEnabled(r.Context(), enabled); err != nil {
		h.logger.Error("ui set ad_clean_default_enabled failed", "err", err)
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("更新全局广告净化开关失败"), http.StatusSeeOther)
		return
	}
	if err := h.syncAdCleanVault(r); err != nil {
		h.logger.Error("ui sync ad_clean_rules.json failed", "err", err)
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("数据库已更新，但同步 ad_clean_rules.json 失败"), http.StatusSeeOther)
		return
	}
	msg := "已关闭全局正文广告净化"
	if enabled {
		msg = "已开启全局正文广告净化（单篇仍可独立关闭）"
	}
	http.Redirect(w, r, "/manage?tab=adclean&msg="+urlQueryEscape(msg), http.StatusSeeOther)
}

// CreateAdCleanRuleSubmit handles POST /manage/adclean/rules.
func (h *Handler) CreateAdCleanRuleSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.logger.Warn("ui parse form failed for adclean create", "err", err)
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("请求参数无效"), http.StatusSeeOther)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	scopeHost := strings.TrimSpace(r.FormValue("scope_host"))
	matchType := strings.TrimSpace(r.FormValue("match_type"))
	pattern := strings.TrimSpace(r.FormValue("pattern"))
	if err := adclean.ValidateRule(matchType, pattern); err != nil {
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("新增广告净化规则失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if _, err := h.metaDB.CreateAdCleanRule(r.Context(), meta.AdCleanRule{
		Name:      name,
		Enabled:   true,
		ScopeHost: scopeHost,
		MatchType: matchType,
		Pattern:   pattern,
	}); err != nil {
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("新增广告净化规则失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := h.syncAdCleanVault(r); err != nil {
		h.logger.Error("ui sync ad_clean_rules.json failed", "err", err)
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("规则已保存，但同步 ad_clean_rules.json 失败"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/manage?tab=adclean&msg="+urlQueryEscape("已新增广告净化规则"), http.StatusSeeOther)
}

// ToggleAdCleanRuleSubmit handles POST /manage/adclean/rules/{id}/toggle.
func (h *Handler) ToggleAdCleanRuleSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cur, err := h.metaDB.GetAdCleanRule(r.Context(), id)
	if err != nil {
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("规则不存在"), http.StatusSeeOther)
		return
	}
	next := !cur.Enabled
	if _, err := h.metaDB.UpdateAdCleanRule(r.Context(), id, meta.AdCleanRulePatch{Enabled: &next}); err != nil {
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("切换规则状态失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := h.syncAdCleanVault(r); err != nil {
		h.logger.Error("ui sync ad_clean_rules.json failed", "err", err)
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("状态已更新，但同步 ad_clean_rules.json 失败"), http.StatusSeeOther)
		return
	}
	msg := "已停用规则"
	if next {
		msg = "已启用规则"
	}
	http.Redirect(w, r, "/manage?tab=adclean&msg="+urlQueryEscape(msg), http.StatusSeeOther)
}

// DeleteAdCleanRuleSubmit handles POST /manage/adclean/rules/{id}/delete.
func (h *Handler) DeleteAdCleanRuleSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.metaDB.DeleteAdCleanRule(r.Context(), id); err != nil {
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("删除规则失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if err := h.syncAdCleanVault(r); err != nil {
		h.logger.Error("ui sync ad_clean_rules.json failed", "err", err)
		http.Redirect(w, r, "/manage?tab=adclean&err="+urlQueryEscape("规则已删除，但同步 ad_clean_rules.json 失败"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/manage?tab=adclean&msg="+urlQueryEscape("已删除自定义广告净化规则"), http.StatusSeeOther)
}
