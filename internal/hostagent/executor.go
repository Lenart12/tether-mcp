package hostagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/pmezard/go-difflib/difflib"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

const (
	maxInlineBytes = 10 * 1024
	defaultLines   = 300
	ringBufCap     = 256 * 1024
	defaultTailCap = 8192
)

func trimUTF8Start(b []byte) []byte {
	i := 0
	for i < len(b) && !utf8.RuneStart(b[i]) {
		i++
	}
	return b[i:]
}

func trimUTF8End(s string, maxBytes int) string {
	if maxBytes >= len(s) {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func trimUTF8Tail(s string, maxBytes int) string {
	if maxBytes >= len(s) {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	i := len(s) - maxBytes
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

type ringBuffer struct {
	mu    sync.Mutex
	buf   []byte
	cap   int
	total int64
}

func newRingBuffer(capacity int) *ringBuffer {
	return &ringBuffer{
		buf: make([]byte, 0, capacity),
		cap: capacity,
	}
}

// Total returns how many bytes were ever written, including those trimmed from the buffer.
func (r *ringBuffer) Total() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total += int64(len(p))
	if len(p) >= r.cap {
		r.buf = r.buf[:0]
		r.buf = append(r.buf, p[len(p)-r.cap:]...)
		return len(p), nil
	}
	overflow := len(r.buf) + len(p) - r.cap
	if overflow > 0 {
		copy(r.buf, r.buf[overflow:])
		r.buf = r.buf[:len(r.buf)-overflow]
	}
	r.buf = append(r.buf, p...)
	return len(p), nil
}

func (r *ringBuffer) Tail(maxBytes int) (string, int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	trimmed := r.total > int64(len(r.buf))
	data := r.buf
	if maxBytes > 0 && len(data) > maxBytes {
		data = data[len(data)-maxBytes:]
		trimmed = true
	}
	if trimmed {
		data = trimUTF8Start(data)
	}
	return string(data), r.total, trimmed
}

type localTask struct {
	mu           sync.Mutex
	eventMu      sync.Mutex
	stdinMu      sync.Mutex
	info         protocol.TaskInfo
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	stdinClosed  bool
	stopped      bool
	suppressExit bool
	promoted     bool
	reaped       bool
	waitErr      error
	stdout       *ringBuffer
	stderr       *ringBuffer
	doneCh       chan struct{}
}

func (lt *localTask) snapshot(tailBytes int) protocol.TaskInfo {
	lt.mu.Lock()
	cp := lt.info
	if lt.info.ExitCode != nil {
		v := *lt.info.ExitCode
		cp.ExitCode = &v
	}
	if lt.info.EndedAt != nil {
		v := *lt.info.EndedAt
		cp.EndedAt = &v
	}
	lt.mu.Unlock()

	out, outBytes, outTrim := lt.stdout.Tail(tailBytes)
	errOut, errBytes, errTrim := lt.stderr.Tail(tailBytes)

	cp.Stdout = out
	cp.Stderr = errOut
	cp.StdoutBytes = outBytes
	cp.StderrBytes = errBytes
	cp.StdoutTrimmed = outTrim
	cp.StderrTrimmed = errTrim
	return cp
}

func (lt *localTask) closeStdin() {
	lt.stdinMu.Lock()
	if !lt.stdinClosed && lt.stdin != nil {
		_ = lt.stdin.Close()
		lt.stdinClosed = true
	}
	lt.stdinMu.Unlock()
}

func (lt *localTask) writeStdin(input string) error {
	lt.mu.Lock()
	state := lt.info.State
	lt.mu.Unlock()
	if state != "running" {
		return fmt.Errorf("task %s is %s", lt.info.ID, state)
	}
	lt.stdinMu.Lock()
	defer lt.stdinMu.Unlock()
	if lt.stdinClosed || lt.stdin == nil {
		return fmt.Errorf("task %s stdin is closed", lt.info.ID)
	}
	_, err := io.WriteString(lt.stdin, input)
	return err
}

func (lt *localTask) stopProcess(suppressExit bool) {
	lt.mu.Lock()
	if suppressExit {
		lt.suppressExit = true
	}
	lt.stopped = true
	if lt.info.State == "running" {
		lt.info.State = "stopped"
		ended := time.Now().UTC()
		lt.info.EndedAt = &ended
	}
	alreadyReaped := lt.reaped
	lt.mu.Unlock()

	lt.closeStdin()

	if alreadyReaped {
		return
	}

	_ = signalProcessGroupTerm(lt.cmd)

	select {
	case <-lt.doneCh:
		return
	case <-time.After(250 * time.Millisecond):
	}

	lt.mu.Lock()
	alreadyReaped = lt.reaped
	lt.mu.Unlock()
	if !alreadyReaped {
		_ = signalProcessGroupKill(lt.cmd)
	}

	select {
	case <-lt.doneCh:
	case <-time.After(2 * time.Second):
	}
}

// TaskEventCallback receives lifecycle events for background tasks run on the host.
type TaskEventCallback func(ev protocol.HostTaskEvent)

// Executor runs workspace snapshots, file tools, commands, skills, and async tasks locally on the host.
type Executor struct {
	mu          sync.Mutex
	homeDir     string
	tasks       map[string]map[string]*localTask // sessionID -> taskID -> task
	onTaskEvent TaskEventCallback
}

// NewExecutor creates a local host tool executor.
func NewExecutor(cb TaskEventCallback) *Executor {
	return &Executor{
		tasks:       make(map[string]map[string]*localTask),
		onTaskEvent: cb,
	}
}

// SetHomeDir configures the home directory used for global skills & rules discovery.
func (e *Executor) SetHomeDir(homeDir string) {
	e.mu.Lock()
	e.homeDir = strings.TrimSpace(homeDir)
	e.mu.Unlock()
}

func (e *Executor) effectiveHomeDir() string {
	e.mu.Lock()
	h := e.homeDir
	e.mu.Unlock()
	if h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return home
}

// SetTaskEventCallback sets or updates the task lifecycle callback.
func (e *Executor) SetTaskEventCallback(cb TaskEventCallback) {
	e.mu.Lock()
	e.onTaskEvent = cb
	e.mu.Unlock()
}

// DiscoverWorkspaces scans candidate roots (or subdirectories of roots) for workspace directories.
func DiscoverWorkspaces(roots []string) []protocol.WorkspaceInfo {
	seen := make(map[string]struct{})
	var out []protocol.WorkspaceInfo

	addDir := func(name, full string) {
		clean := filepath.Clean(full)
		if _, dup := seen[clean]; dup {
			return
		}
		info, err := os.Stat(clean)
		if err != nil || !info.IsDir() {
			return
		}
		seen[clean] = struct{}{}
		t := info.ModTime().UTC()
		if strings.TrimSpace(name) == "" {
			name = filepath.Base(clean)
		}
		out = append(out, protocol.WorkspaceInfo{
			Name:       name,
			Path:       clean,
			Persistent: true,
			UpdatedAt:  &t,
		})
	}

	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		if strings.HasPrefix(root, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				root = filepath.Join(home, strings.TrimPrefix(root, "~/"))
			}
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			continue
		}
		// If root contains .git or AGENTS.md or GEMINI.md, treat root itself as a workspace.
		if hasProjectMarkers(root) {
			addDir(filepath.Base(root), root)
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			addDir(filepath.Base(root), root)
			continue
		}
		for _, ent := range entries {
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			sub := filepath.Join(root, ent.Name())
			if hasProjectMarkers(sub) {
				addDir(ent.Name(), sub)
			}
		}
		if len(out) == 0 {
			addDir(filepath.Base(root), root)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func hasProjectMarkers(dir string) bool {
	for _, m := range []string{".git", "AGENTS.md", "GEMINI.md", "go.mod", "package.json", "pyproject.toml"} {
		if _, err := os.Stat(filepath.Join(dir, m)); err == nil {
			return true
		}
	}
	return false
}

// HandleToolRequest executes a single protocol.ToolRequest and returns JSON-serializable output or an error.
func (e *Executor) HandleToolRequest(ctx context.Context, req protocol.ToolRequest) (string, error) {
	ws := strings.TrimSpace(req.Workspace)
	if ws == "" {
		if home, err := os.UserHomeDir(); err == nil {
			ws = home
		} else {
			ws = "."
		}
	}
	if ws == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			ws = home
		}
	} else if strings.HasPrefix(ws, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			ws = filepath.Join(home, strings.TrimPrefix(ws, "~/"))
		}
	}
	ws = filepath.Clean(ws)

	switch req.Tool {
	case "snapshot":
		info, err := os.Stat(ws)
		if err != nil {
			return "", fmt.Errorf("workspace %q does not exist: %w", ws, err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("workspace %q is not a directory", ws)
		}
		snap := e.buildSnapshot(ctx, ws)
		raw, err := json.Marshal(snap)
		if err != nil {
			return "", err
		}
		return string(raw), nil

	case "view_file":
		var p protocol.ViewFileParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return "", err
		}
		return e.viewFile(ws, p)

	case "create_file":
		var p protocol.CreateFileParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return "", err
		}
		return e.createFile(ws, p)

	case "edit_file":
		var p protocol.EditFileParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return "", err
		}
		return e.editFile(ws, p)

	case "run_command":
		var p protocol.RunCommandParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return "", err
		}
		sid := strings.TrimSpace(req.SessionID)
		if sid == "" {
			sid = strings.TrimSpace(p.SessionID)
		}
		return e.runCommand(ctx, sid, ws, p)

	case "read_skill":
		var p protocol.ReadSkillParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return "", err
		}
		out, err := e.readSkill(ws, p.Name)
		if err != nil {
			return "", err
		}
		return spillIfLarge(out, "skill-"+p.Name), nil

	case "manage_task":
		var p protocol.ManageTaskParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return "", err
		}
		return e.manageTask(ctx, req.SessionID, ws, p)

	case "list_tasks":
		tasks := e.ListSessionTasks(req.SessionID)
		raw, _ := json.Marshal(tasks)
		return string(raw), nil

	case "stop_session_tasks":
		e.stopSessionTasks(req.SessionID)
		return `{"ok":true}`, nil

	case "create_workspace":
		var p struct {
			Name string `json:"name"`
			Path string `json:"path"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return "", err
		}
		info, err := CreateAntigravityProject(e.homeDir, ws, p.Name, p.Path)
		if err != nil {
			return "", err
		}
		raw, err := json.Marshal(info)
		if err != nil {
			return "", err
		}
		return string(raw), nil

	case "remove_workspace":
		var p struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return "", err
		}
		if err := RemoveAntigravityProject(e.homeDir, p.Path); err != nil {
			return "", err
		}
		return `{"ok":true}`, nil

	default:
		return "", fmt.Errorf("unsupported host tool %q", req.Tool)
	}
}

func resolveHostPath(ws, target string) string {
	target = strings.TrimSpace(target)
	if target == "" || target == "." {
		return ws
	}
	if target == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Clean(home)
		}
	}
	if strings.HasPrefix(target, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Clean(filepath.Join(home, strings.TrimPrefix(target, "~/")))
		}
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	return filepath.Clean(filepath.Join(ws, target))
}

func sanitizeSpillPrefix(prefix string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, prefix)
	if safe == "" {
		return "out"
	}
	return safe
}

func spillIfLarge(text, prefix string) string {
	if len(text) <= maxInlineBytes {
		return text
	}
	spillDir := filepath.Join(os.TempDir(), "tether-spill")
	_ = os.MkdirAll(spillDir, 0o700)
	name := fmt.Sprintf("%s-%s.txt", sanitizeSpillPrefix(prefix), strings.ReplaceAll(uuid.NewString(), "-", "")[:10])
	full := filepath.Join(spillDir, name)
	head := trimUTF8End(text, maxInlineBytes/2)
	tail := trimUTF8Tail(text, maxInlineBytes/4)
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		return fmt.Sprintf("%s\n\n... [TRUNCATED: %d bytes total; spill write failed] ...\n\n%s", head, len(text), tail)
	}
	return fmt.Sprintf("%s\n\n... [TRUNCATED: %d bytes total; full output saved to %s — use view_file to inspect] ...\n\n%s", head, len(text), full, tail)
}

func (e *Executor) viewFile(ws string, p protocol.ViewFileParams) (string, error) {
	full := resolveHostPath(ws, p.Path)
	data, err := os.ReadFile(full)
	if err != nil {
		return "", err
	}
	lines := []string{}
	if len(data) > 0 {
		norm := strings.TrimSuffix(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
		lines = strings.Split(norm, "\n")
	}
	total := len(lines)
	if total == 0 {
		return fmt.Sprintf("File: %s (empty file, 0 lines)", full), nil
	}
	start := p.StartLine
	if start < 1 {
		start = 1
	}
	if start > total {
		return fmt.Sprintf("File: %s (requested start_line=%d exceeds %d total lines)", full, start, total), nil
	}
	end := p.EndLine
	if end <= 0 {
		end = min(total, start+defaultLines-1)
	} else if end > total {
		end = total
	}
	if end < start {
		end = start
	}
	var b strings.Builder
	fmt.Fprintf(&b, "File: %s (lines %d-%d of %d)", full, start, end, total)
	if end < total {
		fmt.Fprintf(&b, " [more lines available; pass start_line=%d]", end+1)
	}
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "\n%4d | %s", i, lines[i-1])
	}
	return spillIfLarge(b.String(), "view"), nil
}

func (e *Executor) createFile(ws string, p protocol.CreateFileParams) (string, error) {
	full := resolveHostPath(ws, p.Path)
	if _, err := os.Stat(full); err == nil && !p.Overwrite {
		return "", fmt.Errorf("file %s already exists (pass overwrite=true to replace)", full)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(full, []byte(p.Content), 0o644); err != nil {
		return "", err
	}
	lineCount := 0
	if p.Content != "" {
		lineCount = strings.Count(strings.TrimSuffix(p.Content, "\n"), "\n") + 1
	}
	return fmt.Sprintf("Wrote %s (%d bytes, %d lines)", full, len(p.Content), lineCount), nil
}

func (e *Executor) editFile(ws string, p protocol.EditFileParams) (string, error) {
	if p.OldText == "" {
		return "", errors.New("old_text must not be empty")
	}
	full := resolveHostPath(ws, p.Path)
	mode := os.FileMode(0o644)
	if info, sErr := os.Stat(full); sErr == nil && info.Mode().Perm() != 0 {
		mode = info.Mode().Perm()
	}
	raw, err := os.ReadFile(full)
	if err != nil {
		return "", err
	}
	orig := string(raw)
	count := strings.Count(orig, p.OldText)
	if count == 0 {
		return "", fmt.Errorf("old_text not found in %s", full)
	}
	if count > 1 && !p.ReplaceAll {
		return "", fmt.Errorf("old_text matches %d locations in %s (set replace_all=true to replace all)", count, full)
	}
	var updated string
	if p.ReplaceAll {
		updated = strings.ReplaceAll(orig, p.OldText, p.NewText)
	} else {
		updated = strings.Replace(orig, p.OldText, p.NewText, 1)
	}
	if err := os.WriteFile(full, []byte(updated), mode); err != nil {
		return "", err
	}
	ud := difflib.UnifiedDiff{
		A:        difflib.SplitLines(orig),
		B:        difflib.SplitLines(updated),
		FromFile: "a/" + filepath.Base(full),
		ToFile:   "b/" + filepath.Base(full),
		Context:  2,
	}
	diffStr, _ := difflib.GetUnifiedDiffString(ud)
	if diffStr == "" {
		diffStr = "(no textual diff)"
	}
	return spillIfLarge(fmt.Sprintf("Updated %s (%d replacement(s)).\n%s", full, count, diffStr), "diff"), nil
}

func newShellCommand(ctx context.Context, dir, command string) *exec.Cmd {
	shell := "sh"
	if bashPath, err := exec.LookPath("bash"); err == nil && bashPath != "" {
		shell = bashPath
	}
	var cmd *exec.Cmd
	if ctx != nil {
		cmd = exec.CommandContext(ctx, shell, "-c", command)
		cmd.Cancel = func() error {
			return signalProcessGroupKill(cmd)
		}
		cmd.WaitDelay = 2 * time.Second
	} else {
		cmd = exec.Command(shell, "-c", command)
	}
	cmd.Dir = dir
	setProcessGroup(cmd)
	return cmd
}

func (e *Executor) runCommand(ctx context.Context, sessionID, ws string, p protocol.RunCommandParams) (string, error) {
	if strings.TrimSpace(p.Command) == "" {
		return "", errors.New("command is required")
	}
	cwd := ws
	if strings.TrimSpace(p.Cwd) != "" {
		cwd = resolveHostPath(ws, p.Cwd)
	}
	waitDur := protocol.ClampRunCommandWait(p.Timeout)

	lt, _, err := e.startLocalTask(sessionID, cwd, p.Command, false, 0)
	if err != nil {
		return "", err
	}

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-lt.doneCh:
		return formatCompletedHostCommand(cwd, lt), nil

	case <-ctx.Done():
		lt.stopProcess(true)
		return "", ctx.Err()

	case <-timer.C:
		lt.eventMu.Lock()
		lt.mu.Lock()
		if lt.reaped {
			lt.mu.Unlock()
			lt.eventMu.Unlock()
			<-lt.doneCh
			return formatCompletedHostCommand(cwd, lt), nil
		}
		lt.promoted = true
		lt.mu.Unlock()

		e.mu.Lock()
		if e.tasks[sessionID] == nil {
			e.tasks[sessionID] = make(map[string]*localTask)
		}
		e.tasks[sessionID][lt.info.ID] = lt
		e.mu.Unlock()

		snap := lt.snapshot(defaultTailCap)
		e.emitTaskEvent(protocol.HostTaskEvent{
			SessionID: sessionID,
			Kind:      "task_started",
			Task:      snap,
		})
		lt.eventMu.Unlock()

		return spillIfLarge(protocol.FormatPromotedCommand(snap, waitDur), "cmd"), nil
	}
}

func formatCompletedHostCommand(cwd string, lt *localTask) string {
	lt.mu.Lock()
	exitCode := 0
	if lt.info.ExitCode != nil {
		exitCode = *lt.info.ExitCode
	}
	nonExitErr := lt.waitErr
	lt.mu.Unlock()

	outStr, outBytes, outTrim := lt.stdout.Tail(0)
	errStr, errBytes, errTrim := lt.stderr.Tail(0)

	var b strings.Builder
	fmt.Fprintf(&b, "cwd=%s exit=%d", cwd, exitCode)
	if len(outStr) > 0 {
		if outTrim {
			fmt.Fprintf(&b, "\n--- stdout (trimmed to last 256 KiB; %d bytes total) ---\n%s", outBytes, outStr)
		} else {
			fmt.Fprintf(&b, "\n--- stdout ---\n%s", outStr)
		}
	}
	if len(errStr) > 0 || nonExitErr != nil {
		if errTrim {
			fmt.Fprintf(&b, "\n--- stderr (trimmed to last 256 KiB; %d bytes total) ---\n%s", errBytes, errStr)
		} else {
			fmt.Fprintf(&b, "\n--- stderr ---\n%s", errStr)
		}
		if nonExitErr != nil {
			if len(errStr) > 0 && !strings.HasSuffix(errStr, "\n") {
				b.WriteByte('\n')
			}
			b.WriteString(nonExitErr.Error())
		}
	}
	return spillIfLarge(b.String(), "cmd")
}

type hostSkill struct {
	Name        string
	Description string
	Path        string
	Body        string
}

func discoverHostSkills(ws, home string) []hostSkill {
	if strings.TrimSpace(home) == "" {
		home, _ = os.UserHomeDir()
	}
	dirs := []string{
		filepath.Join(ws, ".agents", "skills"),
		filepath.Join(ws, ".gemini", "skills"),
	}
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".agents", "skills"),
			filepath.Join(home, ".gemini", "skills"),
			filepath.Join(home, ".gemini", "config", "plugins"),
		)
	}
	seen := make(map[string]struct{})
	var skills []hostSkill
	for _, base := range dirs {
		info, err := os.Stat(base)
		if err != nil || !info.IsDir() {
			continue
		}
		var skillPaths []string
		_ = filepath.WalkDir(base, func(p string, d os.DirEntry, wErr error) error {
			if wErr != nil {
				return nil
			}
			if d.IsDir() {
				if p != base && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Name() == "SKILL.md" {
				skillPaths = append(skillPaths, p)
			}
			return nil
		})
		sort.Strings(skillPaths)
		for _, skillFile := range skillPaths {
			raw, err := os.ReadFile(skillFile)
			if err != nil {
				continue
			}
			name := filepath.Base(filepath.Dir(skillFile))
			desc := ""
			text := string(raw)
			norm := strings.ReplaceAll(text, "\r\n", "\n")
			if strings.HasPrefix(norm, "---\n") {
				if idx := strings.Index(norm[4:], "\n---"); idx >= 0 {
					for _, line := range strings.Split(norm[4:4+idx], "\n") {
						if k, v, ok := strings.Cut(line, ":"); ok {
							k = strings.TrimSpace(k)
							v = strings.Trim(strings.TrimSpace(v), `"'`)
							if k == "name" && v != "" {
								name = v
							} else if k == "description" {
								desc = v
							}
						}
					}
				}
			}
			key := strings.ToLower(name)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			skills = append(skills, hostSkill{
				Name:        name,
				Description: desc,
				Path:        skillFile,
				Body:        text,
			})
		}
	}
	sort.Slice(skills, func(i, j int) bool {
		return strings.ToLower(skills[i].Name) < strings.ToLower(skills[j].Name)
	})
	return skills
}

