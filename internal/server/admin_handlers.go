package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/buildinfo"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/opml"
	"github.com/yunge-org/yunge/internal/queue"
	"github.com/yunge-org/yunge/internal/tenant"
)

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := auth.PrincipalFromContext(ctx)
	stats, err := s.tenants.CollectUserStats(ctx)
	if err != nil {
		s.logger.Warn("collect user stats failed", "err", err)
	}
	enabledCount, disabledCount := 0, 0
	var emptyUsers []system.User
	for _, st := range stats {
		if st.User.Disabled {
			disabledCount++
		} else {
			enabledCount++
			if st.Articles == 0 && st.TotalSites == 0 {
				emptyUsers = append(emptyUsers, st.User)
			}
		}
	}
	jobCounts, jErr := s.scheduler.GetJobStatusCounts(ctx)
	if jErr != nil {
		s.logger.Warn("admin overview get job counts failed", "err", jErr)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	s.assets.RenderAdmin(w, "admin_overview.html", map[string]any{
		"Title":             "运维总览 · 芸阁管理后台",
		"ActiveNav":         "overview",
		"AdminName":         p.EffectiveDisplayName(),
		"Version":           buildinfo.Version,
		"Commit":            buildinfo.Commit,
		"UserCount":         len(stats),
		"EnabledUserCount":  enabledCount,
		"DisabledUserCount": disabledCount,
		"UserStats":         stats,
		"EmptyUsers":        emptyUsers,
		"Legacy":            s.tenants.LegacyStatus(ctx),
		"QueuePaused":       s.scheduler.IsPaused(),
		"JobCounts":         jobCounts,
		"HeapAlloc":         int64(ms.HeapAlloc),
		"Goroutines":        runtime.NumGoroutine(),
		"RendererEnabled":   s.tenants.RendererEnabled(),
		"Flash":             strings.TrimSpace(r.URL.Query().Get("msg")),
		"FlashError":        strings.TrimSpace(r.URL.Query().Get("err")),
	}, s.logger)
}

func (s *Server) handleAdminUsersPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := auth.PrincipalFromContext(ctx)
	stats, err := s.tenants.CollectUserStats(ctx)
	if err != nil {
		s.logger.Warn("admin users page collect stats failed", "err", err)
	}
	s.assets.RenderAdmin(w, "admin_users.html", map[string]any{
		"Title":      "用户管理 · 芸阁管理后台",
		"ActiveNav":  "users",
		"AdminName":  p.EffectiveDisplayName(),
		"UserStats":  stats,
		"Legacy":     s.tenants.LegacyStatus(ctx),
		"Flash":      strings.TrimSpace(r.URL.Query().Get("msg")),
		"FlashError": strings.TrimSpace(r.URL.Query().Get("err")),
	}, s.logger)
}

