package broker

import (
	"context"
	"crypto/rand"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/sandbox"
	"github.com/Lenart12/tether-mcp/internal/store"
)

const (
	pairingCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	pairingCodeTTL      = 10 * time.Minute
)

// PairingCodeResult is returned when a user generates a short-lived single-use host pairing code.
type PairingCodeResult struct {
	Code       string    `json:"code"`
	ExpiresAt  time.Time `json:"expires_at"`
	TTLSeconds int       `json:"ttl_seconds"`
}

func normalizePairingCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func hashPairingCode(raw string) string {
	norm := normalizePairingCode(raw)
	if norm == "" {
		return ""
	}
	sum := sha512.Sum512([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// CreateHostPairingCode generates a single-use 8-character pairing code (XXXX-XXXX) valid for 10 minutes.
func (b *Broker) CreateHostPairingCode(ctx context.Context, userID string) (*PairingCodeResult, error) {
	if strings.TrimSpace(userID) == "" {
		return nil, errors.New("user_id is required")
	}
	rawBytes := make([]byte, 8)
	if _, err := rand.Read(rawBytes); err != nil {
		return nil, fmt.Errorf("generate pairing code: %w", err)
	}
	chars := make([]byte, 8)
	for i, rb := range rawBytes {
		chars[i] = pairingCodeAlphabet[int(rb)%len(pairingCodeAlphabet)]
	}
	code := string(chars[:4]) + "-" + string(chars[4:])
	expiresAt := time.Now().UTC().Add(pairingCodeTTL)
	if err := b.store.CreateHostPairingCode(ctx, hashPairingCode(code), userID, expiresAt); err != nil {
		return nil, fmt.Errorf("store pairing code: %w", err)
	}
	return &PairingCodeResult{
		Code:       code,
		ExpiresAt:  expiresAt,
		TTLSeconds: int(pairingCodeTTL.Seconds()),
	}, nil
}

// --- UI / Management Methods ---

func (b *Broker) ListSessions(ctx context.Context, userID string, limit int) ([]protocol.SessionInfo, error) {
	return b.store.ListSessionsByUser(ctx, userID, limit)
}

func (b *Broker) ListHosts(ctx context.Context, userID string) ([]store.Host, error) {
	hosts, err := b.store.ListHostsByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	for i := range hosts {
		hosts[i].Online = b.hosts.IsOnline(hosts[i].ID)
	}
	return hosts, nil
}

func (b *Broker) ApproveHost(ctx context.Context, userID, hostID string) error {
	if err := b.store.UpdateHostStatus(ctx, userID, hostID, "approved"); err != nil {
		return err
	}
	payload := map[string]string{"host_id": hostID, "status": "approved"}
	if u, err := b.store.GetUserByID(ctx, userID); err == nil && u.DefaultConfigHostID == "" {
		if err := b.store.SetUserDefaultConfigHost(ctx, userID, hostID); err == nil {
			payload["default_config_host_id"] = hostID
		}
	}
	b.hosts.NotifyApproved(hostID)
	b.events.Publish(userID, protocol.UIStreamEvent{
		Type:      "host_updated",
		Payload:   payload,
		Timestamp: time.Now().UTC(),
	})
	return nil
}

func (b *Broker) RevokeHost(ctx context.Context, userID, hostID string) error {
	if err := b.store.UpdateHostStatus(ctx, userID, hostID, "revoked"); err != nil {
		return err
	}
	payload := map[string]string{"host_id": hostID, "status": "revoked"}
	if u, err := b.store.GetUserByID(ctx, userID); err == nil && u.DefaultConfigHostID == hostID {
		nextHostID := ""
		if approved, err := b.store.ListApprovedHostsByUser(ctx, userID); err == nil && len(approved) > 0 {
			sort.Slice(approved, func(i, j int) bool {
				li, lj := approved[i].LastSeen, approved[j].LastSeen
				if li != nil && lj != nil && !li.Equal(*lj) {
					return li.After(*lj)
				}
				if (li != nil) != (lj != nil) {
					return li != nil
				}
				return approved[i].UpdatedAt.After(approved[j].UpdatedAt)
			})
			nextHostID = approved[0].ID
		}
		if err := b.store.SetUserDefaultConfigHost(ctx, userID, nextHostID); err == nil {
			payload["default_config_host_id"] = nextHostID
		}
	}
	b.hosts.NotifyRevoked(hostID)
	b.events.Publish(userID, protocol.UIStreamEvent{
		Type:      "host_updated",
		Payload:   payload,
		Timestamp: time.Now().UTC(),
	})
	return nil
}

func (b *Broker) SetDefaultConfigHost(ctx context.Context, userID, hostID string) error {
	hostID = strings.TrimSpace(hostID)
	if hostID != "" {
		if !isValidHostID(hostID) {
			return errors.New("invalid host_id")
		}
		h, err := b.store.GetHostByID(ctx, hostID)
		if err != nil {
			return err
		}
		if h.UserID != userID {
			return store.ErrNotFound
		}
		if h.Status != "approved" {
			return fmt.Errorf("host %q is %s; only approved hosts can be selected as default config host", h.Name, h.Status)
		}
	}
	return b.store.SetUserDefaultConfigHost(ctx, userID, hostID)
}

func (b *Broker) SetLastSelection(ctx context.Context, userID, target string, workspace *string) (store.LastSelection, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return store.LastSelection{}, errors.New("target must not be empty")
	}
	if target != "sandbox" {
		if !isValidHostID(target) {
			return store.LastSelection{}, errors.New("invalid target")
		}
		h, err := b.store.GetHostByID(ctx, target)
		if err != nil {
			return store.LastSelection{}, err
		}
		if h.UserID != userID {
			return store.LastSelection{}, store.ErrNotFound
		}
	}
	u, err := b.store.GetUserByID(ctx, userID)
	if err != nil {
		return store.LastSelection{}, err
	}
	sel := u.LastSelection
	sel.Target = target
	if workspace != nil {
		ws := strings.TrimSpace(*workspace)
		if len(ws) > 1024 {
			return store.LastSelection{}, errors.New("workspace too long")
		}
		if sel.Workspaces == nil {
			sel.Workspaces = map[string]string{}
		}
		if ws == "" {
			delete(sel.Workspaces, target)
		} else {
			sel.Workspaces[target] = ws
		}
	}
	if err := b.store.SetUserLastSelection(ctx, userID, sel); err != nil {
		return store.LastSelection{}, err
	}
	return sel, nil
}

func (b *Broker) AddUserNote(ctx context.Context, userID, sessionID, note string) (*protocol.SessionEvent, error) {
	// A note only queues an event, so a sleeping sandbox stays asleep until Gemini's next tool call.
	sess, err := b.store.GetSessionForUser(ctx, sessionID, userID)
	if err != nil {
		return nil, err
	}
	if sess.State != "active" && sess.State != "sleeping" {
		return nil, errors.New("this session has ended")
	}
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, errors.New("note must not be empty")
	}
	ev := b.events.Enqueue(protocol.SessionEvent{
		SessionID: sess.ID,
		UserID:    userID,
		Kind:      "user_note",
		Title:     "User note",
		Body:      note,
	})
	return &ev, nil
}

func (b *Broker) CloseSession(ctx context.Context, userID, sessionID string) (*protocol.SessionInfo, error) {
	sess, err := b.store.GetSessionForUser(ctx, sessionID, userID)
	if err != nil {
		return nil, err
	}
	if sess.State == "active" || sess.State == "sleeping" {
		if sess.TargetKind == protocol.TargetSandbox && b.sandbox != nil {
			b.sandbox.StopSessionTasks(ctx, sess.ID)
			// Handoff subchats can share a container; keep it while another session still uses it.
			if n, err := b.store.CountOtherActiveSessionsOnContainer(ctx, sess.ContainerID, sess.ID); sess.ContainerID != "" && err == nil && n == 0 {
				_ = b.sandbox.Remove(ctx, sess.ContainerID)
			}
		} else if sess.TargetKind == protocol.TargetHost && b.hosts.IsOnline(sess.Target) {
			stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, _ = b.callHostTool(stopCtx, sess.Target, sess.ID, sess.Workspace, "stop_session_tasks", nil)
			cancel()
		}
		if err := b.store.UpdateSessionState(ctx, sess.ID, "closed"); err != nil {
			return nil, err
		}
		sess.State = "closed"
		b.cancelSessionApprovals(userID, sess.ID)
		b.events.Clear(sess.ID)
		_ = b.store.DeleteFileBaselinesBySession(ctx, sess.ID)
		b.events.Publish(userID, protocol.UIStreamEvent{
			Type:      "session_updated",
			SessionID: sess.ID,
			Payload:   sess,
			Timestamp: time.Now().UTC(),
		})
	}
	return sess, nil
}

// SessionTimeline aggregates a session's tool calls, background tasks, handoffs, plan, baselines, and pending events.
type SessionTimeline struct {
	Session       *protocol.SessionInfo    `json:"session"`
	ToolCalls     []protocol.ToolCallLog   `json:"tool_calls"`
	Tasks         []protocol.TaskInfo      `json:"tasks"`
	Handoffs      []protocol.HandoffCard   `json:"handoffs"`
	PendingEvents []protocol.SessionEvent  `json:"pending_events"`
	Plan          []protocol.PlanStep      `json:"plan,omitempty"`
	Baselines     []store.FileBaselineMeta `json:"baselines,omitempty"`
}

func (b *Broker) GetSessionTimeline(ctx context.Context, userID, sessionID string) (*SessionTimeline, error) {
	sess, err := b.store.GetSessionForUser(ctx, sessionID, userID)
	if err != nil {
		return nil, err
	}
	toolCalls, err := b.store.ListToolCallsBySession(ctx, userID, sessionID, 300)
	if err != nil {
		return nil, err
	}
	if toolCalls == nil {
		toolCalls = []protocol.ToolCallLog{}
	}
	if running := b.RunningToolCalls(sessionID); len(running) > 0 {
		seen := make(map[string]struct{}, len(toolCalls))
		for _, tc := range toolCalls {
			seen[tc.ID] = struct{}{}
		}
		for _, rc := range running {
			if _, ok := seen[rc.ID]; !ok {
				toolCalls = append(toolCalls, rc)
			}
		}
	}
	handoffs, err := b.store.ListHandoffsBySession(ctx, userID, sessionID)
	if err != nil {
		return nil, err
	}
	if handoffs == nil {
		handoffs = []protocol.HandoffCard{}
	}
	var tasks []protocol.TaskInfo
	if b.sandbox != nil && sess.TargetKind == protocol.TargetSandbox {
		tasks = b.sandbox.ListSessionTasks(sessionID)
	} else if sess.TargetKind == protocol.TargetHost && sess.State == "active" && b.hosts.IsOnline(sess.Target) {
		listCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		if raw, lErr := b.callHostTool(listCtx, sess.Target, sess.ID, sess.Workspace, "list_tasks", nil); lErr == nil {
			_ = json.Unmarshal([]byte(raw), &tasks)
		}
		cancel()
	}
	if tasks == nil {
		tasks = []protocol.TaskInfo{}
	}
	pending := b.events.Peek(sessionID)
	if pending == nil {
		pending = []protocol.SessionEvent{}
	}
	plan := b.latestSessionPlan(ctx, userID, sessionID)
	if len(plan) == 0 && sess.ParentSessionID != "" {
		if hof, hErr := b.store.GetHandoffClaimedBy(ctx, userID, sessionID); hErr == nil && !hof.ExpectResponse {
			plan = b.latestSessionPlan(ctx, userID, sess.ParentSessionID)
		}
	}
	baselines, _ := b.store.ListFileBaselineMeta(ctx, userID, sessionID)
	if baselines == nil {
		baselines = []store.FileBaselineMeta{}
	}
	return &SessionTimeline{
		Session:       sess,
		ToolCalls:     toolCalls,
		Tasks:         tasks,
		Handoffs:      handoffs,
		PendingEvents: pending,
		Plan:          plan,
		Baselines:     baselines,
	}, nil
}

// RevertFileResult describes the outcome of a UI-initiated file revert.
type RevertFileResult struct {
	Path       string    `json:"path"`
	Action     string    `json:"action"` // restored | deleted
	RevertedAt time.Time `json:"reverted_at"`
}

// RevertSessionFile restores a file to its pre-session baseline (or deletes it if created during this session).
// UI-only: HTTP callers must reject MCP bearer tokens before calling this method.
func (b *Broker) RevertSessionFile(ctx context.Context, userID, sessionID, rawPath string, force bool) (*RevertFileResult, error) {
	sess, err := b.requireActiveSession(ctx, userID, sessionID)
	if err != nil {
		return nil, err
	}
	normPath := normalizeBaselinePath(sess.Workspace, rawPath)
	if normPath == "" {
		return nil, errors.New("path is required")
	}
	bl, err := b.store.GetFileBaseline(ctx, userID, sess.ID, normPath)
	if errors.Is(err, store.ErrNotFound) && rawPath != normPath {
		bl, err = b.store.GetFileBaseline(ctx, userID, sess.ID, strings.TrimSpace(rawPath))
	}
	if err != nil {
		return nil, err
	}

	dispatchRevert := func(target *store.FileBaseline) error {
		params := protocol.RevertFileParams{
			Path:           target.Path,
			Existed:        target.Existed,
			Content:        target.Content,
			Mode:           target.Mode,
			ExpectedSHA256: target.LastAfterSHA256,
			Force:          force,
		}
		var dErr error
		switch sess.TargetKind {
		case protocol.TargetSandbox:
			if b.sandbox == nil {
				return errors.New("sandbox runtime is not available on this broker")
			}
			dErr = b.sandbox.RevertFile(ctx, sess.ContainerID, sess.Workspace, params)
		case protocol.TargetHost:
			if dErr = b.requireHostMinVersion(sess.Target, "0.3.0", "revert_file"); dErr == nil {
				_, dErr = b.callHostTool(ctx, sess.Target, sess.ID, sess.Workspace, "revert_file", params)
			}
		default:
			return fmt.Errorf("unsupported target kind %q", sess.TargetKind)
		}
		if dErr != nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(dErr.Error())), "conflict:") {
			return fmt.Errorf("%w: %s", ErrFileConflict, strings.TrimSpace(strings.TrimPrefix(dErr.Error(), "conflict:")))
		}
		return dErr
	}

	// If reverting the destination of a move_to, restore its linked source first so the file is never lost.
	var linkedSrc *store.FileBaseline
	if bl.LinkedPath != "" {
		if srcBl, sErr := b.store.GetFileBaseline(ctx, userID, sess.ID, bl.LinkedPath); sErr == nil && srcBl.RevertedAt == nil {
			if err := dispatchRevert(srcBl); err != nil {
				return nil, err
			}
			linkedSrc = srcBl
		}
	}

	if err := dispatchRevert(bl); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	if err := b.store.MarkFileBaselineReverted(ctx, userID, sess.ID, bl.Path, now); err != nil {
		return nil, err
	}
	if linkedSrc != nil {
		_ = b.store.MarkFileBaselineReverted(ctx, userID, sess.ID, linkedSrc.Path, now)
		b.events.Publish(userID, protocol.UIStreamEvent{
			Type:      "baseline_updated",
			SessionID: sess.ID,
			Payload: store.FileBaselineMeta{
				Path:       linkedSrc.Path,
				Existed:    linkedSrc.Existed,
				RevertedAt: &now,
				CreatedAt:  linkedSrc.CreatedAt,
			},
			Timestamp: now,
		})
	}
	action := "deleted"
	if bl.Existed {
		action = "restored"
	}
	b.events.Publish(userID, protocol.UIStreamEvent{
		Type:      "baseline_updated",
		SessionID: sess.ID,
		Payload: store.FileBaselineMeta{
			Path:       bl.Path,
			Existed:    bl.Existed,
			LinkedPath: bl.LinkedPath,
			RevertedAt: &now,
			CreatedAt:  bl.CreatedAt,
		},
		Timestamp: now,
	})
	body := fmt.Sprintf("The user reverted %s to its pre-session state (%s) from the Tether UI.", bl.Path, action)
	if linkedSrc != nil {
		body = fmt.Sprintf("The user undid the move from %s to %s (restored %s and removed %s) from the Tether UI.", linkedSrc.Path, bl.Path, linkedSrc.Path, bl.Path)
	}
	b.events.Enqueue(protocol.SessionEvent{
		SessionID: sess.ID,
		UserID:    userID,
		Kind:      "file_reverted",
		Title:     fmt.Sprintf("User reverted %s", bl.Path),
		Body:      body,
		Meta:      map[string]any{"path": bl.Path, "action": action},
	})
	return &RevertFileResult{
		Path:       bl.Path,
		Action:     action,
		RevertedAt: now,
	}, nil
}

