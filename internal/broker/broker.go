package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Lenart12/tether-mcp/internal/auth"
	"github.com/Lenart12/tether-mcp/internal/fileops"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/safety"
	"github.com/Lenart12/tether-mcp/internal/sandbox"
	"github.com/Lenart12/tether-mcp/internal/store"
	"github.com/Lenart12/tether-mcp/internal/version"
)

// ErrFileConflict is returned when reverting a file that was modified since the agent's last write.
var ErrFileConflict = errors.New("file has changed since the agent last edited it")

// TargetUnavailableError is returned when init_workspace is called with an unknown or offline target.
// It always carries the live target list so the caller can recover in one turn.
type TargetUnavailableError struct {
	Target  string                `json:"target"`
	Reason  string                `json:"reason"`
	Targets []protocol.TargetInfo `json:"targets"`
}

func (e *TargetUnavailableError) Error() string {
	return fmt.Sprintf("target %q unavailable: %s", e.Target, e.Reason)
}

// Config configures Broker defaults.
type Config struct {
	DefaultWorkspace string
	IdleTTL          time.Duration
	DataDir          string
	Standalone       bool
}

// Broker coordinates per-user sessions, target discovery, hard-gated tool dispatch,
// async tasks, event injection, handoffs, sandboxes, and paired desktop hosts.
type Broker struct {
	store               *store.Store
	sandbox             sandbox.Runtime
	events              *EventHub
	hosts               *HostHub
	approvals           *safety.ApprovalManager
	approvalWaitTimeout time.Duration
	cfg                 Config
	authMu              sync.RWMutex
	authSrv             *auth.Server
	// ponytail: one global lock serializes sandbox wake-ups; per-session locks if wakes ever contend.
	wakeMu       sync.Mutex
	runningMu    sync.Mutex
	runningCalls map[string]map[string]protocol.ToolCallLog // sessionID -> callID -> log
	inputMu      sync.Mutex
	partialInput map[string]string // sessionID+"\x00"+taskID -> stdin sent since the last newline
}

const maxPartialInput = 4096

const defaultApprovalWaitTimeout = 20 * time.Second

// New creates a new Broker instance and wires sandbox task lifecycle events into the EventHub.
func New(st *store.Store, rt sandbox.Runtime, cfg Config) *Broker {
	if cfg.DefaultWorkspace == "" {
		cfg.DefaultWorkspace = "/workspace"
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = 30 * time.Minute
	}
	b := &Broker{
		store:               st,
		sandbox:             rt,
		events:              NewEventHub(),
		approvals:           safety.NewApprovalManager(safety.DefaultApprovalTTL),
		approvalWaitTimeout: defaultApprovalWaitTimeout,
		cfg:                 cfg,
	}
	b.hosts = NewHostHub(b)
	b.approvals.SetOnExpired(b.publishApprovalResolved)
	b.events.SetIdleAlertHandler(func(userID, sessionID, title, body string) {
		b.hosts.PushDesktopNotify(userID, protocol.DesktopNotifyPayload{
			SessionID: sessionID,
			Title:     title,
			Body:      body,
			Level:     "attention",
		})
	})
	if rt != nil {
		rt.SetTaskEventHandler(b.HandleTaskEvent)
	}
	return b
}

// Events returns the Broker's EventHub for SSE subscriptions and in-flight tracking.
func (b *Broker) Events() *EventHub {
	return b.events
}

// Hosts returns the Broker's HostHub for /ws/host connections and remote tool dispatch.
func (b *Broker) Hosts() *HostHub {
	return b.hosts
}

// Approvals returns the Broker's server-side command approval manager.
func (b *Broker) Approvals() *safety.ApprovalManager {
	return b.approvals
}

// SetAuthServer attaches the embedded auth.Server so HostHub can mint host-bound UI JWTs.
func (b *Broker) SetAuthServer(authSrv *auth.Server) {
	b.authMu.Lock()
	b.authSrv = authSrv
	b.authMu.Unlock()
}

func (b *Broker) getAuthServer() *auth.Server {
	b.authMu.RLock()
	defer b.authMu.RUnlock()
	return b.authSrv
}

// HandleTaskEvent bridges background sandbox task updates/exits into the session event queue and UI stream.
func (b *Broker) HandleTaskEvent(ev sandbox.TaskEvent) {
	b.events.Publish(ev.UserID, protocol.UIStreamEvent{
		Type:      "task_updated",
		SessionID: ev.SessionID,
		Payload:   ev.Task,
		Timestamp: time.Now().UTC(),
	})

	if ev.Kind == "task_exited" {
		// Do not enqueue late task_exited events into EventHub if the session has already closed/reaped.
		if b.store != nil && ev.UserID != "" {
			if sess, err := b.store.GetSessionForUser(context.Background(), ev.SessionID, ev.UserID); err != nil || sess.State != "active" {
				return
			}
		}
		exitStr := "unknown"
		if ev.Task.ExitCode != nil {
			exitStr = fmt.Sprintf("%d", *ev.Task.ExitCode)
		}
		var bodyParts []string
		bodyParts = append(bodyParts, fmt.Sprintf("task_id: %s", ev.Task.ID), fmt.Sprintf("command: %s", ev.Task.Command))
		if strings.TrimSpace(ev.Task.Stdout) != "" {
			bodyParts = append(bodyParts, "stdout tail:\n"+strings.TrimSpace(ev.Task.Stdout))
		}
		if strings.TrimSpace(ev.Task.Stderr) != "" {
			bodyParts = append(bodyParts, "stderr tail:\n"+strings.TrimSpace(ev.Task.Stderr))
		}
		b.events.Enqueue(protocol.SessionEvent{
			SessionID: ev.SessionID,
			UserID:    ev.UserID,
			Kind:      "task_exited",
			Title:     fmt.Sprintf("Background task %s (exit code %s): %s", ev.Task.State, exitStr, truncateRunes(ev.Task.Command, 60)),
			Body:      strings.Join(bodyParts, "\n"),
			Meta: map[string]any{
				"task_id":   ev.Task.ID,
				"state":     ev.Task.State,
				"exit_code": ev.Task.ExitCode,
			},
		})
	}
}

// HandleSessionReaped notifies UI streams when the idle reaper removes a sandbox session.
func (b *Broker) HandleSessionReaped(sess protocol.SessionInfo) {
	b.cancelSessionApprovals(sess.UserID, sess.ID)
	// A sleeping session keeps its queued events (notes, handoff responses) and baselines for when it wakes.
	if sess.State != "sleeping" {
		b.events.Clear(sess.ID)
		if b.store != nil {
			_ = b.store.DeleteFileBaselinesBySession(context.Background(), sess.ID)
		}
	}
	b.events.Publish(sess.UserID, protocol.UIStreamEvent{
		Type:      "session_updated",
		SessionID: sess.ID,
		Payload:   sess,
		Timestamp: time.Now().UTC(),
	})
}

