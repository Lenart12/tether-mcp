package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Lenart12/tether-mcp/internal/agentcfg"
	"github.com/Lenart12/tether-mcp/internal/fileops"
	"github.com/Lenart12/tether-mcp/internal/media"
	"github.com/Lenart12/tether-mcp/internal/protocol"
)

const (
	documentExtractTimeout = 15 * time.Second
	listDirTimeout         = 10 * time.Second
	searchFilesTimeout     = 25 * time.Second
	maxBaselineBytes       = 512 * 1024 // 512 KiB
	maxEditBatchFiles      = 20
	maxUIOutputBytes       = 64 * 1024 // 64 KiB
)

func (m *Manager) Snapshot(ctx context.Context, containerID, workspace, workspaceName string) (*protocol.WorkspaceSnapshot, error) {
	ws := ResolvePOSIXPath(m.cfg.DefaultWorkspace, workspace)
	snap := &protocol.WorkspaceSnapshot{
		Workspace:      ws,
		WorkspaceName:  workspaceName,
		IdleTTLSeconds: int(m.cfg.IdleTTL.Seconds()),
	}

	// Top-level files
	if out, _, code, err := m.execShell(ctx, containerID, ws, `ls -1A 2>/dev/null | head -n 100`, 5*time.Second); err == nil && code == 0 {
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if line != "" {
				snap.FilesTopLevel = append(snap.FilesTopLevel, line)
			}
		}
	}

	// Git snapshot if inside a git repo
	if branch, _, code, err := m.execShell(ctx, containerID, ws, `git rev-parse --abbrev-ref HEAD 2>/dev/null`, 5*time.Second); err == nil && code == 0 {
		snap.GitBranch = strings.TrimSpace(branch)
		if st, _, scode, serr := m.execShell(ctx, containerID, ws, `git status --short 2>/dev/null | head -n 50`, 5*time.Second); serr == nil && scode == 0 {
			snap.GitStatus = strings.TrimSpace(st)
		}
	}

	// Rules discovery
	snap.Rules = m.discoverRules(ctx, containerID, ws, workspaceName)

	// Skills 1-line index
	skills, _ := m.discoverSkills(ctx, containerID, ws)
	for _, sk := range skills {
		snap.Skills = append(snap.Skills, protocol.SkillSummary{
			Name:        sk.Name,
			Description: sk.Description,
			Path:        sk.Path,
		})
	}

	return snap, nil
}

