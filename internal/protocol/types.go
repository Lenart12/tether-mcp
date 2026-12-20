package protocol

import (
	"fmt"
	"strings"
	"time"
)

// TargetKind identifies the execution backend for a session.
type TargetKind string

const (
	TargetSandbox TargetKind = "sandbox"
	TargetHost    TargetKind = "host"
)

// WorkspaceInfo describes an available or persistent workspace on a target.
type WorkspaceInfo struct {
	Name       string     `json:"name"`
	Path       string     `json:"path"`
	Persistent bool       `json:"persistent"`
	UpdatedAt  *time.Time `json:"updated_at,omitempty"`
	FileCount  int        `json:"file_count,omitempty"`
	// Scanned marks a host folder listed only because it sits in a shared folder; it isn't a
	// registered project, so it can't be removed from the list.
	Scanned bool `json:"scanned,omitempty"`
}

// WorkspaceFileEntry describes a file or directory inside a workspace.
type WorkspaceFileEntry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

// TargetInfo describes an available execution target returned during discovery.
type TargetInfo struct {
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	Kind             TargetKind      `json:"kind"`
	Online           bool            `json:"online"`
	OS               string          `json:"os,omitempty"`
	Arch             string          `json:"arch,omitempty"`
	DefaultWorkspace string          `json:"default_workspace"`
	Workspaces       []WorkspaceInfo `json:"workspaces,omitempty"`
	LastSeen         *time.Time      `json:"last_seen,omitempty"`
}

// SkillSummary is a 1-line index entry for a SKILL.md.
type SkillSummary struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Path        string `json:"path"`
}

// RuleDoc holds a loaded AGENTS.md, GEMINI.md, or rules/*.md file.
type RuleDoc struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// WorkspaceSnapshot is returned when init_workspace activates a session.
type WorkspaceSnapshot struct {
	SessionID       string         `json:"session_id"`
	ParentSessionID string         `json:"parent_session_id,omitempty"`
	Title           string         `json:"title,omitempty"`
	Handoff         *HandoffBrief  `json:"handoff,omitempty"`
	Target          string         `json:"target"`
	TargetKind      TargetKind     `json:"target_kind"`
	Workspace       string         `json:"workspace"`
	WorkspaceName   string         `json:"workspace_name,omitempty"`
	Persistent      bool           `json:"persistent,omitempty"`
	Image           string         `json:"image,omitempty"`
	IdleTTLSeconds  int            `json:"idle_ttl_seconds"`
	Storage         string         `json:"storage,omitempty"`
	Guide           []string       `json:"guide,omitempty"`
	GitBranch       string         `json:"git_branch,omitempty"`
	GitStatus       string         `json:"git_status,omitempty"`
	FilesTopLevel   []string       `json:"files_top_level,omitempty"`
	Rules           []RuleDoc      `json:"rules,omitempty"`
	Skills          []SkillSummary `json:"skills,omitempty"`
}

// DiscoveryResult is returned when init_workspace is called with no target.
type DiscoveryResult struct {
	Message string       `json:"message"`
	Targets []TargetInfo `json:"targets"`
}

// SessionInfo tracks an active or reaped broker session.
type SessionInfo struct {
	ID              string     `json:"id"`
	ParentSessionID string     `json:"parent_session_id,omitempty"`
	Title           string     `json:"title,omitempty"`
	UserID          string     `json:"user_id"`
	Target          string     `json:"target"`
	TargetKind      TargetKind `json:"target_kind"`
	Workspace       string     `json:"workspace"`
	WorkspaceName   string     `json:"workspace_name,omitempty"`
	Persistent      bool       `json:"persistent,omitempty"`
	ContainerID     string     `json:"container_id,omitempty"`
	Image           string     `json:"image,omitempty"`
	State           string     `json:"state"` // active | closed | reaped
	CreatedAt       time.Time  `json:"created_at"`
	LastActiveAt    time.Time  `json:"last_active_at"`
}

// ViewFileParams are inputs for view_file.
type ViewFileParams struct {
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
}