// ListTargets returns "sandbox" (unless Standalone) plus the user's approved paired hosts, including known workspaces per target.
func (b *Broker) ListTargets(ctx context.Context, userID string) ([]protocol.TargetInfo, error) {
	var targets []protocol.TargetInfo
	if !b.cfg.Standalone {
		sbxWorkspaces, _ := b.ListUserWorkspaces(userID)
		targets = append(targets, protocol.TargetInfo{
			ID:               "sandbox",
			Name:             "sandbox",
			Kind:             protocol.TargetSandbox,
			Online:           true,
			OS:               "linux",
			DefaultWorkspace: b.cfg.DefaultWorkspace,
			Workspaces:       sbxWorkspaces,
		})
	}

	hosts, err := b.store.ListApprovedHostsByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, h := range hosts {
		ws := h.Workspaces
		if len(ws) == 0 && strings.TrimSpace(h.DefaultWorkspace) != "" {
			ws = []protocol.WorkspaceInfo{{
				Name:       filepath.Base(h.DefaultWorkspace),
				Path:       h.DefaultWorkspace,
				Persistent: true,
			}}
		}
		online := b.hosts.IsOnline(h.ID)
		targets = append(targets, protocol.TargetInfo{
			ID:               h.ID,
			Name:             h.Name,
			Kind:             protocol.TargetHost,
			Online:           online,
			OS:               h.OS,
			Arch:             h.Arch,
			DefaultWorkspace: h.DefaultWorkspace,
			Workspaces:       ws,
			LastSeen:         h.LastSeen,
		})
	}
	return targets, nil
}

// InitWorkspaceResult holds either a DiscoveryResult (when target is empty) or a WorkspaceSnapshot.
type InitWorkspaceResult struct {
	Discovery *protocol.DiscoveryResult
	Snapshot  *protocol.WorkspaceSnapshot
}

const maxSessionTitleRunes = 60

// InitWorkspace implements the un-gated bootstrap tool: discovery mode, session allocation,
// or claiming a handoff (which inherits the parent's machine and workspace).
func (b *Broker) InitWorkspace(ctx context.Context, user *store.User, target, workspace, title, handoffID string) (*InitWorkspaceResult, error) {
	title = strings.TrimSpace(title)
	handoffID = strings.TrimSpace(handoffID)
	if handoffID == "" {
		if strings.TrimSpace(target) != "" && title == "" {
			return nil, errors.New(`title is required when starting a session: pass a short task title (3-6 words), e.g. title="Fix login redirect"`)
		}
		return b.allocateSession(ctx, user, target, workspace, truncateRunes(title, maxSessionTitleRunes), "", nil)
	}

	hof, err := b.store.GetHandoffForUser(ctx, user.ID, handoffID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("handoff %q was not found or has expired", handoffID)
	}
	if err != nil {
		return nil, err
	}
	if hof.Response != "" {
		return nil, fmt.Errorf("handoff %q is already finished (answered by session %s)", hof.ID, hof.ClaimedSessionID)
	}
	parent, err := b.store.GetSessionForUser(ctx, hof.SessionID, user.ID)
	if err != nil {
		return nil, fmt.Errorf("load handoff parent session: %w", err)
	}

	var shared *protocol.SessionInfo
	switch parent.TargetKind {
	case protocol.TargetSandbox:
		target, workspace = "sandbox", parent.WorkspaceName
		if workspace == "" {
			workspace = "scratch"
		}
		if parent.State == "active" && parent.ContainerID != "" {
			shared = parent
		}
	default:
		target, workspace = parent.Target, parent.Workspace
	}
	if title == "" {
		title = hof.Title
	}
	res, err := b.allocateSession(ctx, user, target, workspace, truncateRunes(title, maxSessionTitleRunes), parent.ID, shared)
	if err != nil {
		return nil, err
	}
	snap := res.Snapshot
	now := time.Now().UTC()
	if err := b.store.ClaimHandoff(ctx, hof.ID, snap.SessionID, now); err != nil {
		return nil, fmt.Errorf("claim handoff: %w", err)
	}
	// The handoff follows the latest paste: an earlier chat that claimed it stops here.
	if prev := hof.ClaimedSessionID; prev != "" {
		if _, err := b.CloseSession(ctx, user.ID, prev); err != nil {
			slog.Warn("close previous handoff claimer", "session_id", prev, "err", err)
		}
	}
	hof.ClaimedSessionID, hof.ClaimedAt = snap.SessionID, &now
	b.publishHandoff(user.ID, *hof)

	snap.Handoff = &protocol.HandoffBrief{ID: hof.ID, Title: hof.Title, Summary: hof.Summary, Instructions: hof.Instructions}
	if !hof.ExpectResponse {
		if steps := b.latestSessionPlan(ctx, user.ID, parent.ID); len(steps) > 0 {
			snap.Handoff.Steps = steps
		}
	}
	if hof.ExpectResponse {
		snap.Handoff.Respond = fmt.Sprintf("When finished, call create_file(session_id=%q, path=%q, content=<your result in Markdown>). "+
			"That delivers your result to the parent session and ends this session; the file is not written to the workspace.",
			snap.SessionID, protocol.HandoffResponseFile)
	} else if parent.State == "active" {
		// A continuation replaces the parent chat, so the parent session ends here.
		if _, err := b.CloseSession(ctx, user.ID, parent.ID); err != nil {
			slog.Warn("close handoff parent session", "session_id", parent.ID, "err", err)
		}
	}
	return res, nil
}