// ViewFile reads a UTF-8 text file, lists a directory, detects inline raster images (PNG/JPEG/GIF/WebP up to 2 MiB),
// or extracts text from PDF/DOCX/XLSX inside the container, with 1-based line numbers and 10 KiB spill-to-disk.
func (m *Manager) ViewFile(ctx context.Context, containerID, workspace string, p protocol.ViewFileParams) (string, *protocol.Image, error) {
	target := ResolvePOSIXPath(workspace, p.Path)

	var content string
	switch kind := media.DocumentKind(target); kind {
	case "pdf", "docx", "xlsx":
		cmd := []string{"tether-extract", target}
		extractCtx, cancel := context.WithTimeout(ctx, documentExtractTimeout)
		defer cancel()

		out, stderr, code, err := m.execRaw(extractCtx, containerID, ResolvePOSIXPath(workspace, "."), cmd)
		if err != nil {
			if errors.Is(extractCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				return "", nil, fmt.Errorf("extract %s (%s): timed out after %s", target, kind, documentExtractTimeout)
			}
			return "", nil, fmt.Errorf("extract %s (%s): %w", target, kind, err)
		}
		if code != 0 {
			if msg := strings.TrimSpace(stderr); msg != "" {
				return "", nil, fmt.Errorf("extract %s (%s) failed (exit %d): %s", target, kind, code, msg)
			}
			return "", nil, fmt.Errorf("extract %s (%s) failed (exit %d)", target, kind, code)
		}
		content = out
	default:
		raw, err := m.readFile(ctx, containerID, target)
		if err != nil {
			if errors.Is(err, errIsDirectory) {
				listCtx, cancel := context.WithTimeout(ctx, listDirTimeout)
				defer cancel()

				out, stderr, code, listErr := m.execRaw(listCtx, containerID, ResolvePOSIXPath(workspace, "."), []string{"tether-extract", "listdir", "--", target})
				if listErr != nil {
					if errors.Is(listCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
						return "", nil, fmt.Errorf("list directory %s: timed out after %s", target, listDirTimeout)
					}
					return "", nil, fmt.Errorf("list directory %s: %w", target, listErr)
				}
				if code != 0 {
					if msg := strings.TrimSpace(stderr); msg != "" {
						return "", nil, fmt.Errorf("list directory %s failed (exit %d): %s", target, code, msg)
					}
					return "", nil, fmt.Errorf("list directory %s failed (exit %d)", target, code)
				}
				spilled, spillErr := m.spillIfLarge(ctx, containerID, out, "listdir")
				return spilled, nil, spillErr
			}
			return "", nil, err
		}
		if mimeType, w, h, ok := media.DetectImage(raw); ok {
			if len(raw) > media.MaxImageBytes {
				return "", nil, fmt.Errorf("image %s (%s, %s) exceeds the 2 MiB inline limit; resize or compress it via run_command before viewing", target, mimeType, media.FormatByteSize(int64(len(raw))))
			}
			size := int64(len(raw))
			caption := media.FormatImageCaption(target, mimeType, w, h, size)
			return caption, &protocol.Image{
				Data:     raw,
				MimeType: mimeType,
				Width:    w,
				Height:   h,
				Size:     size,
			}, nil
		}
		content = string(raw)
	}

	formatted := FormatViewLines(target, content, p.StartLine, p.EndLine)
	out, err := m.spillIfLarge(ctx, containerID, formatted, "view")
	return out, nil, err
}

// SearchFiles runs file-name or regex content search inside the sandbox via tether-extract search.
func (m *Manager) SearchFiles(ctx context.Context, containerID, workspace string, p protocol.SearchFilesParams) (string, error) {
	target := ResolvePOSIXPath(workspace, p.Path)
	args := []string{"tether-extract", "search", "-root", target}
	if p.Pattern != "" {
		args = append(args, "-pattern", p.Pattern)
	}
	if p.Glob != "" {
		args = append(args, "-glob", p.Glob)
	}
	if p.MaxResults > 0 {
		args = append(args, "-max-results", strconv.Itoa(p.MaxResults))
	}

	searchCtx, cancel := context.WithTimeout(ctx, searchFilesTimeout)
	defer cancel()

	out, stderr, code, err := m.execRaw(searchCtx, containerID, ResolvePOSIXPath(workspace, "."), args)
	if err != nil {
		if errors.Is(searchCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return "", fmt.Errorf("search %s: timed out after %s", target, searchFilesTimeout)
		}
		return "", fmt.Errorf("search %s: %w", target, err)
	}
	if code != 0 {
		if msg := strings.TrimSpace(stderr); msg != "" {
			return "", fmt.Errorf("search %s failed: %s", target, msg)
		}
		return "", fmt.Errorf("search %s failed (exit %d)", target, code)
	}
	return m.spillIfLarge(ctx, containerID, out, "search")
}

func buildSandboxBaseline(filePath string, existed bool, orig []byte, mode os.FileMode, after []byte, deleted bool) protocol.FileChangeBaseline {
	bl := protocol.FileChangeBaseline{
		Path:    filePath,
		Existed: existed,
	}
	if !deleted {
		sum := sha256.Sum256(after)
		bl.AfterSHA256 = hex.EncodeToString(sum[:])
	}
	if !existed {
		if !deleted && (len(after) > maxBaselineBytes || bytes.IndexByte(after, 0) >= 0) {
			bl.Skipped = true
		}
		return bl
	}
	if len(orig) > maxBaselineBytes || bytes.IndexByte(orig, 0) >= 0 {
		bl.Skipped = true
		return bl
	}
	bl.Content = append([]byte(nil), orig...)
	if perm := mode.Perm(); perm != 0 {
		bl.Mode = uint32(perm)
	}
	return bl
}