func (s *Server) handleAdminCreateUserSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_ = r.ParseForm()
	username := strings.TrimSpace(r.FormValue("username"))
	displayName := strings.TrimSpace(r.FormValue("display_name"))
	password := r.FormValue("password")
	migrateLegacy := r.FormValue("migrate_legacy") == "1"

	pwHash, err := auth.HashPassword(password)
	if err != nil {
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	u, err := s.sysDB.CreateUser(ctx, username, displayName, pwHash)
	if errors.Is(err, system.ErrUsernameTaken) {
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("用户名已存在"), http.StatusSeeOther)
		return
	}
	if err != nil {
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("创建用户失败："+err.Error()), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("已创建普通用户 %s", u.Username)
	if migrateLegacy {
		imported, mErr := s.tenants.MigrateLegacyData(ctx, u.ID)
		if mErr != nil {
			http.Redirect(w, r, "/admin/users?err="+url.QueryEscape(msg+"，但历史数据迁入失败："+mErr.Error()), http.StatusSeeOther)
			return
		}
		if imported > 0 && s.runner != nil {
			s.runner.NotifyAllJobs()
		}
		msg = fmt.Sprintf("%s，并已迁入历史归档数据（导入待抓取任务 %d 条）", msg, imported)
	}
	s.logger.Info("admin created normal user", "user_id", u.ID, "username", u.Username, "migrated_legacy", migrateLegacy)
	http.Redirect(w, r, "/admin/users?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleAdminToggleUserSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	_ = r.ParseForm()
	disabled := r.FormValue("disabled") == "1"
	u, err := s.sysDB.GetUserByID(ctx, id)
	if err != nil || u.Role != auth.RoleUser {
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("普通用户不存在"), http.StatusSeeOther)
		return
	}
	if err := s.sysDB.SetUserDisabled(ctx, id, disabled); err != nil {
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("更新状态失败"), http.StatusSeeOther)
		return
	}
	if disabled {
		s.tenants.Evict(id)
		http.Redirect(w, r, "/admin/users?msg="+url.QueryEscape("已禁用用户 "+u.Username+" 并吊销其全部登录会话"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/users?msg="+url.QueryEscape("已启用用户 "+u.Username), http.StatusSeeOther)
}

func (s *Server) handleAdminResetPasswordSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	_ = r.ParseForm()
	newPw := r.FormValue("new_password")
	u, err := s.sysDB.GetUserByID(ctx, id)
	if err != nil || u.Role != auth.RoleUser {
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("普通用户不存在"), http.StatusSeeOther)
		return
	}
	pwHash, err := auth.HashPassword(newPw)
	if err != nil {
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if err := s.sysDB.ResetUserPasswordRevokeAll(ctx, id, pwHash); err != nil {
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("重置密码失败"), http.StatusSeeOther)
		return
	}
	s.logger.Info("admin reset user password and revoked sessions/tokens", "target_user_id", id)
	http.Redirect(w, r, "/admin/users?msg="+url.QueryEscape("已重置 "+u.Username+" 的密码并吊销其旧会话与 API 密钥"), http.StatusSeeOther)
}

func (s *Server) handleAdminDeleteUserSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	_ = r.ParseForm()
	deleteData := r.FormValue("delete_data") == "1"
	u, err := s.sysDB.GetUserByID(ctx, id)
	if err != nil || u.Role != auth.RoleUser {
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("普通用户不存在"), http.StatusSeeOther)
		return
	}
	// Acquire the exclusive tenant barrier before deleting the account to prevent
	// orphan disk directories or maintenance tasks resurrecting a deleted user.
	exclCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	endExcl, exErr := s.tenants.BeginExclusive(exclCtx, id)
	cancel()
	if exErr != nil {
		if errors.Is(exErr, tenant.ErrTenantMaintenance) || errors.Is(exErr, context.DeadlineExceeded) {
			http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("该用户存在正在执行的存储维护任务或活跃请求，请先取消维护后再删除"), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("无法锁定用户空间，请稍后重试"), http.StatusSeeOther)
		return
	}
	defer endExcl()

	if err := s.sysDB.DeleteUser(ctx, id); err != nil {
		http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("删除用户失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if deleteData {
		dbDir, vaultDir, pErr := s.tenants.UserPaths(id)
		if pErr != nil {
			http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("账号已删除，但解析磁盘路径失败"), http.StatusSeeOther)
			return
		}
		if err := os.RemoveAll(dbDir); err != nil {
			s.logger.Warn("remove deleted user db dir failed", "user_id", id, "err", err)
			http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("账号已删除，但清理数据库目录失败"), http.StatusSeeOther)
			return
		}
		if err := os.RemoveAll(vaultDir); err != nil {
			s.logger.Warn("remove deleted user vault dir failed", "user_id", id, "err", err)
			http.Redirect(w, r, "/admin/users?err="+url.QueryEscape("账号已删除，但清理归档目录失败"), http.StatusSeeOther)
			return
		}
	}
	s.logger.Info("admin deleted user", "target_user_id", id, "deleted_data", deleteData)
	http.Redirect(w, r, "/admin/users?msg="+url.QueryEscape("已删除用户 "+u.Username), http.StatusSeeOther)
}

func (s *Server) handleAdminMigrateLegacySubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_ = r.ParseForm()
	targetID := strings.TrimSpace(r.FormValue("target_user_id"))
	imported, err := s.tenants.MigrateLegacyData(ctx, targetID)
	if err != nil {
		http.Redirect(w, r, "/admin?err="+url.QueryEscape("迁入失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if imported > 0 && s.runner != nil {
		s.runner.NotifyAllJobs()
	}
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape(fmt.Sprintf("已原子迁入历史归档数据，导入待抓取任务 %d 条", imported)), http.StatusSeeOther)
}

func (s *Server) handleAdminSubscriptionsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := auth.PrincipalFromContext(ctx)
	subs, err := s.tenants.CollectAllSubscriptions(ctx, "")
	if err != nil {
		s.logger.Warn("collect all subscriptions failed", "err", err)
	}
	s.assets.RenderAdmin(w, "admin_subscriptions.html", map[string]any{
		"Title":         "追踪站点与 OPML · 芸阁管理后台",
		"ActiveNav":     "subscriptions",
		"AdminName":     p.EffectiveDisplayName(),
		"Subscriptions": subs,
	}, s.logger)
}

func (s *Server) handleAdminExportOPML(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	onlyUID := strings.TrimSpace(r.URL.Query().Get("user_id"))
	rawMonitored := strings.TrimSpace(r.URL.Query().Get("monitored"))
	onlyMonitored := rawMonitored == "1" || strings.EqualFold(rawMonitored, "true")
	subs, err := s.tenants.CollectAllSubscriptions(ctx, onlyUID)
	if err != nil {
		http.Error(w, "导出 OPML 失败", http.StatusInternalServerError)
		return
	}
	if onlyMonitored {
		for i := range subs {
			subs[i].Sites = meta.FilterMonitoredSites(subs[i].Sites)
			subs[i].OnlyMonitored = true
		}
	}
	var raw []byte
	filename := "yunge-all-subscriptions.opml"
	if onlyMonitored {
		filename = "yunge-all-monitored-subscriptions.opml"
	}
	if onlyUID != "" {
		if len(subs) == 0 {
			http.NotFound(w, r)
			return
		}
		raw, err = opml.MarshalUser(subs[0])
		if onlyMonitored {
			filename = "yunge-" + subs[0].Username + "-monitored-subscriptions.opml"
		} else {
			filename = "yunge-" + subs[0].Username + "-subscriptions.opml"
		}
	} else {
		raw, err = opml.MarshalAllUsers(subs)
	}
	if err != nil {
		http.Error(w, "编码 OPML 失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleAdminJobsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := auth.PrincipalFromContext(ctx)
	q := r.URL.Query()
	userID := strings.TrimSpace(q.Get("user_id"))
	status := strings.TrimSpace(q.Get("status"))
	host := strings.TrimSpace(q.Get("host"))
	searchQ := strings.TrimSpace(q.Get("q"))
	pageNum := 1
	if pg, err := strconv.Atoi(q.Get("page")); err == nil && pg > 0 {
		pageNum = pg
	}
	users, _ := s.sysDB.ListUsers(ctx)
	normalUsers := make([]system.User, 0, len(users))
	userNames := make(map[string]string, len(users))
	for _, u := range users {
		userNames[u.ID] = u.EffectiveDisplayName()
		if u.Role == auth.RoleUser {
			normalUsers = append(normalUsers, u)
		}
	}
	page, err := s.scheduler.ListJobsPage(ctx, queue.JobFilter{
		UserID: userID,
		Status: status,
		Host:   host,
		Query:  searchQ,
		Page:   pageNum,
		Limit:  50,
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	buildAdminJobsURL := func(pg int) string {
		params := url.Values{}
		if userID != "" {
			params.Set("user_id", userID)
		}
		if status != "" {
			params.Set("status", status)
		}
		if host != "" {
			params.Set("host", host)
		}
		if searchQ != "" {
			params.Set("q", searchQ)
		}
		if pg > 1 {
			params.Set("page", strconv.Itoa(pg))
		}
		if enc := params.Encode(); enc != "" {
			return "/admin/jobs?" + enc
		}
		return "/admin/jobs"
	}
	curURL := buildAdminJobsURL(page.Page)
	s.assets.RenderAdmin(w, "admin_jobs.html", map[string]any{
		"Title":        "全局抓取队列 · 芸阁管理后台",
		"ActiveNav":    "jobs",
		"AdminName":    p.EffectiveDisplayName(),
		"Users":        normalUsers,
		"UserNames":    userNames,
		"Jobs":         page.Items,
		"Counts":       page.Counts,
		"Paused":       page.Paused,
		"ActiveUserID": userID,
		"ActiveStatus": status,
		"ActiveHost":   host,
		"SearchQ":      searchQ,
		"CurrentURL":   curURL,
		"Page":         page.Page,
		"TotalPages":   page.TotalPages,
		"TotalFiltered": page.TotalFiltered,
		"HasPrev":      page.HasPrev,
		"HasMore":      page.HasMore,
		"PrevPageURL":  buildAdminJobsURL(page.Page - 1),
		"NextPageURL":  buildAdminJobsURL(page.Page + 1),
		"Flash":        strings.TrimSpace(q.Get("msg")),
		"FlashError":   strings.TrimSpace(q.Get("err")),
	}, s.logger)
}

func safeAdminJobsReturn(raw, msg string) string {
	return safeAdminJobsRedirect(raw, "msg", msg)
}

func safeAdminJobsErr(raw, msg string) string {
	return safeAdminJobsRedirect(raw, "err", msg)
}

func safeAdminJobsRedirect(raw, key, msg string) string {
	ret := strings.TrimSpace(raw)
	if ret == "" || !strings.HasPrefix(ret, "/admin/jobs") || strings.HasPrefix(ret, "//") {
		ret = "/admin/jobs"
	}
	if msg == "" {
		return ret
	}
	sep := "?"
	if strings.Contains(ret, "?") {
		sep = "&"
	}
	return ret + sep + key + "=" + url.QueryEscape(msg)
}

func (s *Server) handleAdminJobsPauseSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if err := s.scheduler.SetPaused(r.Context(), true); err != nil {
		s.logger.Error("admin pause global queue failed", "err", err)
		http.Redirect(w, r, safeAdminJobsErr(r.FormValue("return_to"), "暂停失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, safeAdminJobsReturn(r.FormValue("return_to"), "已暂停全局抓取队列"), http.StatusSeeOther)
}

func (s *Server) handleAdminJobsResumeSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if err := s.scheduler.SetPaused(r.Context(), false); err != nil {
		s.logger.Error("admin resume global queue failed", "err", err)
		http.Redirect(w, r, safeAdminJobsErr(r.FormValue("return_to"), "恢复失败："+err.Error()), http.StatusSeeOther)
		return
	}
	if s.runner != nil {
		s.runner.NotifyAllJobs()
	}
	http.Redirect(w, r, safeAdminJobsReturn(r.FormValue("return_to"), "已恢复全局抓取队列"), http.StatusSeeOther)
}

func (s *Server) handleAdminJobsRetryDeadSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	n, err := s.scheduler.RetryAllDeadJobsForUser(r.Context(), strings.TrimSpace(r.FormValue("user_id")), strings.TrimSpace(r.FormValue("host")))
	if err != nil {
		s.logger.Error("admin retry dead jobs failed", "err", err)
		http.Redirect(w, r, safeAdminJobsErr(r.FormValue("return_to"), "重试多次失败任务失败"), http.StatusSeeOther)
		return
	}
	if n > 0 && s.runner != nil {
		s.runner.NotifyAllJobs()
	}
	http.Redirect(w, r, safeAdminJobsReturn(r.FormValue("return_to"), fmt.Sprintf("已重新入队 %d 条多次失败任务", n)), http.StatusSeeOther)
}

func (s *Server) handleAdminJobsCancelQueuedSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	n, err := s.scheduler.CancelQueuedJobsForUser(r.Context(), strings.TrimSpace(r.FormValue("user_id")), strings.TrimSpace(r.FormValue("host")))
	if err != nil {
		s.logger.Error("admin cancel queued jobs failed", "err", err)
		http.Redirect(w, r, safeAdminJobsErr(r.FormValue("return_to"), "取消排队任务失败"), http.StatusSeeOther)
		return
	}
	if s.runner != nil && n > 0 {
		s.runner.NotifyAllJobs()
	}
	http.Redirect(w, r, safeAdminJobsReturn(r.FormValue("return_to"), fmt.Sprintf("已取消 %d 条排队任务", n)), http.StatusSeeOther)
}

func (s *Server) handleAdminJobsClearFinishedSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	n, err := s.scheduler.ClearFinishedJobsForUser(r.Context(), strings.TrimSpace(r.FormValue("user_id")), strings.TrimSpace(r.FormValue("host")))
	if err != nil {
		s.logger.Error("admin clear finished jobs failed", "err", err)
		http.Redirect(w, r, safeAdminJobsErr(r.FormValue("return_to"), "清理历史记录失败"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, safeAdminJobsReturn(r.FormValue("return_to"), fmt.Sprintf("已清理 %d 条历史记录", n)), http.StatusSeeOther)
}

func (s *Server) handleAdminJobRetrySubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Redirect(w, r, safeAdminJobsErr(r.FormValue("return_to"), "无效的任务 ID"), http.StatusSeeOther)
		return
	}
	if _, rErr := s.scheduler.RetryJob(r.Context(), id); rErr != nil {
		s.logger.Warn("admin retry job failed", "job_id", id, "err", rErr)
		http.Redirect(w, r, safeAdminJobsErr(r.FormValue("return_to"), "任务不存在或当前状态不可重试"), http.StatusSeeOther)
		return
	}
	if s.runner != nil {
		s.runner.NotifyJob()
	}
	http.Redirect(w, r, safeAdminJobsReturn(r.FormValue("return_to"), "任务已重新排队"), http.StatusSeeOther)
}

func (s *Server) handleAdminJobCancelSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Redirect(w, r, safeAdminJobsErr(r.FormValue("return_to"), "无效的任务 ID"), http.StatusSeeOther)
		return
	}
	if _, cErr := s.scheduler.CancelJob(r.Context(), id); cErr != nil {
		s.logger.Warn("admin cancel job failed", "job_id", id, "err", cErr)
		http.Redirect(w, r, safeAdminJobsErr(r.FormValue("return_to"), "任务不存在或当前状态不可取消"), http.StatusSeeOther)
		return
	}
	if s.runner != nil {
		s.runner.NotifyAllJobs()
	}
	http.Redirect(w, r, safeAdminJobsReturn(r.FormValue("return_to"), "任务已取消"), http.StatusSeeOther)
}