func (b *Broker) ListHandoffs(ctx context.Context, userID string, limit int) ([]protocol.HandoffCard, error) {
	cards, err := b.store.ListHandoffsByUser(ctx, userID, limit)
	if err != nil {
		return nil, err
	}
	if cards == nil {
		cards = []protocol.HandoffCard{}
	}
	return cards, nil
}

// ListUserWorkspaces scans the user's persisted sandbox workspaces on disk.
func (b *Broker) ListUserWorkspaces(userID string) ([]protocol.WorkspaceInfo, error) {
	if b.cfg.DataDir == "" || userID == "" {
		return []protocol.WorkspaceInfo{}, nil
	}
	root := filepath.Join(b.cfg.DataDir, "workspaces", userID)
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return []protocol.WorkspaceInfo{}, nil
		}
		return nil, err
	}
	var out []protocol.WorkspaceInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name, ok := sandbox.SanitizeWorkspaceName(e.Name())
		if !ok {
			continue
		}
		wsDir := filepath.Join(root, name)
		info, err := e.Info()
		if err != nil {
			continue
		}
		t := info.ModTime().UTC()
		subEntries, _ := os.ReadDir(wsDir)
		out = append(out, protocol.WorkspaceInfo{
			Name:       name,
			Path:       b.cfg.DefaultWorkspace,
			Persistent: true,
			UpdatedAt:  &t,
			FileCount:  len(subEntries),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != nil && out[j].UpdatedAt != nil && !out[i].UpdatedAt.Equal(*out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(*out[j].UpdatedAt)
		}
		return out[i].Name < out[j].Name
	})
	if out == nil {
		out = []protocol.WorkspaceInfo{}
	}
	return out, nil
}

