package server

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/tenant"
)

func (s *Server) handleUserAccountPage(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	u, err := s.sysDB.GetUserByID(ctx, p.UserID)
	if err != nil {
		http.Error(w, "账号不存在", http.StatusNotFound)
		return
	}
	tokens, err := s.sysDB.ListUserAPITokens(ctx, p.UserID)
	if err != nil {
		s.logger.Warn("list user api tokens failed", "user_id", p.UserID, "err", err)
	}
	sidebar, err := ws.UI.BuildSidebar(ctx, "account")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.assets.RenderUser(w, "account.html", map[string]any{
		"Title":       "账号与 API 密钥 · 芸阁",
		"Sidebar":     sidebar,
		"User":        u,
		"Tokens":      tokens,
		"Flash":       strings.TrimSpace(r.URL.Query().Get("msg")),
		"FlashError":  strings.TrimSpace(r.URL.Query().Get("err")),
		"NewTokenRaw": "",
	}, s.logger)
}

func (s *Server) handleUserPasswordSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	cur := r.FormValue("current_password")
	next := r.FormValue("new_password")
	confirm := r.FormValue("new_password_confirm")

	if next != confirm {
		http.Redirect(w, r, "/account?err="+url.QueryEscape("两次输入的新密码不一致"), http.StatusSeeOther)
		return
	}
	u, err := s.sysDB.GetUserByID(ctx, p.UserID)
	if err != nil || !auth.VerifyPassword(cur, u.PasswordHash) {
		http.Redirect(w, r, "/account?err="+url.QueryEscape("当前密码不正确"), http.StatusSeeOther)
		return
	}
	newHash, err := auth.HashPassword(next)
	if err != nil {
		http.Redirect(w, r, "/account?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if err := s.sysDB.UpdateUserPassword(ctx, p.UserID, newHash); err != nil {
		s.logger.Error("update user password failed", "user_id", p.UserID, "err", err)
		http.Redirect(w, r, "/account?err="+url.QueryEscape("修改密码失败"), http.StatusSeeOther)
		return
	}
	// Keep the current browser session alive by issuing a fresh session token.
	if err := s.issueSessionCookie(w, r, p.UserID); err != nil {
		s.logger.Error("re-issue user session cookie after password change failed", "user_id", p.UserID, "err", err)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.logger.Info("user updated own password", "user_id", p.UserID)
	http.Redirect(w, r, "/account?msg="+url.QueryEscape("密码已更新，其他设备会话已退出"), http.StatusSeeOther)
}

func (s *Server) handleUserCreateTokenSubmit(ws *tenant.Workspace, w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	scope := strings.TrimSpace(r.FormValue("scope"))
	if scope != auth.ScopeReadOnly && scope != auth.ScopeFull {
		http.Redirect(w, r, "/account?err="+url.QueryEscape("无效的密钥权限范围"), http.StatusSeeOther)
		return
	}
	raw, prefix, hash, err := auth.GenerateAPIToken()
	if err != nil {
		http.Redirect(w, r, "/account?err="+url.QueryEscape("生成密钥失败"), http.StatusSeeOther)
		return
	}
	if _, err := s.sysDB.CreateAPIToken(ctx, p.UserID, name, hash, prefix, scope); err != nil {
		http.Redirect(w, r, "/account?err="+url.QueryEscape("创建密钥失败："+err.Error()), http.StatusSeeOther)
		return
	}
	s.logger.Info("user created personal api token", "user_id", p.UserID, "prefix", prefix, "scope", scope)

	// Re-render page directly using the already-acquired workspace so the raw token shows once.
	u, err := s.sysDB.GetUserByID(ctx, p.UserID)
	if err != nil {
		s.logger.Error("load user after token creation failed", "user_id", p.UserID, "err", err)
		http.Redirect(w, r, "/account?msg="+url.QueryEscape("密钥已创建"), http.StatusSeeOther)
		return
	}
	tokens, err := s.sysDB.ListUserAPITokens(ctx, p.UserID)
	if err != nil {
		s.logger.Warn("list tokens after creation failed", "user_id", p.UserID, "err", err)
	}
	sidebar, err := ws.UI.BuildSidebar(ctx, "account")
	if err != nil {
		s.logger.Warn("build sidebar after token creation failed", "user_id", p.UserID, "err", err)
	}
	s.assets.RenderUser(w, "account.html", map[string]any{
		"Title":       "账号与 API 密钥 · 芸阁",
		"Sidebar":     sidebar,
		"User":        u,
		"Tokens":      tokens,
		"Flash":       "已生成新密钥，请立即复制保存（页面刷新后将不再显示）。",
		"FlashError":  "",
		"NewTokenRaw": raw,
	}, s.logger)
}

func (s *Server) handleUserRevokeTokenSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	tokenID := r.PathValue("id")
	if err := s.sysDB.RevokeAPIToken(ctx, p.UserID, tokenID); err != nil {
		http.Redirect(w, r, "/account?err="+url.QueryEscape("吊销密钥失败"), http.StatusSeeOther)
		return
	}
	s.logger.Info("user revoked personal api token", "user_id", p.UserID, "token_id", tokenID)
	http.Redirect(w, r, "/account?msg="+url.QueryEscape("密钥已吊销"), http.StatusSeeOther)
}

