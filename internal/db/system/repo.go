package system

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/auth"
	"github.com/yunge-org/yunge/internal/db/meta"
)

// User represents an account row stored in system.sqlite.
type User struct {
	ID           string `json:"id"`
	Username     string `json:"username"`
	DisplayName  string `json:"display_name"`
	Role         string `json:"role"`
	PasswordHash string `json:"-"`
	Disabled     bool   `json:"disabled"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
	LastLoginAt  string `json:"last_login_at,omitempty"`
}

// EffectiveDisplayName returns DisplayName when non-empty, otherwise Username.
func (u User) EffectiveDisplayName() string {
	if strings.TrimSpace(u.DisplayName) != "" {
		return u.DisplayName
	}
	return u.Username
}

// SessionInfo represents a resolved session paired with its user account.
type SessionInfo struct {
	TokenHash string
	ExpiresAt string
	User      User
}

// APIToken represents a personal API token metadata row (never holds raw token).
type APIToken struct {
	ID          string `json:"id"`
	UserID      string `json:"user_id"`
	Name        string `json:"name"`
	TokenPrefix string `json:"token_prefix"`
	Scope       string `json:"scope"`
	CreatedAt   string `json:"created_at"`
	LastUsedAt  string `json:"last_used_at,omitempty"`
	RevokedAt   string `json:"revoked_at,omitempty"`
}

// ResolvedToken pairs a validated API token record with its owning user.
type ResolvedToken struct {
	Token APIToken
	User  User
}

const userSelectCols = `id, username, display_name, role, password_hash, disabled, created_at, updated_at, COALESCE(last_login_at, '')`

func scanUser(row interface{ Scan(dest ...any) error }) (User, error) {
	var u User
	var disabled int
	if err := row.Scan(
		&u.ID, &u.Username, &u.DisplayName, &u.Role, &u.PasswordHash,
		&disabled, &u.CreatedAt, &u.UpdatedAt, &u.LastLoginAt,
	); err != nil {
		return User{}, err
	}
	u.Disabled = disabled != 0
	return u, nil
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") || strings.Contains(msg, "constraint failed: unique")
}

// CountAdmins returns the number of admin accounts (0 or 1).
func (d *DB) CountAdmins(ctx context.Context) (int, error) {
	var n int
	if err := d.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = ?`, auth.RoleAdmin).Scan(&n); err != nil {
		return 0, fmt.Errorf("count admins: %w", err)
	}
	return n, nil
}

// GetAdmin returns the singleton admin account, or ErrNotFound if uninitialized.
func (d *DB) GetAdmin(ctx context.Context) (User, error) {
	row := d.read.QueryRowContext(ctx, `SELECT `+userSelectCols+` FROM users WHERE role = ? LIMIT 1`, auth.RoleAdmin)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("get admin: %w", err)
	}
	return u, nil
}