// CreateUserWorkspace creates a new empty persistent sandbox workspace directory for userID.
func (b *Broker) CreateUserWorkspace(userID, rawName string) (*protocol.WorkspaceInfo, error) {
	if b.cfg.DataDir == "" || userID == "" {
		return nil, errors.New("workspace storage not configured")
	}
	name, ok := sandbox.SanitizeWorkspaceName(rawName)
	if !ok {
		return nil, errors.New("invalid project name: use letters, numbers, hyphens, underscores, or dots (max 64 chars)")
	}
	wsDir := filepath.Clean(filepath.Join(b.cfg.DataDir, "workspaces", userID, name))
	if _, err := os.Stat(wsDir); err == nil {
		return nil, fmt.Errorf("project %q already exists: %w", name, os.ErrExist)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		return nil, fmt.Errorf("create workspace: %w", err)
	}
	now := time.Now().UTC()
	return &protocol.WorkspaceInfo{
		Name:       name,
		Path:       b.cfg.DefaultWorkspace,
		Persistent: true,
		UpdatedAt:  &now,
		FileCount:  0,
	}, nil
}

// CreateHostWorkspace creates or registers a project folder on a paired online host.
func (b *Broker) CreateHostWorkspace(ctx context.Context, userID, hostID, name, wsPath string) (*protocol.WorkspaceInfo, error) {
	host, err := b.store.GetHostByID(ctx, hostID)
	if err != nil || host.UserID != userID || host.Status != "approved" {
		return nil, store.ErrNotFound
	}
	if b.hosts == nil || !b.hosts.IsOnline(host.ID) {
		return nil, fmt.Errorf("host %q is offline", host.Name)
	}
	params, _ := json.Marshal(map[string]string{
		"name": strings.TrimSpace(name),
		"path": strings.TrimSpace(wsPath),
	})
	raw, err := b.hosts.CallTool(ctx, host.ID, protocol.ToolRequest{
		Workspace: host.DefaultWorkspace,
		Tool:      "create_workspace",
		Params:    params,
	})
	if err != nil {
		return nil, err
	}
	var info protocol.WorkspaceInfo
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		return nil, fmt.Errorf("decode host workspace: %w", err)
	}
	return &info, nil
}