// CreateFileParams are inputs for create_file.
type CreateFileParams struct {
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
	Content   string `json:"content"`
	Overwrite bool   `json:"overwrite,omitempty"`
}

// EditHunk represents a single search-and-replace operation inside edit_file.
type EditHunk struct {
	OldText    string `json:"old_text"`
	NewText    string `json:"new_text"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

// EditFileParams are inputs for edit_file.
type EditFileParams struct {
	SessionID  string           `json:"session_id,omitempty"`
	Path       string           `json:"path,omitempty"`
	OldText    string           `json:"old_text,omitempty"`
	NewText    string           `json:"new_text,omitempty"`
	ReplaceAll bool             `json:"replace_all,omitempty"`
	Edits      []EditHunk       `json:"edits,omitempty"`
	Files      []EditFileParams `json:"files,omitempty"`
	Delete     bool             `json:"delete,omitempty"`
	MoveTo     string           `json:"move_to,omitempty"`
}

// SearchFilesParams are inputs for search_files.
type SearchFilesParams struct {
	SessionID  string `json:"session_id"`
	Path       string `json:"path,omitempty"`
	Pattern    string `json:"pattern,omitempty"`
	Glob       string `json:"glob,omitempty"`
	MaxResults int    `json:"max_results,omitempty"`
}

// RunCommandParams are inputs for run_command.
type RunCommandParams struct {
	SessionID string `json:"session_id"`
	Command   string `json:"command"`
	Cwd       string `json:"cwd,omitempty"`
	Timeout   int    `json:"timeout,omitempty"`
}

const (
	DefaultRunCommandWait = 30 * time.Second
	MaxRunCommandWait     = 45 * time.Second
)

// ClampRunCommandWait returns the blocking wait window before run_command promotes
// a still-running command into a background task (default 30s, max 45s to stay under
// the ~60s MCP client call deadline).
func ClampRunCommandWait(timeoutSec int) time.Duration {
	if timeoutSec <= 0 {
		return DefaultRunCommandWait
	}
	d := time.Duration(timeoutSec) * time.Second
	if d > MaxRunCommandWait {
		return MaxRunCommandWait
	}
	return d
}

// FormatPromotedCommand formats the run_command response when a long-running command
// is automatically promoted to a background task.
func FormatPromotedCommand(task TaskInfo, waited time.Duration) string {
	elapsed := waited.Round(time.Second)
	var b strings.Builder
	fmt.Fprintf(&b, "status=backgrounded task_id=%s cwd=%s elapsed=%s\n", task.ID, task.Cwd, elapsed)
	fmt.Fprintf(&b, "Still running; promoted to background task. Use manage_task(task_id=%q) to poll, send_input, or stop.", task.ID)
	if task.Stdout != "" {
		if task.StdoutTrimmed {
			fmt.Fprintf(&b, "\n--- stdout (so far, %d bytes, trimmed) ---\n%s", task.StdoutBytes, task.Stdout)
		} else {
			fmt.Fprintf(&b, "\n--- stdout (so far, %d bytes) ---\n%s", task.StdoutBytes, task.Stdout)
		}
	}
	if task.Stderr != "" {
		if task.StderrTrimmed {
			fmt.Fprintf(&b, "\n--- stderr (so far, %d bytes, trimmed) ---\n%s", task.StderrBytes, task.Stderr)
		} else {
			fmt.Fprintf(&b, "\n--- stderr (so far, %d bytes) ---\n%s", task.StderrBytes, task.Stderr)
		}
	}
	return b.String()
}

// ReadSkillParams are inputs for read_skill.
type ReadSkillParams struct {
	SessionID string `json:"session_id"`
	Name      string `json:"name"`
}

// ManageTaskParams are inputs for manage_task (start | poll | send_input | stop | list).
type ManageTaskParams struct {
	SessionID string `json:"session_id"`
	Action    string `json:"action"` // start | poll | send_input | stop | list
	TaskID    string `json:"task_id,omitempty"`
	Command   string `json:"command,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Input     string `json:"input,omitempty"`
	TailBytes int    `json:"tail_bytes,omitempty"`
	WaitMs    int    `json:"wait_ms,omitempty"`
	IdleMs    int    `json:"idle_ms,omitempty"`
}