// CreateAdmin creates the singleton administrator account. Returns ErrAdminExists if one already exists.
func (d *DB) CreateAdmin(ctx context.Context, username, displayName, passwordHash string) (User, error) {
	u, err := auth.ValidateUsername(username)
	if err != nil {
		return User{}, err
	}
	dn := strings.TrimSpace(displayName)
	if dn == "" {
		dn = u
	}
	now := meta.NowRFC3339()
	id := meta.NewID()

	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return User{}, fmt.Errorf("begin create admin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var adminCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = ?`, auth.RoleAdmin).Scan(&adminCount); err != nil {
		return User{}, fmt.Errorf("check existing admin: %w", err)
	}
	if adminCount > 0 {
		return User{}, ErrAdminExists
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO users (id, username, display_name, role, password_hash, disabled, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, 0, ?, ?)`,
		id, u, dn, auth.RoleAdmin, passwordHash, now, now,
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			if strings.Contains(strings.ToLower(err.Error()), "role") {
				return User{}, ErrAdminExists
			}
			return User{}, ErrUsernameTaken
		}
		return User{}, fmt.Errorf("insert admin: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return User{}, fmt.Errorf("commit create admin tx: %w", err)
	}
	return User{
		ID: id, Username: u, DisplayName: dn, Role: auth.RoleAdmin,
		PasswordHash: passwordHash, CreatedAt: now, UpdatedAt: now,
	}, nil
}

// CreateUser creates a normal (role='user') account.
func (d *DB) CreateUser(ctx context.Context, username, displayName, passwordHash string) (User, error) {
	u, err := auth.ValidateUsername(username)
	if err != nil {
		return User{}, err
	}
	dn := strings.TrimSpace(displayName)
	if dn == "" {
		dn = u
	}
	now := meta.NowRFC3339()
	id := meta.NewID()

	_, err = d.write.ExecContext(ctx, `
INSERT INTO users (id, username, display_name, role, password_hash, disabled, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, 0, ?, ?)`,
		id, u, dn, auth.RoleUser, passwordHash, now, now,
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return User{}, ErrUsernameTaken
		}
		return User{}, fmt.Errorf("insert user: %w", err)
	}
	return User{
		ID: id, Username: u, DisplayName: dn, Role: auth.RoleUser,
		PasswordHash: passwordHash, CreatedAt: now, UpdatedAt: now,
	}, nil
}

// GetUserByID fetches a user by primary key.
func (d *DB) GetUserByID(ctx context.Context, id string) (User, error) {
	row := d.read.QueryRowContext(ctx, `SELECT `+userSelectCols+` FROM users WHERE id = ?`, id)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("get user by id: %w", err)
	}
	return u, nil
}

// GetUserByUsername fetches a user by case-insensitive username.
func (d *DB) GetUserByUsername(ctx context.Context, username string) (User, error) {
	row := d.read.QueryRowContext(ctx, `SELECT `+userSelectCols+` FROM users WHERE username = ? COLLATE NOCASE`, strings.TrimSpace(username))
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("get user by username: %w", err)
	}
	return u, nil
}

// ListUsers returns all accounts ordered with admin first then creation time.
func (d *DB) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := d.read.QueryContext(ctx, `
SELECT `+userSelectCols+` FROM users
ORDER BY CASE WHEN role = 'admin' THEN 0 ELSE 1 END, created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("scan user: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ListEnabledNormalUsers returns all non-disabled normal (role='user') accounts.
func (d *DB) ListEnabledNormalUsers(ctx context.Context) ([]User, error) {
	rows, err := d.read.QueryContext(ctx, `
SELECT `+userSelectCols+` FROM users
WHERE role = ? AND disabled = 0
ORDER BY created_at ASC, id ASC`, auth.RoleUser)
	if err != nil {
		return nil, fmt.Errorf("list enabled normal users: %w", err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("scan user: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetUserDisabled enables or disables a user; disabling immediately revokes all active sessions and API tokens.
func (d *DB) SetUserDisabled(ctx context.Context, userID string, disabled bool) error {
	val := 0
	if disabled {
		val = 1
	}
	now := meta.NowRFC3339()
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin set disabled tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE users SET disabled = ?, updated_at = ? WHERE id = ?`, val, now, userID)
	if err != nil {
		return fmt.Errorf("update user disabled: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if disabled {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
			return fmt.Errorf("revoke disabled user sessions: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, now, userID); err != nil {
			return fmt.Errorf("revoke disabled user tokens: %w", err)
		}
	}
	return tx.Commit()
}

// UpdateUserPassword sets a new password hash and revokes all active sessions for that user.
func (d *DB) UpdateUserPassword(ctx context.Context, userID, passwordHash string) error {
	return d.updateUserPassword(ctx, userID, passwordHash, false)
}

// ResetUserPasswordRevokeAll sets a new password hash and revokes BOTH sessions and personal API tokens.
func (d *DB) ResetUserPasswordRevokeAll(ctx context.Context, userID, passwordHash string) error {
	return d.updateUserPassword(ctx, userID, passwordHash, true)
}

func (d *DB) updateUserPassword(ctx context.Context, userID, passwordHash string, revokeTokens bool) error {
	now := meta.NowRFC3339()
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update password tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?`, passwordHash, now, userID)
	if err != nil {
		return fmt.Errorf("update user password: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("revoke user sessions after password change: %w", err)
	}
	if revokeTokens {
		if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, now, userID); err != nil {
			return fmt.Errorf("revoke user api tokens after password reset: %w", err)
		}
	}
	return tx.Commit()
}

// UpdateUserDisplayName updates a user's display name.
func (d *DB) UpdateUserDisplayName(ctx context.Context, userID, displayName string) error {
	dn := strings.TrimSpace(displayName)
	now := meta.NowRFC3339()
	res, err := d.write.ExecContext(ctx, `UPDATE users SET display_name = ?, updated_at = ? WHERE id = ?`, dn, now, userID)
	if err != nil {
		return fmt.Errorf("update display name: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// TouchUserLastLogin records the user's latest login timestamp.
func (d *DB) TouchUserLastLogin(ctx context.Context, userID string) error {
	now := meta.NowRFC3339()
	_, err := d.write.ExecContext(ctx, `UPDATE users SET last_login_at = ? WHERE id = ?`, now, userID)
	return err
}

// DeleteUser removes a normal user (sessions and API tokens cascade-delete).
// Admin accounts cannot be deleted via this method.
func (d *DB) DeleteUser(ctx context.Context, userID string) error {
	tx, err := d.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete user tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var role string
	if err := tx.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, userID).Scan(&role); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("lookup user role: %w", err)
	}
	if role == auth.RoleAdmin {
		return fmt.Errorf("cannot delete admin account")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM crawl_jobs WHERE user_id = ? AND status IN ('queued', 'retrying')`, userID); err != nil {
		return fmt.Errorf("delete queued jobs for user: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM paused_hosts WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("delete paused hosts for user: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_queue_prefs WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("delete queue prefs for user: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, userID); err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	return tx.Commit()
}

// CreateSession persists a new login session hash.
func (d *DB) CreateSession(ctx context.Context, tokenHash, userID string, ttl time.Duration, userAgent, ipAddr string) error {
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	expStr := now.Add(ttl).Format(time.RFC3339Nano)
	_, err := d.write.ExecContext(ctx, `
INSERT INTO sessions (token_hash, user_id, expires_at, created_at, last_seen_at, user_agent, ip_addr)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
		tokenHash, userID, expStr, nowStr, nowStr, truncateStr(userAgent, 256), truncateStr(ipAddr, 64),
	)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	return nil
}

// GetSessionWithUser validates a session hash and returns its owning user if active and unexpired.
func (d *DB) GetSessionWithUser(ctx context.Context, tokenHash string) (SessionInfo, error) {
	nowStr := meta.NowRFC3339()
	var info SessionInfo
	var disabled int
	err := d.read.QueryRowContext(ctx, `
SELECT s.token_hash, s.expires_at,
       u.id, u.username, u.display_name, u.role, u.password_hash, u.disabled,
       u.created_at, u.updated_at, COALESCE(u.last_login_at, '')
FROM sessions s
JOIN users u ON u.id = s.user_id
WHERE s.token_hash = ? AND s.expires_at > ?`,
		tokenHash, nowStr,
	).Scan(
		&info.TokenHash, &info.ExpiresAt,
		&info.User.ID, &info.User.Username, &info.User.DisplayName, &info.User.Role,
		&info.User.PasswordHash, &disabled, &info.User.CreatedAt, &info.User.UpdatedAt, &info.User.LastLoginAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionInfo{}, ErrSessionInvalid
	}
	if err != nil {
		return SessionInfo{}, fmt.Errorf("get session: %w", err)
	}
	info.User.Disabled = disabled != 0
	if info.User.Disabled {
		return SessionInfo{}, ErrSessionInvalid
	}
	return info, nil
}

// TouchSession updates last_seen_at on a session row (best-effort caller).
func (d *DB) TouchSession(ctx context.Context, tokenHash string) error {
	_, err := d.write.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?`, meta.NowRFC3339(), tokenHash)
	return err
}

// DeleteSession deletes a single session hash.
func (d *DB) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := d.write.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteUserSessions revokes all sessions belonging to userID.
func (d *DB) DeleteUserSessions(ctx context.Context, userID string) error {
	_, err := d.write.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

// PruneExpiredSessions removes expired session records and returns deleted row count.
func (d *DB) PruneExpiredSessions(ctx context.Context) (int64, error) {
	res, err := d.write.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, meta.NowRFC3339())
	if err != nil {
		return 0, fmt.Errorf("prune expired sessions: %w", err)
	}
	return res.RowsAffected()
}

// CreateAPIToken persists a hashed personal API token record after strict scope validation.
func (d *DB) CreateAPIToken(ctx context.Context, userID, name, tokenHash, tokenPrefix, scope string) (APIToken, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return APIToken{}, fmt.Errorf("token name cannot be empty")
	}
	if len(name) > 80 {
		name = name[:80]
	}
	if scope != auth.ScopeReadOnly && scope != auth.ScopeFull {
		return APIToken{}, fmt.Errorf("invalid token scope %q: must be %q or %q", scope, auth.ScopeFull, auth.ScopeReadOnly)
	}
	now := meta.NowRFC3339()
	id := meta.NewID()
	_, err := d.write.ExecContext(ctx, `
INSERT INTO api_tokens (id, user_id, name, token_hash, token_prefix, scope, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, userID, name, tokenHash, tokenPrefix, scope, now,
	)
	if err != nil {
		return APIToken{}, fmt.Errorf("create api token: %w", err)
	}
	return APIToken{
		ID: id, UserID: userID, Name: name, TokenPrefix: tokenPrefix, Scope: scope, CreatedAt: now,
	}, nil
}

// ListUserAPITokens returns all API token records (including revoked) for a user.
func (d *DB) ListUserAPITokens(ctx context.Context, userID string) ([]APIToken, error) {
	rows, err := d.read.QueryContext(ctx, `
SELECT id, user_id, name, token_prefix, scope, created_at, COALESCE(last_used_at, ''), COALESCE(revoked_at, '')
FROM api_tokens
WHERE user_id = ?
ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list api tokens: %w", err)
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		var tk APIToken
		if err := rows.Scan(&tk.ID, &tk.UserID, &tk.Name, &tk.TokenPrefix, &tk.Scope, &tk.CreatedAt, &tk.LastUsedAt, &tk.RevokedAt); err != nil {
			return nil, fmt.Errorf("scan api token: %w", err)
		}
		out = append(out, tk)
	}
	return out, rows.Err()
}

// ResolveAPIToken validates a hashed personal API token and returns its metadata and owning user.
func (d *DB) ResolveAPIToken(ctx context.Context, tokenHash string) (ResolvedToken, error) {
	var res ResolvedToken
	var disabled int
	err := d.read.QueryRowContext(ctx, `
SELECT t.id, t.user_id, t.name, t.token_prefix, t.scope, t.created_at, COALESCE(t.last_used_at, ''), COALESCE(t.revoked_at, ''),
       u.id, u.username, u.display_name, u.role, u.password_hash, u.disabled,
       u.created_at, u.updated_at, COALESCE(u.last_login_at, '')
FROM api_tokens t
JOIN users u ON u.id = t.user_id
WHERE t.token_hash = ? AND t.revoked_at IS NULL`,
		tokenHash,
	).Scan(
		&res.Token.ID, &res.Token.UserID, &res.Token.Name, &res.Token.TokenPrefix,
		&res.Token.Scope, &res.Token.CreatedAt, &res.Token.LastUsedAt, &res.Token.RevokedAt,
		&res.User.ID, &res.User.Username, &res.User.DisplayName, &res.User.Role,
		&res.User.PasswordHash, &disabled, &res.User.CreatedAt, &res.User.UpdatedAt, &res.User.LastLoginAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ResolvedToken{}, ErrTokenInvalid
	}
	if err != nil {
		return ResolvedToken{}, fmt.Errorf("resolve api token: %w", err)
	}
	res.User.Disabled = disabled != 0
	if res.User.Disabled {
		return ResolvedToken{}, ErrTokenInvalid
	}
	return res, nil
}

// TouchAPITokenLastUsed updates last_used_at on an API token row.
func (d *DB) TouchAPITokenLastUsed(ctx context.Context, tokenID string) error {
	_, err := d.write.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, meta.NowRFC3339(), tokenID)
	return err
}

// RevokeAPIToken marks an API token owned by userID as revoked.
func (d *DB) RevokeAPIToken(ctx context.Context, userID, tokenID string) error {
	now := meta.NowRFC3339()
	res, err := d.write.ExecContext(ctx, `
UPDATE api_tokens SET revoked_at = ? WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		now, tokenID, userID,
	)
	if err != nil {
		return fmt.Errorf("revoke api token: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetSetting reads a persistent value from system_settings.
func (d *DB) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := d.read.QueryRowContext(ctx, `SELECT value FROM system_settings WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get system setting %q: %w", key, err)
	}
	return val, true, nil
}

// SetSetting upserts a persistent value into system_settings.
func (d *DB) SetSetting(ctx context.Context, key, value string) error {
	now := meta.NowRFC3339()
	_, err := d.write.ExecContext(ctx, `
INSERT INTO system_settings (key, value, updated_at)
VALUES (?, ?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, now,
	)
	if err != nil {
		return fmt.Errorf("set system setting %q: %w", key, err)
	}
	return nil
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
