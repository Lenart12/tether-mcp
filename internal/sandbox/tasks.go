package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/Lenart12/tether-mcp/internal/fileops"
	"github.com/Lenart12/tether-mcp/internal/protocol"
)

const (
	taskRingBufferBytes = 256 * 1024 // 256 KiB per stream
	defaultPollTail     = 8 * 1024   // 8 KiB default tail on poll
)

// TaskEvent is emitted asynchronously when a background task changes state (e.g., exits).
type TaskEvent struct {
	SessionID string
	UserID    string
	Kind      string // task_exited | task_updated
	Task      protocol.TaskInfo
}

// TaskEventHandler receives async task lifecycle notifications.
type TaskEventHandler func(TaskEvent)

type taskHandle struct {
	mu           sync.Mutex
	eventMu      sync.Mutex
	id           string
	sessionID    string
	userID       string
	containerID  string
	execID       string
	pidFile      string
	command      string
	cwd          string
	state        string // running | exited | stopped | failed
	exitCode     *int
	startedAt    time.Time
	endedAt      *time.Time
	stdout       *fileops.RingBuffer
	stderr       *fileops.RingBuffer
	attach       *types.HijackedResponse
	stopped      bool
	suppressExit bool
	promoted     bool
	reaped       bool
	doneCh       chan struct{}
}

func (t *taskHandle) snapshot(tailBytes int) protocol.TaskInfo {
	t.mu.Lock()
	defer t.mu.Unlock()

	var stdout, stderr string
	var outBytes, errBytes int64
	var outTrim, errTrim bool
	if tailBytes >= 0 {
		stdout, outBytes, outTrim = t.stdout.Tail(tailBytes)
		stderr, errBytes, errTrim = t.stderr.Tail(tailBytes)
	} else {
		_, outBytes, outTrim = t.stdout.Tail(0)
		_, errBytes, errTrim = t.stderr.Tail(0)
	}

	var exitCopy *int
	if t.exitCode != nil {
		v := *t.exitCode
		exitCopy = &v
	}
	var endCopy *time.Time
	if t.endedAt != nil {
		v := *t.endedAt
		endCopy = &v
	}

	return protocol.TaskInfo{
		ID:            t.id,
		SessionID:     t.sessionID,
		Command:       t.command,
		Cwd:           t.cwd,
		State:         t.state,
		ExitCode:      exitCopy,
		StartedAt:     t.startedAt,
		EndedAt:       endCopy,
		Stdout:        stdout,
		Stderr:        stderr,
		StdoutBytes:   outBytes,
		StderrBytes:   errBytes,
		StdoutTrimmed: outTrim,
		StderrTrimmed: errTrim,
	}
}

func (t *taskHandle) snapshotSince(outOffset, errOffset int64) protocol.TaskInfo {
	t.mu.Lock()
	defer t.mu.Unlock()

	stdout, outBytes, outGap := t.stdout.Since(outOffset)
	stderr, errBytes, errGap := t.stderr.Since(errOffset)

	var exitCopy *int
	if t.exitCode != nil {
		v := *t.exitCode
		exitCopy = &v
	}
	var endCopy *time.Time
	if t.endedAt != nil {
		v := *t.endedAt
		endCopy = &v
	}

	return protocol.TaskInfo{
		ID:            t.id,
		SessionID:     t.sessionID,
		Command:       t.command,
		Cwd:           t.cwd,
		State:         t.state,
		ExitCode:      exitCopy,
		StartedAt:     t.startedAt,
		EndedAt:       endCopy,
		Stdout:        stdout,
		Stderr:        stderr,
		StdoutBytes:   outBytes,
		StderrBytes:   errBytes,
		StdoutTrimmed: outGap,
		StderrTrimmed: errGap,
	}
}

// SetTaskEventHandler registers a callback fired when background tasks exit or update.
func (m *Manager) SetTaskEventHandler(h TaskEventHandler) {
	m.tasksMu.Lock()
	defer m.tasksMu.Unlock()
	m.onTaskEvent = h
}

// ListSessionTasks returns metadata for all tasks tracked for a session.
func (m *Manager) ListSessionTasks(sessionID string) []protocol.TaskInfo {
	m.tasksMu.Lock()
	handles := make([]*taskHandle, 0, len(m.tasks[sessionID]))
	for _, h := range m.tasks[sessionID] {
		handles = append(handles, h)
	}
	m.tasksMu.Unlock()

	out := make([]protocol.TaskInfo, 0, len(handles))
	for _, h := range handles {
		out = append(out, h.snapshot(512))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartedAt.Before(out[j].StartedAt)
	})
	return out
}

