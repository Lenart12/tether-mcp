package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

// --- Hosts ---

func (s *Store) UpsertHost(ctx context.Context, h Host) error {
	now := time.Now().UTC().Unix()
	var lastSeen sql.NullInt64
	if h.LastSeen != nil {
		lastSeen = sql.NullInt64{Int64: h.LastSeen.UTC().Unix(), Valid: true}
	}
	onlineInt := 0
	if h.Online {
		onlineInt = 1
	}
	wsJSON, err := json.Marshal(h.Workspaces)
	if err != nil || string(wsJSON) == "null" {
		wsJSON = []byte("[]")
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO hosts (id, user_id, name, public_key, status, os, arch, default_workspace, workspaces, online, last_seen, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	name = excluded.name,
	status = excluded.status,
	os = excluded.os,
	arch = excluded.arch,
	default_workspace = excluded.default_workspace,
	workspaces = excluded.workspaces,
	online = excluded.online,
	last_seen = excluded.last_seen,
	updated_at = excluded.updated_at
`, h.ID, h.UserID, h.Name, h.PublicKey, h.Status, h.OS, h.Arch, h.DefaultWorkspace, string(wsJSON), onlineInt, lastSeen, now, now)
	return err
}

func (s *Store) GetHostByID(ctx context.Context, hostID string) (*Host, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, user_id, name, public_key, status, os, arch, default_workspace, workspaces, online, last_seen, created_at, updated_at
FROM hosts WHERE id = ?
`, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hosts, err := scanHosts(rows)
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, ErrNotFound
	}
	return &hosts[0], nil
}

func (s *Store) SetHostOnline(ctx context.Context, hostID string, online bool) error {
	onlineInt := 0
	if online {
		onlineInt = 1
	}
	now := time.Now().UTC().Unix()
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET online = ?, last_seen = ?, updated_at = ? WHERE id = ?`, onlineInt, now, now, hostID)
	return err
}

func (s *Store) UpdateHostWorkspaces(ctx context.Context, hostID string, workspaces []protocol.WorkspaceInfo) error {
	wsJSON, err := json.Marshal(workspaces)
	if err != nil || string(wsJSON) == "null" {
		wsJSON = []byte("[]")
	}
	now := time.Now().UTC().Unix()
	_, err = s.db.ExecContext(ctx, `UPDATE hosts SET workspaces = ?, last_seen = ?, updated_at = ? WHERE id = ?`, string(wsJSON), now, now, hostID)
	return err
}

// MarkHostOnlineIfApproved atomically updates host metadata and sets online=1 ONLY if the host is
// still in status='approved'. Returns ErrNotFound if the host was revoked or deleted concurrently.
func (s *Store) MarkHostOnlineIfApproved(ctx context.Context, h Host) error {
	wsJSON, err := json.Marshal(h.Workspaces)
	if err != nil || string(wsJSON) == "null" {
		wsJSON = []byte("[]")
	}
	now := time.Now().UTC().Unix()
	res, err := s.db.ExecContext(ctx, `
UPDATE hosts
SET name = ?, os = ?, arch = ?, default_workspace = ?, workspaces = ?, online = 1, last_seen = ?, updated_at = ?
WHERE id = ? AND status = 'approved'
`, h.Name, h.OS, h.Arch, h.DefaultWorkspace, string(wsJSON), now, now, h.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetAllHostsOffline(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET online = 0 WHERE online != 0`)
	return err
}

func (s *Store) ListApprovedHostsByUser(ctx context.Context, userID string) ([]Host, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, user_id, name, public_key, status, os, arch, default_workspace, workspaces, online, last_seen, created_at, updated_at
FROM hosts WHERE user_id = ? AND status = 'approved' ORDER BY name ASC
`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanHosts(rows)
}

func (s *Store) ListHostsByUser(ctx context.Context, userID string) ([]Host, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, user_id, name, public_key, status, os, arch, default_workspace, workspaces, online, last_seen, created_at, updated_at
FROM hosts WHERE user_id = ? ORDER BY CASE status WHEN 'pending' THEN 0 WHEN 'approved' THEN 1 ELSE 2 END, name ASC
`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanHosts(rows)
}

