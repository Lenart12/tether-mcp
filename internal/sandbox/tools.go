package sandbox

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

func (m *Manager) Snapshot(ctx context.Context, containerID, workspace string) (*protocol.WorkspaceSnapshot, error) {
	ws := ResolvePOSIXPath(m.cfg.DefaultWorkspace, workspace)
	snap := &protocol.WorkspaceSnapshot{
		Workspace:      ws,
		IdleTTLSeconds: int(m.cfg.IdleTTL.Seconds()),
		DownstreamMCPs: []string{},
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
	snap.Rules = m.discoverRules(ctx, containerID, ws)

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

// ViewFile reads a UTF-8 text file with 1-based line numbers and 10 KiB spill-to-disk.
func (m *Manager) ViewFile(ctx context.Context, containerID, workspace string, p protocol.ViewFileParams) (string, error) {
	target := ResolvePOSIXPath(workspace, p.Path)
	raw, err := m.readFile(ctx, containerID, target)
	if err != nil {
		return "", err
	}
	formatted := FormatViewLines(target, string(raw), p.StartLine, p.EndLine)
	return m.spillIfLarge(ctx, containerID, formatted, "view")
}

// CreateFile writes a new UTF-8 file (creating parent dirs), refusing overwrite unless Overwrite=true.
func (m *Manager) CreateFile(ctx context.Context, containerID, workspace string, p protocol.CreateFileParams) (string, error) {
	target := ResolvePOSIXPath(workspace, p.Path)
	if !p.Overwrite {
		exists, err := m.pathExists(ctx, containerID, target)
		if err != nil {
			return "", err
		}
		if exists {
			return "", fmt.Errorf("file already exists: %s (use edit_file or pass overwrite=true)", target)
		}
	}
	if err := m.writeFile(ctx, containerID, target, []byte(p.Content)); err != nil {
		return "", err
	}
	lines := 0
	if p.Content != "" {
		lines = strings.Count(strings.TrimSuffix(p.Content, "\n"), "\n") + 1
	}
	return fmt.Sprintf("Wrote %d bytes (%d lines) to %s", len(p.Content), lines, target), nil
}

// EditFile applies a targeted search-and-replace edit and returns a unified diff.
func (m *Manager) EditFile(ctx context.Context, containerID, workspace string, p protocol.EditFileParams) (string, error) {
	target := ResolvePOSIXPath(workspace, p.Path)
	if p.OldText == "" {
		return "", errors.New("old_text must not be empty")
	}
	raw, err := m.readFile(ctx, containerID, target)
	if err != nil {
		return "", err
	}
	original := string(raw)
	count := strings.Count(original, p.OldText)
	if count == 0 {
		return "", fmt.Errorf("old_text not found in %s", target)
	}
	if count > 1 && !p.ReplaceAll {
		return "", fmt.Errorf("old_text matched %d times in %s; provide more context or set replace_all=true", count, target)
	}

	var updated string
	replaced := 1
	if p.ReplaceAll {
		updated = strings.ReplaceAll(original, p.OldText, p.NewText)
		replaced = count
	} else {
		updated = strings.Replace(original, p.OldText, p.NewText, 1)
	}

	mode := m.statFileMode(ctx, containerID, target)
	if err := m.writeFileWithMode(ctx, containerID, target, []byte(updated), mode); err != nil {
		return "", err
	}
	diff, err := ComputeUnifiedDiff(target, original, updated)
	if err != nil {
		return "", err
	}
	return m.spillIfLarge(ctx, containerID, fmt.Sprintf("Updated %s (%d replacement(s)).\n%s", target, replaced, diff), "diff")
}

// RunCommand executes a shell command inside the sandbox with timeout and 10 KiB spill-to-disk.
func (m *Manager) RunCommand(ctx context.Context, containerID, workspace string, p protocol.RunCommandParams) (string, error) {
	if strings.TrimSpace(p.Command) == "" {
		return "", errors.New("command is required")
	}
	workdir := ResolvePOSIXPath(workspace, p.Cwd)
	timeoutSec := p.Timeout
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	if timeoutSec > 300 {
		timeoutSec = 300
	}

	stdout, stderr, exitCode, err := m.execShell(ctx, containerID, workdir, p.Command, time.Duration(timeoutSec)*time.Second)
	if err != nil {
		return "", err
	}
	combined := fmt.Sprintf("cwd=%s\nexit=%d\n--- stdout ---\n%s\n--- stderr ---\n%s", workdir, exitCode, stdout, stderr)
	return m.spillIfLarge(ctx, containerID, combined, "cmd")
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
	out, _, code, _ := m.execRaw(ctx, containerID, skillDir, []string{"find", ".", "-type", "f"})
	var siblings []string
	if code == 0 {
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			rel := strings.TrimPrefix(strings.TrimSpace(line), "./")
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
		"/root/.agents/skills",
		"/root/.gemini/skills",
		"/root/.gemini/config/plugins",
	}
	args := []string{"sh", "-c", `for d in "$@"; do [ -d "$d" ] && find "$d" -type f -name SKILL.md 2>/dev/null; done`, "--"}
	args = append(args, roots...)
	out, _, _, err := m.execRaw(ctx, containerID, ws, args)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]discoveredSkill)
	paths := strings.Split(strings.TrimSpace(out), "\n")
	sort.Strings(paths)
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		raw, err := m.readFile(ctx, containerID, p)
		if err != nil {
			continue
		}
		meta := ParseFrontmatter(string(raw))
		name := meta["name"]
		if name == "" {
			name = path.Base(path.Dir(p))
		}
		if _, exists := seen[name]; !exists {
			seen[name] = discoveredSkill{
				Name:        name,
				Description: meta["description"],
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

func (m *Manager) discoverRules(ctx context.Context, containerID, ws string) []protocol.RuleDoc {
	candidates := []string{
		path.Join(ws, "AGENTS.md"),
		path.Join(ws, "GEMINI.md"),
	}
	ruleDirs := []string{
		path.Join(ws, "rules"),
		path.Join(ws, ".agents/rules"),
		path.Join(ws, ".gemini/rules"),
		"/root/.gemini/config/rules",
	}
	args := []string{"sh", "-c", `for d in "$@"; do [ -d "$d" ] && find "$d" -maxdepth 1 -type f -name '*.md' 2>/dev/null | sort; done`, "--"}
	args = append(args, ruleDirs...)
	if out, _, _, err := m.execRaw(ctx, containerID, ws, args); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				candidates = append(candidates, line)
			}
		}
	}

	var docs []protocol.RuleDoc
	for _, p := range candidates {
		raw, err := m.readFile(ctx, containerID, p)
		if err != nil {
			continue
		}
		docs = append(docs, protocol.RuleDoc{
			Path:    p,
			Content: string(raw),
		})
	}
	return docs
}
