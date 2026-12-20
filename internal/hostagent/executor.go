package hostagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/pmezard/go-difflib/difflib"

	"github.com/Lenart12/tether-mcp/internal/agentcfg"
	"github.com/Lenart12/tether-mcp/internal/fileops"
	"github.com/Lenart12/tether-mcp/internal/media"
	"github.com/Lenart12/tether-mcp/internal/protocol"
)

const (
	ringBufCap               = 256 * 1024
	defaultTailCap           = 8192
	extractTimeout           = 15 * time.Second
	tailSeekChunkBytes       = 2 * 1024 * 1024
	maxBaselineBytes         = 512 * 1024
	baselineBinarySniffBytes = 8 * 1024
	maxUIOutputBytes         = 64 * 1024
	maxBatchEditFiles        = 20
)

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
	stdout       *fileops.RingBuffer
	stderr       *fileops.RingBuffer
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

func (lt *localTask) snapshotSince(outOffset, errOffset int64) protocol.TaskInfo {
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

	out, outBytes, outGap := lt.stdout.Since(outOffset)
	errOut, errBytes, errGap := lt.stderr.Since(errOffset)

	cp.Stdout = out
	cp.Stderr = errOut
	cp.StdoutBytes = outBytes
	cp.StderrBytes = errBytes
	cp.StdoutTrimmed = outGap
	cp.StderrTrimmed = errGap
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

	// Close stdin only after signalling: a send_input blocked on a full pipe holds stdinMu
	// until the process dies and the write fails.
	defer lt.closeStdin()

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
	policy      HostPolicy
	tasks       map[string]map[string]*localTask // sessionID -> taskID -> task
	onTaskEvent TaskEventCallback
	extractFunc func(ctx context.Context, path string) (string, error)
}

// NewExecutor creates a local host tool executor.
func NewExecutor(cb TaskEventCallback) *Executor {
	return &Executor{
		policy: HostPolicy{
			SecurityMode: SecurityModeFull,
			AllowShell:   true,
		},
		tasks:       make(map[string]map[string]*localTask),
		onTaskEvent: cb,
	}
}

// SetPolicy updates the host filesystem jail and shell execution policy.
func (e *Executor) SetPolicy(p HostPolicy) {
	mode, err := NormalizeSecurityMode(string(p.SecurityMode))
	if err != nil {
		mode = SecurityModeJailed
	}
	p.SecurityMode = mode
	e.mu.Lock()
	e.policy = cloneHostPolicy(p)
	if strings.TrimSpace(p.HomeDir) != "" {
		e.homeDir = strings.TrimSpace(p.HomeDir)
	}
	e.mu.Unlock()
}

// Policy returns a copy of the active HostPolicy.
func (e *Executor) Policy() HostPolicy {
	e.mu.Lock()
	defer e.mu.Unlock()
	return cloneHostPolicy(e.policy)
}

// ListWorkspaces returns the host's projects: registered ones plus those found in shared folders.
func (e *Executor) ListWorkspaces() []protocol.WorkspaceInfo {
	return DiscoverHostWorkspaces(e.Policy().WorkspaceRoots, e.effectiveHomeDir())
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
			Scanned:    true,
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

// HandleToolRequestResponse executes a single protocol.ToolRequest and returns a ToolResponse (including any Image) or an error.
func (e *Executor) HandleToolRequestResponse(ctx context.Context, req protocol.ToolRequest) (protocol.ToolResponse, error) {
	if err := rejectNullBytes(req.Workspace); err != nil {
		return protocol.ToolResponse{}, err
	}
	home := e.effectiveHomeDir()
	ws := strings.TrimSpace(req.Workspace)
	if ws == "" {
		if home != "" {
			ws = home
		} else {
			ws = "."
		}
	}
	if ws == "~" && home != "" {
		ws = home
	} else if strings.HasPrefix(ws, "~/") && home != "" {
		ws = filepath.Join(home, strings.TrimPrefix(ws, "~/"))
	}
	ws = filepath.Clean(ws)

	switch req.Tool {
	case "view_file":
		var p protocol.ViewFileParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return protocol.ToolResponse{}, err
		}
		out, img, err := e.viewFileContext(ctx, ws, p)
		if err != nil {
			return protocol.ToolResponse{}, err
		}
		return protocol.ToolResponse{Output: out, Image: img}, nil

	case "search_files":
		var p protocol.SearchFilesParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return protocol.ToolResponse{}, err
		}
		out, err := e.searchFiles(ctx, ws, p)
		if err != nil {
			return protocol.ToolResponse{}, err
		}
		return protocol.ToolResponse{Output: out}, nil

	case "create_file":
		var p protocol.CreateFileParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return protocol.ToolResponse{}, err
		}
		return e.createFileResponse(ws, p)

	case "edit_file":
		var p protocol.EditFileParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return protocol.ToolResponse{}, err
		}
		return e.editFileResponse(ws, p)

	case "revert_file":
		var p protocol.RevertFileParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return protocol.ToolResponse{}, err
		}
		if err := e.revertFile(ws, p); err != nil {
			return protocol.ToolResponse{}, err
		}
		return protocol.ToolResponse{Output: `{"ok":true}`}, nil
	}

	out, err := e.handleTextToolRequest(ctx, home, ws, req)
	if err != nil {
		return protocol.ToolResponse{}, err
	}
	return protocol.ToolResponse{Output: out}, nil
}

// HandleToolRequest executes a single protocol.ToolRequest and returns JSON-serializable output or an error.
func (e *Executor) HandleToolRequest(ctx context.Context, req protocol.ToolRequest) (string, error) {
	resp, err := e.HandleToolRequestResponse(ctx, req)
	if err != nil {
		return "", err
	}
	return resp.Output, nil
}

func (e *Executor) handleTextToolRequest(ctx context.Context, home, ws string, req protocol.ToolRequest) (string, error) {
	switch req.Tool {
	case "snapshot":
		info, err := os.Stat(ws)
		if err != nil {
			return "", fmt.Errorf("workspace %q does not exist: %w", ws, err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("workspace %q is not a directory", ws)
		}
		if err := e.checkJailedWorkspace(ws); err != nil {
			return "", err
		}
		snap := e.buildSnapshot(ctx, ws)
		raw, err := json.Marshal(snap)
		if err != nil {
			return "", err
		}
		return string(raw), nil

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
		if err := e.checkJailedWorkspace(ws); err != nil {
			return "", err
		}
		out, err := e.readSkill(ws, p.Name)
		if err != nil {
			return "", err
		}
		return e.spillIfLarge(out, "skill-"+p.Name), nil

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
		targetPath, err := resolveWorkspaceTargetPath(home, ws, p.Name, p.Path)
		if err != nil {
			return "", err
		}
		// create_workspace and remove_workspace are only sent by the broker's management API
		// (the user's own UI), never by MCP agents, so the folder the user picks is trusted
		// and may sit outside the jail; registering it is what widens the jail.
		if err := e.checkDeniedPath(targetPath); err != nil {
			return "", err
		}
		info, err := CreateAntigravityProject(home, ws, p.Name, p.Path)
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
		if err := rejectNullBytes(p.Path); err != nil {
			return "", err
		}
		targetPath := expandHomePath(p.Path, home)
		if targetPath == "" {
			return "", errors.New("project path is required")
		}
		if abs, aErr := filepath.Abs(targetPath); aErr == nil {
			targetPath = filepath.Clean(abs)
		}
		if err := e.checkDeniedPath(targetPath); err != nil {
			return "", err
		}
		if err := RemoveAntigravityProject(home, p.Path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("%s is not a registered project; it is listed because it is inside a shared folder", targetPath)
			}
			return "", err
		}
		return `{"ok":true}`, nil

	default:
		return "", fmt.Errorf("unsupported host tool %q", req.Tool)
	}
}

