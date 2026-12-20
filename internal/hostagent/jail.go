package hostagent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/google/uuid"

	"github.com/Lenart12/tether-mcp/internal/fileops"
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

type jailedROAllowance struct {
	dir            string
	followSymlinks bool
}

func jailedReadOnlyAllowances(homeDir string) []jailedROAllowance {
	var dirs []jailedROAllowance
	add := func(d string, followSymlinks bool) {
		if strings.TrimSpace(d) == "" {
			return
		}
		clean := filepath.Clean(d)
		if filepath.IsAbs(clean) {
			dirs = append(dirs, jailedROAllowance{dir: clean, followSymlinks: followSymlinks})
		}
	}
	if homeDir != "" {
		add(filepath.Join(homeDir, ".agents", "skills"), true)
		add(filepath.Join(homeDir, ".gemini", "skills"), true)
		add(filepath.Join(homeDir, ".gemini", "config", "rules"), true)
		add(filepath.Join(homeDir, ".gemini", "config", "plugins"), true)
	}
	add(hostSpillDir(homeDir), false)
	return dirs
}

func jailedHomeDirs(homeDir string) []string {
	var out []string
	seen := make(map[string]struct{}, 4)
	add := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" {
			return
		}
		clean := filepath.Clean(h)
		key := clean
		if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
			key = strings.ToLower(clean)
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, clean)
		if resolved := evalSymlinksBestEffort(clean); resolved != clean {
			rKey := resolved
			if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
				rKey = strings.ToLower(resolved)
			}
			if _, ok := seen[rKey]; !ok {
				seen[rKey] = struct{}{}
				out = append(out, resolved)
			}
		}
	}
	add(homeDir)
	if h, err := os.UserHomeDir(); err == nil {
		add(h)
	}
	return out
}

func isAllowedHiddenHomeEntry(name string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		name = strings.ToLower(name)
	}
	return name == ".agents" || name == ".gemini" || name == ".config"
}