func (s *Server) handleAdminAccountPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := auth.PrincipalFromContext(ctx)
	u, err := s.sysDB.GetUserByID(ctx, p.UserID)
	if err != nil {
		http.Error(w, "账号不存在", http.StatusNotFound)
		return
	}
	tokens, _ := s.sysDB.ListUserAPITokens(ctx, p.UserID)
	s.assets.RenderAdmin(w, "admin_account.html", map[string]any{
		"Title":       "管理员账号 · 芸阁管理后台",
		"ActiveNav":   "account",
		"AdminName":   p.EffectiveDisplayName(),
		"User":        u,
		"Tokens":      tokens,
		"Flash":       strings.TrimSpace(r.URL.Query().Get("msg")),
		"FlashError":  strings.TrimSpace(r.URL.Query().Get("err")),
		"NewTokenRaw": "",
	}, s.logger)
}

func (s *Server) handleAdminPasswordSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := auth.PrincipalFromContext(ctx)
	_ = r.ParseForm()
	cur := r.FormValue("current_password")
	next := r.FormValue("new_password")
	confirm := r.FormValue("new_password_confirm")
	if next != confirm {
		http.Redirect(w, r, "/admin/account?err="+url.QueryEscape("两次输入的新密码不一致"), http.StatusSeeOther)
		return
	}
	u, err := s.sysDB.GetUserByID(ctx, p.UserID)
	if err != nil || !auth.VerifyPassword(cur, u.PasswordHash) {
		http.Redirect(w, r, "/admin/account?err="+url.QueryEscape("当前密码不正确"), http.StatusSeeOther)
		return
	}
	newHash, err := auth.HashPassword(next)
	if err != nil {
		http.Redirect(w, r, "/admin/account?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if err := s.sysDB.ResetUserPasswordRevokeAll(ctx, p.UserID, newHash); err != nil {
		http.Redirect(w, r, "/admin/account?err="+url.QueryEscape("修改管理员密码失败"), http.StatusSeeOther)
		return
	}
	if err := s.issueSessionCookie(w, r, p.UserID); err != nil {
		s.logger.Error("re-issue admin session cookie after password change failed", "admin_id", p.UserID, "err", err)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.logger.Info("admin updated password and revoked existing sessions/tokens", "admin_id", p.UserID)
	http.Redirect(w, r, "/admin/account?msg="+url.QueryEscape("管理员密码已更新，其他设备会话与旧运维密钥已吊销"), http.StatusSeeOther)
}

func (s *Server) handleAdminCreateTokenSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := auth.PrincipalFromContext(ctx)
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	scope := strings.TrimSpace(r.FormValue("scope"))
	if scope != auth.ScopeReadOnly && scope != auth.ScopeFull {
		http.Redirect(w, r, "/admin/account?err="+url.QueryEscape("无效的密钥权限范围"), http.StatusSeeOther)
		return
	}
	raw, prefix, hash, err := auth.GenerateAPIToken()
	if err != nil {
		http.Redirect(w, r, "/admin/account?err="+url.QueryEscape("生成密钥失败"), http.StatusSeeOther)
		return
	}
	if _, err := s.sysDB.CreateAPIToken(ctx, p.UserID, name, hash, prefix, scope); err != nil {
		http.Redirect(w, r, "/admin/account?err="+url.QueryEscape("创建密钥失败："+err.Error()), http.StatusSeeOther)
		return
	}
	s.logger.Info("admin created ops api token", "admin_id", p.UserID, "prefix", prefix, "scope", scope)
	u, err := s.sysDB.GetUserByID(ctx, p.UserID)
	if err != nil {
		s.logger.Error("load admin after token creation failed", "admin_id", p.UserID, "err", err)
		http.Redirect(w, r, "/admin/account?msg="+url.QueryEscape("密钥已创建"), http.StatusSeeOther)
		return
	}
	tokens, err := s.sysDB.ListUserAPITokens(ctx, p.UserID)
	if err != nil {
		s.logger.Warn("list admin tokens after creation failed", "admin_id", p.UserID, "err", err)
	}
	s.assets.RenderAdmin(w, "admin_account.html", map[string]any{
		"Title":       "管理员账号 · 芸阁管理后台",
		"ActiveNav":   "account",
		"AdminName":   p.EffectiveDisplayName(),
		"User":        u,
		"Tokens":      tokens,
		"Flash":       "已生成管理员运维密钥，请立即复制保存（刷新后不再显示）。",
		"FlashError":  "",
		"NewTokenRaw": raw,
	}, s.logger)
}

func (s *Server) handleAdminRevokeTokenSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := auth.PrincipalFromContext(ctx)
	tokenID := r.PathValue("id")
	if err := s.sysDB.RevokeAPIToken(ctx, p.UserID, tokenID); err != nil {
		http.Redirect(w, r, "/admin/account?err="+url.QueryEscape("吊销密钥失败"), http.StatusSeeOther)
		return
	}
	s.logger.Info("admin revoked ops api token", "admin_id", p.UserID, "token_id", tokenID)
	http.Redirect(w, r, "/admin/account?msg="+url.QueryEscape("运维密钥已吊销"), http.StatusSeeOther)
}