func (s *Store) UpdateHostStatus(ctx context.Context, userID, hostID, status string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE hosts SET status = ?, updated_at = ? WHERE id = ? AND user_id = ?`,
		status, time.Now().UTC().Unix(), hostID, userID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Host Pairing Codes ---

func (s *Store) CreateHostPairingCode(ctx context.Context, codeHash, userID string, expiresAt time.Time) error {
	now := time.Now().UTC()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM host_pairing_codes WHERE used = 1 OR expires_at < ?`, now.Unix())
	_, err := s.db.ExecContext(ctx, `
INSERT INTO host_pairing_codes (code_hash, user_id, created_at, expires_at, used)
VALUES (?, ?, ?, ?, 0)
`, codeHash, userID, now.Unix(), expiresAt.UTC().Unix())
	return err
}

// ConsumeHostPairingCode atomically marks a valid, unexpired, unused pairing code as used and returns its owner userID.
func (s *Store) ConsumeHostPairingCode(ctx context.Context, codeHash string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var userID string
	var expires int64
	var used int
	err = tx.QueryRowContext(ctx, `
SELECT user_id, expires_at, used FROM host_pairing_codes WHERE code_hash = ?
`, codeHash).Scan(&userID, &expires, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if used != 0 || time.Now().UTC().After(time.Unix(expires, 0).UTC()) {
		return "", ErrNotFound
	}
	res, err := tx.ExecContext(ctx, `UPDATE host_pairing_codes SET used = 1 WHERE code_hash = ? AND used = 0`, codeHash)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return userID, nil
}

func scanHosts(rows *sql.Rows) ([]Host, error) {
	var hosts []Host
	for rows.Next() {
		var h Host
		var wsJSON string
		var onlineInt int
		var lastSeen sql.NullInt64
		var created, updated int64
		if err := rows.Scan(&h.ID, &h.UserID, &h.Name, &h.PublicKey, &h.Status, &h.OS, &h.Arch, &h.DefaultWorkspace, &wsJSON, &onlineInt, &lastSeen, &created, &updated); err != nil {
			return nil, err
		}
		if wsJSON != "" {
			_ = json.Unmarshal([]byte(wsJSON), &h.Workspaces)
		}
		h.Online = onlineInt != 0
		if lastSeen.Valid {
			t := time.Unix(lastSeen.Int64, 0).UTC()
			h.LastSeen = &t
		}
		h.CreatedAt = time.Unix(created, 0).UTC()
		h.UpdatedAt = time.Unix(updated, 0).UTC()
		hosts = append(hosts, h)
	}
	return hosts, rows.Err()
}

// --- Sessions ---

func (s *Store) CreateSession(ctx context.Context, sess protocol.SessionInfo) error {
	persInt := 0
	if sess.Persistent {
		persInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO sessions (id, parent_session_id, user_id, target, target_kind, workspace, workspace_name, persistent, container_id, image, state, created_at, last_active_at, title)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`, sess.ID, sess.ParentSessionID, sess.UserID, sess.Target, string(sess.TargetKind), sess.Workspace, sess.WorkspaceName, persInt, sess.ContainerID, sess.Image, sess.State, sess.CreatedAt.UTC().Unix(), sess.LastActiveAt.UTC().Unix(), sess.Title)
	return err
}

func (s *Store) GetSessionForUser(ctx context.Context, sessionID, userID string) (*protocol.SessionInfo, error) {
	var sess protocol.SessionInfo
	var kind string
	var persInt int
	var created, lastActive int64
	err := s.db.QueryRowContext(ctx, `
SELECT id, parent_session_id, user_id, target, target_kind, workspace, workspace_name, persistent, container_id, image, state, created_at, last_active_at, title
FROM sessions WHERE id = ? AND user_id = ?
`, sessionID, userID).Scan(&sess.ID, &sess.ParentSessionID, &sess.UserID, &sess.Target, &kind, &sess.Workspace, &sess.WorkspaceName, &persInt, &sess.ContainerID, &sess.Image, &sess.State, &created, &lastActive, &sess.Title)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	sess.TargetKind = protocol.TargetKind(kind)
	sess.Persistent = persInt != 0
	sess.CreatedAt = time.Unix(created, 0).UTC()
	sess.LastActiveAt = time.Unix(lastActive, 0).UTC()
	return &sess, nil
}

func (s *Store) TouchSession(ctx context.Context, sessionID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_active_at = ? WHERE id = ? AND state = 'active'`, at.UTC().Unix(), sessionID)
	return err
}

func (s *Store) UpdateSessionState(ctx context.Context, sessionID, state string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET state = ? WHERE id = ?`, state, sessionID)
	return err
}

func (s *Store) SetSessionTitle(ctx context.Context, sessionID, title string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET title = ? WHERE id = ?`, title, sessionID)
	return err
}