func (b *Broker) allocateSession(ctx context.Context, user *store.User, target, workspace, title, parentSessionID string, shared *protocol.SessionInfo) (*InitWorkspaceResult, error) {
	target = strings.TrimSpace(target)
	targets, err := b.ListTargets(ctx, user.ID)
	if err != nil {
		return nil, err
	}

	// Discovery mode when no target is provided.
	if target == "" {
		return &InitWorkspaceResult{
			Discovery: &protocol.DiscoveryResult{
				Message: "Select a target and call init_workspace(target=...) to allocate a session_id before calling any other tool.",
				Targets: targets,
			},
		}, nil
	}

	// Ephemeral Docker sandbox target.
	if strings.EqualFold(target, "sandbox") {
		if b.cfg.Standalone || b.sandbox == nil {
			reason := "sandbox runtime is not available on this broker"
			if b.cfg.Standalone {
				reason = "cloud sandbox is not available in standalone mode"
			}
			return nil, &TargetUnavailableError{
				Target:  target,
				Reason:  reason,
				Targets: targets,
			}
		}

		if !strings.EqualFold(strings.TrimSpace(workspace), "scratch") {
			// Saved by default: an unnamed session gets its own workspace named after its title.
			if name := workspaceSlug(workspace); name != "" {
				workspace = name
			} else {
				workspace = b.uniqueWorkspaceName(user.ID, workspaceSlug(title))
			}
		}
		sessionID := "sess_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		var spawned *sandbox.SpawnResult
		if shared != nil {
			spawned = &sandbox.SpawnResult{
				ContainerID:   shared.ContainerID,
				Image:         shared.Image,
				Workspace:     shared.Workspace,
				WorkspaceName: shared.WorkspaceName,
				Persistent:    shared.Persistent,
			}
		} else {
			var err error
			spawned, err = b.sandbox.Spawn(ctx, sandbox.SpawnOptions{
				SessionID:           sessionID,
				UserID:              user.ID,
				Workspace:           strings.TrimSpace(workspace),
				DefaultConfigHostID: b.approvedDefaultConfigHostID(ctx, user.ID, user.DefaultConfigHostID),
			})
			if err != nil {
				slog.Error("failed to spawn sandbox", "session_id", sessionID, "user_id", user.ID, "workspace", workspace, "err", err)
				return nil, fmt.Errorf("spawn sandbox: %w", err)
			}
		}

		now := time.Now().UTC()
		sess := protocol.SessionInfo{
			ID:              sessionID,
			ParentSessionID: parentSessionID,
			Title:           title,
			UserID:          user.ID,
			Target:          "sandbox",
			TargetKind:      protocol.TargetSandbox,
			Workspace:       spawned.Workspace,
			WorkspaceName:   spawned.WorkspaceName,
			Persistent:      spawned.Persistent,
			ContainerID:     spawned.ContainerID,
			Image:           spawned.Image,
			State:           "active",
			CreatedAt:       now,
			LastActiveAt:    now,
		}
		if err := b.store.CreateSession(ctx, sess); err != nil {
			if shared == nil {
				_ = b.sandbox.Remove(context.Background(), spawned.ContainerID)
			}
			return nil, fmt.Errorf("persist session: %w", err)
		}

		b.events.Publish(user.ID, protocol.UIStreamEvent{
			Type:      "session_updated",
			SessionID: sessionID,
			Payload:   sess,
			Timestamp: now,
		})

		snap, err := b.sandbox.Snapshot(ctx, spawned.ContainerID, spawned.Workspace, spawned.WorkspaceName)
		if err != nil {
			snap = &protocol.WorkspaceSnapshot{Workspace: spawned.Workspace}
		}
		snap.SessionID = sessionID
		snap.ParentSessionID = parentSessionID
		snap.Title = title
		snap.Target = "sandbox"
		snap.TargetKind = protocol.TargetSandbox
		snap.WorkspaceName = spawned.WorkspaceName
		snap.Persistent = spawned.Persistent
		snap.Image = spawned.Image
		snap.IdleTTLSeconds = int(b.cfg.IdleTTL.Seconds())
		if spawned.Persistent {
			snap.Storage = fmt.Sprintf("Files under %s are saved in workspace %q and kept between sessions. "+
				"After %s without activity the sandbox sleeps and restarts on the next tool call: installed system packages, files outside %s, and running processes are reset then. "+
				"Keep dependencies inside the project (.venv, node_modules) or install them from %s/%s, which runs automatically on restart.",
				spawned.Workspace, spawned.WorkspaceName, b.cfg.IdleTTL, spawned.Workspace, spawned.Workspace, workspaceSetupScript)
			if shared == nil {
				if setup := b.runWorkspaceSetup(ctx, user.ID, &sess); setup != "" {
					snap.Storage += " " + setup
				}
			}
		} else {
			snap.Storage = fmt.Sprintf("Temporary sandbox: all files are deleted after %s without activity. To keep files, start a session with a workspace name instead.", b.cfg.IdleTTL)
		}
		snap.Guide = sessionGuide(protocol.TargetSandbox)

		return &InitWorkspaceResult{Snapshot: snap}, nil
	}

	// Paired local desktop host target (dispatched over live /ws/host tunnel).
	for _, t := range targets {
		if t.Kind == protocol.TargetHost && (t.ID == target || strings.EqualFold(t.Name, target)) {
			if !t.Online || !b.hosts.IsOnline(t.ID) {
				return nil, &TargetUnavailableError{
					Target:  target,
					Reason:  "host is currently offline",
					Targets: targets,
				}
			}
			sessionID := "sess_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			ws := strings.TrimSpace(workspace)
			if ws == "" {
				ws = t.DefaultWorkspace
			} else if !filepath.IsAbs(ws) && !strings.HasPrefix(ws, "~") {
				for _, known := range t.Workspaces {
					if strings.EqualFold(known.Name, ws) && known.Path != "" {
						ws = known.Path
						break
					}
				}
			}
			rawSnap, err := b.callHostTool(ctx, t.ID, sessionID, ws, "snapshot", nil)
			if err != nil {
				if !b.hosts.IsOnline(t.ID) || strings.Contains(strings.ToLower(err.Error()), "disconnected") || strings.Contains(strings.ToLower(err.Error()), "not connected") {
					refreshed, _ := b.ListTargets(ctx, user.ID)
					return nil, &TargetUnavailableError{
						Target:  target,
						Reason:  "host disconnected during snapshot: " + err.Error(),
						Targets: refreshed,
					}
				}
				return nil, fmt.Errorf("snapshot host %q: %w", t.Name, err)
			}
			var snap protocol.WorkspaceSnapshot
			if err := json.Unmarshal([]byte(rawSnap), &snap); err != nil {
				snap = protocol.WorkspaceSnapshot{Workspace: ws}
			}
			if snap.Workspace == "" {
				snap.Workspace = ws
			}
			wsName := filepath.Base(snap.Workspace)
			now := time.Now().UTC()
			sess := protocol.SessionInfo{
				ID:              sessionID,
				ParentSessionID: parentSessionID,
				Title:           title,
				UserID:          user.ID,
				Target:          t.ID,
				TargetKind:      protocol.TargetHost,
				Workspace:       snap.Workspace,
				WorkspaceName:   wsName,
				Persistent:      true,
				State:           "active",
				CreatedAt:       now,
				LastActiveAt:    now,
			}
			if err := b.store.CreateSession(ctx, sess); err != nil {
				return nil, fmt.Errorf("persist host session: %w", err)
			}
			b.events.Publish(user.ID, protocol.UIStreamEvent{
				Type:      "session_updated",
				SessionID: sessionID,
				Payload:   sess,
				Timestamp: now,
			})
			snap.SessionID = sessionID
			snap.ParentSessionID = parentSessionID
			snap.Title = title
			snap.Target = t.Name
			snap.TargetKind = protocol.TargetHost
			snap.WorkspaceName = wsName
			snap.Persistent = true
			snap.Guide = sessionGuide(protocol.TargetHost)
			return &InitWorkspaceResult{Snapshot: &snap}, nil
		}
	}

	return nil, &TargetUnavailableError{
		Target:  target,
		Reason:  "unknown target for this user",
		Targets: targets,
	}
}