func (e *Executor) readSkill(ws, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("skill name is required")
	}
	skills := discoverHostSkills(ws, e.effectiveHomeDir())
	var avail []string
	for _, sk := range skills {
		avail = append(avail, sk.Name)
		if strings.EqualFold(sk.Name, name) {
			var siblings []string
			skillDir := filepath.Dir(sk.Path)
			_ = filepath.WalkDir(skillDir, func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					if rel, rErr := filepath.Rel(skillDir, p); rErr == nil {
						relSlash := filepath.ToSlash(rel)
						if relSlash != "SKILL.md" {
							siblings = append(siblings, relSlash)
						}
					}
				}
				return nil
			})
			sort.Strings(siblings)
			var b strings.Builder
			fmt.Fprintf(&b, "Path: %s\n\n%s", sk.Path, sk.Body)
			if len(siblings) > 0 {
				fmt.Fprintf(&b, "\n\n--- Sibling resources (%d) ---\n%s", len(siblings), strings.Join(siblings, "\n"))
			}
			return b.String(), nil
		}
	}
	availStr := "(none found)"
	if len(avail) > 0 {
		availStr = strings.Join(avail, ", ")
	}
	return "", fmt.Errorf("skill %q not found; available: %s", name, availStr)
}

const maxRuleDocBytes = 256 * 1024