// CreateFile writes a new UTF-8 file (creating parent dirs), refusing overwrite unless Overwrite=true.
func (m *Manager) CreateFile(ctx context.Context, containerID, workspace string, p protocol.CreateFileParams) (protocol.ToolResponse, error) {
	if strings.TrimSpace(p.Path) == "" {
		return protocol.ToolResponse{}, errors.New("path is required")
	}
	target := ResolvePOSIXPath(workspace, p.Path)

	stat, exists, err := m.statPath(ctx, containerID, target)
	if err != nil {
		return protocol.ToolResponse{}, err
	}
	if exists && !p.Overwrite {
		return protocol.ToolResponse{}, fmt.Errorf("file already exists: %s (use edit_file or pass overwrite=true)", target)
	}

	var orig []byte
	var origMode os.FileMode
	if exists {
		if stat.Mode.IsDir() {
			return protocol.ToolResponse{}, fmt.Errorf("%w: %s", errIsDirectory, target)
		}
		orig, err = m.readFileBounded(ctx, containerID, target, maxBaselineBytes+1)
		if err != nil {
			return protocol.ToolResponse{}, err
		}
		origMode = stat.Mode.Perm()
		if origMode == 0 {
			origMode = 0o644
		}
	}

	after := []byte(p.Content)
	if err := m.writeFile(ctx, containerID, target, after); err != nil {
		return protocol.ToolResponse{}, err
	}

	lines := 0
	if p.Content != "" {
		lines = strings.Count(strings.TrimSuffix(p.Content, "\n"), "\n") + 1
	}
	out := fmt.Sprintf("Wrote %d bytes (%d lines) to %s", len(p.Content), lines, target)
	return protocol.ToolResponse{
		Output:    out,
		Baselines: []protocol.FileChangeBaseline{buildSandboxBaseline(target, exists, orig, origMode, after, false)},
	}, nil
}

type editOpKind int

const (
	editOpText editOpKind = iota
	editOpDelete
	editOpMove
)

type preparedEdit struct {
	kind      editOpKind
	target    string
	dst       string
	orig      []byte
	mode      os.FileMode
	updated   []byte
	section   string
	baselines []protocol.FileChangeBaseline
}