func (e *Executor) resolveHostPath(ws, target string) (string, error) {
	if err := rejectNullBytes(target); err != nil {
		return "", err
	}
	target = strings.TrimSpace(target)
	if target == "" || target == "." {
		return ws, nil
	}
	home := e.effectiveHomeDir()
	if target == "~" && home != "" {
		return filepath.Clean(home), nil
	}
	if strings.HasPrefix(target, "~/") && home != "" {
		return filepath.Clean(filepath.Join(home, strings.TrimPrefix(target, "~/"))), nil
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target), nil
	}
	return filepath.Clean(filepath.Join(ws, target)), nil
}

func (e *Executor) validateWriteTarget(full string) (string, string, error) {
	if err := e.checkDeniedPath(full); err != nil {
		return "", "", err
	}
	policy := e.Policy()
	if !policy.AllowShell && isGitProtectedWritePath(full) {
		return "", "", fmt.Errorf("permission denied: writing to git metadata is blocked when shell execution is disabled (%s)", full)
	}
	if policy.SecurityMode != SecurityModeJailed {
		return "", "", nil
	}
	home := e.effectiveHomeDir()
	if err := checkSensitiveWritePath(full, home); err != nil {
		return "", "", err
	}
	return matchJailedRule(full, true, policy, home)
}

func hostSpillDir(home string) string {
	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		return filepath.Join(cacheDir, "tether-host", "spill")
	}
	if strings.TrimSpace(home) == "" {
		home, _ = os.UserHomeDir()
	}
	if strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".cache", "tether-host", "spill")
	}
	return filepath.Join(os.TempDir(), "tether-host", "spill")
}

func (e *Executor) spillIfLarge(text, prefix string) string {
	if len(text) <= fileops.MaxInlineBytes {
		return text
	}
	spillDir := hostSpillDir(e.effectiveHomeDir())
	_ = os.MkdirAll(spillDir, 0o700)
	name := fmt.Sprintf("%s-%s.txt", fileops.SanitizeSpillPrefix(prefix), strings.ReplaceAll(uuid.NewString(), "-", "")[:10])
	full := filepath.Join(spillDir, name)
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		return fileops.FormatSpilledOutput(text, "")
	}
	return fileops.FormatSpilledOutput(text, full)
}

func evalSymlinksBestEffort(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func isWithinDir(candidate, dir string) bool {
	rel, err := relPath(dir, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// relPath is filepath.Rel, case-folded on the usually case-insensitive macOS and Windows filesystems.
func relPath(base, target string) (string, error) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		base, target = strings.ToLower(base), strings.ToLower(target)
	}
	return filepath.Rel(base, target)
}

func (e *Executor) deniedConfigDirs() []string {
	var dirs []string
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" || d == "." {
			return
		}
		clean := filepath.Clean(d)
		dirs = append(dirs, clean)
		if resolved := evalSymlinksBestEffort(clean); resolved != clean {
			dirs = append(dirs, resolved)
		}
	}
	add(DefaultConfigDir())
	if home := e.effectiveHomeDir(); home != "" {
		add(filepath.Join(home, ".config", "tether-host"))
		add(filepath.Join(home, ".config", "tether-host-dev"))
	}
	return dirs
}

func (e *Executor) deniedSearchDirs() []string {
	cfgDirs := e.deniedConfigDirs()
	defaultDirs := fileops.DefaultDeniedSearchDirs(e.effectiveHomeDir())
	out := make([]string, 0, len(cfgDirs)+len(defaultDirs))
	out = append(out, cfgDirs...)
	out = append(out, defaultDirs...)
	return out
}

func (e *Executor) checkDeniedPath(full string) error {
	clean := filepath.Clean(full)
	resolved := evalSymlinksBestEffort(clean)
	for _, dir := range e.deniedConfigDirs() {
		if isWithinDir(clean, dir) || isWithinDir(resolved, dir) {
			return fmt.Errorf("permission denied: access to tether-host config directory is not allowed (%s)", full)
		}
	}
	return nil
}

var errFileExceedsMaxReadSize = errors.New("file exceeds maximum readable size")

func readOpenFileBounded(f *os.File, info os.FileInfo, displayPath string, maxBytes int64) ([]byte, error) {
	if info.IsDir() {
		return nil, fmt.Errorf("not a file (is a directory): %s", displayPath)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("read %s: %w (%d bytes)", displayPath, errFileExceedsMaxReadSize, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("read %s: %w (%d bytes)", displayPath, errFileExceedsMaxReadSize, maxBytes)
	}
	return data, nil
}

func readFileBounded(full string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(full)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return readOpenFileBounded(f, info, full, maxBytes)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	return writeReaderAtomic(path, bytes.NewReader(data), mode)
}

func writeReaderAtomic(path string, r io.Reader, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tether-write-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, r); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func copyToTempFile(f *os.File, displayPath string) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("not a file (is a directory): %s", displayPath)
	}
	if info.Size() > fileops.MaxReadBytes {
		return "", fmt.Errorf("file %s is %d bytes, over the %d-byte limit for document extraction", displayPath, info.Size(), fileops.MaxReadBytes)
	}
	tmp, err := os.CreateTemp("", "tether-extract-*"+filepath.Ext(displayPath))
	if err != nil {
		return "", err
	}
	_, err = io.Copy(tmp, io.LimitReader(f, fileops.MaxReadBytes))
	if cErr := tmp.Close(); err == nil {
		err = cErr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

func (e *Executor) extractDocument(ctx context.Context, full string) (string, error) {
	e.mu.Lock()
	fn := e.extractFunc
	e.mu.Unlock()
	if fn != nil {
		subCtx, cancel := context.WithTimeout(ctx, extractTimeout)
		defer cancel()
		return fn(subCtx, full)
	}
	return extractDocumentSubprocess(ctx, full)
}

func extractDocumentSubprocess(ctx context.Context, path string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate host binary for document extraction: %w", err)
	}
	subCtx, cancel := context.WithTimeout(ctx, extractTimeout)
	defer cancel()

	cmd := exec.CommandContext(subCtx, exe, "__extract", path)
	hideSubprocessWindow(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("extract %s: %s", path, msg)
		}
		return "", fmt.Errorf("extract %s: %w", path, err)
	}
	return stdout.String(), nil
}

func readTailView(f *os.File, displayPath string, startLine, endLine int) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("not a file (is a directory): %s", displayPath)
	}
	n := -startLine
	size := info.Size()

	if size <= fileops.MaxReadBytes {
		lines, total, rErr := fileops.ReadTailLines(io.LimitReader(f, fileops.MaxReadBytes), n)
		if rErr != nil {
			return "", rErr
		}
		if total == 0 {
			return fmt.Sprintf("File: %s (empty file, 0 lines)", displayPath), nil
		}
		start := total - len(lines) + 1
		end := total
		if endLine > 0 && endLine < total {
			end = endLine
			if end < start {
				end = start
			}
		}
		var b strings.Builder
		fmt.Fprintf(&b, "File: %s (lines %d-%d of %d)", displayPath, start, end, total)
		if end < total {
			fmt.Fprintf(&b, " [more lines available; pass start_line=%d]", end+1)
		}
		for i := start; i <= end; i++ {
			fmt.Fprintf(&b, "\n%4d | %s", i, lines[i-start])
		}
		return b.String(), nil
	}

	offset := size - tailSeekChunkBytes
	if offset < 0 {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	chunk, err := io.ReadAll(io.LimitReader(f, tailSeekChunkBytes*2))
	if err != nil {
		return "", err
	}
	if offset > 0 {
		if idx := bytes.IndexByte(chunk, '\n'); idx >= 0 {
			chunk = chunk[idx+1:]
		} else {
			chunk = fileops.TrimUTF8Start(chunk)
		}
	}
	lines, _, err := fileops.ReadTailLines(bytes.NewReader(chunk), n)
	if err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return fmt.Sprintf("File: %s (0 complete lines in final 2 MiB tail chunk of %d-byte file)", displayPath, size), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "File: %s (last %d lines; scanned final 2 MiB tail chunk of %d-byte file)", displayPath, len(lines), size)
	for _, line := range lines {
		fmt.Fprintf(&b, "\n     | %s", line)
	}
	return b.String(), nil
}