func (e *Executor) buildSnapshot(ctx context.Context, ws string) protocol.WorkspaceSnapshot {
	snap := protocol.WorkspaceSnapshot{
		Workspace:      ws,
		DownstreamMCPs: []string{},
	}

	if entries, err := os.ReadDir(ws); err == nil {
		for _, ent := range entries {
			n := ent.Name()
			if ent.IsDir() {
				n += "/"
			}
			snap.FilesTopLevel = append(snap.FilesTopLevel, n)
			if len(snap.FilesTopLevel) >= 100 {
				break
			}
		}
	}

	// Run git commands directly without requiring ws/.git so repository subdirectories work too.
	if out, _, code, gErr := runQuickCmd(ctx, ws, "git rev-parse --abbrev-ref HEAD 2>/dev/null"); gErr == nil && code == 0 {
		snap.GitBranch = strings.TrimSpace(out)
		if stOut, _, sCode, sErr := runQuickCmd(ctx, ws, "git status --short 2>/dev/null | head -n 50"); sErr == nil && sCode == 0 {
			snap.GitStatus = strings.TrimSpace(stOut)
		}
	}

	home := e.effectiveHomeDir()
	ruleCandidates := []string{
		filepath.Join(ws, "AGENTS.md"),
		filepath.Join(ws, "GEMINI.md"),
	}
	ruleDirs := []string{
		filepath.Join(ws, "rules"),
		filepath.Join(ws, ".agents", "rules"),
		filepath.Join(ws, ".gemini", "rules"),
	}
	if home != "" {
		ruleDirs = append(ruleDirs, filepath.Join(home, ".gemini", "config", "rules"))
	}
	for _, dir := range ruleDirs {
		if matches, err := filepath.Glob(filepath.Join(dir, "*.md")); err == nil {
			sort.Strings(matches)
			ruleCandidates = append(ruleCandidates, matches...)
		}
	}
	seenRules := make(map[string]struct{}, len(ruleCandidates))
	for _, rp := range ruleCandidates {
		cleanRP := filepath.Clean(rp)
		if _, dup := seenRules[cleanRP]; dup {
			continue
		}
		seenRules[cleanRP] = struct{}{}
		f, err := os.Open(cleanRP)
		if err != nil {
			continue
		}
		data, rErr := io.ReadAll(io.LimitReader(f, maxRuleDocBytes))
		_ = f.Close()
		if rErr != nil {
			continue
		}
		snap.Rules = append(snap.Rules, protocol.RuleDoc{Path: cleanRP, Content: string(data)})
	}

	for _, sk := range discoverHostSkills(ws, home) {
		snap.Skills = append(snap.Skills, protocol.SkillSummary{
			Name:        sk.Name,
			Description: sk.Description,
			Path:        sk.Path,
		})
	}

	return snap
}