// EditFile applies one or more targeted search-and-replace edits, deletions, or moves
// (single file or up to 20 files in a batch) and returns a unified diff with baselines.
func (m *Manager) EditFile(ctx context.Context, containerID, workspace string, p protocol.EditFileParams) (protocol.ToolResponse, error) {
	var items []protocol.EditFileParams
	isBatch := len(p.Files) > 0
	if isBatch {
		if p.Path != "" || p.OldText != "" || p.NewText != "" || p.ReplaceAll || len(p.Edits) > 0 || p.Delete || p.MoveTo != "" {
			return protocol.ToolResponse{}, errors.New("cannot combine files batch with top-level path, old_text, new_text, replace_all, edits, delete, or move_to")
		}
		if len(p.Files) > maxEditBatchFiles {
			return protocol.ToolResponse{}, fmt.Errorf("edit_file batch supports at most %d files (got %d)", maxEditBatchFiles, len(p.Files))
		}
		items = p.Files
	} else {
		items = []protocol.EditFileParams{p}
	}

	seen := make(map[string]struct{}, len(items)*2)
	prepared := make([]preparedEdit, 0, len(items))

	for i, item := range items {
		itemPrefix := ""
		if isBatch {
			itemPrefix = fmt.Sprintf("files[%d]: ", i)
		}
		if len(item.Files) > 0 {
			return protocol.ToolResponse{}, fmt.Errorf("%snested files batch is not allowed", itemPrefix)
		}
		if strings.TrimSpace(item.Path) == "" {
			return protocol.ToolResponse{}, fmt.Errorf("%spath is required", itemPrefix)
		}

		target := ResolvePOSIXPath(workspace, item.Path)
		if _, dup := seen[target]; dup {
			return protocol.ToolResponse{}, fmt.Errorf("%sduplicate path in edit_file batch: %s", itemPrefix, target)
		}
		seen[target] = struct{}{}

		moveToRaw := strings.TrimSpace(item.MoveTo)
		hasDelete := item.Delete
		hasMove := moveToRaw != ""
		hasText := item.OldText != "" || item.NewText != "" || item.ReplaceAll || len(item.Edits) > 0

		if hasDelete && (hasMove || hasText) {
			return protocol.ToolResponse{}, fmt.Errorf("%sdelete cannot be combined with move_to or text edits", itemPrefix)
		}
		if hasMove && hasText {
			return protocol.ToolResponse{}, fmt.Errorf("%smove_to cannot be combined with text edits", itemPrefix)
		}

		switch {
		case hasDelete:
			ok, err := m.isRegularNonSymlink(ctx, containerID, target)
			if err != nil {
				return protocol.ToolResponse{}, fmt.Errorf("%s%w", itemPrefix, err)
			}
			if !ok {
				return protocol.ToolResponse{}, fmt.Errorf("%scannot delete %s: must be an existing regular file (not a directory or symlink)", itemPrefix, target)
			}
			raw, err := m.readFile(ctx, containerID, target)
			if err != nil {
				return protocol.ToolResponse{}, fmt.Errorf("%s%w", itemPrefix, err)
			}
			mode := os.FileMode(m.statFileMode(ctx, containerID, target))
			var section string
			if bytes.IndexByte(raw, 0) < 0 && len(raw) <= maxBaselineBytes {
				diff, _ := fileops.ComputeUnifiedDiff(target, string(raw), "")
				if diff != "" {
					section = fmt.Sprintf("Deleted %s.\n%s", target, diff)
				} else {
					section = fmt.Sprintf("Deleted %s.", target)
				}
			} else {
				section = fmt.Sprintf("Deleted %s.", target)
			}
			prepared = append(prepared, preparedEdit{
				kind:      editOpDelete,
				target:    target,
				orig:      raw,
				mode:      mode,
				section:   section,
				baselines: []protocol.FileChangeBaseline{buildSandboxBaseline(target, true, raw, mode, nil, true)},
			})

		case hasMove:
			dst := ResolvePOSIXPath(workspace, moveToRaw)
			if dst == target {
				return protocol.ToolResponse{}, fmt.Errorf("%scannot move %s onto itself", itemPrefix, target)
			}
			if _, dup := seen[dst]; dup {
				return protocol.ToolResponse{}, fmt.Errorf("%sduplicate path in edit_file batch: %s", itemPrefix, dst)
			}
			seen[dst] = struct{}{}

			ok, err := m.isRegularNonSymlink(ctx, containerID, target)
			if err != nil {
				return protocol.ToolResponse{}, fmt.Errorf("%s%w", itemPrefix, err)
			}
			if !ok {
				return protocol.ToolResponse{}, fmt.Errorf("%scannot move %s: source must be an existing regular file (not a directory or symlink)", itemPrefix, target)
			}
			dstFree, err := m.pathNotExistsOrSymlink(ctx, containerID, dst)
			if err != nil {
				return protocol.ToolResponse{}, fmt.Errorf("%s%w", itemPrefix, err)
			}
			if !dstFree {
				return protocol.ToolResponse{}, fmt.Errorf("%scannot move %s to %s: destination already exists", itemPrefix, target, dst)
			}
			raw, err := m.readFile(ctx, containerID, target)
			if err != nil {
				return protocol.ToolResponse{}, fmt.Errorf("%s%w", itemPrefix, err)
			}
			mode := os.FileMode(m.statFileMode(ctx, containerID, target))
			srcBL := buildSandboxBaseline(target, true, raw, mode, nil, true)
			dstBL := buildSandboxBaseline(dst, false, nil, 0, raw, false)
			if srcBL.Skipped {
				dstBL.Skipped = true
			} else {
				dstBL.LinkedPath = target
			}
			prepared = append(prepared, preparedEdit{
				kind:      editOpMove,
				target:    target,
				dst:       dst,
				orig:      raw,
				mode:      mode,
				section:   fmt.Sprintf("Moved %s -> %s.", target, dst),
				baselines: []protocol.FileChangeBaseline{srcBL, dstBL},
			})

		default:
			hunks, err := fileops.NormalizeEditHunks(item.OldText, item.NewText, item.ReplaceAll, item.Edits)
			if err != nil {
				return protocol.ToolResponse{}, fmt.Errorf("%s%w", itemPrefix, err)
			}
			raw, err := m.readFile(ctx, containerID, target)
			if err != nil {
				return protocol.ToolResponse{}, fmt.Errorf("%s%w", itemPrefix, err)
			}
			updated, diff, replaced, err := fileops.ApplyEdits(target, string(raw), hunks)
			if err != nil {
				return protocol.ToolResponse{}, fmt.Errorf("%s%w", itemPrefix, err)
			}
			mode := os.FileMode(m.statFileMode(ctx, containerID, target))
			updatedBytes := []byte(updated)
			prepared = append(prepared, preparedEdit{
				kind:      editOpText,
				target:    target,
				orig:      raw,
				mode:      mode,
				updated:   updatedBytes,
				section:   fmt.Sprintf("Updated %s (%d replacement(s)).\n%s", target, replaced, diff),
				baselines: []protocol.FileChangeBaseline{buildSandboxBaseline(target, true, raw, mode, updatedBytes, false)},
			})
		}
	}

	applied := make([]preparedEdit, 0, len(prepared))
	for i, op := range prepared {
		var applyErr error
		switch op.kind {
		case editOpText:
			applyErr = m.writeFileWithMode(ctx, containerID, op.target, op.updated, int64(op.mode.Perm()))
		case editOpDelete:
			applyErr = m.removeFile(ctx, containerID, op.target)
		case editOpMove:
			applyErr = m.moveFile(ctx, containerID, op.target, op.dst)
		}
		if applyErr != nil {
			rbErrs := m.rollbackPreparedEdits(ctx, containerID, applied)
			baseErr := applyErr
			if isBatch {
				baseErr = fmt.Errorf("files[%d]: %w", i, applyErr)
			}
			if len(rbErrs) > 0 {
				return protocol.ToolResponse{}, fmt.Errorf("%w; rollback failed for %s", baseErr, strings.Join(rbErrs, "; "))
			}
			return protocol.ToolResponse{}, baseErr
		}
		applied = append(applied, op)
	}

	sections := make([]string, 0, len(applied))
	baselines := make([]protocol.FileChangeBaseline, 0, len(applied))
	for _, op := range applied {
		sections = append(sections, op.section)
		baselines = append(baselines, op.baselines...)
	}

	var combined string
	if len(sections) == 1 {
		combined = sections[0]
	} else {
		trimmed := make([]string, len(sections))
		for i, s := range sections {
			trimmed[i] = strings.TrimRight(s, "\n")
		}
		combined = strings.Join(trimmed, "\n\n")
	}

	spilled, err := m.spillIfLarge(ctx, containerID, combined, "diff")
	if err != nil {
		spilled = fileops.FormatSpilledOutput(combined, "")
	}
	return protocol.ToolResponse{
		Output:    spilled,
		UIOutput:  fileops.TrimUTF8End(combined, maxUIOutputBytes),
		Baselines: baselines,
	}, nil
}