func (e *Executor) viewFile(ws string, p protocol.ViewFileParams) (string, error) {
	out, _, err := e.viewFileContext(context.Background(), ws, p)
	return out, err
}

func (e *Executor) viewFileContext(ctx context.Context, ws string, p protocol.ViewFileParams) (string, *protocol.Image, error) {
	full, err := e.resolveHostPath(ws, p.Path)
	if err != nil {
		return "", nil, err
	}
	if err := e.checkDeniedPath(full); err != nil {
		return "", nil, err
	}
	policy := e.Policy()

	if media.DocumentKind(full) != "" {
		if policy.SecurityMode == SecurityModeJailed {
			ruleRoot, rel, mErr := matchJailedRule(full, false, policy, e.effectiveHomeDir())
			if mErr != nil {
				return "", nil, mErr
			}
			root, oErr := os.OpenRoot(ruleRoot)
			if oErr != nil {
				return "", nil, oErr
			}
			f, fErr := root.Open(rel)
			_ = root.Close()
			if fErr != nil {
				return "", nil, fErr
			}
			// The extractor subprocess reads by path, so hand it a private copy made through
			// the jailed handle; otherwise a symlink swapped in after this check would be followed.
			tmpPath, cErr := copyToTempFile(f, full)
			_ = f.Close()
			if cErr != nil {
				return "", nil, cErr
			}
			defer os.Remove(tmpPath)
			text, exErr := e.extractDocument(ctx, tmpPath)
			if exErr != nil {
				return "", nil, exErr
			}
			return e.spillIfLarge(fileops.FormatViewLines(full, text, p.StartLine, p.EndLine), "view"), nil, nil
		} else {
			info, sErr := os.Stat(full)
			if sErr != nil {
				return "", nil, sErr
			}
			if info.IsDir() {
				return "", nil, fmt.Errorf("not a file (is a directory): %s", full)
			}
		}
		text, exErr := e.extractDocument(ctx, full)
		if exErr != nil {
			return "", nil, exErr
		}
		return e.spillIfLarge(fileops.FormatViewLines(full, text, p.StartLine, p.EndLine), "view"), nil, nil
	}

	if p.StartLine < 0 {
		var out string
		if policy.SecurityMode == SecurityModeJailed {
			ruleRoot, rel, mErr := matchJailedRule(full, false, policy, e.effectiveHomeDir())
			if mErr != nil {
				return "", nil, mErr
			}
			root, oErr := os.OpenRoot(ruleRoot)
			if oErr != nil {
				return "", nil, oErr
			}
			defer root.Close()
			f, fErr := root.Open(rel)
			if fErr != nil {
				return "", nil, fErr
			}
			defer f.Close()
			out, err = readTailView(f, full, p.StartLine, p.EndLine)
		} else {
			f, fErr := os.Open(full)
			if fErr != nil {
				return "", nil, fErr
			}
			defer f.Close()
			out, err = readTailView(f, full, p.StartLine, p.EndLine)
		}
		if err != nil {
			return "", nil, err
		}
		return e.spillIfLarge(out, "view"), nil, nil
	}

	var data []byte
	if policy.SecurityMode == SecurityModeJailed {
		ruleRoot, rel, mErr := matchJailedRule(full, false, policy, e.effectiveHomeDir())
		if mErr != nil {
			return "", nil, mErr
		}
		root, oErr := os.OpenRoot(ruleRoot)
		if oErr != nil {
			return "", nil, oErr
		}
		defer root.Close()
		f, fErr := root.Open(rel)
		if fErr != nil {
			return "", nil, fErr
		}
		defer f.Close()
		info, sErr := f.Stat()
		if sErr != nil {
			return "", nil, sErr
		}
		if info.IsDir() {
			entries, rErr := f.ReadDir(-1)
			if rErr != nil {
				return "", nil, rErr
			}
			return e.spillIfLarge(fileops.FormatDirListing(full, entries, e.deniedSearchDirs()), "dir"), nil, nil
		}
		data, err = readOpenFileBounded(f, info, full, fileops.MaxReadBytes)
	} else {
		if info, sErr := os.Stat(full); sErr == nil && info.IsDir() {
			out, lErr := fileops.ListDir(full, e.deniedSearchDirs())
			if lErr != nil {
				return "", nil, lErr
			}
			return e.spillIfLarge(out, "dir"), nil, nil
		}
		data, err = readFileBounded(full, fileops.MaxReadBytes)
	}
	if err != nil {
		return "", nil, err
	}
	if mimeType, w, h, ok := media.DetectImage(data); ok {
		if len(data) > media.MaxImageBytes {
			return "", nil, fmt.Errorf("image %s (%s, %s) exceeds the 2 MiB inline limit; resize or compress it via run_command before viewing", full, mimeType, media.FormatByteSize(int64(len(data))))
		}
		size := int64(len(data))
		caption := media.FormatImageCaption(full, mimeType, w, h, size)
		return caption, &protocol.Image{
			Data:     data,
			MimeType: mimeType,
			Width:    w,
			Height:   h,
			Size:     size,
		}, nil
	}
	return e.spillIfLarge(fileops.FormatViewLines(full, string(data), p.StartLine, p.EndLine), "view"), nil, nil
}

