package hostagent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

var errShellDisabled = errors.New("shell execution is disabled on this host")

// HostPolicy defines local filesystem jail and shell execution controls for Executor.
type HostPolicy struct {
	SecurityMode     SecurityMode
	AllowShell       bool
	HomeDir          string
	WorkspaceRoots   []string
	DefaultWorkspace string
	DirectoryRules   []DirectoryRule
}

// PolicyFromConfig builds a HostPolicy from a persisted/effective host configuration.
func PolicyFromConfig(cfg PersistedConfig) HostPolicy {
	mode, err := NormalizeSecurityMode(string(cfg.SecurityMode))
	if err != nil {
		mode = SecurityModeJailed
	}
	return HostPolicy{
		SecurityMode:     mode,
		AllowShell:       cfg.AllowShell,
		HomeDir:          cfg.HomeDir,
		WorkspaceRoots:   append([]string(nil), cfg.WorkspaceRoots...),
		DefaultWorkspace: cfg.DefaultWorkspace,
		DirectoryRules:   append([]DirectoryRule(nil), cfg.DirectoryRules...),
	}
}

func cloneHostPolicy(p HostPolicy) HostPolicy {
	cp := p
	cp.WorkspaceRoots = append([]string(nil), p.WorkspaceRoots...)
	cp.DirectoryRules = append([]DirectoryRule(nil), p.DirectoryRules...)
	return cp
}

func rejectNullBytes(raw string) error {
	if strings.ContainsRune(raw, '\x00') {
		return errors.New("invalid path: contains null byte")
	}
	return nil
}

func expandHomePath(raw, home string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if strings.TrimSpace(home) == "" {
		home, _ = os.UserHomeDir()
	}
	if p == "~" && home != "" {
		return filepath.Clean(home)
	}
	if strings.HasPrefix(p, "~/") && home != "" {
		return filepath.Clean(filepath.Join(home, strings.TrimPrefix(p, "~/")))
	}
	return filepath.Clean(p)
}

func isGitProtectedWritePath(full string) bool {
	check := func(p string) bool {
		slash := filepath.ToSlash(filepath.Clean(p))
		parts := strings.Split(slash, "/")
		for _, part := range parts {
			if strings.EqualFold(part, ".git") {
				return true
			}
		}
		base := filepath.Base(p)
		return strings.EqualFold(base, ".gitmodules") || strings.EqualFold(base, ".gitattributes")
	}
	if check(full) {
		return true
	}
	resolved := evalSymlinksBestEffort(full)
	return resolved != full && check(resolved)
}

func sensitiveWriteDirs(homeDir string) []string {
	var homes []string
	if h := strings.TrimSpace(homeDir); h != "" {
		homes = append(homes, filepath.Clean(h))
	}
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		cleanH := filepath.Clean(h)
		if len(homes) == 0 || homes[0] != cleanH {
			homes = append(homes, cleanH)
		}
	}
	var dirs []string
	add := func(d string) {
		clean := filepath.Clean(d)
		dirs = append(dirs, clean)
		if resolved := evalSymlinksBestEffort(clean); resolved != clean {
			dirs = append(dirs, resolved)
		}
	}
	for _, h := range homes {
		add(filepath.Join(h, ".ssh"))
		add(filepath.Join(h, ".gnupg"))
		add(filepath.Join(h, ".aws"))
		// Registered projects widen the jail, so jailed file tools must not register their own.
		add(antigravityProjectsDir(h))
	}
	return dirs
}

func checkSensitiveWritePath(full, homeDir string) error {
	clean := filepath.Clean(full)
	resolved := evalSymlinksBestEffort(clean)
	for _, dir := range sensitiveWriteDirs(homeDir) {
		if isWithinDir(clean, dir) || isWithinDir(resolved, dir) {
			return fmt.Errorf("permission denied: writing to sensitive directory is not allowed in jailed mode (%s)", full)
		}
	}
	return nil
}

func jailedPrimaryRules(policy HostPolicy, homeDir string) []DirectoryRule {
	seen := make(map[string]struct{}, len(policy.DirectoryRules)+len(policy.WorkspaceRoots))
	out := make([]DirectoryRule, 0, len(policy.DirectoryRules)+len(policy.WorkspaceRoots))

	for _, r := range policy.DirectoryRules {
		p := expandHomePath(r.Path, homeDir)
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		mode := strings.ToLower(strings.TrimSpace(r.Mode))
		if mode != "ro" && mode != "rw" {
			continue
		}
		key := strings.ToLower(p)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, DirectoryRule{Path: p, Mode: mode})
	}

	roots := policy.WorkspaceRoots
	if len(roots) == 0 && strings.TrimSpace(policy.DefaultWorkspace) != "" {
		roots = []string{policy.DefaultWorkspace}
	}
	for _, r := range roots {
		p := expandHomePath(r, homeDir)
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		key := strings.ToLower(p)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, DirectoryRule{Path: p, Mode: "rw"})
	}
	// Registered projects are listed as workspaces, so they must be usable too.
	// ponytail: re-reads the projects dir on every check, cache it if that ever shows up in profiles.
	for _, w := range DiscoverAntigravityProjects(homeDir) {
		key := strings.ToLower(w.Path)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, DirectoryRule{Path: w.Path, Mode: "rw"})
	}
	return out
}