// StopSessionTasks stops and removes tracking for all tasks belonging to sessionID.
func (m *Manager) StopSessionTasks(ctx context.Context, sessionID string) {
	m.tasksMu.Lock()
	sessionTasks := m.tasks[sessionID]
	delete(m.tasks, sessionID)
	m.tasksMu.Unlock()

	for _, h := range sessionTasks {
		_ = m.stopTaskHandle(ctx, h, true)
	}
}

// HasRunningTasks reports whether sessionID currently has any running background tasks.
func (m *Manager) HasRunningTasks(sessionID string) bool {
	m.tasksMu.Lock()
	handles := make([]*taskHandle, 0, len(m.tasks[sessionID]))
	for _, h := range m.tasks[sessionID] {
		handles = append(handles, h)
	}
	m.tasksMu.Unlock()

	for _, h := range handles {
		h.mu.Lock()
		running := h.state == "running"
		h.mu.Unlock()
		if running {
			return true
		}
	}
	return false
}

// ManageTask executes start | poll | send_input | stop | list for async tasks inside the sandbox.
func (m *Manager) ManageTask(ctx context.Context, userID, containerID, workspace string, p protocol.ManageTaskParams) (string, error) {
	action := strings.ToLower(strings.TrimSpace(p.Action))
	switch action {
	case "start":
		return m.taskStart(ctx, userID, containerID, workspace, p)
	case "poll":
		return m.taskPoll(ctx, containerID, p)
	case "send_input":
		return m.taskSendInput(ctx, containerID, p)
	case "stop":
		return m.taskStop(ctx, p)
	case "list":
		tasks := m.ListSessionTasks(p.SessionID)
		b, _ := json.MarshalIndent(map[string]any{
			"session_id": p.SessionID,
			"count":      len(tasks),
			"tasks":      tasks,
		}, "", "  ")
		return string(b), nil
	default:
		return "", fmt.Errorf("invalid manage_task action %q: expected start, poll, send_input, stop, or list", p.Action)
	}
}

func (m *Manager) startTaskExec(ctx context.Context, userID, containerID, workdir, sessionID, command string, promoted bool) (*taskHandle, error) {
	taskID := "task_" + randomHex(4)
	pidFile := path.Join(SpillDir, taskID+".pid")

	// Start in its own session (setsid) when available so stop can kill the full process group.
	// Store "pgid:<pid>" when setsid is active or "pid:<pid>" otherwise, and clean up pidFile on exit.
	wrapper := `mkdir -p "$(dirname "$1")"
if command -v setsid >/dev/null 2>&1; then
  exec setsid /bin/sh -c 'trap "rm -f \"\$1\"" EXIT; printf "pgid:%s\n" "$$" > "$1"; if command -v bash >/dev/null 2>&1; then bash -c "$2"; else sh -c "$2"; fi' -- "$1" "$2"
else
  trap 'rm -f "$1"' EXIT
  printf "pid:%s\n" "$$" > "$1"
  if command -v bash >/dev/null 2>&1; then bash -c "$2"; else sh -c "$2"; fi
fi`

	execResp, err := m.cli.ContainerExecCreate(ctx, containerID, container.ExecOptions{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false,
		Env:          []string{"PYTHONUNBUFFERED=1"},
		WorkingDir:   workdir,
		Cmd:          []string{"/bin/sh", "-c", wrapper, "--", pidFile, command},
	})
	if err != nil {
		return nil, fmt.Errorf("create task exec: %w", err)
	}

	attach, err := m.cli.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("attach task exec: %w", err)
	}

	h := &taskHandle{
		id:          taskID,
		sessionID:   sessionID,
		userID:      userID,
		containerID: containerID,
		execID:      execResp.ID,
		pidFile:     pidFile,
		command:     command,
		cwd:         workdir,
		state:       "running",
		startedAt:   time.Now().UTC(),
		stdout:      fileops.NewRingBuffer(taskRingBufferBytes),
		stderr:      fileops.NewRingBuffer(taskRingBufferBytes),
		attach:      &attach,
		promoted:    promoted,
		doneCh:      make(chan struct{}),
	}

	if promoted {
		m.tasksMu.Lock()
		if m.tasks[sessionID] == nil {
			m.tasks[sessionID] = make(map[string]*taskHandle)
		}
		m.tasks[sessionID][taskID] = h
		cb := m.onTaskEvent
		m.tasksMu.Unlock()

		if cb != nil {
			cb(TaskEvent{
				SessionID: sessionID,
				UserID:    userID,
				Kind:      "task_updated",
				Task:      h.snapshot(512),
			})
		}
	}

	go m.watchTask(h)
	go m.streamTaskOutput(h)
	return h, nil
}

func (m *Manager) taskStart(ctx context.Context, userID, containerID, workspace string, p protocol.ManageTaskParams) (string, error) {
	if strings.TrimSpace(p.Command) == "" {
		return "", errors.New("command is required for manage_task action=start")
	}
	workdir := ResolvePOSIXPath(workspace, p.Cwd)
	h, err := m.startTaskExec(ctx, userID, containerID, workdir, p.SessionID, p.Command, true)
	if err != nil {
		return "", err
	}
	snap := h.snapshot(0)
	b, _ := json.MarshalIndent(snap, "", "  ")
	return string(b), nil
}

