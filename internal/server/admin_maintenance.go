package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/db/system"
	"github.com/yunge-org/yunge/internal/maintenance"
	"github.com/yunge-org/yunge/internal/server/ui"
	"github.com/yunge-org/yunge/internal/vault"
)

type maintTaskView struct {
	system.MaintenanceTask
	TaskTypeLabel string `json:"task_type_label"`
	StatusLabel   string `json:"status_label"`
	StatusBadge   string `json:"status_badge"`
	ModeLabel     string `json:"mode_label"`
	DurationText  string `json:"duration_text"`
	SummaryText   string `json:"summary_text"`
	CanCancel     bool   `json:"can_cancel"`
	CanApply      bool   `json:"can_apply"`
	ApplyLabel    string `json:"apply_label,omitempty"`
	ApplyNote     string `json:"apply_note,omitempty"`
	ApplyGrace    int    `json:"apply_grace_hours,omitempty"`
	ApplyDays     int    `json:"apply_older_days,omitempty"`
}

type maintUserView struct {
	maintenance.UserOverviewItem
	HealthLabel      string `json:"health_label"`
	HealthBadge      string `json:"health_badge"`
	HealthTooltip    string `json:"health_tooltip"`
	TotalBytes       int64  `json:"total_bytes"`
	ActiveTypeLabel  string `json:"active_type_label,omitempty"`
	ActiveTaskID     string `json:"active_task_id,omitempty"`
	ActiveTaskStatus string `json:"active_task_status,omitempty"`
}

func formatMaintDuration(startedAt, finishedAt string) string {
	if startedAt == "" {
		return "—"
	}
	st, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		return "—"
	}
	end := time.Now().UTC()
	if finishedAt != "" {
		if ft, fErr := time.Parse(time.RFC3339Nano, finishedAt); fErr == nil {
			end = ft
		}
	}
	d := end.Sub(st)
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return "<1 秒"
	}
	if d < time.Minute {
		return strconv.FormatFloat(d.Seconds(), 'f', 1, 64) + " 秒"
	}
	return strconv.Itoa(int(d.Minutes())) + " 分 " + strconv.Itoa(int(d.Seconds())%60) + " 秒"
}

func buildVerifyTooltip(rep *vault.VerifyReport) string {
	if rep == nil {
		return "尚未执行空间体检"
	}
	parts := make([]string, 0, len(rep.Issues)+2)
	if rep.DeepBlobHash {
		parts = append(parts, "含深度媒体哈希校验")
	} else {
		parts = append(parts, "快速结构体检")
	}
	for _, iss := range rep.Issues {
		parts = append(parts, ui.MaintIssueLabel(iss.Code)+" "+strconv.Itoa(iss.Count)+" 项")
	}
	if len(rep.Issues) == 0 {
		parts = append(parts, "未发现异常或待清理项")
	}
	return strings.Join(parts, "；")
}