// requireActiveSession enforces the session_id hard gate and per-user isolation.
func (b *Broker) requireActiveSession(ctx context.Context, userID, sessionID string) (*protocol.SessionInfo, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("missing required session_id: call init_workspace first to allocate a session")
	}
	sess, err := b.store.GetSessionForUser(ctx, sessionID, userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errors.New("invalid session_id: not found for current user (call init_workspace to start a session)")
	}
	if err != nil {
		return nil, err
	}
	switch sess.State {
	case "active":
	case "sleeping", "reaping":
		if sess, err = b.wakeSession(ctx, userID, sess.ID); err != nil {
			return nil, err
		}
	case "reaped":
		return nil, fmt.Errorf("this session was a temporary sandbox and expired after %s without activity; its files are gone. Start a new session with init_workspace", b.cfg.IdleTTL)
	default:
		return nil, errors.New("this session has ended (in Tether, or because its handoff moved to another chat): call init_workspace to start a new session")
	}
	if sess.TargetKind == protocol.TargetHost && !b.hosts.IsOnline(sess.Target) {
		name := sess.Target
		if h, err := b.store.GetHostByID(ctx, sess.Target); err == nil {
			name = h.Name
		}
		return nil, fmt.Errorf("%s is offline: ask the user to open the Tether desktop app on it, then retry", name)
	}
	_ = b.store.TouchSession(ctx, sessionID, time.Now().UTC())
	return sess, nil
}

// wakeSession gives a sleeping sandbox session a container again: the one another session
// still shares, or a fresh one on the same saved workspace.
func (b *Broker) wakeSession(ctx context.Context, userID, sessionID string) (*protocol.SessionInfo, error) {
	b.wakeMu.Lock()
	defer b.wakeMu.Unlock()
	sess, err := b.store.GetSessionForUser(ctx, sessionID, userID)
	if err != nil {
		return nil, err
	}
	if sess.State == "active" {
		return sess, nil
	}
	if sess.State == "reaping" {
		return nil, fmt.Errorf("session %q is going to sleep; retry in a few seconds", sessionID)
	}
	if b.sandbox == nil {
		return nil, errors.New("sandbox runtime is not available on this broker")
	}
	containerID := sess.ContainerID
	image := sess.Image
	fresh := true
	if n, err := b.store.CountOtherActiveSessionsOnContainer(ctx, containerID, sess.ID); err == nil && n > 0 && containerID != "" {
		fresh = false
	} else {
		user, err := b.store.GetUserByID(ctx, userID)
		if err != nil {
			return nil, err
		}
		spawned, err := b.sandbox.Spawn(ctx, sandbox.SpawnOptions{
			SessionID:           sess.ID,
			UserID:              userID,
			Workspace:           sess.WorkspaceName,
			DefaultConfigHostID: b.approvedDefaultConfigHostID(ctx, userID, user.DefaultConfigHostID),
		})
		if err != nil {
			slog.Error("failed to wake sandbox", "session_id", sess.ID, "user_id", userID, "workspace", sess.WorkspaceName, "err", err)
			return nil, fmt.Errorf("wake sandbox: %w", err)
		}
		containerID = spawned.ContainerID
		image = spawned.Image
	}
	now := time.Now().UTC()
	if err := b.store.WakeSession(ctx, sess.ID, containerID, image, now); err != nil {
		return nil, err
	}
	sess.ContainerID, sess.Image, sess.State, sess.LastActiveAt = containerID, image, "active", now
	b.events.Publish(userID, protocol.UIStreamEvent{Type: "session_updated", SessionID: sess.ID, Payload: *sess, Timestamp: now})
	note := "The sandbox was asleep and has restarted: files in /workspace are unchanged, but installed system packages, files outside /workspace, and background processes were reset."
	if fresh {
		if setup := b.runWorkspaceSetup(ctx, userID, sess); setup != "" {
			note += " " + setup
		}
	}
	b.events.Enqueue(protocol.SessionEvent{SessionID: sess.ID, UserID: userID, Kind: "sandbox_woke", Title: "Sandbox restarted", Body: note})
	return sess, nil
}

const workspaceSetupScript = ".tether/setup.sh"

// runWorkspaceSetup starts the workspace's setup script as a background task when one exists
// and returns a sentence for the agent about it.
func (b *Broker) runWorkspaceSetup(ctx context.Context, userID string, sess *protocol.SessionInfo) string {
	if !sess.Persistent {
		return ""
	}
	out, err := b.sandbox.RunCommand(ctx, userID, sess.ContainerID, sess.Workspace, protocol.RunCommandParams{SessionID: sess.ID, Command: "test -f " + workspaceSetupScript})
	if err != nil || !strings.Contains(out, "exit=0") {
		return ""
	}
	started, err := b.sandbox.ManageTask(ctx, userID, sess.ContainerID, sess.Workspace, protocol.ManageTaskParams{
		SessionID: sess.ID, Action: "start", Command: "sh " + workspaceSetupScript,
	})
	if err != nil {
		return "Starting /workspace/" + workspaceSetupScript + " failed: " + err.Error()
	}
	var task struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(started), &task)
	return fmt.Sprintf("Started /workspace/%s as background task %s; wait for it (manage_task poll) before relying on what it installs.", workspaceSetupScript, task.ID)
}

func (b *Broker) callHostToolResponse(ctx context.Context, hostID, sessionID, workspace, tool string, params any) (protocol.ToolResponse, error) {
	var rawParams json.RawMessage
	if params != nil {
		data, err := json.Marshal(params)
		if err != nil {
			return protocol.ToolResponse{}, fmt.Errorf("marshal host tool params: %w", err)
		}
		rawParams = data
	}
	return b.hosts.CallToolResponse(ctx, hostID, protocol.ToolRequest{
		SessionID: sessionID,
		Workspace: workspace,
		Tool:      tool,
		Params:    rawParams,
	})
}

func (b *Broker) callHostTool(ctx context.Context, hostID, sessionID, workspace, tool string, params any) (string, error) {
	resp, err := b.callHostToolResponse(ctx, hostID, sessionID, workspace, tool, params)
	if err != nil {
		return "", err
	}
	return resp.Output, nil
}

func (b *Broker) ViewFile(ctx context.Context, userID string, p protocol.ViewFileParams) (string, *protocol.Image, error) {
	sess, err := b.requireActiveSession(ctx, userID, p.SessionID)
	if err != nil {
		return "", nil, err
	}
	switch sess.TargetKind {
	case protocol.TargetSandbox:
		return b.sandbox.ViewFile(ctx, sess.ContainerID, sess.Workspace, p)
	case protocol.TargetHost:
		if p.StartLine < 0 {
			if err := b.requireHostMinVersion(sess.Target, "0.2.0", "view_file start_line<0"); err != nil {
				return "", nil, err
			}
		}
		resp, err := b.callHostToolResponse(ctx, sess.Target, sess.ID, sess.Workspace, "view_file", p)
		if err != nil {
			return "", nil, err
		}
		return resp.Output, resp.Image, nil
	default:
		return "", nil, fmt.Errorf("unsupported target kind %q", sess.TargetKind)
	}
}