func (m *Manager) rollbackPreparedEdits(ctx context.Context, containerID string, applied []preparedEdit) []string {
	if len(applied) == 0 {
		return nil
	}
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	var errs []string
	for i := len(applied) - 1; i >= 0; i-- {
		prev := applied[i]
		switch prev.kind {
		case editOpText, editOpDelete:
			if err := m.writeFileWithMode(rbCtx, containerID, prev.target, prev.orig, int64(prev.mode.Perm())); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", prev.target, err))
			}
		case editOpMove:
			if err := m.moveFile(rbCtx, containerID, prev.dst, prev.target); err != nil {
				if writeErr := m.writeFileWithMode(rbCtx, containerID, prev.target, prev.orig, int64(prev.mode.Perm())); writeErr != nil {
					errs = append(errs, fmt.Sprintf("%s: %v", prev.target, writeErr))
				} else if rmErr := m.removeFile(rbCtx, containerID, prev.dst); rmErr != nil {
					errs = append(errs, fmt.Sprintf("%s: %v", prev.dst, rmErr))
				}
			}
		}
	}
	return errs
}

// RevertFile restores a file to its pre-session baseline (or deletes it if created during this session).
func (m *Manager) RevertFile(ctx context.Context, containerID, workspace string, p protocol.RevertFileParams) error {
	if strings.TrimSpace(p.Path) == "" {
		return errors.New("path is required")
	}
	target := ResolvePOSIXPath(workspace, p.Path)

	stat, exists, err := m.statPath(ctx, containerID, target)
	if err != nil {
		return err
	}
	if exists && stat.Mode.IsDir() {
		return fmt.Errorf("cannot revert %s: path is a directory", target)
	}

	var curSHA string
	if exists {
		raw, readErr := m.readFile(ctx, containerID, target)
		if readErr != nil {
			if errors.Is(readErr, errIsDirectory) {
				return fmt.Errorf("cannot revert %s: path is a directory", target)
			}
			if !p.Force {
				return readErr
			}
		} else {
			sum := sha256.Sum256(raw)
			curSHA = hex.EncodeToString(sum[:])
		}
	}

	if !p.Force && curSHA != p.ExpectedSHA256 {
		return fmt.Errorf("conflict: %s has changed since the agent last edited it", target)
	}

	if p.Existed {
		mode := int64(os.FileMode(p.Mode).Perm())
		if mode == 0 {
			mode = 0o644
		}
		return m.writeFileWithMode(ctx, containerID, target, p.Content, mode)
	}

	if !exists {
		return nil
	}
	ok, err := m.isRegularNonSymlink(ctx, containerID, target)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("cannot delete %s: not a regular file", target)
	}
	return m.removeFile(ctx, containerID, target)
}