func runQuickCmd(ctx context.Context, dir, command string) (string, string, int, error) {
	cCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := newShellCommand(cCtx, dir, command)
	var ob, eb bytes.Buffer
	cmd.Stdout = &ob
	cmd.Stderr = &eb
	err := cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	return ob.String(), eb.String(), code, err
}

// taskStreamInterval throttles live task_updated events while a background task produces output.
var taskStreamInterval = time.Second

// streamTaskOutput emits task_updated at most once per taskStreamInterval while a promoted
// task is running and its output has grown, so the UI can show live output.
func (e *Executor) streamTaskOutput(sessionID string, lt *localTask) {
	ticker := time.NewTicker(taskStreamInterval)
	defer ticker.Stop()
	var lastBytes int64
	for {
		select {
		case <-lt.doneCh:
			return
		case <-ticker.C:
		}
		total := lt.stdout.Total() + lt.stderr.Total()
		// eventMu orders this against task_started/task_exited, so a stale "running" snapshot never follows the exit.
		lt.eventMu.Lock()
		lt.mu.Lock()
		live := lt.promoted && !lt.suppressExit && lt.info.State == "running"
		lt.mu.Unlock()
		if live && total != lastBytes {
			e.emitTaskEvent(protocol.HostTaskEvent{
				SessionID: sessionID,
				Kind:      "task_updated",
				Task:      lt.snapshot(defaultTailCap),
			})
		}
		lastBytes = total
		lt.eventMu.Unlock()
	}
}