// RemoveHostWorkspace unlists a project from a paired online host's local projects config (does not delete files).
func (b *Broker) RemoveHostWorkspace(ctx context.Context, userID, hostID, wsPath string) error {
	host, err := b.store.GetHostByID(ctx, hostID)
	if err != nil || host.UserID != userID || host.Status != "approved" {
		return store.ErrNotFound
	}
	if b.hosts == nil || !b.hosts.IsOnline(host.ID) {
		return fmt.Errorf("host %q is offline", host.Name)
	}
	params, _ := json.Marshal(map[string]string{
		"path": strings.TrimSpace(wsPath),
	})
	_, err = b.hosts.CallTool(ctx, host.ID, protocol.ToolRequest{
		Workspace: host.DefaultWorkspace,
		Tool:      "remove_workspace",
		Params:    params,
	})
	return err
}

func (b *Broker) workspaceBaseDir(userID, wsName string) (string, error) {
	if b.cfg.DataDir == "" || userID == "" {
		return "", errors.New("workspace storage not configured")
	}
	name, ok := sandbox.SanitizeWorkspaceName(wsName)
	if !ok {
		return "", errors.New("invalid workspace name")
	}
	baseDir := filepath.Clean(filepath.Join(b.cfg.DataDir, "workspaces", userID, name))
	info, err := os.Stat(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", store.ErrNotFound
		}
		return "", err
	}
	if !info.IsDir() {
		return "", store.ErrNotFound
	}
	return baseDir, nil
}