// taskStreamInterval throttles live task_updated events while a background task produces output.
var taskStreamInterval = time.Second

// streamTaskOutput emits task_updated at most once per taskStreamInterval while a promoted
// task is running and its output has grown, so the UI can show live output.
func (m *Manager) streamTaskOutput(h *taskHandle) {
	ticker := time.NewTicker(taskStreamInterval)
	defer ticker.Stop()
	var lastBytes int64
	for {
		select {
		case <-h.doneCh:
			return
		case <-ticker.C:
		}
		total := h.stdout.Total() + h.stderr.Total()
		// eventMu orders this against the promotion and exit events, so a stale "running" snapshot never follows task_exited.
		h.eventMu.Lock()
		h.mu.Lock()
		live := h.promoted && !h.suppressExit && h.state == "running"
		h.mu.Unlock()
		if live && total != lastBytes {
			m.tasksMu.Lock()
			cb := m.onTaskEvent
			m.tasksMu.Unlock()
			if cb != nil {
				cb(TaskEvent{
					SessionID: h.sessionID,
					UserID:    h.userID,
					Kind:      "task_updated",
					Task:      h.snapshot(defaultPollTail),
				})
			}
		}
		lastBytes = total
		h.eventMu.Unlock()
	}
}

func (m *Manager) watchTask(h *taskHandle) {
	defer close(h.doneCh)
	_, _ = stdcopy.StdCopy(h.stdout, h.stderr, h.attach.Reader)

	h.mu.Lock()
	if h.attach != nil {
		h.attach.Close()
		h.attach = nil
	}
	h.mu.Unlock()

	inspectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inspect, err := m.cli.ContainerExecInspect(inspectCtx, h.execID)

	now := time.Now().UTC()
	h.mu.Lock()
	h.reaped = true
	h.endedAt = &now
	if err == nil {
		code := inspect.ExitCode
		h.exitCode = &code
	}
	if h.stopped {
		h.state = "stopped"
	} else {
		h.state = "exited"
	}
	h.mu.Unlock()

	h.eventMu.Lock()
	h.mu.Lock()
	shouldEmit := h.promoted && !h.suppressExit
	h.mu.Unlock()
	if shouldEmit {
		m.tasksMu.Lock()
		cb := m.onTaskEvent
		m.tasksMu.Unlock()
		if cb != nil {
			cb(TaskEvent{
				SessionID: h.sessionID,
				UserID:    h.userID,
				Kind:      "task_exited",
				Task:      h.snapshot(2048),
			})
		}
	}
	h.eventMu.Unlock()
}

func (m *Manager) getTaskHandle(sessionID, taskID string) (*taskHandle, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, errors.New("task_id is required")
	}
	m.tasksMu.Lock()
	defer m.tasksMu.Unlock()
	if m.tasks[sessionID] == nil {
		return nil, fmt.Errorf("task %q not found in session %s", taskID, sessionID)
	}
	h, ok := m.tasks[sessionID][taskID]
	if !ok {
		return nil, fmt.Errorf("task %q not found in session %s", taskID, sessionID)
	}
	return h, nil
}

func waitForTaskOutput(ctx context.Context, h *taskHandle, startTotal int64, wait, idle time.Duration) {
	select {
	case <-h.doneCh:
		return
	default:
	}

	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	lastTotal := startTotal
	var lastChange time.Time

	for {
		select {
		case <-h.doneCh:
			return
		case <-deadline.C:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			cur := h.stdout.Total() + h.stderr.Total()
			if cur != lastTotal {
				lastTotal = cur
				lastChange = time.Now()
			} else if !lastChange.IsZero() && time.Since(lastChange) >= idle {
				return
			}
		}
	}
}

func (m *Manager) taskPoll(ctx context.Context, containerID string, p protocol.ManageTaskParams) (string, error) {
	h, err := m.getTaskHandle(p.SessionID, p.TaskID)
	if err != nil {
		return "", err
	}
	if p.WaitMs > 0 {
		outOffset := h.stdout.Total()
		errOffset := h.stderr.Total()
		wait, idle := protocol.ClampTaskWait(p.WaitMs, p.IdleMs)
		waitForTaskOutput(ctx, h, outOffset+errOffset, wait, idle)
		snap := h.snapshotSince(outOffset, errOffset)
		b, _ := json.MarshalIndent(snap, "", "  ")
		return m.spillIfLarge(ctx, containerID, string(b), "task-"+h.id)
	}
	tailBytes := p.TailBytes
	if tailBytes <= 0 {
		tailBytes = defaultPollTail
	}
	snap := h.snapshot(tailBytes)
	b, _ := json.MarshalIndent(snap, "", "  ")
	return m.spillIfLarge(ctx, containerID, string(b), "task-"+h.id)
}