func buildMaintTaskView(t system.MaintenanceTask) maintTaskView {
	modeLabel := "正式执行"
	if t.DryRun {
		modeLabel = "试运行预览"
	} else if t.TaskType == maintenance.TaskVerify {
		modeLabel = "只读检查"
	}
	v := maintTaskView{
		MaintenanceTask: t,
		TaskTypeLabel:   ui.MaintTaskTypeLabel(t.TaskType),
		StatusLabel:     ui.MaintTaskStatusLabel(t.Status),
		StatusBadge:     ui.MaintTaskStatusBadge(t.Status),
		ModeLabel:       modeLabel,
		DurationText:    formatMaintDuration(t.StartedAt, t.FinishedAt),
		CanCancel:       t.Status == maintenance.StatusQueued || t.Status == maintenance.StatusRunning,
	}

	if t.Status == maintenance.StatusFailed || t.Status == maintenance.StatusInterrupted || t.Status == maintenance.StatusCanceled {
		v.SummaryText = t.ErrorMsg
		return v
	}
	if t.Status != maintenance.StatusDone {
		return v
	}

	var params struct {
		GraceHours int `json:"grace_hours"`
		OlderDays  int `json:"older_days"`
	}
	_ = json.Unmarshal([]byte(t.ParamsJSON), &params)

	switch t.TaskType {
	case maintenance.TaskVerify:
		var rep vault.VerifyReport
		if err := json.Unmarshal([]byte(t.SummaryJSON), &rep); err == nil {
			v.SummaryText = ui.MaintHealthLabel(rep.Status) + " · 热 " + strconv.Itoa(rep.HotArticles) + " / 冷 " + strconv.Itoa(rep.ColdArticles) + " · 媒体 " + ui.FormatBytes(rep.BlobsBytes)
			if len(rep.Issues) > 0 {
				v.SummaryText += " · " + buildVerifyTooltip(&rep)
			}
		}
	case maintenance.TaskCleanup:
		var sum maintenance.CleanupSummary
		if err := json.Unmarshal([]byte(t.SummaryJSON), &sum); err == nil {
			if t.DryRun {
				v.SummaryText = "预计可清理未引用媒体 " + strconv.Itoa(sum.DeletedBlobs) + " 个、过期临时缓存 " + strconv.Itoa(sum.DeletedStaging) + " 项，释放 " + ui.FormatBytes(sum.TotalReclaimedBytes) + "（无锁估算快照）"
				if sum.TotalReclaimable > 0 {
					v.CanApply = true
					v.ApplyLabel = "按此结果执行"
					v.ApplyGrace = params.GraceHours
					if v.ApplyGrace < maintenance.MinGraceHours {
						v.ApplyGrace = maintenance.DefaultGraceHours
					}
				} else {
					v.ApplyNote = "当前无需清理"
				}
			} else {
				v.SummaryText = "已清理未引用媒体 " + strconv.Itoa(sum.DeletedBlobs) + " 个、过期临时缓存 " + strconv.Itoa(sum.DeletedStaging) + " 项，释放 " + ui.FormatBytes(sum.TotalReclaimedBytes)
			}
		}
	case maintenance.TaskPackCold:
		var st vault.PackStats
		if err := json.Unmarshal([]byte(t.SummaryJSON), &st); err == nil {
			if t.DryRun {
				v.SummaryText = "预计可冷归档 " + strconv.Itoa(st.PackedCount) + " 篇（约 " + ui.FormatBytes(st.BytesBefore) + "，跳过 " + strconv.Itoa(st.Skipped) + " 篇；无锁估算快照）"
				if st.PackedCount > 0 {
					v.CanApply = true
					v.ApplyLabel = "按此结果执行"
					v.ApplyDays = params.OlderDays
					if v.ApplyDays < maintenance.MinOlderDays {
						v.ApplyDays = maintenance.DefaultOlderDays
					}
				} else {
					v.ApplyNote = "暂无符合条件的文章"
				}
			} else {
				v.SummaryText = "已冷归档 " + strconv.Itoa(st.PackedCount) + " 篇（" + ui.FormatBytes(st.BytesBefore) + " → " + ui.FormatBytes(st.BytesAfter) + "，跳过 " + strconv.Itoa(st.Skipped) + " 篇）"
			}
		}
	case maintenance.TaskRebuildIndex:
		var st vault.RebuildStats
		if err := json.Unmarshal([]byte(t.SummaryJSON), &st); err == nil {
			v.SummaryText = "重建完成：站点 " + strconv.Itoa(st.Sites) + " 个、文章 " + strconv.Itoa(st.Articles) + " 篇、媒体 " + strconv.Itoa(st.Blobs) + " 个、跳过 " + strconv.Itoa(st.Skipped) + " 项"
		}
	}
	return v
}

func buildMaintUserViews(items []maintenance.UserOverviewItem) []maintUserView {
	out := make([]maintUserView, 0, len(items))
	for _, it := range items {
		mv := maintUserView{
			UserOverviewItem: it,
			HealthLabel:      ui.MaintHealthLabel(it.HealthStatus),
			HealthBadge:      ui.MaintHealthBadge(it.HealthStatus),
			HealthTooltip:    buildVerifyTooltip(it.LastVerifyReport),
			TotalBytes:       it.ArticleBytes + it.DBBytes,
		}
		if it.ActiveTask != nil {
			mv.ActiveTypeLabel = ui.MaintTaskTypeLabel(it.ActiveTask.TaskType)
			mv.ActiveTaskID = it.ActiveTask.ID
			mv.ActiveTaskStatus = it.ActiveTask.Status
		}
		out = append(out, mv)
	}
	return out
}

func (s *Server) handleAdminMaintenancePage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := auth.PrincipalFromContext(ctx)
	ov, err := s.maint.Overview(ctx)
	if err != nil {
		s.logger.Warn("admin maintenance overview failed", "err", err)
	}
	tasks, err := s.maint.ListTasks(ctx, "", 50)
	if err != nil {
		s.logger.Warn("admin maintenance list tasks failed", "err", err)
	}
	taskViews := make([]maintTaskView, 0, len(tasks))
	for _, t := range tasks {
		taskViews = append(taskViews, buildMaintTaskView(t))
	}
	s.assets.RenderAdmin(w, "admin_maintenance.html", map[string]any{
		"Title":      "存储维护 · 芸阁管理后台",
		"ActiveNav":  "maintenance",
		"AdminName":  p.EffectiveDisplayName(),
		"Users":      buildMaintUserViews(ov.Users),
		"Tasks":      taskViews,
		"HasActive":  ov.HasActive,
		"QueuePaused": ov.QueuePaused,
		"MaxGlobal":  ov.MaxGlobal,
	}, s.logger)
}