func (b *Broker) SearchFiles(ctx context.Context, userID string, p protocol.SearchFilesParams) (string, error) {
	sess, err := b.requireActiveSession(ctx, userID, p.SessionID)
	if err != nil {
		return "", err
	}
	switch sess.TargetKind {
	case protocol.TargetSandbox:
		return b.sandbox.SearchFiles(ctx, sess.ContainerID, sess.Workspace, p)
	case protocol.TargetHost:
		if err := b.requireHostMinVersion(sess.Target, "0.3.0", "search_files"); err != nil {
			return "", err
		}
		return b.callHostTool(ctx, sess.Target, sess.ID, sess.Workspace, "search_files", p)
	default:
		return "", fmt.Errorf("unsupported target kind %q", sess.TargetKind)
	}
}

func (b *Broker) CreateFile(ctx context.Context, userID string, p protocol.CreateFileParams) (string, error) {
	sess, err := b.requireActiveSession(ctx, userID, p.SessionID)
	if err != nil {
		return "", err
	}
	if filepath.Base(p.Path) == protocol.HandoffResponseFile {
		if hof, err := b.store.GetHandoffClaimedBy(ctx, userID, sess.ID); err == nil && hof.ExpectResponse && hof.Response == "" {
			return b.deliverHandoffResponse(ctx, userID, sess, hof, p.Content)
		}
	}
	var resp protocol.ToolResponse
	switch sess.TargetKind {
	case protocol.TargetSandbox:
		resp, err = b.sandbox.CreateFile(ctx, sess.ContainerID, sess.Workspace, p)
	case protocol.TargetHost:
		resp, err = b.callHostToolResponse(ctx, sess.Target, sess.ID, sess.Workspace, "create_file", p)
	default:
		return "", fmt.Errorf("unsupported target kind %q", sess.TargetKind)
	}
	if err != nil {
		return "", err
	}
	b.recordFileBaselines(ctx, userID, sess, resp.Baselines)
	return resp.Output, nil
}

func (b *Broker) EditFile(ctx context.Context, userID string, p protocol.EditFileParams) (string, error) {
	out, _, err := b.EditFileDetailed(ctx, userID, p)
	return out, err
}

// EditFileDetailed executes edit_file and returns both the LLM-facing output (spilled at 10 KiB)
// and an optional unspilled UI diff output (up to 64 KiB) for ToolCallLog storage.
func (b *Broker) EditFileDetailed(ctx context.Context, userID string, p protocol.EditFileParams) (string, string, error) {
	sess, err := b.requireActiveSession(ctx, userID, p.SessionID)
	if err != nil {
		return "", "", err
	}
	var resp protocol.ToolResponse
	switch sess.TargetKind {
	case protocol.TargetSandbox:
		resp, err = b.sandbox.EditFile(ctx, sess.ContainerID, sess.Workspace, p)
	case protocol.TargetHost:
		if len(p.Files) > 0 || p.Delete || strings.TrimSpace(p.MoveTo) != "" {
			if err := b.requireHostMinVersion(sess.Target, "0.3.0", "edit_file batch/delete/move"); err != nil {
				return "", "", err
			}
		} else if len(p.Edits) > 0 {
			if err := b.requireHostMinVersion(sess.Target, "0.2.0", "edit_file edits"); err != nil {
				return "", "", err
			}
		}
		resp, err = b.callHostToolResponse(ctx, sess.Target, sess.ID, sess.Workspace, "edit_file", p)
	default:
		return "", "", fmt.Errorf("unsupported target kind %q", sess.TargetKind)
	}
	if err != nil {
		return "", "", err
	}
	b.recordFileBaselines(ctx, userID, sess, resp.Baselines)
	return resp.Output, resp.UIOutput, nil
}

func (b *Broker) approvedDefaultConfigHostID(ctx context.Context, userID, hostID string) string {
	hostID = strings.TrimSpace(hostID)
	if hostID == "" || b.store == nil {
		return ""
	}
	h, err := b.store.GetHostByID(ctx, hostID)
	if err != nil || h.UserID != userID || h.Status != "approved" {
		return ""
	}
	return hostID
}

func normalizeBaselinePath(workspace, rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return ""
	}
	ws := strings.TrimSpace(workspace)
	pSlash := strings.ReplaceAll(p, "\\", "/")
	wsSlash := strings.TrimRight(strings.ReplaceAll(ws, "\\", "/"), "/")
	if wsSlash != "" && strings.HasPrefix(pSlash, wsSlash+"/") {
		pSlash = strings.TrimPrefix(pSlash, wsSlash+"/")
	}
	cleaned := path.Clean(pSlash)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func (b *Broker) recordFileBaselines(ctx context.Context, userID string, sess *protocol.SessionInfo, baselines []protocol.FileChangeBaseline) {
	if b.store == nil || sess == nil || len(baselines) == 0 {
		return
	}
	now := time.Now().UTC()
	for _, bl := range baselines {
		normPath := normalizeBaselinePath(sess.Workspace, bl.Path)
		if normPath == "" {
			continue
		}
		skipped := bl.Skipped || len(bl.Content) > store.MaxBaselineBytes
		var content []byte
		if !skipped {
			content = bl.Content
		}
		rec := store.FileBaseline{
			SessionID:       sess.ID,
			Path:            normPath,
			UserID:          userID,
			Existed:         bl.Existed,
			Content:         content,
			Mode:            bl.Mode,
			LastAfterSHA256: bl.AfterSHA256,
			Skipped:         skipped,
			LinkedPath:      normalizeBaselinePath(sess.Workspace, bl.LinkedPath),
			CreatedAt:       now,
		}
		meta, storedSkipped, err := b.store.UpsertFileBaseline(context.WithoutCancel(ctx), rec)
		if err != nil {
			slog.Warn("persist file baseline", "session_id", sess.ID, "path", normPath, "err", err)
			continue
		}
		if storedSkipped {
			continue
		}
		b.events.Publish(userID, protocol.UIStreamEvent{
			Type:      "baseline_updated",
			SessionID: sess.ID,
			Payload:   meta,
			Timestamp: now,
		})
	}
}

func (b *Broker) publishApprovalResolved(rec safety.PendingApproval) {
	b.events.Publish(rec.UserID, protocol.UIStreamEvent{
		Type:      "approval_resolved",
		SessionID: rec.SessionID,
		Payload:   rec,
		Timestamp: time.Now().UTC(),
	})
}

func (b *Broker) cancelSessionApprovals(userID, sessionID string) {
	for _, rec := range b.approvals.CancelSession(userID, sessionID) {
		b.publishApprovalResolved(rec)
	}
}