func jailedReadOnlyAllowances(homeDir string) []string {
	var dirs []string
	add := func(d string) {
		if strings.TrimSpace(d) == "" {
			return
		}
		clean := filepath.Clean(d)
		if filepath.IsAbs(clean) {
			dirs = append(dirs, clean)
		}
	}
	if homeDir != "" {
		add(filepath.Join(homeDir, ".agents", "skills"))
		add(filepath.Join(homeDir, ".gemini", "skills"))
		add(filepath.Join(homeDir, ".gemini", "config", "rules"))
		add(filepath.Join(homeDir, ".gemini", "config", "plugins"))
	}
	add(hostSpillDir(homeDir))
	return dirs
}

func matchJailedRule(full string, wantWrite bool, policy HostPolicy, homeDir string) (string, string, error) {
	cleanFull := filepath.Clean(full)
	if !filepath.IsAbs(cleanFull) {
		if abs, err := filepath.Abs(cleanFull); err == nil {
			cleanFull = filepath.Clean(abs)
		}
	}

	var best *DirectoryRule
	for _, r := range jailedPrimaryRules(policy, homeDir) {
		if isWithinDir(cleanFull, r.Path) {
			if best == nil || len(r.Path) > len(best.Path) {
				rc := r
				best = &rc
			}
		}
	}
	if best != nil {
		if wantWrite && best.Mode != "rw" {
			return "", "", fmt.Errorf("permission denied: %s is read-only under directory rule %s", full, best.Path)
		}
		rel, err := relPath(best.Path, cleanFull)
		if err != nil {
			return "", "", err
		}
		return best.Path, rel, nil
	}

	if !wantWrite {
		var bestRO string
		for _, dir := range jailedReadOnlyAllowances(homeDir) {
			if isWithinDir(cleanFull, dir) && len(dir) > len(bestRO) {
				bestRO = dir
			}
		}
		if bestRO != "" {
			rel, err := relPath(bestRO, cleanFull)
			if err != nil {
				return "", "", err
			}
			return bestRO, rel, nil
		}
	}

	return "", "", fmt.Errorf("permission denied: %s is outside allowed directories", full)
}

func readFileBoundedInRoot(root *os.Root, rel, displayPath string, maxBytes int64) ([]byte, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("not a file (is a directory): %s", displayPath)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("read %s: file exceeds maximum readable size (%d bytes)", displayPath, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("read %s: file exceeds maximum readable size (%d bytes)", displayPath, maxBytes)
	}
	return data, nil
}

func writeFileAtomicInRoot(root *os.Root, rel string, data []byte, mode os.FileMode) error {
	cleanRel := filepath.Clean(rel)
	if cleanRel == "." || cleanRel == "" {
		return errors.New("cannot write to directory root")
	}
	dir := filepath.Dir(cleanRel)
	if dir != "." && dir != "" {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmpName := ".tether-write-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12] + ".tmp"
	tmpRel := tmpName
	if dir != "." && dir != "" {
		tmpRel = filepath.Join(dir, tmpName)
	}
	f, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmpRel, cleanRel); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func resolveWorkspaceTargetPath(homeDir, defaultWorkspace, rawName, rawPath string) (string, error) {
	if err := rejectNullBytes(rawName); err != nil {
		return "", err
	}
	if err := rejectNullBytes(rawPath); err != nil {
		return "", err
	}
	if strings.TrimSpace(homeDir) == "" {
		homeDir, _ = os.UserHomeDir()
	}
	name := strings.TrimSpace(rawName)
	targetPath := strings.TrimSpace(rawPath)
	if targetPath == "" {
		if name == "" {
			return "", errors.New("project name or path is required")
		}
		if strings.HasPrefix(name, "~/") || filepath.IsAbs(name) {
			targetPath = name
		} else {
			if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
				return "", errors.New("invalid project name")
			}
			base := strings.TrimSpace(defaultWorkspace)
			if base == "" {
				base = homeDir
			}
			targetPath = filepath.Join(base, name)
		}
	}
	if strings.HasPrefix(targetPath, "~/") && homeDir != "" {
		targetPath = filepath.Join(homeDir, strings.TrimPrefix(targetPath, "~/"))
	} else if targetPath == "~" && homeDir != "" {
		targetPath = homeDir
	}
	absPath, err := filepath.Abs(targetPath)
	if err != nil {
		return "", fmt.Errorf("resolve project path: %w", err)
	}
	return filepath.Clean(absPath), nil
}