// --- Admin REST APIs ---

func (s *Server) handleAdminAPIOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	stats, err := s.tenants.CollectUserStats(ctx)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed collecting user stats")
		return
	}
	jobCounts, _ := s.scheduler.GetJobStatusCounts(ctx)
	writeJSONData(w, http.StatusOK, map[string]any{
		"version":      buildinfo.Version,
		"commit":       buildinfo.Commit,
		"queue_paused": s.scheduler.IsPaused(),
		"job_counts":   jobCounts,
		"legacy":       s.tenants.LegacyStatus(ctx),
		"users":        stats,
	})
}

func (s *Server) handleAdminAPIListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.sysDB.ListUsers(r.Context())
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed listing users")
		return
	}
	writeJSONData(w, http.StatusOK, map[string]any{"items": users})
}

func (s *Server) handleAdminAPICreateUser(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var body struct {
		Username      string `json:"username"`
		DisplayName   string `json:"display_name"`
		Password      string `json:"password"`
		MigrateLegacy bool   `json:"migrate_legacy"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	pwHash, err := auth.HashPassword(body.Password)
	if err != nil {
		writeJSONErr(w, http.StatusBadRequest, err.Error())
		return
	}
	u, err := s.sysDB.CreateUser(r.Context(), body.Username, body.DisplayName, pwHash)
	if errors.Is(err, system.ErrUsernameTaken) {
		writeJSONErr(w, http.StatusConflict, "username already exists")
		return
	}
	if err != nil {
		writeJSONErr(w, http.StatusBadRequest, err.Error())
		return
	}
	imported := 0
	if body.MigrateLegacy {
		n, mErr := s.tenants.MigrateLegacyData(r.Context(), u.ID)
		if mErr != nil {
			writeJSONData(w, http.StatusCreated, map[string]any{"user": u, "migration_error": mErr.Error()})
			return
		}
		imported = n
		if n > 0 && s.runner != nil {
			s.runner.NotifyAllJobs()
		}
	}
	writeJSONData(w, http.StatusCreated, map[string]any{"user": u, "imported_jobs": imported})
}

func (s *Server) handleAdminAPIUpdateUser(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	id := r.PathValue("id")
	u, err := s.sysDB.GetUserByID(r.Context(), id)
	if err != nil || u.Role != auth.RoleUser {
		writeJSONErr(w, http.StatusNotFound, "user not found")
		return
	}
	var body struct {
		DisplayName *string `json:"display_name"`
		Disabled    *bool   `json:"disabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if body.DisplayName != nil {
		if err := s.sysDB.UpdateUserDisplayName(r.Context(), id, *body.DisplayName); err != nil {
			writeJSONErr(w, http.StatusInternalServerError, "failed updating display_name")
			return
		}
	}
	if body.Disabled != nil {
		if err := s.sysDB.SetUserDisabled(r.Context(), id, *body.Disabled); err != nil {
			writeJSONErr(w, http.StatusInternalServerError, "failed updating disabled state")
			return
		}
		if *body.Disabled {
			s.tenants.Evict(id)
		}
	}
	updated, _ := s.sysDB.GetUserByID(r.Context(), id)
	writeJSONData(w, http.StatusOK, updated)
}