// RunCommand executes a shell command inside the sandbox. If it does not finish within the
// blocking wait window (default 30s, max 45s), it is automatically promoted to a background task.
func (m *Manager) RunCommand(ctx context.Context, userID, containerID, workspace string, p protocol.RunCommandParams) (string, error) {
	if strings.TrimSpace(p.Command) == "" {
		return "", errors.New("command is required")
	}
	workdir := ResolvePOSIXPath(workspace, p.Cwd)
	waitDur := protocol.ClampRunCommandWait(p.Timeout)

	h, err := m.startTaskExec(ctx, userID, containerID, workdir, p.SessionID, p.Command, false)
	if err != nil {
		return "", err
	}

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-h.doneCh:
		return m.formatCompletedSandboxCommand(ctx, containerID, workdir, h)

	case <-ctx.Done():
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.stopTaskHandle(stopCtx, h, true)
		return "", ctx.Err()

	case <-timer.C:
		h.eventMu.Lock()
		h.mu.Lock()
		if h.reaped {
			h.mu.Unlock()
			h.eventMu.Unlock()
			<-h.doneCh
			return m.formatCompletedSandboxCommand(ctx, containerID, workdir, h)
		}
		h.promoted = true
		h.mu.Unlock()

		m.tasksMu.Lock()
		if m.tasks[p.SessionID] == nil {
			m.tasks[p.SessionID] = make(map[string]*taskHandle)
		}
		m.tasks[p.SessionID][h.id] = h
		cb := m.onTaskEvent
		m.tasksMu.Unlock()

		snap := h.snapshot(defaultPollTail)
		if cb != nil {
			cb(TaskEvent{
				SessionID: p.SessionID,
				UserID:    userID,
				Kind:      "task_updated",
				Task:      h.snapshot(512),
			})
		}
		h.eventMu.Unlock()

		return m.spillIfLarge(ctx, containerID, protocol.FormatPromotedCommand(snap, waitDur), "cmd")
	}
}