func cleanWorkspaceRelPath(relPath string) (string, error) {
	cleaned := strings.TrimSpace(relPath)
	cleaned = strings.TrimPrefix(cleaned, "/workspace/")
	cleaned = strings.TrimPrefix(cleaned, "/workspace")
	cleaned = strings.TrimLeft(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return ".", nil
	}
	norm := filepath.Clean(filepath.FromSlash(cleaned))
	if norm == ".." || strings.HasPrefix(norm, ".."+string(filepath.Separator)) || filepath.IsAbs(norm) {
		return "", errors.New("path escapes workspace")
	}
	return norm, nil
}

// ResolveWorkspaceFile safely resolves a relative path inside a user's persistent sandbox workspace,
// rejecting lexical escapes and symlinks that resolve outside the workspace root.
func (b *Broker) ResolveWorkspaceFile(userID, wsName, relPath string) (string, error) {
	baseDir, err := b.workspaceBaseDir(userID, wsName)
	if err != nil {
		return "", err
	}
	rel, err := cleanWorkspaceRelPath(relPath)
	if err != nil {
		return "", err
	}
	if rel == "." {
		return baseDir, nil
	}
	target := filepath.Clean(filepath.Join(baseDir, rel))
	if target != baseDir && !strings.HasPrefix(target, baseDir+string(filepath.Separator)) {
		return "", errors.New("path escapes workspace")
	}
	realBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		return "", err
	}
	if realTarget, err := filepath.EvalSymlinks(target); err == nil {
		if realTarget != realBase && !strings.HasPrefix(realTarget, realBase+string(filepath.Separator)) {
			return "", errors.New("path escapes workspace via symlink")
		}
	}
	return target, nil
}