const (
	MaxTaskWait     = 30 * time.Second
	DefaultTaskIdle = 500 * time.Millisecond
)

// ClampTaskWait normalizes wait_ms and idle_ms for interactive manage_task waits.
// Wait is capped at MaxTaskWait (30s); when wait > 0 and idleMs <= 0, idle defaults to 500ms.
func ClampTaskWait(waitMs, idleMs int) (wait, idle time.Duration) {
	if waitMs <= 0 {
		return 0, 0
	}
	wait = time.Duration(waitMs) * time.Millisecond
	if wait > MaxTaskWait {
		wait = MaxTaskWait
	}
	if idleMs <= 0 {
		idle = DefaultTaskIdle
	} else {
		idle = time.Duration(idleMs) * time.Millisecond
	}
	if idle > wait {
		idle = wait
	}
	return wait, idle
}

// TaskInfo describes an async background task running inside a session.
type TaskInfo struct {
	ID            string     `json:"id"`
	SessionID     string     `json:"session_id"`
	Command       string     `json:"command"`
	Cwd           string     `json:"cwd"`
	State         string     `json:"state"` // running | exited | stopped | failed
	ExitCode      *int       `json:"exit_code,omitempty"`
	StartedAt     time.Time  `json:"started_at"`
	EndedAt       *time.Time `json:"ended_at,omitempty"`
	Stdout        string     `json:"stdout,omitempty"`
	Stderr        string     `json:"stderr,omitempty"`
	StdoutBytes   int64      `json:"stdout_bytes"`
	StderrBytes   int64      `json:"stderr_bytes"`
	StdoutTrimmed bool       `json:"stdout_trimmed,omitempty"`
	StderrTrimmed bool       `json:"stderr_trimmed,omitempty"`
}

// CheckEventsParams are inputs for check_events.
type CheckEventsParams struct {
	SessionID string `json:"session_id"`
	WaitMs    int    `json:"wait_ms,omitempty"`
	IdleMs    int    `json:"idle_ms,omitempty"`
}

const (
	MaxEventWait     = 40 * time.Second
	DefaultEventIdle = 500 * time.Millisecond
)

// ClampEventWait normalizes wait_ms and idle_ms for long-polling check_events calls.
// Wait is capped at MaxEventWait (40s) to stay under the ~60s MCP client call deadline.
func ClampEventWait(waitMs, idleMs int) (wait, idle time.Duration) {
	if waitMs <= 0 {
		return 0, 0
	}
	wait = time.Duration(waitMs) * time.Millisecond
	if wait > MaxEventWait {
		wait = MaxEventWait
	}
	if idleMs <= 0 {
		idle = DefaultEventIdle
	} else {
		idle = time.Duration(idleMs) * time.Millisecond
	}
	if idle > wait {
		idle = wait
	}
	return wait, idle
}