func (e *Executor) searchFiles(ctx context.Context, ws string, p protocol.SearchFilesParams) (string, error) {
	full, err := e.resolveHostPath(ws, p.Path)
	if err != nil {
		return "", err
	}
	if err := e.checkDeniedPath(full); err != nil {
		return "", err
	}
	policy := e.Policy()
	if policy.SecurityMode == SecurityModeJailed {
		ruleRoot, rel, mErr := matchJailedRule(full, false, policy, e.effectiveHomeDir())
		if mErr != nil {
			return "", mErr
		}
		root, oErr := os.OpenRoot(ruleRoot)
		if oErr != nil {
			return "", oErr
		}
		_, sErr := root.Stat(rel)
		_ = root.Close()
		if sErr != nil {
			return "", sErr
		}
	}
	res, err := fileops.Search(ctx, fileops.SearchOptions{
		Root:       full,
		Pattern:    p.Pattern,
		Glob:       p.Glob,
		MaxResults: p.MaxResults,
		DeniedDirs: e.deniedSearchDirs(),
	})
	if err != nil {
		return "", err
	}
	return e.spillIfLarge(res.Format(), "search"), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func isBinaryBytes(data []byte) bool {
	n := min(len(data), baselineBinarySniffBytes)
	return bytes.IndexByte(data[:n], 0) >= 0
}

func buildFileBaseline(filePath string, existed bool, orig []byte, mode os.FileMode, after []byte, deleted bool) protocol.FileChangeBaseline {
	afterHash := ""
	if !deleted {
		afterHash = sha256Hex(after)
	}
	b := protocol.FileChangeBaseline{
		Path:        filePath,
		Existed:     existed,
		Mode:        uint32(mode.Perm()),
		AfterSHA256: afterHash,
	}
	if existed {
		if len(orig) > maxBaselineBytes || isBinaryBytes(orig) {
			b.Skipped = true
			return b
		}
		b.Content = append([]byte(nil), orig...)
	}
	return b
}

func pathDedupKey(clean string) string {
	clean = filepath.Clean(clean)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func (e *Executor) createFile(ws string, p protocol.CreateFileParams) (string, error) {
	resp, err := e.createFileResponse(ws, p)
	if err != nil {
		return "", err
	}
	return resp.Output, nil
}

func (e *Executor) createFileResponse(ws string, p protocol.CreateFileParams) (protocol.ToolResponse, error) {
	full, err := e.resolveHostPath(ws, p.Path)
	if err != nil {
		return protocol.ToolResponse{}, err
	}
	ruleRoot, rel, err := e.validateWriteTarget(full)
	if err != nil {
		return protocol.ToolResponse{}, err
	}

	afterBytes := []byte(p.Content)
	existed := false
	var orig []byte
	var origMode os.FileMode
	origSkipped := false

	if ruleRoot != "" {
		root, oErr := os.OpenRoot(ruleRoot)
		if oErr != nil {
			return protocol.ToolResponse{}, oErr
		}
		defer root.Close()
		if info, sErr := root.Stat(rel); sErr == nil {
			if !p.Overwrite {
				return protocol.ToolResponse{}, fmt.Errorf("file %s already exists (pass overwrite=true to replace)", full)
			}
			if info.IsDir() {
				return protocol.ToolResponse{}, fmt.Errorf("cannot overwrite directory %s", full)
			}
			existed = true
			origMode = info.Mode().Perm()
			if info.Size() > maxBaselineBytes {
				origSkipped = true
			} else if f, fErr := root.Open(rel); fErr == nil {
				data, rErr := io.ReadAll(io.LimitReader(f, maxBaselineBytes+1))
				_ = f.Close()
				if rErr == nil {
					orig = data
				} else {
					origSkipped = true
				}
			} else {
				origSkipped = true
			}
		} else if !errors.Is(sErr, os.ErrNotExist) {
			return protocol.ToolResponse{}, sErr
		}
		if err := writeFileAtomicInRoot(root, rel, afterBytes, 0o644); err != nil {
			return protocol.ToolResponse{}, err
		}
	} else {
		if info, sErr := os.Stat(full); sErr == nil {
			if !p.Overwrite {
				return protocol.ToolResponse{}, fmt.Errorf("file %s already exists (pass overwrite=true to replace)", full)
			}
			if info.IsDir() {
				return protocol.ToolResponse{}, fmt.Errorf("cannot overwrite directory %s", full)
			}
			existed = true
			origMode = info.Mode().Perm()
			if info.Size() > maxBaselineBytes {
				origSkipped = true
			} else if f, fErr := os.Open(full); fErr == nil {
				data, rErr := io.ReadAll(io.LimitReader(f, maxBaselineBytes+1))
				_ = f.Close()
				if rErr == nil {
					orig = data
				} else {
					origSkipped = true
				}
			} else {
				origSkipped = true
			}
		} else if !errors.Is(sErr, os.ErrNotExist) {
			return protocol.ToolResponse{}, sErr
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return protocol.ToolResponse{}, err
		}
		if err := writeFileAtomic(full, afterBytes, 0o644); err != nil {
			return protocol.ToolResponse{}, err
		}
	}

	baseline := buildFileBaseline(full, existed, orig, origMode, afterBytes, false)
	if origSkipped {
		baseline.Skipped = true
		baseline.Content = nil
	}

	lineCount := 0
	if p.Content != "" {
		lineCount = strings.Count(strings.TrimSuffix(p.Content, "\n"), "\n") + 1
	}
	out := fmt.Sprintf("Wrote %s (%d bytes, %d lines)", full, len(p.Content), lineCount)
	return protocol.ToolResponse{
		Output:    out,
		Baselines: []protocol.FileChangeBaseline{baseline},
	}, nil
}

type editOpKind int

const (
	editOpText editOpKind = iota
	editOpDelete
	editOpMove
)

type preparedEditOp struct {
	kind          editOpKind
	full          string
	ruleRoot      string
	rel           string
	dstFull       string
	dstRuleRoot   string
	dstRel        string
	origBytes     []byte
	origMode      os.FileMode
	rollbackBytes []byte
	hasRollback   bool
	updatedBytes  []byte
	diffStr       string
	totalReplaced int
}

func (e *Executor) editFile(ws string, p protocol.EditFileParams) (string, error) {
	resp, err := e.editFileResponse(ws, p)
	if err != nil {
		return "", err
	}
	return resp.Output, nil
}

func (e *Executor) editFileResponse(ws string, p protocol.EditFileParams) (protocol.ToolResponse, error) {
	var items []protocol.EditFileParams
	if len(p.Files) > 0 {
		if strings.TrimSpace(p.Path) != "" || p.OldText != "" || p.NewText != "" || p.ReplaceAll || len(p.Edits) > 0 || p.Delete || strings.TrimSpace(p.MoveTo) != "" {
			return protocol.ToolResponse{}, errors.New("cannot combine files batch with top-level path, old_text, new_text, edits, delete, or move_to")
		}
		if len(p.Files) > maxBatchEditFiles {
			return protocol.ToolResponse{}, fmt.Errorf("edit_file batch supports at most %d files (got %d)", maxBatchEditFiles, len(p.Files))
		}
		items = p.Files
	} else {
		items = []protocol.EditFileParams{p}
	}

	multi := len(items) > 1
	batchErr := func(idx int, itemPath string, err error) error {
		if !multi || err == nil {
			return err
		}
		label := strings.TrimSpace(itemPath)
		if label == "" {
			label = "(empty path)"
		}
		return fmt.Errorf("files[%d] (%s): %w", idx, label, err)
	}

	// Phase A: validate and prepare all operations in memory before touching disk.
	seen := make(map[string]struct{}, len(items)*2)
	ops := make([]preparedEditOp, 0, len(items))

	for idx, item := range items {
		if len(item.Files) > 0 {
			return protocol.ToolResponse{}, batchErr(idx, item.Path, errors.New("nested files batches are not allowed"))
		}
		if strings.TrimSpace(item.Path) == "" {
			return protocol.ToolResponse{}, batchErr(idx, item.Path, errors.New("path is required"))
		}
		full, err := e.resolveHostPath(ws, item.Path)
		if err != nil {
			return protocol.ToolResponse{}, batchErr(idx, item.Path, err)
		}
		srcKey := pathDedupKey(full)
		if _, dup := seen[srcKey]; dup {
			return protocol.ToolResponse{}, batchErr(idx, item.Path, fmt.Errorf("duplicate path in edit_file batch: %s", full))
		}
		seen[srcKey] = struct{}{}

		ruleRoot, rel, err := e.validateWriteTarget(full)
		if err != nil {
			return protocol.ToolResponse{}, batchErr(idx, item.Path, err)
		}

		isDelete := item.Delete
		isMove := strings.TrimSpace(item.MoveTo) != ""
		hasTextEdit := item.OldText != "" || len(item.Edits) > 0
		hasExtraTextFields := item.NewText != "" || item.ReplaceAll

		modes := 0
		if isDelete {
			modes++
		}
		if isMove {
			modes++
		}
		if hasTextEdit {
			modes++
		}
		if modes > 1 || ((isDelete || isMove) && hasExtraTextFields) {
			return protocol.ToolResponse{}, batchErr(idx, item.Path, fmt.Errorf("edit_file for %s: delete, move_to, and text edits are mutually exclusive", full))
		}

		switch {
		case isDelete:
			orig, rollback, hasRollback, mode, err := readRegularFileBaseline(ruleRoot, rel, full, multi)
			if err != nil {
				return protocol.ToolResponse{}, batchErr(idx, item.Path, err)
			}
			ops = append(ops, preparedEditOp{
				kind:          editOpDelete,
				full:          full,
				ruleRoot:      ruleRoot,
				rel:           rel,
				origBytes:     orig,
				origMode:      mode,
				rollbackBytes: rollback,
				hasRollback:   hasRollback,
			})

		case isMove:
			dstFull, err := e.resolveHostPath(ws, item.MoveTo)
			if err != nil {
				return protocol.ToolResponse{}, batchErr(idx, item.Path, err)
			}
			dstKey := pathDedupKey(dstFull)
			if srcKey == dstKey {
				return protocol.ToolResponse{}, batchErr(idx, item.Path, fmt.Errorf("cannot move %s onto itself", full))
			}
			if _, dup := seen[dstKey]; dup {
				return protocol.ToolResponse{}, batchErr(idx, item.Path, fmt.Errorf("duplicate path in edit_file batch: %s", dstFull))
			}
			seen[dstKey] = struct{}{}

			dstRuleRoot, dstRel, err := e.validateWriteTarget(dstFull)
			if err != nil {
				return protocol.ToolResponse{}, batchErr(idx, item.Path, err)
			}
			orig, _, _, mode, err := readRegularFileBaseline(ruleRoot, rel, full, false)
			if err != nil {
				return protocol.ToolResponse{}, batchErr(idx, item.Path, err)
			}
			if err := ensureNotExists(dstRuleRoot, dstRel, dstFull); err != nil {
				return protocol.ToolResponse{}, batchErr(idx, item.Path, err)
			}
			ops = append(ops, preparedEditOp{
				kind:        editOpMove,
				full:        full,
				ruleRoot:    ruleRoot,
				rel:         rel,
				dstFull:     dstFull,
				dstRuleRoot: dstRuleRoot,
				dstRel:      dstRel,
				origBytes:   orig,
				origMode:    mode,
			})

		default:
			hunks, err := fileops.NormalizeEditHunks(item.OldText, item.NewText, item.ReplaceAll, item.Edits)
			if err != nil {
				return protocol.ToolResponse{}, batchErr(idx, item.Path, err)
			}
			orig, mode, err := readRegularFileForEdit(ruleRoot, rel, full)
			if err != nil {
				return protocol.ToolResponse{}, batchErr(idx, item.Path, err)
			}
			updated, diffStr, totalReplaced, err := fileops.ApplyEdits(full, string(orig), hunks)
			if err != nil {
				return protocol.ToolResponse{}, batchErr(idx, item.Path, err)
			}
			ops = append(ops, preparedEditOp{
				kind:          editOpText,
				full:          full,
				ruleRoot:      ruleRoot,
				rel:           rel,
				origBytes:     orig,
				origMode:      mode,
				updatedBytes:  []byte(updated),
				diffStr:       diffStr,
				totalReplaced: totalReplaced,
			})
		}
	}

	// Phase B: apply all prepared operations, rolling back in reverse order on failure.
	applied := 0
	var applyErr error
	for i := range ops {
		if err := applyPreparedEditOp(&ops[i]); err != nil {
			applyErr = batchErr(i, items[i].Path, err)
			break
		}
		applied++
	}
	if applyErr != nil {
		var rollbackErrs []string
		for i := applied - 1; i >= 0; i-- {
			if rbErr := rollbackPreparedEditOp(&ops[i]); rbErr != nil {
				rollbackErrs = append(rollbackErrs, fmt.Sprintf("%s: %v", ops[i].full, rbErr))
			}
		}
		if len(rollbackErrs) > 0 {
			return protocol.ToolResponse{}, fmt.Errorf("%w (rollback failed for %s)", applyErr, strings.Join(rollbackErrs, "; "))
		}
		return protocol.ToolResponse{}, applyErr
	}

	// Phase C: format combined output and build baselines.
	parts := make([]string, 0, len(ops))
	baselines := make([]protocol.FileChangeBaseline, 0, len(ops))
	for _, op := range ops {
		switch op.kind {
		case editOpText:
			diffStr := op.diffStr
			if diffStr == "" {
				diffStr = "(no textual diff)"
			}
			parts = append(parts, fmt.Sprintf("Updated %s (%d replacement(s)).\n%s", op.full, op.totalReplaced, diffStr))
			baselines = append(baselines, buildFileBaseline(op.full, true, op.origBytes, op.origMode, op.updatedBytes, false))

		case editOpDelete:
			parts = append(parts, formatDeleteOutput(op.full, op.origBytes))
			baselines = append(baselines, buildFileBaseline(op.full, true, op.origBytes, op.origMode, nil, true))

		case editOpMove:
			parts = append(parts, fmt.Sprintf("Moved %s -> %s.", op.full, op.dstFull))
			srcBase := buildFileBaseline(op.full, true, op.origBytes, op.origMode, nil, true)
			var dstBase protocol.FileChangeBaseline
			if srcBase.Skipped {
				dstBase = protocol.FileChangeBaseline{
					Path:    op.dstFull,
					Existed: false,
					Skipped: true,
				}
			} else {
				dstBase = buildFileBaseline(op.dstFull, false, nil, 0, op.origBytes, false)
				dstBase.LinkedPath = op.full
			}
			baselines = append(baselines, srcBase, dstBase)
		}
	}

	combined := strings.Join(parts, "\n\n")
	uiOut := fileops.TrimUTF8End(combined, maxUIOutputBytes)
	llmOut := e.spillIfLarge(combined, "diff")
	return protocol.ToolResponse{
		Output:    llmOut,
		UIOutput:  uiOut,
		Baselines: baselines,
	}, nil
}

// readRegularFileBaseline verifies via Lstat that the target exists and is a regular file
// (never a directory or symlink), then reads up to maxBaselineBytes+1 bytes for baseline
// capture. When captureRollback is true and the file fits within fileops.MaxReadBytes, it
// also returns the full bytes for mid-batch rollback.
func readRegularFileBaseline(ruleRoot, rel, full string, captureRollback bool) (baseline []byte, rollback []byte, hasRollback bool, mode os.FileMode, err error) {
	mode = os.FileMode(0o644)
	var root *os.Root
	var info os.FileInfo
	if ruleRoot != "" {
		root, err = os.OpenRoot(ruleRoot)
		if err != nil {
			return nil, nil, false, 0, err
		}
		defer root.Close()
		info, err = root.Lstat(rel)
	} else {
		info, err = os.Lstat(full)
	}
	if err != nil {
		return nil, nil, false, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, false, 0, fmt.Errorf("target must be a regular file (not a directory or symlink): %s", full)
	}
	if info.Mode().Perm() != 0 {
		mode = info.Mode().Perm()
	}

	var f *os.File
	if root != nil {
		f, err = root.Open(rel)
	} else {
		f, err = os.Open(full)
	}
	if err != nil {
		return nil, nil, false, 0, err
	}
	defer f.Close()

	sample, err := io.ReadAll(io.LimitReader(f, maxBaselineBytes+1))
	if err != nil {
		return nil, nil, false, 0, err
	}
	if !captureRollback {
		return sample, nil, false, mode, nil
	}
	if len(sample) <= maxBaselineBytes {
		return sample, sample, true, mode, nil
	}
	if info.Size() <= fileops.MaxReadBytes {
		remLimit := int64(fileops.MaxReadBytes) - int64(len(sample))
		rest, rErr := io.ReadAll(io.LimitReader(f, remLimit+1))
		if rErr == nil && int64(len(sample)+len(rest)) <= fileops.MaxReadBytes {
			fullData := make([]byte, len(sample)+len(rest))
			copy(fullData, sample)
			copy(fullData[len(sample):], rest)
			return sample, fullData, true, mode, nil
		}
	}
	return sample, nil, false, mode, nil
}

func readRegularFileForEdit(ruleRoot, rel, full string) ([]byte, os.FileMode, error) {
	mode := os.FileMode(0o644)
	if ruleRoot != "" {
		root, err := os.OpenRoot(ruleRoot)
		if err != nil {
			return nil, 0, err
		}
		defer root.Close()
		info, err := root.Stat(rel)
		if err != nil {
			return nil, 0, err
		}
		if !info.Mode().IsRegular() {
			return nil, 0, fmt.Errorf("not a regular file: %s", full)
		}
		if info.Mode().Perm() != 0 {
			mode = info.Mode().Perm()
		}
		data, err := readFileBoundedInRoot(root, rel, full, fileops.MaxReadBytes)
		return data, mode, err
	}
	info, err := os.Stat(full)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("not a regular file: %s", full)
	}
	if info.Mode().Perm() != 0 {
		mode = info.Mode().Perm()
	}
	data, err := readFileBounded(full, fileops.MaxReadBytes)
	return data, mode, err
}

func ensureNotExists(ruleRoot, rel, full string) error {
	if ruleRoot != "" {
		root, err := os.OpenRoot(ruleRoot)
		if err != nil {
			return err
		}
		defer root.Close()
		if _, err := root.Lstat(rel); err == nil {
			return fmt.Errorf("destination %s already exists", full)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if _, err := os.Lstat(full); err == nil {
		return fmt.Errorf("destination %s already exists", full)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func writeTargetFile(ruleRoot, rel, full string, data []byte, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	if ruleRoot != "" {
		root, err := os.OpenRoot(ruleRoot)
		if err != nil {
			return err
		}
		defer root.Close()
		return writeFileAtomicInRoot(root, rel, data, mode)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(full, data, mode)
}

func removeTargetFile(ruleRoot, rel, full string) error {
	if ruleRoot != "" {
		root, err := os.OpenRoot(ruleRoot)
		if err != nil {
			return err
		}
		defer root.Close()
		return root.Remove(rel)
	}
	return os.Remove(full)
}

func isCrossDeviceErr(err error) bool {
	if errors.Is(err, syscall.EXDEV) {
		return true
	}
	// Windows returns ERROR_NOT_SAME_DEVICE (17) on cross-drive renames.
	return runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(17))
}

func copyTargetFileAtomic(srcRuleRoot, srcRel, srcFull, dstRuleRoot, dstRel, dstFull string, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	var srcRoot *os.Root
	var srcFile *os.File
	var err error
	if srcRuleRoot != "" {
		srcRoot, err = os.OpenRoot(srcRuleRoot)
		if err != nil {
			return err
		}
		defer srcRoot.Close()
		srcFile, err = srcRoot.Open(srcRel)
	} else {
		srcFile, err = os.Open(srcFull)
	}
	if err != nil {
		return err
	}
	defer srcFile.Close()

	if dstRuleRoot != "" {
		dstRoot, err := os.OpenRoot(dstRuleRoot)
		if err != nil {
			return err
		}
		defer dstRoot.Close()
		return writeReaderAtomicInRoot(dstRoot, dstRel, srcFile, mode)
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o755); err != nil {
		return err
	}
	return writeReaderAtomic(dstFull, srcFile, mode)
}

func moveTargetFile(srcRuleRoot, srcRel, srcFull, dstRuleRoot, dstRel, dstFull string, mode os.FileMode) error {
	if srcRuleRoot == "" && dstRuleRoot == "" {
		if err := os.MkdirAll(filepath.Dir(dstFull), 0o755); err != nil {
			return err
		}
		err := os.Rename(srcFull, dstFull)
		if err == nil {
			return nil
		}
		if !isCrossDeviceErr(err) {
			return err
		}
	} else if srcRuleRoot != "" && srcRuleRoot == dstRuleRoot {
		root, err := os.OpenRoot(srcRuleRoot)
		if err != nil {
			return err
		}
		cleanDstRel := filepath.Clean(dstRel)
		if dir := filepath.Dir(cleanDstRel); dir != "." && dir != "" {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				_ = root.Close()
				return err
			}
		}
		err = root.Rename(filepath.Clean(srcRel), cleanDstRel)
		_ = root.Close()
		if err == nil {
			return nil
		}
		if !isCrossDeviceErr(err) {
			return err
		}
	}

	if err := copyTargetFileAtomic(srcRuleRoot, srcRel, srcFull, dstRuleRoot, dstRel, dstFull, mode); err != nil {
		return err
	}
	if err := removeTargetFile(srcRuleRoot, srcRel, srcFull); err != nil {
		_ = removeTargetFile(dstRuleRoot, dstRel, dstFull)
		return err
	}
	return nil
}

func applyPreparedEditOp(op *preparedEditOp) error {
	switch op.kind {
	case editOpText:
		return writeTargetFile(op.ruleRoot, op.rel, op.full, op.updatedBytes, op.origMode)
	case editOpDelete:
		return removeTargetFile(op.ruleRoot, op.rel, op.full)
	case editOpMove:
		return moveTargetFile(op.ruleRoot, op.rel, op.full, op.dstRuleRoot, op.dstRel, op.dstFull, op.origMode)
	default:
		return errors.New("unknown edit operation")
	}
}

func rollbackPreparedEditOp(op *preparedEditOp) error {
	switch op.kind {
	case editOpText:
		return writeTargetFile(op.ruleRoot, op.rel, op.full, op.origBytes, op.origMode)
	case editOpDelete:
		if !op.hasRollback {
			return fmt.Errorf("deleted file exceeds %d-byte rollback buffer", fileops.MaxReadBytes)
		}
		return writeTargetFile(op.ruleRoot, op.rel, op.full, op.rollbackBytes, op.origMode)
	case editOpMove:
		return moveTargetFile(op.dstRuleRoot, op.dstRel, op.dstFull, op.ruleRoot, op.rel, op.full, op.origMode)
	default:
		return errors.New("unknown edit operation")
	}
}

func formatDeleteOutput(full string, orig []byte) string {
	const maxDeleteDiffBytes = 64 * 1024
	if len(orig) == 0 || len(orig) > maxDeleteDiffBytes || isBinaryBytes(orig) {
		return fmt.Sprintf("Deleted %s.", full)
	}
	base := path.Base(strings.ReplaceAll(full, "\\", "/"))
	diffStr, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(string(orig)),
		B:        nil,
		FromFile: "a/" + base,
		ToFile:   "/dev/null",
		Context:  2,
	})
	if err != nil || diffStr == "" {
		return fmt.Sprintf("Deleted %s.", full)
	}
	return fmt.Sprintf("Deleted %s.\n%s", full, diffStr)
}

func (e *Executor) revertFile(ws string, p protocol.RevertFileParams) error {
	if strings.TrimSpace(p.Path) == "" {
		return errors.New("path is required")
	}
	full, err := e.resolveHostPath(ws, p.Path)
	if err != nil {
		return err
	}
	ruleRoot, rel, err := e.validateWriteTarget(full)
	if err != nil {
		return err
	}

	var root *os.Root
	if ruleRoot != "" {
		root, err = os.OpenRoot(ruleRoot)
		if err != nil {
			return err
		}
		defer root.Close()
	}

	curExists := false
	curSHA := ""
	var info os.FileInfo
	var sErr error
	if root != nil {
		info, sErr = root.Lstat(rel)
	} else {
		info, sErr = os.Lstat(full)
	}
	if sErr == nil {
		if info.IsDir() {
			return fmt.Errorf("cannot revert %s: target is a directory", full)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("cannot revert %s: target is not a regular file", full)
		}
		curExists = true
		if !p.Force {
			var curBytes []byte
			if root != nil {
				curBytes, err = readFileBoundedInRoot(root, rel, full, fileops.MaxReadBytes)
			} else {
				curBytes, err = readFileBounded(full, fileops.MaxReadBytes)
			}
			if err != nil {
				if errors.Is(err, errFileExceedsMaxReadSize) {
					return fmt.Errorf("conflict: %s exceeds readable size and has changed since the agent last edited it", full)
				}
				return err
			}
			curSHA = sha256Hex(curBytes)
		}
	} else if !errors.Is(sErr, os.ErrNotExist) {
		return sErr
	}

	if !p.Force && curSHA != p.ExpectedSHA256 {
		return fmt.Errorf("conflict: %s has changed since the agent last edited it", full)
	}

	if p.Existed {
		mode := os.FileMode(p.Mode).Perm()
		if mode == 0 {
			mode = 0o644
		}
		if root != nil {
			return writeFileAtomicInRoot(root, rel, p.Content, mode)
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		return writeFileAtomic(full, p.Content, mode)
	}

	if !curExists {
		return nil
	}
	if root != nil {
		if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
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
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	setProcessGroup(cmd)
	return cmd
}

func (e *Executor) runCommand(ctx context.Context, sessionID, ws string, p protocol.RunCommandParams) (string, error) {
	if !e.Policy().AllowShell {
		return "", errShellDisabled
	}
	if strings.TrimSpace(p.Command) == "" {
		return "", errors.New("command is required")
	}
	cwd := ws
	if strings.TrimSpace(p.Cwd) != "" {
		var err error
		cwd, err = e.resolveHostPath(ws, p.Cwd)
		if err != nil {
			return "", err
		}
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
		return e.formatCompletedHostCommand(cwd, lt), nil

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
			return e.formatCompletedHostCommand(cwd, lt), nil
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

		return e.spillIfLarge(protocol.FormatPromotedCommand(snap, waitDur), "cmd"), nil
	}
}

func (e *Executor) formatCompletedHostCommand(cwd string, lt *localTask) string {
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
	return e.spillIfLarge(b.String(), "cmd")
}

type hostSkill struct {
	Name        string
	Description string
	Path        string
	Body        string
	AllowedRoot string
}

func discoverHostSkills(ws, home string) []hostSkill {
	if strings.TrimSpace(home) == "" {
		home, _ = os.UserHomeDir()
	}

	type skillRoot struct {
		dir         string
		isPlugins   bool
		overrides   map[string]bool
		allowedRoot string
	}
	roots := []skillRoot{
		{dir: filepath.Join(ws, ".agents", "skills"), allowedRoot: ws},
		{dir: filepath.Join(ws, ".gemini", "skills"), allowedRoot: ws},
		{dir: filepath.Join(ws, ".agents", "plugins"), isPlugins: true, allowedRoot: ws},
	}
	if home != "" {
		geminiCfgDir := filepath.Join(home, ".gemini", "config")
		roots = append(roots,
			skillRoot{dir: filepath.Join(home, ".agents", "skills")},
			skillRoot{dir: filepath.Join(home, ".gemini", "skills")},
			skillRoot{
				dir:       filepath.Join(geminiCfgDir, "plugins"),
				isPlugins: true,
				overrides: agentcfg.LoadPluginOverrides(geminiCfgDir),
			},
		)
	}

	deniedDirs := agentcfg.DefaultDeniedDirs(home)
	seen := make(map[string]struct{})
	var skills []hostSkill
	for _, r := range roots {
		base := filepath.Clean(r.dir)
		info, err := os.Stat(base)
		if err != nil || !info.IsDir() {
			continue
		}
		walkOpts := agentcfg.WalkOptions{
			MaxDepth:    16,
			MaxFiles:    2000,
			SkipHidden:  true,
			DeniedDirs:  deniedDirs,
			AllowedRoot: r.allowedRoot,
			HomeDir:     home,
		}
		var skillPaths []string
		_ = agentcfg.WalkFollowingSymlinks(base, walkOpts, func(p string, d os.DirEntry, wErr error) error {
			if wErr != nil {
				return nil
			}
			if d.IsDir() {
				if r.isPlugins && filepath.Dir(p) == base {
					if !agentcfg.IsPluginEnabled(p, d.Name(), r.overrides) {
						return filepath.SkipDir
					}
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
			raw, err := readFileBounded(skillFile, 256*1024)
			if err != nil {
				continue
			}
			text := string(raw)
			fm := agentcfg.ParseFrontmatter(text)
			name := filepath.Base(filepath.Dir(skillFile))
			if fm.Name != "" {
				name = fm.Name
			}
			key := strings.ToLower(name)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			skills = append(skills, hostSkill{
				Name:        name,
				Description: fm.Description,
				Path:        skillFile,
				Body:        text,
				AllowedRoot: r.allowedRoot,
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
	home := e.effectiveHomeDir()
	skills := discoverHostSkills(ws, home)
	deniedDirs := agentcfg.DefaultDeniedDirs(home)
	var avail []string
	for _, sk := range skills {
		avail = append(avail, sk.Name)
		if strings.EqualFold(sk.Name, name) {
			walkOpts := agentcfg.WalkOptions{
				MaxDepth:    16,
				MaxFiles:    2000,
				SkipHidden:  true,
				DeniedDirs:  deniedDirs,
				AllowedRoot: sk.AllowedRoot,
				HomeDir:     home,
			}
			var siblings []string
			skillDir := filepath.Dir(sk.Path)
			_ = agentcfg.WalkFollowingSymlinks(skillDir, walkOpts, func(p string, d os.DirEntry, err error) error {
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

func (e *Executor) checkJailedWorkspace(ws string) error {
	policy := e.Policy()
	if policy.SecurityMode != SecurityModeJailed {
		return nil
	}
	_, _, err := matchJailedRule(ws, false, policy, e.effectiveHomeDir())
	return err
}

func collectMarkdownFilesInDir(dir string, denied []string, allowedRoot, homeDir string) []string {
	cleanDir := filepath.Clean(dir)
	info, err := os.Stat(cleanDir)
	if err != nil || !info.IsDir() {
		return nil
	}
	var files []string
	walkOpts := agentcfg.WalkOptions{
		MaxDepth:    1,
		MaxFiles:    2000,
		SkipHidden:  true,
		DeniedDirs:  denied,
		AllowedRoot: allowedRoot,
		HomeDir:     homeDir,
	}
	_ = agentcfg.WalkFollowingSymlinks(cleanDir, walkOpts, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	return files
}

func collectPluginRuleFiles(pluginsDir string, overrides map[string]bool, denied []string, allowedRoot, homeDir string) []string {
	base := filepath.Clean(pluginsDir)
	info, err := os.Stat(base)
	if err != nil || !info.IsDir() {
		return nil
	}
	type pluginEntry struct {
		name string
		dir  string
	}
	var plugins []pluginEntry
	walkOpts := agentcfg.WalkOptions{
		MaxDepth:    1,
		MaxFiles:    2000,
		SkipHidden:  true,
		DeniedDirs:  denied,
		AllowedRoot: allowedRoot,
		HomeDir:     homeDir,
	}
	_ = agentcfg.WalkFollowingSymlinks(base, walkOpts, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil || !d.IsDir() {
			return nil
		}
		if filepath.Clean(p) == base {
			return nil
		}
		if agentcfg.IsPluginEnabled(p, d.Name(), overrides) {
			plugins = append(plugins, pluginEntry{name: d.Name(), dir: p})
		}
		return filepath.SkipDir
	})
	sort.Slice(plugins, func(i, j int) bool {
		return plugins[i].name < plugins[j].name
	})

	var files []string
	for _, pl := range plugins {
		files = append(files, collectMarkdownFilesInDir(filepath.Join(pl.dir, "rules"), denied, allowedRoot, homeDir)...)
	}
	return files
}

func readRuleCandidate(rp string, precedence int, denied []string) (agentcfg.RuleCandidate, bool) {
	cleanRP := filepath.Clean(rp)
	canon, err := filepath.EvalSymlinks(cleanRP)
	if err != nil {
		canon = cleanRP
	} else {
		canon = filepath.Clean(canon)
	}
	for _, d := range denied {
		if fileops.IsWithinDir(cleanRP, d) || fileops.IsWithinDir(canon, d) {
			return agentcfg.RuleCandidate{}, false
		}
	}
	f, err := os.Open(cleanRP)
	if err != nil {
		return agentcfg.RuleCandidate{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return agentcfg.RuleCandidate{}, false
	}
	data, err := io.ReadAll(io.LimitReader(f, agentcfg.MaxRuleFileBytes+4096))
	if err != nil {
		return agentcfg.RuleCandidate{}, false
	}
	return agentcfg.RuleCandidate{
		Path:          cleanRP,
		CanonicalPath: canon,
		Content:       string(data),
		Precedence:    precedence,
	}, true
}

func (e *Executor) buildSnapshot(ctx context.Context, ws string) protocol.WorkspaceSnapshot {
	snap := protocol.WorkspaceSnapshot{Workspace: ws}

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

	// Git honors repo config such as core.fsmonitor, so it counts as shell execution.
	if e.Policy().AllowShell {
		if out, _, code, gErr := runQuickCmd(ctx, ws, "git rev-parse --abbrev-ref HEAD 2>/dev/null"); gErr == nil && code == 0 {
			snap.GitBranch = strings.TrimSpace(out)
			if stOut, _, sCode, sErr := runQuickCmd(ctx, ws, "git status --short 2>/dev/null | head -n 50"); sErr == nil && sCode == 0 {
				snap.GitStatus = strings.TrimSpace(stOut)
			}
		}
	}

	home := e.effectiveHomeDir()
	denied := append(agentcfg.DefaultDeniedDirs(home), e.deniedConfigDirs()...)
	var candidates []agentcfg.RuleCandidate
	addRuleFile := func(rp string, precedence int) {
		if cand, ok := readRuleCandidate(rp, precedence, denied); ok {
			candidates = append(candidates, cand)
		}
	}

	// Precedence 0: workspace root AGENTS.md and GEMINI.md (must remain inside ws).
	cleanWS := filepath.Clean(ws)
	resolvedWS := evalSymlinksBestEffort(cleanWS)
	addWorkspaceRootRuleFile := func(rp string) {
		resolved := evalSymlinksBestEffort(rp)
		if !fileops.IsWithinDir(resolved, cleanWS) && !fileops.IsWithinDir(resolved, resolvedWS) {
			return
		}
		addRuleFile(rp, 0)
	}
	addWorkspaceRootRuleFile(filepath.Join(ws, "AGENTS.md"))
	addWorkspaceRootRuleFile(filepath.Join(ws, "GEMINI.md"))

	// Precedence 1: workspace rule directories.
	for _, dir := range []string{
		filepath.Join(ws, "rules"),
		filepath.Join(ws, ".agents", "rules"),
		filepath.Join(ws, ".gemini", "rules"),
	} {
		for _, rp := range collectMarkdownFilesInDir(dir, denied, ws, home) {
			addRuleFile(rp, 1)
		}
	}

	// Precedence 2: user-global rules under ~/.gemini/config/rules.
	if home != "" {
		for _, rp := range collectMarkdownFilesInDir(filepath.Join(home, ".gemini", "config", "rules"), denied, "", home) {
			addRuleFile(rp, 2)
		}
	}

	// Precedence 3: enabled plugin rules (user and workspace plugins, deterministically sorted).
	if home != "" {
		geminiCfgDir := filepath.Join(home, ".gemini", "config")
		overrides := agentcfg.LoadPluginOverrides(geminiCfgDir)
		for _, rp := range collectPluginRuleFiles(filepath.Join(geminiCfgDir, "plugins"), overrides, denied, "", home) {
			addRuleFile(rp, 3)
		}
	}
	for _, rp := range collectPluginRuleFiles(filepath.Join(ws, ".agents", "plugins"), nil, denied, ws, home) {
		addRuleFile(rp, 3)
	}

	snap.Rules = agentcfg.SelectRules(candidates, agentcfg.HostWorkspaceCandidates(ws), home)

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
func (e *Executor) streamTaskOutput(sessionID string, lt *localTask, interval time.Duration) {
	ticker := time.NewTicker(interval)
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
	stdoutRing := fileops.NewRingBuffer(ringBufCap)
	stderrRing := fileops.NewRingBuffer(ringBufCap)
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

	go e.streamTaskOutput(sessionID, lt, taskStreamInterval)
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

func waitForLocalTaskOutput(ctx context.Context, lt *localTask, startTotal int64, wait, idle time.Duration) {
	select {
	case <-lt.doneCh:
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
		case <-lt.doneCh:
			return
		case <-deadline.C:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			cur := lt.stdout.Total() + lt.stderr.Total()
			if cur != lastTotal {
				lastTotal = cur
				lastChange = time.Now()
			} else if !lastChange.IsZero() && time.Since(lastChange) >= idle {
				return
			}
		}
	}
}

func (e *Executor) manageTask(ctx context.Context, sessionID, ws string, p protocol.ManageTaskParams) (string, error) {
	if !e.Policy().AllowShell {
		return "", errShellDisabled
	}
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
			var err error
			cwd, err = e.resolveHostPath(ws, p.Cwd)
			if err != nil {
				return "", err
			}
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
		// Poll waits for activity but returns the usual tail, so output produced
		// between calls (or before the task exited) isn't dropped.
		if p.WaitMs > 0 {
			wait, idle := protocol.ClampTaskWait(p.WaitMs, p.IdleMs)
			waitForLocalTaskOutput(ctx, lt, lt.stdout.Total()+lt.stderr.Total(), wait, idle)
		}
		snap := lt.snapshot(tailCap)
		raw, _ := json.MarshalIndent(snap, "", "  ")
		return e.spillIfLarge(string(raw), "task-"+lt.info.ID), nil

	case "send_input":
		lt, err := e.findTask(sessionID, p.TaskID)
		if err != nil {
			return "", err
		}
		var outOffset, errOffset int64
		if p.WaitMs > 0 {
			outOffset = lt.stdout.Total()
			errOffset = lt.stderr.Total()
		}
		if err := lt.writeStdin(p.Input); err != nil {
			return "", err
		}
		if p.WaitMs > 0 {
			wait, idle := protocol.ClampTaskWait(p.WaitMs, p.IdleMs)
			waitForLocalTaskOutput(ctx, lt, outOffset+errOffset, wait, idle)
			snap := lt.snapshotSince(outOffset, errOffset)
			raw, _ := json.MarshalIndent(snap, "", "  ")
			return e.spillIfLarge(string(raw), "task-"+lt.info.ID), nil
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
		return e.spillIfLarge(string(raw), "tasks"), nil

	default:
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