// OpenWorkspaceFile opens a regular file strictly confined inside a user's persistent sandbox workspace
// using os.OpenRoot so symlinks cannot escape the workspace directory.
func (b *Broker) OpenWorkspaceFile(userID, wsName, relPath string) (*os.File, os.FileInfo, func(), error) {
	baseDir, err := b.workspaceBaseDir(userID, wsName)
	if err != nil {
		return nil, nil, nil, err
	}
	rel, err := cleanWorkspaceRelPath(relPath)
	if err != nil {
		return nil, nil, nil, err
	}
	if rel == "." {
		return nil, nil, nil, errors.New("path must reference a file")
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, nil, nil, err
	}
	f, err := root.Open(rel)
	if err != nil {
		_ = root.Close()
		if os.IsNotExist(err) {
			return nil, nil, nil, store.ErrNotFound
		}
		return nil, nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		_ = f.Close()
		_ = root.Close()
		return nil, nil, nil, store.ErrNotFound
	}
	cleanup := func() {
		_ = f.Close()
		_ = root.Close()
	}
	return f, info, cleanup, nil
}

// ListWorkspaceFiles lists files inside a user's persistent sandbox workspace (optionally under subPath),
// strictly confined via os.OpenRoot.
func (b *Broker) ListWorkspaceFiles(userID, wsName, subPath string) ([]protocol.WorkspaceFileEntry, error) {
	baseDir, err := b.workspaceBaseDir(userID, wsName)
	if err != nil {
		return nil, err
	}
	rel, err := cleanWorkspaceRelPath(subPath)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	dirFile, err := root.Open(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, store.ErrNotFound
		}
		return nil, err
	}
	defer dirFile.Close()

	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var out []protocol.WorkspaceFileEntry
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		entryRel := e.Name()
		if rel != "." {
			entryRel = filepath.Join(rel, e.Name())
		}
		out = append(out, protocol.WorkspaceFileEntry{
			Name:    e.Name(),
			Path:    filepath.ToSlash(entryRel),
			IsDir:   e.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().UTC(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return out[i].Name < out[j].Name
	})
	if out == nil {
		out = []protocol.WorkspaceFileEntry{}
	}
	return out, nil
}