// SessionEvent is an async notification queued for a session and piggybacked on the next tool call.
type SessionEvent struct {
	ID        string         `json:"id"`
	SessionID string         `json:"session_id"`
	UserID    string         `json:"user_id"`
	Kind      string         `json:"kind"` // task_exited | task_output | host_status | user_note | session_reaped
	Title     string         `json:"title"`
	Body      string         `json:"body,omitempty"`
	Meta      map[string]any `json:"meta,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

// CreateHandoffParams are inputs for create_handoff.
type CreateHandoffParams struct {
	SessionID      string `json:"session_id"`
	Title          string `json:"title"`
	Summary        string `json:"summary"`
	Instructions   string `json:"instructions"`
	ExpectResponse bool   `json:"expect_response,omitempty"`
}

// HandoffCard is a handoff to a new chat: either a continuation (compaction) or a subtask that reports back.
type HandoffCard struct {
	ID               string     `json:"id"`
	SessionID        string     `json:"session_id"`
	UserID           string     `json:"user_id"`
	Title            string     `json:"title"`
	Summary          string     `json:"summary"`
	Instructions     string     `json:"instructions"`
	ExpectResponse   bool       `json:"expect_response,omitempty"`
	Prompt           string     `json:"prompt"`
	ClaimedSessionID string     `json:"claimed_session_id,omitempty"`
	ClaimedAt        *time.Time `json:"claimed_at,omitempty"`
	Response         string     `json:"response,omitempty"`
	RespondedAt      *time.Time `json:"responded_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

// HandoffBrief is what init_workspace(handoff=...) hands the claiming chat.
type HandoffBrief struct {
	ID           string     `json:"id"`
	Title        string     `json:"title"`
	Summary      string     `json:"summary,omitempty"`
	Instructions string     `json:"instructions"`
	Respond      string     `json:"respond,omitempty"`
	Steps        []PlanStep `json:"steps,omitempty"`
}

// HandoffResponseFile is the create_file path a subtask chat uses to report back; it is never written to disk.
const HandoffResponseFile = "HANDOFF-RESPONSE.md"

// HandoffPrompt is the one-line prompt the user pastes into a new chat to claim a handoff.
// HandoffPrompt is what the user pastes into a new chat. The title comes first so Gemini names
// the chat after the task, and naming Tether MCP keeps Gemini from guessing which tool is meant.
func HandoffPrompt(id, title string) string {
	if title = strings.TrimSpace(title); title == "" {
		title = "Continue from Tether"
	}
	return fmt.Sprintf("%s: call init_workspace(handoff=%q) using Tether MCP.", title, id)
}

// CheckEventsPrompt is what the user pastes into an idle chat that has updates waiting.
func CheckEventsPrompt(sessionID string, n int) string {
	return fmt.Sprintf("Call check_events(session_id=%q) using Tether MCP to see %d new update(s).", sessionID, n)
}

// ToolCallLog records a single MCP tool execution for chronological display in the UI.
type ToolCallLog struct {
	ID         string    `json:"id"`
	SessionID  string    `json:"session_id"`
	UserID     string    `json:"user_id"`
	ToolName   string    `json:"tool_name"`
	Arguments  string    `json:"arguments"`
	Output     string    `json:"output"`
	IsError    bool      `json:"is_error"`
	Running    bool      `json:"running,omitempty"`
	DurationMs int64     `json:"duration_ms"`
	CreatedAt  time.Time `json:"created_at"`
}

const MaxPlanSteps = 12

// PlanStep is a single item in an agent's pinned task checklist.
type PlanStep struct {
	Title  string `json:"title"`
	Status string `json:"status"` // pending | in_progress | done | skipped
}

// NotifyUserParams are inputs for notify_user.
type NotifyUserParams struct {
	SessionID     string     `json:"session_id"`
	Message       string     `json:"message,omitempty"`
	Level         string     `json:"level,omitempty"` // info | done | attention
	PathsToReview []string   `json:"paths_to_review,omitempty"`
	BlockedOnUser bool       `json:"blocked_on_user,omitempty"`
	Steps         []PlanStep `json:"steps,omitempty"`
}

// UserNotification is an explicit agent->UI checkpoint, summary, or attention alert.
type UserNotification struct {
	ID            string     `json:"id"`
	SessionID     string     `json:"session_id"`
	UserID        string     `json:"user_id"`
	Message       string     `json:"message,omitempty"`
	Level         string     `json:"level"`
	PathsToReview []string   `json:"paths_to_review,omitempty"`
	BlockedOnUser bool       `json:"blocked_on_user,omitempty"`
	Steps         []PlanStep `json:"steps,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

// UIStreamEvent is pushed over SSE to connected Broker web UI / Wails Host clients.
type UIStreamEvent struct {
	Type      string    `json:"type"` // tool_call | session_event | handoff | idle_alert | user_notification | session_updated | task_updated | host_updated | approval_requested | approval_resolved
	SessionID string    `json:"session_id,omitempty"`
	Payload   any       `json:"payload"`
	Timestamp time.Time `json:"timestamp"`
}