func (s *Server) handleAdminAPIMaintenanceOverview(w http.ResponseWriter, r *http.Request) {
	ov, err := s.maint.Overview(r.Context())
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed loading maintenance overview")
		return
	}
	writeJSONData(w, http.StatusOK, map[string]any{
		"users":         buildMaintUserViews(ov.Users),
		"has_active":    ov.HasActive,
		"queue_paused":  ov.QueuePaused,
		"max_global":    ov.MaxGlobal,
		"running_count": ov.RunningCount,
	})
}

func (s *Server) handleAdminAPIMaintenanceListTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	tasks, err := s.maint.ListTasks(r.Context(), strings.TrimSpace(q.Get("user_id")), limit)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "failed listing maintenance tasks")
		return
	}
	items := make([]maintTaskView, 0, len(tasks))
	hasActive := false
	for _, t := range tasks {
		tv := buildMaintTaskView(t)
		if tv.CanCancel {
			hasActive = true
		}
		items = append(items, tv)
	}
	writeJSONData(w, http.StatusOK, map[string]any{
		"items":      items,
		"has_active": hasActive,
	})
}

func (s *Server) handleAdminAPIMaintenanceStartTask(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var body struct {
		UserID       string `json:"user_id"`
		TaskType     string `json:"task_type"`
		DryRun       bool   `json:"dry_run"`
		DeepBlobHash bool   `json:"deep_blob_hash"`
		GraceHours   *int   `json:"grace_hours"`
		OlderDays    *int   `json:"older_days"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONErr(w, http.StatusBadRequest, "请求体格式不正确")
		return
	}
	p, _ := auth.PrincipalFromContext(r.Context())
	task, err := s.maint.StartTask(r.Context(), maintenance.StartRequest{
		UserID:       strings.TrimSpace(body.UserID),
		TaskType:     strings.TrimSpace(body.TaskType),
		DryRun:       body.DryRun,
		DeepBlobHash: body.DeepBlobHash,
		GraceHours:   body.GraceHours,
		OlderDays:    body.OlderDays,
		CreatedBy:    p.Username,
	})
	if err != nil {
		switch {
		case errors.Is(err, maintenance.ErrInvalidParams):
			writeJSONErr(w, http.StatusBadRequest, "维护参数超出允许范围")
		case errors.Is(err, maintenance.ErrInvalidTarget):
			writeJSONErr(w, http.StatusBadRequest, "维护目标必须是普通用户账号")
		case errors.Is(err, system.ErrNotFound):
			writeJSONErr(w, http.StatusNotFound, "目标用户不存在")
		case errors.Is(err, maintenance.ErrUserTaskRunning):
			writeJSONErr(w, http.StatusConflict, "该用户已有维护任务正在排队或执行中")
		case errors.Is(err, maintenance.ErrGlobalLimitReached):
			writeJSONErr(w, http.StatusConflict, "当前已有 2 个维护任务在执行，请等待其中一个完成")
		case errors.Is(err, maintenance.ErrManagerClosed):
			writeJSONErr(w, http.StatusServiceUnavailable, "服务正在停止或重启，暂时无法启动维护任务")
		default:
			_, safeMsg := maintenance.SanitizeError(err)
			writeJSONErr(w, http.StatusInternalServerError, safeMsg)
		}
		return
	}
	writeJSONData(w, http.StatusAccepted, buildMaintTaskView(task))
}

func (s *Server) handleAdminAPIMaintenanceVerifyAll(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	res, err := s.maint.StartVerifyAll(r.Context(), p.Username, false)
	if err != nil {
		if errors.Is(err, maintenance.ErrManagerClosed) {
			writeJSONErr(w, http.StatusServiceUnavailable, "服务正在停止或重启")
			return
		}
		_, safeMsg := maintenance.SanitizeError(err)
		writeJSONErr(w, http.StatusInternalServerError, safeMsg)
		return
	}
	writeJSONData(w, http.StatusAccepted, res)
}

func (s *Server) handleAdminAPIMaintenanceCancelTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	task, err := s.maint.CancelTask(r.Context(), id)
	if err != nil {
		if errors.Is(err, system.ErrNotFound) {
			writeJSONErr(w, http.StatusNotFound, "维护任务不存在")
			return
		}
		if errors.Is(err, maintenance.ErrTaskNotCancelable) {
			writeJSONErr(w, http.StatusConflict, "任务已结束，无法取消")
			return
		}
		_, safeMsg := maintenance.SanitizeError(err)
		writeJSONErr(w, http.StatusInternalServerError, safeMsg)
		return
	}
	writeJSONData(w, http.StatusOK, buildMaintTaskView(task))
}