// DeleteWorkspace removes a user's persistent sandbox workspace directory.
func (b *Broker) DeleteWorkspace(userID, wsName string) error {
	dirPath, err := b.workspaceBaseDir(userID, wsName)
	if err != nil {
		return err
	}
	return os.RemoveAll(dirPath)
}

// ReadSessionFile reads a text file from an active session (or falls back to the persistent sandbox workspace on disk).
func (b *Broker) ReadSessionFile(ctx context.Context, userID, sessionID, filePath string) (string, error) {
	sess, err := b.store.GetSessionForUser(ctx, sessionID, userID)
	if err != nil {
		return "", err
	}
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return "", errors.New("path is required")
	}
	if sess.State == "active" && sess.TargetKind == protocol.TargetSandbox && b.sandbox != nil && sess.ContainerID != "" {
		out, _, err := b.sandbox.ViewFile(ctx, sess.ContainerID, sess.Workspace, protocol.ViewFileParams{
			SessionID: sessionID,
			Path:      filePath,
			StartLine: 1,
			EndLine:   600,
		})
		return out, err
	}
	if sess.State == "active" && sess.TargetKind == protocol.TargetHost {
		return b.callHostTool(ctx, sess.Target, sess.ID, sess.Workspace, "view_file", protocol.ViewFileParams{
			SessionID: sessionID,
			Path:      filePath,
			StartLine: 1,
			EndLine:   600,
		})
	}
	if sess.TargetKind == protocol.TargetSandbox && sess.Persistent && sess.WorkspaceName != "" {
		f, _, cleanup, err := b.OpenWorkspaceFile(userID, sess.WorkspaceName, filePath)
		if err != nil {
			return "", err
		}
		defer cleanup()
		data, err := io.ReadAll(io.LimitReader(f, 256*1024))
		if err != nil {
			return "", err
		}
		return sandbox.FormatViewLines(filePath, string(data), 1, 600), nil
	}
	return "", fmt.Errorf("session %q is %s and not backed by a persistent workspace", sessionID, sess.State)
}

// ControlTask allows the UI to send input to or stop a running background task.
func (b *Broker) ControlTask(ctx context.Context, userID, sessionID, taskID, action, input string) (string, error) {
	if action != "send_input" && action != "stop" {
		return "", fmt.Errorf("unsupported ui task action %q", action)
	}
	return b.ManageTask(ctx, userID, protocol.ManageTaskParams{
		SessionID: sessionID,
		Action:    action,
		TaskID:    taskID,
		Input:     input,
	})
}

func (b *Broker) RenameSession(ctx context.Context, userID, sessionID, title string) (*protocol.SessionInfo, error) {
	title = truncateRunes(strings.TrimSpace(title), 60)
	if title == "" {
		return nil, fmt.Errorf("title is required")
	}
	sess, err := b.store.GetSessionForUser(ctx, sessionID, userID)
	if err != nil {
		return nil, err
	}
	if err := b.store.SetSessionTitle(ctx, sess.ID, title); err != nil {
		return nil, err
	}
	sess.Title = title
	b.events.Publish(userID, protocol.UIStreamEvent{
		Type:      "session_updated",
		SessionID: sess.ID,
		Payload:   sess,
		Timestamp: time.Now().UTC(),
	})
	return sess, nil
}