func validateEscapingROAllowanceTarget(resolved string, bestROVariants []string, homeDir, origFull string) error {
	cleanResolved := filepath.Clean(resolved)
	if filepath.Dir(cleanResolved) == cleanResolved {
		return fmt.Errorf("permission denied: escaping symlink target is not allowed in jailed mode (%s)", origFull)
	}
	homes := jailedHomeDirs(homeDir)
	for _, h := range homes {
		if fileops.IsWithinDir(h, cleanResolved) {
			return fmt.Errorf("permission denied: escaping symlink target is not allowed in jailed mode (%s)", origFull)
		}
	}
	for _, ro := range bestROVariants {
		if fileops.IsWithinDir(ro, cleanResolved) {
			return fmt.Errorf("permission denied: escaping symlink target is not allowed in jailed mode (%s)", origFull)
		}
	}
	if err := checkSensitiveReadPath(cleanResolved, homeDir); err != nil {
		return err
	}
	for _, h := range homes {
		if !fileops.IsWithinDir(cleanResolved, h) {
			continue
		}
		rel, err := relPath(h, cleanResolved)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		first := rel
		if idx := strings.IndexRune(rel, filepath.Separator); idx >= 0 {
			first = rel[:idx]
		}
		if strings.HasPrefix(first, ".") && !isAllowedHiddenHomeEntry(first) {
			return fmt.Errorf("permission denied: escaping symlink target is not allowed in jailed mode (%s)", origFull)
		}
		if strings.EqualFold(first, "Library") || strings.EqualFold(first, "AppData") {
			return fmt.Errorf("permission denied: escaping symlink target is not allowed in jailed mode (%s)", origFull)
		}
	}
	return nil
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
		if !wantWrite {
			if err := checkSensitiveReadPath(cleanFull, homeDir); err != nil {
				return "", "", err
			}
		}
		rel, err := relPath(best.Path, cleanFull)
		if err != nil {
			return "", "", err
		}
		return best.Path, rel, nil
	}

	if !wantWrite {
		var bestRO jailedROAllowance
		for _, a := range jailedReadOnlyAllowances(homeDir) {
			if isWithinDir(cleanFull, a.dir) && len(a.dir) > len(bestRO.dir) {
				bestRO = a
			}
		}
		if bestRO.dir != "" {
			rel, err := relPath(bestRO.dir, cleanFull)
			if err != nil {
				return "", "", err
			}
			if !bestRO.followSymlinks {
				return bestRO.dir, rel, nil
			}

			resolvedBestRO := evalSymlinksBestEffort(bestRO.dir)
			bestROVariants := []string{bestRO.dir}
			if resolvedBestRO != bestRO.dir {
				bestROVariants = append(bestROVariants, resolvedBestRO)
			}
			if linfo, lErr := os.Lstat(bestRO.dir); lErr == nil && linfo.Mode()&os.ModeSymlink != 0 {
				if !fileops.IsWithinDir(resolvedBestRO, bestRO.dir) {
					if err := validateEscapingROAllowanceTarget(resolvedBestRO, []string{bestRO.dir}, homeDir, full); err != nil {
						return "", "", err
					}
				}
			}

			// Validate any intermediate symlink under bestRO so a link to ~ or / cannot be
			// traversed into arbitrary subdirectories.
			if rel != "." {
				cur := bestRO.dir
				for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
					if part == "" || part == "." {
						continue
					}
					cur = filepath.Join(cur, part)
					linfo, lErr := os.Lstat(cur)
					if lErr != nil {
						break
					}
					if linfo.Mode()&os.ModeSymlink != 0 {
						if resolvedCur, rErr := filepath.EvalSymlinks(cur); rErr == nil {
							resolvedCur = filepath.Clean(resolvedCur)
							if !fileops.IsWithinDir(resolvedCur, bestRO.dir) && !fileops.IsWithinDir(resolvedCur, resolvedBestRO) {
								if err := validateEscapingROAllowanceTarget(resolvedCur, bestROVariants, homeDir, full); err != nil {
									return "", "", err
								}
							}
						}
					}
				}
			}

			// Symlinked skills/rules/plugins may point outside the allowance root (e.g. ~/dotfiles).
			// Go's os.Root refuses escaping symlinks, so resolve them here after strict target validation.
			if resolved, err := filepath.EvalSymlinks(cleanFull); err == nil {
				resolved = filepath.Clean(resolved)
				if !fileops.IsWithinDir(resolved, bestRO.dir) && !fileops.IsWithinDir(resolved, resolvedBestRO) {
					if err := validateEscapingROAllowanceTarget(resolved, bestROVariants, homeDir, full); err != nil {
						return "", "", err
					}
					if info, sErr := os.Stat(resolved); sErr == nil && info.IsDir() {
						return resolved, ".", nil
					}
					return filepath.Dir(resolved), filepath.Base(resolved), nil
				}
				if err := checkSensitiveReadPath(resolved, homeDir); err != nil {
					return "", "", err
				}
			}
			return bestRO.dir, rel, nil
		}
	}

	return "", "", fmt.Errorf("permission denied: %s is outside allowed directories", full)
}

func checkSensitiveReadPath(full, homeDir string) error {
	clean := filepath.Clean(full)
	resolved := evalSymlinksBestEffort(clean)
	for _, dir := range fileops.SensitiveDirs(homeDir) {
		if fileops.IsWithinDir(clean, dir) || fileops.IsWithinDir(resolved, dir) {
			return fmt.Errorf("permission denied: reading sensitive directory is not allowed in jailed mode (%s)", full)
		}
	}
	return nil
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
	return readOpenFileBounded(f, info, displayPath, maxBytes)
}

func writeFileAtomicInRoot(root *os.Root, rel string, data []byte, mode os.FileMode) error {
	return writeReaderAtomicInRoot(root, rel, bytes.NewReader(data), mode)
}

func writeReaderAtomicInRoot(root *os.Root, rel string, r io.Reader, mode os.FileMode) error {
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
	if _, err := io.Copy(f, r); err != nil {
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