// WakeSession points a sleeping session at its new container and marks it active again.
func (s *Store) WakeSession(ctx context.Context, sessionID, containerID, image string, at time.Time) error {
	if image != "" {
		_, err := s.db.ExecContext(ctx, `UPDATE sessions SET container_id = ?, image = ?, state = 'active', last_active_at = ? WHERE id = ?`, containerID, image, at.UTC().Unix(), sessionID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET container_id = ?, state = 'active', last_active_at = ? WHERE id = ?`, containerID, at.UTC().Unix(), sessionID)
	return err
}

// ClaimIdleSandboxSession atomically transitions an idle active sandbox session to 'reaping'
// only if it is still active and last_active_at < cutoff, preventing TOCTOU races with tool calls or CloseSession.
func (s *Store) ClaimIdleSandboxSession(ctx context.Context, sessionID string, cutoff time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
UPDATE sessions
SET state = 'reaping'
WHERE id = ? AND target_kind = 'sandbox' AND state = 'active' AND last_active_at < ?
`, sessionID, cutoff.UTC().Unix())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) ListIdleSandboxSessions(ctx context.Context, cutoff time.Time) ([]protocol.SessionInfo, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, parent_session_id, user_id, target, target_kind, workspace, workspace_name, persistent, container_id, image, state, created_at, last_active_at, title
FROM sessions WHERE state = 'active' AND target_kind = 'sandbox' AND last_active_at < ?
`, cutoff.UTC().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSessions(rows)
}

func (s *Store) ListActiveSandboxSessions(ctx context.Context) ([]protocol.SessionInfo, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, parent_session_id, user_id, target, target_kind, workspace, workspace_name, persistent, container_id, image, state, created_at, last_active_at, title
FROM sessions WHERE state = 'active' AND target_kind = 'sandbox'
`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSessions(rows)
}

func (s *Store) ListSessionsByUser(ctx context.Context, userID string, limit int) ([]protocol.SessionInfo, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, parent_session_id, user_id, target, target_kind, workspace, workspace_name, persistent, container_id, image, state, created_at, last_active_at, title
FROM sessions WHERE user_id = ? ORDER BY created_at DESC LIMIT ?
`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSessions(rows)
}

func scanSessions(rows *sql.Rows) ([]protocol.SessionInfo, error) {
	var out []protocol.SessionInfo
	for rows.Next() {
		var sess protocol.SessionInfo
		var kind string
		var persInt int
		var created, lastActive int64
		if err := rows.Scan(&sess.ID, &sess.ParentSessionID, &sess.UserID, &sess.Target, &kind, &sess.Workspace, &sess.WorkspaceName, &persInt, &sess.ContainerID, &sess.Image, &sess.State, &created, &lastActive, &sess.Title); err != nil {
			return nil, err
		}
		sess.TargetKind = protocol.TargetKind(kind)
		sess.Persistent = persInt != 0
		sess.CreatedAt = time.Unix(created, 0).UTC()
		sess.LastActiveAt = time.Unix(lastActive, 0).UTC()
		out = append(out, sess)
	}
	return out, rows.Err()
}

// --- Tool Call Logs ---

func (s *Store) RecordToolCall(ctx context.Context, log protocol.ToolCallLog) error {
	created := log.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	isErr := 0
	if log.IsError {
		isErr = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO tool_calls (id, session_id, user_id, tool_name, arguments, output, is_error, duration_ms, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
`, log.ID, log.SessionID, log.UserID, log.ToolName, log.Arguments, log.Output, isErr, log.DurationMs, created.UnixMilli())
	return err
}

func (s *Store) ListToolCallsBySession(ctx context.Context, userID, sessionID string, limit int) ([]protocol.ToolCallLog, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, user_id, tool_name, arguments, output, is_error, duration_ms, created_at
FROM tool_calls WHERE user_id = ? AND session_id = ? ORDER BY created_at ASC LIMIT ?
`, userID, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanToolCalls(rows)
}

func (s *Store) ListRecentToolCallsByName(ctx context.Context, userID, sessionID, toolName string, limit int) ([]protocol.ToolCallLog, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, user_id, tool_name, arguments, output, is_error, duration_ms, created_at
FROM tool_calls WHERE user_id = ? AND session_id = ? AND tool_name = ? AND is_error = 0 ORDER BY created_at DESC LIMIT ?
`, userID, sessionID, toolName, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanToolCalls(rows)
}