func (e *Executor) emitTaskEvent(ev protocol.HostTaskEvent) {
	e.mu.Lock()
	cb := e.onTaskEvent
	e.mu.Unlock()
	if cb != nil {
		cb(ev)
	}
}

// ListSessionTasks returns sorted snapshots of all tracked tasks for sessionID.
func (e *Executor) ListSessionTasks(sessionID string) []protocol.TaskInfo {
	e.mu.Lock()
	handles := make([]*localTask, 0, len(e.tasks[sessionID]))
	for _, lt := range e.tasks[sessionID] {
		handles = append(handles, lt)
	}
	e.mu.Unlock()

	list := make([]protocol.TaskInfo, 0, len(handles))
	for _, lt := range handles {
		list = append(list, lt.snapshot(512))
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].StartedAt.Before(list[j].StartedAt)
	})
	return list
}

func (e *Executor) startLocalTask(sessionID, cwd, command string, promoted bool, tailCap int) (*localTask, protocol.TaskInfo, error) {
	taskID := "task_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	cmd := newShellCommand(nil, cwd, command)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, protocol.TaskInfo{}, err
	}
	stdoutRing := newRingBuffer(ringBufCap)
	stderrRing := newRingBuffer(ringBufCap)
	cmd.Stdout = stdoutRing
	cmd.Stderr = stderrRing

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return nil, protocol.TaskInfo{}, err
	}

	now := time.Now().UTC()
	lt := &localTask{
		info: protocol.TaskInfo{
			ID:        taskID,
			SessionID: sessionID,
			Command:   command,
			Cwd:       cwd,
			State:     "running",
			StartedAt: now,
		},
		cmd:      cmd,
		stdin:    stdinPipe,
		promoted: promoted,
		stdout:   stdoutRing,
		stderr:   stderrRing,
		doneCh:   make(chan struct{}),
	}

	var startSnap protocol.TaskInfo
	if promoted {
		e.mu.Lock()
		if e.tasks[sessionID] == nil {
			e.tasks[sessionID] = make(map[string]*localTask)
		}
		e.tasks[sessionID][taskID] = lt
		e.mu.Unlock()

		startSnap = lt.snapshot(tailCap)
		e.emitTaskEvent(protocol.HostTaskEvent{
			SessionID: sessionID,
			Kind:      "task_started",
			Task:      startSnap,
		})
	}

	go e.streamTaskOutput(sessionID, lt)
	go func() {
		defer close(lt.doneCh)
		waitErr := cmd.Wait()
		lt.closeStdin()
		ended := time.Now().UTC()

		lt.mu.Lock()
		lt.reaped = true
		if lt.info.EndedAt == nil {
			lt.info.EndedAt = &ended
		}
		if !lt.stopped {
			if waitErr != nil {
				var ee *exec.ExitError
				if errors.As(waitErr, &ee) {
					code := ee.ExitCode()
					lt.info.ExitCode = &code
					lt.info.State = "exited"
				} else {
					code := -1
					lt.info.ExitCode = &code
					lt.info.State = "failed"
					lt.waitErr = waitErr
				}
			} else {
				code := 0
				lt.info.ExitCode = &code
				lt.info.State = "exited"
			}
		} else {
			lt.info.State = "stopped"
		}
		lt.mu.Unlock()

		lt.eventMu.Lock()
		lt.mu.Lock()
		shouldEmit := lt.promoted && !lt.suppressExit
		lt.mu.Unlock()
		if shouldEmit {
			e.emitTaskEvent(protocol.HostTaskEvent{
				SessionID: sessionID,
				Kind:      "task_exited",
				Task:      lt.snapshot(2048),
			})
		}
		lt.eventMu.Unlock()
	}()

	return lt, startSnap, nil
}

