package system

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// MaintenanceTask stores sanitized operational metadata for an admin-triggered
// storage maintenance job. It never stores article titles, URLs, notes, or paths.
type MaintenanceTask struct {
	ID          string `json:"id"`
	UserID      string `json:"user_id"`
	Username    string `json:"username"`
	TaskType    string `json:"task_type"`
	DryRun      bool   `json:"dry_run"`
	Status      string `json:"status"`
	ParamsJSON  string `json:"params_json"`
	SummaryJSON string `json:"summary_json"`
	ErrorCode   string `json:"error_code,omitempty"`
	ErrorMsg    string `json:"error_msg,omitempty"`
	CreatedBy   string `json:"created_by"`
	CreatedAt   string `json:"created_at"`
	StartedAt   string `json:"started_at,omitempty"`
	FinishedAt  string `json:"finished_at,omitempty"`
}

const maintenanceTaskCols = `id, user_id, username, task_type, dry_run, status, params_json, summary_json, error_code, error_msg, created_by, created_at, COALESCE(started_at, ''), COALESCE(finished_at, '')`

func scanMaintenanceTask(row interface{ Scan(dest ...any) error }) (MaintenanceTask, error) {
	var t MaintenanceTask
	var dryRun int
	if err := row.Scan(
		&t.ID, &t.UserID, &t.Username, &t.TaskType, &dryRun, &t.Status,
		&t.ParamsJSON, &t.SummaryJSON, &t.ErrorCode, &t.ErrorMsg,
		&t.CreatedBy, &t.CreatedAt, &t.StartedAt, &t.FinishedAt,
	); err != nil {
		return MaintenanceTask{}, err
	}
	t.DryRun = dryRun != 0
	return t, nil
}