func (b *Broker) checkCommandApproval(ctx context.Context, userID string, sess *protocol.SessionInfo, cwd, command string) error {
	if strings.TrimSpace(cwd) == "" {
		cwd = sess.Workspace
	}
	key := safety.NewApprovalKey(userID, sess.ID, sess.Target, cwd, command)
	for _, stale := range b.approvals.CancelDetachedForSession(userID, sess.ID, key) {
		b.publishApprovalResolved(stale)
	}

	match, hit := safety.CheckCommand(command)
	if !hit {
		return nil
	}
	if b.approvals.ConsumeApproved(key) {
		return nil
	}

	rec, ch := b.approvals.Request(key, command, match)
	b.events.Publish(userID, protocol.UIStreamEvent{
		Type:      "approval_requested",
		SessionID: sess.ID,
		Payload:   rec,
		Timestamp: time.Now().UTC(),
	})
	if b.hosts != nil {
		b.hosts.PushDesktopNotify(userID, protocol.DesktopNotifyPayload{
			SessionID: sess.ID,
			Title:     "Command approval required",
			Body:      fmt.Sprintf("%s: %s", match.Reason, truncateRunes(command, 120)),
			Level:     "attention",
		})
	}

	waitTimeout := b.approvalWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = defaultApprovalWaitTimeout
	}
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	select {
	case status, ok := <-ch:
		if !ok {
			return fmt.Errorf("command approval expired (id=%s, reason: %s). Re-run the command to request approval again.", rec.ID, match.Reason)
		}
		if status == safety.StatusApproved {
			if b.approvals.ConsumeApproved(key) {
				return nil
			}
			return fmt.Errorf("command approval was already consumed or expired (id=%s)", rec.ID)
		}
		if status == safety.StatusDenied {
			return errors.New("command denied by user in Tether")
		}
		return fmt.Errorf("command requires approval in Tether (id=%s, reason: %s). Ask the user to approve it in Tether, then re-run the identical command.", rec.ID, match.Reason)
	case <-ctx.Done():
		if canceled, ok := b.approvals.CancelWaiter(rec.ID, ch); ok && canceled != nil {
			b.publishApprovalResolved(*canceled)
		}
		return ctx.Err()
	case <-timer.C:
		b.approvals.Unwait(rec.ID, ch)
		return fmt.Errorf("command requires approval in Tether (id=%s, reason: %s). Ask the user to approve it in Tether, then re-run the identical command.", rec.ID, match.Reason)
	}
}

func (b *Broker) RunCommand(ctx context.Context, userID string, p protocol.RunCommandParams) (string, error) {
	sess, err := b.requireActiveSession(ctx, userID, p.SessionID)
	if err != nil {
		return "", err
	}
	cwd := strings.TrimSpace(p.Cwd)
	if cwd == "" {
		cwd = sess.Workspace
	}
	if err := b.checkCommandApproval(ctx, userID, sess, cwd, p.Command); err != nil {
		return "", err
	}
	switch sess.TargetKind {
	case protocol.TargetSandbox:
		return b.sandbox.RunCommand(ctx, userID, sess.ContainerID, sess.Workspace, p)
	case protocol.TargetHost:
		return b.callHostTool(ctx, sess.Target, sess.ID, sess.Workspace, "run_command", p)
	default:
		return "", fmt.Errorf("unsupported target kind %q", sess.TargetKind)
	}
}

func (b *Broker) ReadSkill(ctx context.Context, userID string, p protocol.ReadSkillParams) (string, error) {
	sess, err := b.requireActiveSession(ctx, userID, p.SessionID)
	if err != nil {
		return "", err
	}
	var out string
	switch sess.TargetKind {
	case protocol.TargetSandbox:
		out, err = b.sandbox.ReadSkill(ctx, sess.ContainerID, sess.Workspace, p.Name)
	case protocol.TargetHost:
		out, err = b.callHostTool(ctx, sess.Target, sess.ID, sess.Workspace, "read_skill", p)
	default:
		return "", fmt.Errorf("unsupported target kind %q", sess.TargetKind)
	}
	return out, err
}

func (b *Broker) ManageTask(ctx context.Context, userID string, p protocol.ManageTaskParams) (out string, err error) {
	sess, err := b.requireActiveSession(ctx, userID, p.SessionID)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(strings.TrimSpace(p.Action)) {
	case "start":
		cwd := strings.TrimSpace(p.Cwd)
		if cwd == "" {
			cwd = sess.Workspace
		}
		if err := b.checkCommandApproval(ctx, userID, sess, cwd, p.Command); err != nil {
			return "", err
		}
	case "send_input":
		// Check the unfinished line plus this chunk so a command can't be split across calls.
		inputKey := sess.ID + "\x00" + p.TaskID
		b.inputMu.Lock()
		line := b.partialInput[inputKey] + p.Input
		b.inputMu.Unlock()
		if err := b.checkCommandApproval(ctx, userID, sess, sess.Workspace, line); err != nil {
			return "", err
		}
		defer func() {
			if err != nil {
				return
			}
			rest := line[strings.LastIndexByte(line, '\n')+1:]
			if len(rest) > maxPartialInput {
				rest = rest[len(rest)-maxPartialInput:]
			}
			b.inputMu.Lock()
			defer b.inputMu.Unlock()
			if rest == "" {
				delete(b.partialInput, inputKey)
				return
			}
			if b.partialInput == nil {
				b.partialInput = make(map[string]string)
			}
			b.partialInput[inputKey] = rest
		}()
	}
	switch sess.TargetKind {
	case protocol.TargetSandbox:
		return b.sandbox.ManageTask(ctx, userID, sess.ContainerID, sess.Workspace, p)
	case protocol.TargetHost:
		if p.WaitMs > 0 || p.IdleMs > 0 {
			if err := b.requireHostMinVersion(sess.Target, "0.2.0", "manage_task wait_ms"); err != nil {
				return "", err
			}
		}
		return b.callHostTool(ctx, sess.Target, sess.ID, sess.Workspace, "manage_task", p)
	default:
		return "", fmt.Errorf("unsupported target kind %q", sess.TargetKind)
	}
}

// CheckEvents drains and returns queued async events for sessionID, optionally long-polling up to wait_ms.
func (b *Broker) CheckEvents(ctx context.Context, userID string, p protocol.CheckEventsParams) (string, error) {
	sess, err := b.requireActiveSession(ctx, userID, p.SessionID)
	if err != nil {
		return "", err
	}
	wait, idle := protocol.ClampEventWait(p.WaitMs, p.IdleMs)
	start := time.Now()
	events, timedOut := b.events.WaitAndDrain(ctx, sess.ID, wait, idle)
	if ctx.Err() != nil {
		if len(events) > 0 {
			b.events.Requeue(sess.ID, events)
		}
		return "", ctx.Err()
	}
	if events == nil {
		events = []protocol.SessionEvent{}
	}
	payload := map[string]any{
		"session_id": sess.ID,
		"count":      len(events),
		"events":     events,
	}
	if wait > 0 {
		payload["waited_ms"] = time.Since(start).Milliseconds()
		payload["timed_out"] = timedOut
	}
	out, _ := json.MarshalIndent(payload, "", "  ")
	return string(out), nil
}