func (e *Executor) manageTask(ctx context.Context, sessionID, ws string, p protocol.ManageTaskParams) (string, error) {
	tailCap := p.TailBytes
	if tailCap <= 0 {
		tailCap = defaultTailCap
	} else if tailCap > ringBufCap {
		tailCap = ringBufCap
	}

	action := strings.ToLower(strings.TrimSpace(p.Action))
	switch action {
	case "start":
		if strings.TrimSpace(p.Command) == "" {
			return "", errors.New("command is required for manage_task action=start")
		}
		cwd := ws
		if strings.TrimSpace(p.Cwd) != "" {
			cwd = resolveHostPath(ws, p.Cwd)
		}
		_, startSnap, err := e.startLocalTask(sessionID, cwd, p.Command, true, tailCap)
		if err != nil {
			return "", err
		}

		raw, _ := json.MarshalIndent(startSnap, "", "  ")
		return string(raw), nil

	case "poll":
		lt, err := e.findTask(sessionID, p.TaskID)
		if err != nil {
			return "", err
		}
		snap := lt.snapshot(tailCap)
		raw, _ := json.MarshalIndent(snap, "", "  ")
		return spillIfLarge(string(raw), "task-"+lt.info.ID), nil

	case "send_input":
		lt, err := e.findTask(sessionID, p.TaskID)
		if err != nil {
			return "", err
		}
		if err := lt.writeStdin(p.Input); err != nil {
			return "", err
		}
		return fmt.Sprintf(`{"ok":true,"task_id":%q,"bytes":%d}`, p.TaskID, len(p.Input)), nil

	case "stop":
		lt, err := e.findTask(sessionID, p.TaskID)
		if err != nil {
			return "", err
		}
		lt.stopProcess(false)
		snap := lt.snapshot(tailCap)
		raw, _ := json.MarshalIndent(snap, "", "  ")
		return string(raw), nil

	case "list":
		tasks := e.ListSessionTasks(sessionID)
		raw, _ := json.MarshalIndent(map[string]any{
			"session_id": sessionID,
			"count":      len(tasks),
			"tasks":      tasks,
		}, "", "  ")
		return spillIfLarge(string(raw), "tasks"), nil

	default:
		_ = ctx
		return "", fmt.Errorf("unknown manage_task action %q", p.Action)
	}
}