// CreateMaintenanceTask inserts a new maintenance task record.
func (d *DB) CreateMaintenanceTask(ctx context.Context, t MaintenanceTask) error {
	if t.ParamsJSON == "" {
		t.ParamsJSON = "{}"
	}
	if t.SummaryJSON == "" {
		t.SummaryJSON = "{}"
	}
	dryRun := 0
	if t.DryRun {
		dryRun = 1
	}
	var startedAt any
	if t.StartedAt != "" {
		startedAt = t.StartedAt
	}
	var finishedAt any
	if t.FinishedAt != "" {
		finishedAt = t.FinishedAt
	}
	_, err := d.write.ExecContext(
		ctx,
		`INSERT INTO maintenance_tasks (
			id, user_id, username, task_type, dry_run, status,
			params_json, summary_json, error_code, error_msg,
			created_by, created_at, started_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.UserID, t.Username, t.TaskType, dryRun, t.Status,
		t.ParamsJSON, t.SummaryJSON, t.ErrorCode, t.ErrorMsg,
		t.CreatedBy, t.CreatedAt, startedAt, finishedAt,
	)
	if err != nil {
		return fmt.Errorf("create maintenance task: %w", err)
	}
	return nil
}

// UpdateMaintenanceTaskRunning transitions a queued task into running state.
func (d *DB) UpdateMaintenanceTaskRunning(ctx context.Context, id, startedAt string) error {
	res, err := d.write.ExecContext(
		ctx,
		`UPDATE maintenance_tasks SET status = 'running', started_at = ? WHERE id = ? AND status = 'queued'`,
		startedAt, id,
	)
	if err != nil {
		return fmt.Errorf("mark maintenance task running: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// CompleteMaintenanceTask records the terminal outcome of a maintenance task.
func (d *DB) CompleteMaintenanceTask(ctx context.Context, id, status, summaryJSON, errorCode, errorMsg, finishedAt string) error {
	if summaryJSON == "" {
		summaryJSON = "{}"
	}
	_, err := d.write.ExecContext(
		ctx,
		`UPDATE maintenance_tasks
		 SET status = ?, summary_json = ?, error_code = ?, error_msg = ?, finished_at = ?
		 WHERE id = ?`,
		status, summaryJSON, errorCode, errorMsg, finishedAt, id,
	)
	if err != nil {
		return fmt.Errorf("complete maintenance task: %w", err)
	}
	return nil
}

// GetMaintenanceTask fetches a single maintenance task by ID.
func (d *DB) GetMaintenanceTask(ctx context.Context, id string) (MaintenanceTask, error) {
	row := d.read.QueryRowContext(ctx, `SELECT `+maintenanceTaskCols+` FROM maintenance_tasks WHERE id = ?`, id)
	t, err := scanMaintenanceTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return MaintenanceTask{}, ErrNotFound
	}
	if err != nil {
		return MaintenanceTask{}, fmt.Errorf("get maintenance task: %w", err)
	}
	return t, nil
}

// ListMaintenanceTasks lists recent maintenance tasks ordered newest first.
func (d *DB) ListMaintenanceTasks(ctx context.Context, userID string, limit int) ([]MaintenanceTask, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var (
		rows *sql.Rows
		err  error
	)
	if userID != "" {
		rows, err = d.read.QueryContext(
			ctx,
			`SELECT `+maintenanceTaskCols+` FROM maintenance_tasks WHERE user_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`,
			userID, limit,
		)
	} else {
		rows, err = d.read.QueryContext(
			ctx,
			`SELECT `+maintenanceTaskCols+` FROM maintenance_tasks ORDER BY created_at DESC, id DESC LIMIT ?`,
			limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list maintenance tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]MaintenanceTask, 0)
	for rows.Next() {
		t, sErr := scanMaintenanceTask(rows)
		if sErr != nil {
			return nil, fmt.Errorf("scan maintenance task: %w", sErr)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate maintenance tasks: %w", err)
	}
	return out, nil
}

// LatestCompletedVerifyByUser returns the most recent completed verify task for each user.
func (d *DB) LatestCompletedVerifyByUser(ctx context.Context) (map[string]MaintenanceTask, error) {
	rows, err := d.read.QueryContext(
		ctx,
		`SELECT `+maintenanceTaskCols+`
		 FROM maintenance_tasks
		 WHERE task_type = 'verify' AND status = 'done'
		 ORDER BY finished_at DESC, created_at DESC, id DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("query latest verify tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]MaintenanceTask)
	for rows.Next() {
		t, sErr := scanMaintenanceTask(rows)
		if sErr != nil {
			return nil, fmt.Errorf("scan latest verify task: %w", sErr)
		}
		if _, exists := out[t.UserID]; !exists {
			out[t.UserID] = t
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate latest verify tasks: %w", err)
	}
	return out, nil
}

// RecoverInterruptedMaintenanceTasks marks any queued/running tasks left behind by a restart
// as interrupted so the admin UI never shows phantom active locks.
func (d *DB) RecoverInterruptedMaintenanceTasks(ctx context.Context, nowStr string) (int64, error) {
	res, err := d.write.ExecContext(
		ctx,
		`UPDATE maintenance_tasks
		 SET status = 'interrupted',
		     error_code = 'err_interrupted_by_restart',
		     error_msg = '服务重启导致任务中断，请重新发起',
		     finished_at = ?
		 WHERE status IN ('queued', 'running')`,
		nowStr,
	)
	if err != nil {
		return 0, fmt.Errorf("recover interrupted maintenance tasks: %w", err)
	}
	return res.RowsAffected()
}

// PruneOldMaintenanceTasks retains the newest keep finished tasks plus the latest completed
// verify row for every user so overview health summaries are never evicted by busy users.
func (d *DB) PruneOldMaintenanceTasks(ctx context.Context, keep int) (int64, error) {
	if keep <= 0 {
		keep = 200
	}
	res, err := d.write.ExecContext(
		ctx,
		`DELETE FROM maintenance_tasks
		 WHERE status NOT IN ('queued', 'running')
		   AND id NOT IN (
		     SELECT id FROM maintenance_tasks
		     WHERE status NOT IN ('queued', 'running')
		     ORDER BY created_at DESC, id DESC
		     LIMIT ?
		   )
		   AND id NOT IN (
		     SELECT id FROM (
		       SELECT id,
		              ROW_NUMBER() OVER (PARTITION BY user_id ORDER BY finished_at DESC, created_at DESC, id DESC) AS rn
		       FROM maintenance_tasks
		       WHERE task_type = 'verify' AND status = 'done'
		     ) WHERE rn = 1
		   )`,
		keep,
	)
	if err != nil {
		return 0, fmt.Errorf("prune old maintenance tasks: %w", err)
	}
	return res.RowsAffected()
}