func validatePlanSteps(raw []protocol.PlanStep) ([]protocol.PlanStep, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > protocol.MaxPlanSteps {
		return nil, fmt.Errorf("steps accepts at most %d items, got %d", protocol.MaxPlanSteps, len(raw))
	}
	out := make([]protocol.PlanStep, 0, len(raw))
	for i, s := range raw {
		title := strings.TrimSpace(s.Title)
		if title == "" {
			return nil, fmt.Errorf("steps[%d].title must not be empty", i)
		}
		status := strings.ToLower(strings.TrimSpace(s.Status))
		switch status {
		case "pending", "in_progress", "done", "skipped":
		default:
			return nil, fmt.Errorf("steps[%d].status %q is invalid (use pending, in_progress, done, or skipped)", i, s.Status)
		}
		out = append(out, protocol.PlanStep{Title: title, Status: status})
	}
	return out, nil
}

func (b *Broker) latestSessionPlan(ctx context.Context, userID, sessionID string) []protocol.PlanStep {
	if b.store == nil || userID == "" || sessionID == "" {
		return nil
	}
	recent, err := b.store.ListRecentToolCallsByName(ctx, userID, sessionID, "notify_user", 20)
	if err != nil {
		return nil
	}
	for _, tc := range recent {
		var args struct {
			Steps []protocol.PlanStep `json:"steps"`
		}
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err == nil && len(args.Steps) > 0 {
			if valid, vErr := validatePlanSteps(args.Steps); vErr == nil && len(valid) > 0 {
				return valid
			}
		}
	}
	return nil
}

// NotifyUser publishes an explicit agent->UI checkpoint, summary, plan update, or attention alert.
func (b *Broker) NotifyUser(ctx context.Context, userID string, p protocol.NotifyUserParams) (*protocol.UserNotification, error) {
	sess, err := b.requireActiveSession(ctx, userID, p.SessionID)
	if err != nil {
		return nil, err
	}
	msg := strings.TrimSpace(p.Message)
	steps, err := validatePlanSteps(p.Steps)
	if err != nil {
		return nil, err
	}
	if msg == "" && len(steps) == 0 {
		return nil, errors.New("message or steps is required for notify_user")
	}
	level := strings.ToLower(strings.TrimSpace(p.Level))
	switch level {
	case "info", "done", "attention":
	case "":
		if p.BlockedOnUser {
			level = "attention"
		} else {
			level = "info"
		}
	default:
		return nil, fmt.Errorf("invalid level %q (use info, done, or attention)", p.Level)
	}
	if msg == "" && (p.BlockedOnUser || level != "info") {
		return nil, errors.New("message is required when blocked_on_user is true or level is not 'info'")
	}
	var paths []string
	for _, raw := range p.PathsToReview {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			paths = append(paths, trimmed)
		}
	}
	notif := protocol.UserNotification{
		ID:            "ntf_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		SessionID:     sess.ID,
		UserID:        userID,
		Message:       msg,
		Level:         level,
		PathsToReview: paths,
		BlockedOnUser: p.BlockedOnUser,
		Steps:         steps,
		CreatedAt:     time.Now().UTC(),
	}
	b.events.Publish(userID, protocol.UIStreamEvent{
		Type:      "user_notification",
		SessionID: sess.ID,
		Payload:   notif,
		Timestamp: notif.CreatedAt,
	})
	if level != "info" || p.BlockedOnUser {
		title := "Gemini finished"
		if level == "attention" || p.BlockedOnUser {
			title = "Gemini needs your input"
		}
		body := msg
		if body == "" {
			body = "Plan updated"
		}
		b.hosts.PushDesktopNotify(userID, protocol.DesktopNotifyPayload{SessionID: sess.ID, Title: title, Body: body, Level: level})
	}
	return &notif, nil
}

const handoffTTL = 30 * 24 * time.Hour

// CreateHandoff persists a handoff to a new chat and pushes its card to the UI.
func (b *Broker) CreateHandoff(ctx context.Context, userID string, p protocol.CreateHandoffParams) (*protocol.HandoffCard, error) {
	sess, err := b.requireActiveSession(ctx, userID, p.SessionID)
	if err != nil {
		return nil, err
	}
	card := protocol.HandoffCard{
		ID:             "hof_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		SessionID:      sess.ID,
		UserID:         userID,
		Title:          strings.TrimSpace(p.Title),
		Summary:        strings.TrimSpace(p.Summary),
		Instructions:   strings.TrimSpace(p.Instructions),
		ExpectResponse: p.ExpectResponse,
		CreatedAt:      time.Now().UTC(),
	}
	if card.Title == "" || card.Instructions == "" {
		return nil, errors.New("title and instructions are required for create_handoff")
	}
	card.Prompt = protocol.HandoffPrompt(card.ID, card.Title)
	if err := b.store.CreateHandoff(ctx, card, card.CreatedAt.Add(handoffTTL)); err != nil {
		return nil, fmt.Errorf("save handoff: %w", err)
	}
	b.publishHandoff(userID, card)
	return &card, nil
}

func (b *Broker) publishHandoff(userID string, card protocol.HandoffCard) {
	b.events.Publish(userID, protocol.UIStreamEvent{
		Type:      "handoff",
		SessionID: card.SessionID,
		Payload:   card,
		Timestamp: time.Now().UTC(),
	})
}

// deliverHandoffResponse stores a subtask's result, queues it for the parent session, and ends the subtask session.
func (b *Broker) deliverHandoffResponse(ctx context.Context, userID string, sess *protocol.SessionInfo, hof *protocol.HandoffCard, content string) (string, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return "", errors.New("the handoff response is empty: put your result in content")
	}
	now := time.Now().UTC()
	if err := b.store.SetHandoffResponse(ctx, hof.ID, content, now); err != nil {
		return "", fmt.Errorf("save handoff response: %w", err)
	}
	hof.Response, hof.RespondedAt = content, &now
	b.publishHandoff(userID, *hof)
	b.events.Enqueue(protocol.SessionEvent{
		SessionID: hof.SessionID,
		UserID:    userID,
		Kind:      "handoff_response",
		Title:     "Handoff finished: " + hof.Title,
		Body:      content,
		Meta:      map[string]any{"handoff_id": hof.ID, "session_id": sess.ID},
	})
	if _, err := b.CloseSession(ctx, userID, sess.ID); err != nil {
		slog.Warn("close answered handoff session", "session_id", sess.ID, "err", err)
	}
	return "Response delivered to the parent session. This session has ended; no further tool calls are needed.", nil
}

// IsActiveSessionForUser reports whether sessionID exists, is active, and belongs to userID.
func (b *Broker) IsActiveSessionForUser(ctx context.Context, userID, sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || userID == "" || b.store == nil {
		return false
	}
	sess, err := b.store.GetSessionForUser(ctx, sessionID, userID)
	return err == nil && sess.State == "active"
}