func (m *Manager) formatCompletedSandboxCommand(ctx context.Context, containerID, workdir string, h *taskHandle) (string, error) {
	h.mu.Lock()
	exitCode := -1
	if h.exitCode != nil {
		exitCode = *h.exitCode
	}
	h.mu.Unlock()

	stdout, outBytes, outTrim := h.stdout.Tail(0)
	stderr, errBytes, errTrim := h.stderr.Tail(0)

	var b strings.Builder
	fmt.Fprintf(&b, "cwd=%s\nexit=%d", workdir, exitCode)
	if outTrim {
		fmt.Fprintf(&b, "\n--- stdout (trimmed to last 256 KiB; %d bytes total) ---\n%s", outBytes, stdout)
	} else {
		fmt.Fprintf(&b, "\n--- stdout ---\n%s", stdout)
	}
	if errTrim {
		fmt.Fprintf(&b, "\n--- stderr (trimmed to last 256 KiB; %d bytes total) ---\n%s", errBytes, stderr)
	} else {
		fmt.Fprintf(&b, "\n--- stderr ---\n%s", stderr)
	}
	return m.spillIfLarge(ctx, containerID, b.String(), "cmd")
}

// ReadSkill loads the full SKILL.md and sibling resource listing for a named skill inside the sandbox.
func (m *Manager) ReadSkill(ctx context.Context, containerID, workspace, name string) (string, error) {
	ws := ResolvePOSIXPath(workspace, ".")
	skills, err := m.discoverSkills(ctx, containerID, ws)
	if err != nil {
		return "", err
	}
	var match *discoveredSkill
	var names []string
	for i := range skills {
		names = append(names, skills[i].Name)
		if strings.EqualFold(skills[i].Name, name) {
			match = &skills[i]
		}
	}
	if match == nil {
		avail := "(none found)"
		if len(names) > 0 {
			avail = strings.Join(names, ", ")
		}
		return "", fmt.Errorf("skill %q not found; available: %s", name, avail)
	}

	raw, err := m.readFile(ctx, containerID, match.Path)
	if err != nil {
		return "", err
	}
	skillDir := path.Dir(match.Path)
	out, _, _, findErr := m.execRaw(ctx, containerID, skillDir, []string{"sh", "-c", `find -L . -maxdepth 16 -type f -print0 2>/dev/null`})
	var siblings []string
	if findErr == nil {
		for _, entry := range strings.Split(out, "\x00") {
			rel := strings.TrimPrefix(entry, "./")
			if rel != "" && rel != "SKILL.md" {
				siblings = append(siblings, rel)
			}
		}
		sort.Strings(siblings)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Path: %s\n\n%s", match.Path, string(raw))
	if len(siblings) > 0 {
		fmt.Fprintf(&b, "\n\n--- Sibling resources (%d) ---\n%s", len(siblings), strings.Join(siblings, "\n"))
	}
	return m.spillIfLarge(ctx, containerID, b.String(), "skill-"+name)
}

// --- Internal Docker helpers ---

type discoveredSkill struct {
	Name        string
	Description string
	Path        string
}

func (m *Manager) discoverSkills(ctx context.Context, containerID, ws string) ([]discoveredSkill, error) {
	roots := []string{
		path.Join(ws, ".agents/skills"),
		path.Join(ws, ".gemini/skills"),
		path.Join(ws, ".agents/plugins"),
		"/root/.agents/skills",
		"/root/.gemini/skills",
		"/root/.gemini/config/plugins",
	}
	args := []string{"sh", "-c", `for d in "$@"; do [ -d "$d" ] && find -L "$d" -maxdepth 16 -type f -name SKILL.md -print0 2>/dev/null; printf '\0'; done`, "--"}
	args = append(args, roots...)
	out, _, _, err := m.execRaw(ctx, containerID, ws, args)
	if err != nil {
		return nil, err
	}

	var paths []string
	var group []string
	for _, p := range strings.Split(out, "\x00") {
		if p == "" {
			if len(group) > 0 {
				sort.Strings(group)
				paths = append(paths, group...)
				group = nil
			}
			continue
		}
		group = append(group, p)
	}
	if len(group) > 0 {
		sort.Strings(group)
		paths = append(paths, group...)
	}

	seen := make(map[string]discoveredSkill)
	for _, p := range paths {
		raw, err := m.readFile(ctx, containerID, p)
		if err != nil {
			continue
		}
		fm := agentcfg.ParseFrontmatter(string(raw))
		name := fm.Name
		if name == "" {
			name = path.Base(path.Dir(p))
		}
		if _, exists := seen[name]; !exists {
			seen[name] = discoveredSkill{
				Name:        name,
				Description: fm.Description,
				Path:        p,
			}
		}
	}

	result := make([]discoveredSkill, 0, len(seen))
	for _, s := range seen {
		result = append(result, s)
	}
	sort.Slice(result, func(i, j int) bool {
		return strings.ToLower(result[i].Name) < strings.ToLower(result[j].Name)
	})
	return result, nil
}

func (m *Manager) discoverRules(ctx context.Context, containerID, ws, workspaceName string) []protocol.RuleDoc {
	script := `ws="$1"
emit_dir() {
  prec="$1"
  dir="$2"
  [ -d "$dir" ] || return 0
  find -L "$dir" -maxdepth 1 -type f -name '*.md' -exec sh -c 'prec="$1"; shift; for p in "$@"; do printf "%s\t%s\0" "$prec" "$p"; done' -- "$prec" {} + 2>/dev/null
}
for f in "$ws/AGENTS.md" "$ws/GEMINI.md"; do
  [ -f "$f" ] && printf '0\t%s\0' "$f"
done
emit_dir 1 "$ws/rules"
emit_dir 1 "$ws/.agents/rules"
emit_dir 1 "$ws/.gemini/rules"
emit_dir 2 "/root/.gemini/config/rules"
for d in /root/.gemini/config/plugins/*/rules "$ws"/.agents/plugins/*/rules; do
  emit_dir 3 "$d"
done`

	out, _, _, err := m.execRaw(ctx, containerID, ws, []string{"sh", "-c", script, "--", ws})
	if err != nil {
		return nil
	}

	type ruleEntry struct {
		prec int
		path string
	}
	var entries []ruleEntry
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		precStr, filePath, ok := strings.Cut(rec, "\t")
		if !ok || filePath == "" {
			continue
		}
		prec, convErr := strconv.Atoi(strings.TrimSpace(precStr))
		if convErr != nil {
			continue
		}
		entries = append(entries, ruleEntry{prec: prec, path: filePath})
	}
	for start := 0; start < len(entries); {
		end := start + 1
		dir := path.Dir(entries[start].path)
		for end < len(entries) && entries[end].prec == entries[start].prec && path.Dir(entries[end].path) == dir {
			end++
		}
		sort.Slice(entries[start:end], func(i, j int) bool {
			return entries[start+i].path < entries[start+j].path
		})
		start = end
	}

	const maxRuleReadBytes = int64(agentcfg.MaxRuleFileBytes + 4096)
	var candidates []agentcfg.RuleCandidate
	for _, entry := range entries {
		raw, readErr := m.readFileBounded(ctx, containerID, entry.path, maxRuleReadBytes)
		if readErr != nil {
			continue
		}
		candidates = append(candidates, agentcfg.RuleCandidate{
			Path:       entry.path,
			Content:    string(raw),
			Precedence: entry.prec,
		})
	}
	return selectSandboxRules(candidates, ws, workspaceName)
}

func selectSandboxRules(candidates []agentcfg.RuleCandidate, ws, workspaceName string) []protocol.RuleDoc {
	return agentcfg.SelectRules(candidates, agentcfg.SandboxWorkspaceCandidates(ws, workspaceName), "/root")
}