func (s *Server) handleAdminAPIResetPassword(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	id := r.PathValue("id")
	u, err := s.sysDB.GetUserByID(r.Context(), id)
	if err != nil || u.Role != auth.RoleUser {
		writeJSONErr(w, http.StatusNotFound, "user not found")
		return
	}
	var body struct {
		NewPassword string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	pwHash, err := auth.HashPassword(body.NewPassword)
	if err != nil {
		writeJSONErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.sysDB.ResetUserPasswordRevokeAll(r.Context(), id, pwHash); err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed resetting password")
		return
	}
	writeJSONData(w, http.StatusOK, map[string]any{"reset": true})
}

func (s *Server) handleAdminAPIDeleteUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	deleteData := r.URL.Query().Get("delete_data") == "1"
	u, err := s.sysDB.GetUserByID(r.Context(), id)
	if errors.Is(err, system.ErrNotFound) || (err == nil && u.Role != auth.RoleUser) {
		writeJSONErr(w, http.StatusNotFound, "user not found")
		return
	}
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed looking up user")
		return
	}
	exclCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	endExcl, exErr := s.tenants.BeginExclusive(exclCtx, id)
	cancel()
	if exErr != nil {
		if errors.Is(exErr, tenant.ErrTenantMaintenance) || errors.Is(exErr, context.DeadlineExceeded) {
			writeJSONErr(w, http.StatusConflict, "user has an active storage maintenance task; cancel it before deleting")
			return
		}
		writeJSONErr(w, http.StatusServiceUnavailable, "failed locking user workspace")
		return
	}
	defer endExcl()

	if err := s.sysDB.DeleteUser(r.Context(), id); errors.Is(err, system.ErrNotFound) {
		writeJSONErr(w, http.StatusNotFound, "user not found")
		return
	} else if err != nil {
		writeJSONErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if deleteData {
		dbDir, vaultDir, pErr := s.tenants.UserPaths(id)
		if pErr != nil {
			writeJSONErr(w, http.StatusInternalServerError, "user deleted but failed resolving storage paths")
			return
		}
		if err := os.RemoveAll(dbDir); err != nil {
			s.logger.Warn("api delete user db dir failed", "user_id", id, "err", err)
			writeJSONErr(w, http.StatusInternalServerError, "user deleted but failed removing db files")
			return
		}
		if err := os.RemoveAll(vaultDir); err != nil {
			s.logger.Warn("api delete user vault dir failed", "user_id", id, "err", err)
			writeJSONErr(w, http.StatusInternalServerError, "user deleted but failed removing vault files")
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAdminAPIMigrateLegacy(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var body struct {
		TargetUserID string `json:"target_user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	imported, err := s.tenants.MigrateLegacyData(r.Context(), strings.TrimSpace(body.TargetUserID))
	if err != nil {
		writeJSONErr(w, http.StatusConflict, err.Error())
		return
	}
	if imported > 0 && s.runner != nil {
		s.runner.NotifyAllJobs()
	}
	writeJSONData(w, http.StatusOK, map[string]any{"migrated": true, "imported_jobs": imported})
}

func (s *Server) handleAdminAPISubscriptions(w http.ResponseWriter, r *http.Request) {
	onlyUID := strings.TrimSpace(r.URL.Query().Get("user_id"))
	rawMonitored := strings.TrimSpace(r.URL.Query().Get("monitored"))
	onlyMonitored := rawMonitored == "1" || strings.EqualFold(rawMonitored, "true")
	subs, err := s.tenants.CollectAllSubscriptions(r.Context(), onlyUID)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed collecting subscriptions")
		return
	}
	if onlyMonitored {
		for i := range subs {
			subs[i].Sites = meta.FilterMonitoredSites(subs[i].Sites)
			subs[i].OnlyMonitored = true
		}
	}
	writeJSONData(w, http.StatusOK, map[string]any{"items": subs})
}

func (s *Server) handleAdminAPIListJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pageNum, _ := strconv.Atoi(q.Get("page"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	page, err := s.scheduler.ListJobsPage(r.Context(), queue.JobFilter{
		UserID: strings.TrimSpace(q.Get("user_id")),
		Status: strings.TrimSpace(q.Get("status")),
		Host:   strings.TrimSpace(q.Get("host")),
		Query:  strings.TrimSpace(q.Get("q")),
		Page:   pageNum,
		Limit:  limit,
	})
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed listing jobs")
		return
	}
	writeJSONData(w, http.StatusOK, page)
}

func (s *Server) handleAdminAPIPauseJobs(w http.ResponseWriter, r *http.Request) {
	if err := s.scheduler.SetPaused(r.Context(), true); err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed pausing global queue")
		return
	}
	writeJSONData(w, http.StatusOK, map[string]any{"paused": true})
}

func (s *Server) handleAdminAPIResumeJobs(w http.ResponseWriter, r *http.Request) {
	if err := s.scheduler.SetPaused(r.Context(), false); err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed resuming global queue")
		return
	}
	if s.runner != nil {
		s.runner.NotifyAllJobs()
	}
	writeJSONData(w, http.StatusOK, map[string]any{"paused": false})
}

func (s *Server) handleAdminAPIRetryDead(w http.ResponseWriter, r *http.Request) {
	n, err := s.scheduler.RetryAllDeadJobsForUser(r.Context(), strings.TrimSpace(r.URL.Query().Get("user_id")), strings.TrimSpace(r.URL.Query().Get("host")))
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed retrying dead jobs")
		return
	}
	if n > 0 && s.runner != nil {
		s.runner.NotifyAllJobs()
	}
	writeJSONData(w, http.StatusOK, map[string]any{"retried": n})
}

func (s *Server) handleAdminAPICancelQueued(w http.ResponseWriter, r *http.Request) {
	n, err := s.scheduler.CancelQueuedJobsForUser(r.Context(), strings.TrimSpace(r.URL.Query().Get("user_id")), strings.TrimSpace(r.URL.Query().Get("host")))
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed canceling queued jobs")
		return
	}
	if s.runner != nil && n > 0 {
		s.runner.NotifyAllJobs()
	}
	writeJSONData(w, http.StatusOK, map[string]any{"canceled": n})
}

func (s *Server) handleAdminAPIClearFinished(w http.ResponseWriter, r *http.Request) {
	n, err := s.scheduler.ClearFinishedJobsForUser(r.Context(), strings.TrimSpace(r.URL.Query().Get("user_id")), strings.TrimSpace(r.URL.Query().Get("host")))
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed clearing finished jobs")
		return
	}
	writeJSONData(w, http.StatusOK, map[string]any{"cleared": n})
}

func (s *Server) handleAdminAPIJobRetry(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSONErr(w, http.StatusBadRequest, "invalid job id")
		return
	}
	job, err := s.scheduler.RetryJob(r.Context(), id)
	if err != nil {
		writeJSONErr(w, http.StatusNotFound, "job not found or not retryable")
		return
	}
	if s.runner != nil {
		s.runner.NotifyJob()
	}
	writeJSONData(w, http.StatusOK, job)
}

func (s *Server) handleAdminAPIJobCancel(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSONErr(w, http.StatusBadRequest, "invalid job id")
		return
	}
	job, err := s.scheduler.CancelJob(r.Context(), id)
	if err != nil {
		writeJSONErr(w, http.StatusNotFound, "job not found or not cancelable")
		return
	}
	if s.runner != nil {
		s.runner.NotifyAllJobs()
	}
	writeJSONData(w, http.StatusOK, job)
}