// PublishRunningToolCall records an in-flight tool call in memory and broadcasts it to UI streams.
func (b *Broker) PublishRunningToolCall(log protocol.ToolCallLog) {
	if log.ID == "" {
		log.ID = "tc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	if log.CreatedAt.IsZero() {
		log.CreatedAt = time.Now().UTC()
	}
	log.Running = true
	b.runningMu.Lock()
	if b.runningCalls == nil {
		b.runningCalls = make(map[string]map[string]protocol.ToolCallLog)
	}
	if b.runningCalls[log.SessionID] == nil {
		b.runningCalls[log.SessionID] = make(map[string]protocol.ToolCallLog)
	}
	b.runningCalls[log.SessionID][log.ID] = log
	b.runningMu.Unlock()

	b.events.Publish(log.UserID, protocol.UIStreamEvent{
		Type:      "tool_call",
		SessionID: log.SessionID,
		Payload:   log,
		Timestamp: time.Now().UTC(),
	})
}

// ClearRunningToolCall removes an in-flight tool call from memory once it completes or aborts.
func (b *Broker) ClearRunningToolCall(sessionID, callID string) {
	b.runningMu.Lock()
	if m := b.runningCalls[sessionID]; m != nil {
		delete(m, callID)
		if len(m) == 0 {
			delete(b.runningCalls, sessionID)
		}
	}
	b.runningMu.Unlock()
}

// RunningToolCalls returns a sorted snapshot of active in-flight tool calls for sessionID.
func (b *Broker) RunningToolCalls(sessionID string) []protocol.ToolCallLog {
	b.runningMu.Lock()
	m := b.runningCalls[sessionID]
	if len(m) == 0 {
		b.runningMu.Unlock()
		return nil
	}
	out := make([]protocol.ToolCallLog, 0, len(m))
	for _, log := range m {
		out = append(out, log)
	}
	b.runningMu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// RecordToolCall persists a tool call log and broadcasts it to connected UI streams.
func (b *Broker) RecordToolCall(ctx context.Context, log protocol.ToolCallLog) {
	if log.ID == "" {
		log.ID = "tc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	if log.CreatedAt.IsZero() {
		log.CreatedAt = time.Now().UTC()
	}
	// Truncate stored output only if extraordinarily huge (>64 KiB) to keep SQLite snappy.
	const maxStoredOutput = 64 * 1024
	if len(log.Output) > maxStoredOutput {
		log.Output = fileops.TrimUTF8End(log.Output, maxStoredOutput) + "\n... [log truncated for UI storage]"
	}
	_ = b.store.RecordToolCall(ctx, log)
	b.events.Publish(log.UserID, protocol.UIStreamEvent{
		Type:      "tool_call",
		SessionID: log.SessionID,
		Payload:   log,
		Timestamp: log.CreatedAt,
	})
}

// DrainPiggybackEvents atomically drains queued events for a session after verifying user ownership.
func (b *Broker) DrainPiggybackEvents(ctx context.Context, userID, sessionID string) []protocol.SessionEvent {
	if sessionID == "" || userID == "" {
		return nil
	}
	sess, err := b.store.GetSessionForUser(ctx, sessionID, userID)
	if err != nil || sess.State != "active" {
		return nil
	}
	return b.events.Drain(sessionID)
}

// workspaceSlug turns how people and LLMs name projects ("My Project", "/workspace/my-project")
// into a saved-workspace name; it returns "" when nothing usable is left.
func workspaceSlug(raw string) string {
	name := strings.TrimSpace(raw)
	name = strings.Trim(strings.TrimPrefix(name, "/workspace"), "/")
	var sb strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '.' {
			sb.WriteRune(r)
			dash = false
		} else if !dash && sb.Len() > 0 {
			sb.WriteRune('-')
			dash = true
		}
	}
	slug := strings.Trim(sb.String(), "-.")
	if len(slug) > 64 {
		slug = strings.Trim(slug[:64], "-.")
	}
	return slug
}

// uniqueWorkspaceName returns base (or "session") with a numeric suffix if a workspace of that name exists.
func (b *Broker) uniqueWorkspaceName(userID, base string) string {
	if base == "" {
		base = "session"
	}
	taken := map[string]bool{}
	if list, err := b.ListUserWorkspaces(userID); err == nil {
		for _, w := range list {
			taken[w.Name] = true
		}
	}
	if len(base) > 60 {
		base = base[:60]
	}
	name := base
	for i := 2; taken[name]; i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

func truncateRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

// requireHostMinVersion verifies that an online host reports at least minVer before invoking
// a feature introduced in that version.
func (b *Broker) requireHostMinVersion(hostID, minVer, feature string) error {
	if b.cfg.Standalone {
		return nil
	}
	v := ""
	if b.hosts != nil {
		v = b.hosts.HostVersion(hostID)
	}
	if (v != "" && v == version.Version) || hostVersionAtLeast(v, minVer) {
		return nil
	}
	if v == "" {
		return fmt.Errorf("%s requires tether-host %s or newer (connected host did not report a version; please update tether-host)", feature, minVer)
	}
	return fmt.Errorf("%s requires tether-host %s or newer (connected host is %s; please update tether-host)", feature, minVer, v)
}

func hostVersionAtLeast(hostVer, minVer string) bool {
	hv := strings.TrimSuffix(strings.TrimSpace(hostVer), "-dirty")
	mv := strings.TrimSpace(minVer)
	if hv == "" {
		return false
	}
	if hv == "dev" || mv == "" {
		return true
	}
	hMaj, hMin, hPat, hPre, ok1 := parseSemver(hv)
	mMaj, mMin, mPat, mPre, ok2 := parseSemver(mv)
	if !ok1 || !ok2 {
		return false
	}
	if hMaj != mMaj {
		return hMaj > mMaj
	}
	if hMin != mMin {
		return hMin > mMin
	}
	if hPat != mPat {
		return hPat > mPat
	}
	if hPre == "" {
		return true
	}
	if mPre == "" {
		return isGitDescribePostRelease(hPre)
	}
	return hPre >= mPre
}

func isGitDescribePostRelease(pre string) bool {
	if idx := strings.Index(pre, "-g"); idx > 0 {
		if n, err := strconv.Atoi(pre[:idx]); err == nil && n > 0 {
			return true
		}
	}
	return false
}

func parseSemver(raw string) (maj, min, pat int, pre string, ok bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return 0, 0, 0, "", false
	}
	var err error
	if maj, err = strconv.Atoi(parts[0]); err != nil || maj < 0 {
		return 0, 0, 0, "", false
	}
	if min, err = strconv.Atoi(parts[1]); err != nil || min < 0 {
		return 0, 0, 0, "", false
	}
	if pat, err = strconv.Atoi(parts[2]); err != nil || pat < 0 {
		return 0, 0, 0, "", false
	}
	return maj, min, pat, pre, true
}