func (e *Executor) findTask(sessionID, taskID string) (*localTask, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.tasks[sessionID]
	if m == nil {
		return nil, fmt.Errorf("task %q not found in session %q", taskID, sessionID)
	}
	lt, ok := m[taskID]
	if !ok {
		return nil, fmt.Errorf("task %q not found in session %q", taskID, sessionID)
	}
	return lt, nil
}

func (e *Executor) stopSessionTasks(sessionID string) {
	e.mu.Lock()
	var list []*localTask
	for _, lt := range e.tasks[sessionID] {
		list = append(list, lt)
	}
	delete(e.tasks, sessionID)
	e.mu.Unlock()

	for _, lt := range list {
		lt.stopProcess(true)
	}
}

// RunningTaskCount returns the number of currently running background tasks across all sessions.
func (e *Executor) RunningTaskCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	count := 0
	for _, m := range e.tasks {
		for _, lt := range m {
			lt.mu.Lock()
			if lt.info.State == "running" {
				count++
			}
			lt.mu.Unlock()
		}
	}
	return count
}

// StopAllTasks terminates all running background tasks across all sessions on host shutdown.
func (e *Executor) StopAllTasks() {
	e.mu.Lock()
	var list []*localTask
	for sid, m := range e.tasks {
		for _, lt := range m {
			list = append(list, lt)
		}
		delete(e.tasks, sid)
	}
	e.mu.Unlock()

	for _, lt := range list {
		lt.stopProcess(true)
	}
}