func scanToolCalls(rows *sql.Rows) ([]protocol.ToolCallLog, error) {
	var out []protocol.ToolCallLog
	for rows.Next() {
		var tc protocol.ToolCallLog
		var isErr int
		var createdMs int64
		if err := rows.Scan(&tc.ID, &tc.SessionID, &tc.UserID, &tc.ToolName, &tc.Arguments, &tc.Output, &isErr, &tc.DurationMs, &createdMs); err != nil {
			return nil, err
		}
		tc.IsError = isErr != 0
		tc.CreatedAt = time.UnixMilli(createdMs).UTC()
		out = append(out, tc)
	}
	return out, rows.Err()
}

// CountOtherActiveSessionsOnContainer reports how many other active sessions share containerID.
func (s *Store) CountOtherActiveSessionsOnContainer(ctx context.Context, containerID, excludeSessionID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM sessions WHERE container_id = ? AND id != ? AND state = 'active'
`, containerID, excludeSessionID).Scan(&n)
	return n, err
}

// --- Handoffs ---

const handoffCols = `id, session_id, user_id, title, summary, instructions, expect_response, claimed_session_id, claimed_at, response, responded_at, created_at`

func (s *Store) CreateHandoff(ctx context.Context, h protocol.HandoffCard, expiresAt time.Time) error {
	created := h.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO handoffs (id, session_id, expires_at, user_id, title, summary, instructions, expect_response, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
`, h.ID, h.SessionID, expiresAt.UTC().Unix(), h.UserID, h.Title, h.Summary, h.Instructions, boolInt(h.ExpectResponse), created.UnixMilli())
	return err
}

// GetHandoffForUser returns an unexpired handoff owned by userID.
func (s *Store) GetHandoffForUser(ctx context.Context, userID, id string) (*protocol.HandoffCard, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+handoffCols+` FROM handoffs WHERE id = ? AND user_id = ? AND (expires_at = 0 OR expires_at > ?)
`, id, userID, time.Now().UTC().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return firstHandoff(rows)
}

// GetHandoffClaimedBy returns the handoff claimed by sessionID, if any.
func (s *Store) GetHandoffClaimedBy(ctx context.Context, userID, sessionID string) (*protocol.HandoffCard, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+handoffCols+` FROM handoffs WHERE user_id = ? AND claimed_session_id = ? LIMIT 1
`, userID, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return firstHandoff(rows)
}

func (s *Store) ClaimHandoff(ctx context.Context, id, sessionID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE handoffs SET claimed_session_id = ?, claimed_at = ? WHERE id = ?`, sessionID, at.UTC().UnixMilli(), id)
	return err
}

func (s *Store) SetHandoffResponse(ctx context.Context, id, response string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE handoffs SET response = ?, responded_at = ? WHERE id = ?`, response, at.UTC().UnixMilli(), id)
	return err
}

func (s *Store) ListHandoffsBySession(ctx context.Context, userID, sessionID string) ([]protocol.HandoffCard, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+handoffCols+` FROM handoffs WHERE user_id = ? AND session_id = ? ORDER BY created_at DESC
`, userID, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanHandoffs(rows)
}

func (s *Store) ListHandoffsByUser(ctx context.Context, userID string, limit int) ([]protocol.HandoffCard, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+handoffCols+` FROM handoffs WHERE user_id = ? ORDER BY created_at DESC LIMIT ?
`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanHandoffs(rows)
}

func firstHandoff(rows *sql.Rows) (*protocol.HandoffCard, error) {
	list, err := scanHandoffs(rows)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	return &list[0], nil
}

func scanHandoffs(rows *sql.Rows) ([]protocol.HandoffCard, error) {
	var out []protocol.HandoffCard
	for rows.Next() {
		var h protocol.HandoffCard
		var expect int
		var createdMs, claimedMs, respondedMs int64
		if err := rows.Scan(&h.ID, &h.SessionID, &h.UserID, &h.Title, &h.Summary, &h.Instructions, &expect, &h.ClaimedSessionID, &claimedMs, &h.Response, &respondedMs, &createdMs); err != nil {
			return nil, err
		}
		h.ExpectResponse = expect != 0
		h.Prompt = protocol.HandoffPrompt(h.ID, h.Title)
		h.CreatedAt = time.UnixMilli(createdMs).UTC()
		if claimedMs > 0 {
			t := time.UnixMilli(claimedMs).UTC()
			h.ClaimedAt = &t
		}
		if respondedMs > 0 {
			t := time.UnixMilli(respondedMs).UTC()
			h.RespondedAt = &t
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