func (m *Manager) taskSendInput(ctx context.Context, containerID string, p protocol.ManageTaskParams) (string, error) {
	h, err := m.getTaskHandle(p.SessionID, p.TaskID)
	if err != nil {
		return "", err
	}
	h.mu.Lock()
	if h.state != "running" || h.attach == nil {
		state := h.state
		h.mu.Unlock()
		return "", fmt.Errorf("task %q is not running (state=%s)", h.id, state)
	}
	conn := h.attach.Conn
	h.mu.Unlock()

	var outOffset, errOffset int64
	if p.WaitMs > 0 {
		outOffset = h.stdout.Total()
		errOffset = h.stderr.Total()
	}

	if _, err := io.WriteString(conn, p.Input); err != nil {
		return "", fmt.Errorf("write stdin to task %q: %w", h.id, err)
	}
	if p.WaitMs > 0 {
		wait, idle := protocol.ClampTaskWait(p.WaitMs, p.IdleMs)
		waitForTaskOutput(ctx, h, outOffset+errOffset, wait, idle)
		snap := h.snapshotSince(outOffset, errOffset)
		b, _ := json.MarshalIndent(snap, "", "  ")
		return m.spillIfLarge(ctx, containerID, string(b), "task-"+h.id)
	}
	return fmt.Sprintf("Sent %d bytes to task %s stdin.", len(p.Input), h.id), nil
}

func (m *Manager) taskStop(ctx context.Context, p protocol.ManageTaskParams) (string, error) {
	h, err := m.getTaskHandle(p.SessionID, p.TaskID)
	if err != nil {
		return "", err
	}
	if err := m.stopTaskHandle(ctx, h, false); err != nil {
		return "", err
	}
	snap := h.snapshot(1024)
	b, _ := json.MarshalIndent(snap, "", "  ")
	return string(b), nil
}

func (m *Manager) stopTaskHandle(ctx context.Context, h *taskHandle, suppressExit bool) error {
	h.mu.Lock()
	alreadyDone := h.state != "running"
	h.stopped = true
	if suppressExit {
		h.suppressExit = true
	}
	if h.attach != nil {
		_ = h.attach.CloseWrite()
	}
	h.mu.Unlock()

	if alreadyDone {
		select {
		case <-h.doneCh:
		case <-time.After(500 * time.Millisecond):
		}
		return nil
	}

	// Fallback PID from Docker exec inspect in case pidFile hasn't been created yet.
	fallbackPID := ""
	if insp, err := m.cli.ContainerExecInspect(ctx, h.execID); err == nil && insp.Pid > 0 {
		fallbackPID = fmt.Sprintf("%d", insp.Pid)
	}

	// Wait briefly for pidFile to appear on immediate stop, then use POSIX dash-safe `-- -"$pid"`.
	killCmd := `i=0
while [ ! -f "$1" ] && [ "$i" -lt 10 ]; do
  sleep 0.05
  i=$((i + 1))
done
mode=""
pid=""
if [ -f "$1" ]; then
  raw=$(cat "$1" 2>/dev/null || true)
  case "$raw" in
    pgid:*) mode="pgid"; pid="${raw#pgid:}" ;;
    pid:*)  mode="pid";  pid="${raw#pid:}" ;;
    *)      mode="pgid"; pid="$raw" ;;
  esac
elif [ -n "$2" ]; then
  mode="pid"
  pid="$2"
fi
if [ -n "$pid" ]; then
  if [ "$mode" = "pgid" ]; then
    kill -TERM -- -"$pid" 2>/dev/null || kill -TERM "$pid" 2>/dev/null || true
    sleep 0.25
    kill -KILL -- -"$pid" 2>/dev/null || kill -KILL "$pid" 2>/dev/null || true
  else
    kill -TERM "$pid" 2>/dev/null || true
    sleep 0.25
    kill -KILL "$pid" 2>/dev/null || true
  fi
fi
rm -f "$1"`
	killCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _, _, _ = m.execRaw(killCtx, h.containerID, "/", []string{"/bin/sh", "-c", killCmd, "--", h.pidFile, fallbackPID})

	// Wait for watchTask to finish (including callback emission) so callers don't race teardown.
	select {
	case <-h.doneCh:
		return nil
	case <-time.After(2 * time.Second):
	}

	// Force-close attach if still open.
	now := time.Now().UTC()
	h.mu.Lock()
	if h.attach != nil {
		h.attach.Close()
		h.attach = nil
	}
	h.state = "stopped"
	if h.endedAt == nil {
		h.endedAt = &now
	}
	h.mu.Unlock()
	return nil
}
