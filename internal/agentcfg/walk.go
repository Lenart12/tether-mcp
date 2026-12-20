package agentcfg

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Lenart12/tether-mcp/internal/fileops"
)

const (
	defaultMaxWalkDepth = 16
	defaultMaxWalkFiles = 2000
)

// WalkOptions controls directory traversal in WalkFollowingSymlinks.
type WalkOptions struct {
	MaxDepth    int
	MaxFiles    int
	SkipHidden  bool
	DeniedDirs  []string
	AllowedRoot string
	HomeDir     string
}

// DefaultDeniedDirs returns sensitive credential and tether-host directories
// (including symlink-resolved forms) that symlink traversal must never enter.
func DefaultDeniedDirs(homeDir string) []string {
	return fileops.SensitiveDirs(homeDir)
}

type walkState struct {
	maxDepth     int
	maxFiles     int
	yieldedFiles int
	skipHidden   bool
	denied       []string
	allowedRoots []string
	rootVariants []string
	homeDirs     []string
	visited      map[string]bool
}

// WalkFollowingSymlinks walks root recursively while following symlinked
// directories and regular files. It prevents symlink cycles by tracking visited
// canonical directory paths, caps recursion depth and yielded file count, skips
// special files and optionally hidden entries, and refuses to follow symlinks
// escaping AllowedRoot, pointing into DeniedDirs, targeting filesystem/home/root
// ancestors, or targeting sensitive hidden/Library/AppData home locations.
func WalkFollowingSymlinks(root string, opts WalkOptions, fn func(path string, d os.DirEntry, err error) error) error {
	maxDepth := opts.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultMaxWalkDepth
	}
	maxFiles := opts.MaxFiles
	if maxFiles <= 0 {
		maxFiles = defaultMaxWalkFiles
	}

	denied := expandDeniedDirs(opts.DeniedDirs)
	var allowedRoots []string
	if strings.TrimSpace(opts.AllowedRoot) != "" {
		allowedRoots = expandDeniedDirs([]string{opts.AllowedRoot})
	}

	var rawHomes []string
	if h := strings.TrimSpace(opts.HomeDir); h != "" {
		rawHomes = append(rawHomes, h)
	}
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		rawHomes = append(rawHomes, h)
	}
	homeDirs := expandDeniedDirs(rawHomes)

	cleanRoot := filepath.Clean(root)
	absRoot := absClean(cleanRoot)
	if isWithinAny(absRoot, denied) {
		return nil
	}

	resolvedRoot, resolveErr := filepath.EvalSymlinks(cleanRoot)
	var canonRoot string
	if resolveErr == nil {
		canonRoot = absClean(resolvedRoot)
		if isWithinAny(canonRoot, denied) {
			return nil
		}
	} else {
		canonRoot = absRoot
	}

	state := &walkState{
		maxDepth:     maxDepth,
		maxFiles:     maxFiles,
		skipHidden:   opts.SkipHidden,
		denied:       denied,
		allowedRoots: allowedRoots,
		rootVariants: []string{absRoot},
		homeDirs:     homeDirs,
		visited:      make(map[string]bool),
	}

	if linfo, lErr := os.Lstat(cleanRoot); lErr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		if resolveErr == nil && !state.isSymlinkTargetAllowed(canonRoot) {
			return nil
		}
	}

	if canonRoot != absRoot {
		state.rootVariants = append(state.rootVariants, canonRoot)
	}

	info, err := os.Stat(cleanRoot)
	if err != nil {
		return fn(cleanRoot, nil, err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil
	}

	if !info.IsDir() {
		state.yieldedFiles++
	}
	if err := fn(cleanRoot, fs.FileInfoToDirEntry(info), nil); err != nil {
		if err == filepath.SkipDir || err == filepath.SkipAll {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}

	state.visited[visitedKey(canonRoot)] = true

	err = walkDir(cleanRoot, 0, state, fn)
	if err == filepath.SkipAll {
		return nil
	}
	return err
}

func (s *walkState) isSymlinkTargetAllowed(canonTarget string) bool {
	if canonTarget == "" {
		return false
	}

	// 1. Refuse targets inside DeniedDirs.
	if isWithinAny(canonTarget, s.denied) {
		return false
	}

	// 2. If AllowedRoot is configured, refuse targets outside AllowedRoot.
	if len(s.allowedRoots) > 0 && !isWithinAny(canonTarget, s.allowedRoots) {
		return false
	}

	// 3. Refuse filesystem root, homeDir itself, or any ancestor of root or homeDir.
	if filepath.Dir(canonTarget) == canonTarget {
		return false
	}
	for _, h := range s.homeDirs {
		if fileops.IsWithinDir(h, canonTarget) {
			return false
		}
	}
	for _, r := range s.rootVariants {
		if fileops.IsWithinDir(r, canonTarget) {
			return false
		}
	}

	// 4. When resolving outside root, refuse hidden top-level home entries
	// (except .agents, .gemini, .config) as well as Library and AppData.
	if !isWithinAny(canonTarget, s.rootVariants) {
		for _, h := range s.homeDirs {
			top, ok := topComponentUnder(canonTarget, h)
			if !ok {
				continue
			}
			if strings.HasPrefix(top, ".") && !isAllowedHiddenHomeComponent(top) {
				return false
			}
			if strings.EqualFold(top, "Library") || strings.EqualFold(top, "AppData") {
				return false
			}
		}
	}

	return true
}

func walkDir(
	dir string,
	depth int,
	state *walkState,
	fn func(path string, d os.DirEntry, err error) error,
) error {
	if depth >= state.maxDepth {
		return nil
	}
	if state.yieldedFiles >= state.maxFiles {
		return filepath.SkipAll
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		if cbErr := fn(dir, nil, err); cbErr != nil {
			if cbErr == filepath.SkipDir {
				return nil
			}
			return cbErr
		}
		return nil
	}

	for _, entry := range entries {
		if state.yieldedFiles >= state.maxFiles {
			return filepath.SkipAll
		}

		name := entry.Name()
		if state.skipHidden && strings.HasPrefix(name, ".") {
			continue
		}

		childPath := filepath.Join(dir, name)
		isSymlink := entry.Type()&os.ModeSymlink != 0

		if isSymlink {
			resolved, err := filepath.EvalSymlinks(childPath)
			if err != nil {
				continue
			}
			canonResolved := absClean(resolved)
			if !state.isSymlinkTargetAllowed(canonResolved) {
				continue
			}
			info, err := os.Stat(canonResolved)
			if err != nil {
				continue
			}
			if info.IsDir() {
				key := visitedKey(canonResolved)
				if state.visited[key] {
					continue
				}
				state.visited[key] = true
				cbErr := fn(childPath, fs.FileInfoToDirEntry(info), nil)
				if cbErr == filepath.SkipDir {
					continue
				}
				if cbErr != nil {
					return cbErr
				}
				if err := walkDir(childPath, depth+1, state, fn); err != nil {
					return err
				}
				continue
			}
			if info.Mode().IsRegular() {
				if state.yieldedFiles >= state.maxFiles {
					return filepath.SkipAll
				}
				state.yieldedFiles++
				cbErr := fn(childPath, fs.FileInfoToDirEntry(info), nil)
				if cbErr == filepath.SkipDir {
					return nil
				}
				if cbErr != nil {
					return cbErr
				}
			}
			continue
		}

		if isWithinAny(childPath, state.denied) {
			continue
		}

		if entry.IsDir() {
			canon, err := filepath.EvalSymlinks(childPath)
			if err != nil {
				canon = absClean(childPath)
			} else {
				canon = absClean(canon)
			}
			if isWithinAny(canon, state.denied) {
				continue
			}
			key := visitedKey(canon)
			if state.visited[key] {
				continue
			}
			state.visited[key] = true

			cbErr := fn(childPath, entry, nil)
			if cbErr == filepath.SkipDir {
				continue
			}
			if cbErr != nil {
				return cbErr
			}
			if err := walkDir(childPath, depth+1, state, fn); err != nil {
				return err
			}
			continue
		}

		if entry.Type().IsRegular() {
			if state.yieldedFiles >= state.maxFiles {
				return filepath.SkipAll
			}
			state.yieldedFiles++
			cbErr := fn(childPath, entry, nil)
			if cbErr == filepath.SkipDir {
				return nil
			}
			if cbErr != nil {
				return cbErr
			}
		}
	}

	return nil
}

func expandDeniedDirs(dirs []string) []string {
	seen := make(map[string]struct{}, len(dirs)*2)
	var out []string
	add := func(p string) {
		p = filepath.Clean(p)
		if p == "" || p == "." {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = filepath.Clean(abs)
		}
		key := visitedKey(p)
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			out = append(out, p)
		}
	}

	for _, d := range dirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		add(d)
		if resolved := resolveWithAncestors(d); resolved != "" {
			add(resolved)
		}
	}
	return out
}

// resolveWithAncestors resolves symlinks on p or, if p does not exist yet,
// resolves its deepest existing ancestor and re-attaches the remaining suffix.
func resolveWithAncestors(p string) string {
	clean := absClean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return absClean(resolved)
	}

	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return absClean(resolved)
		}
	}
}

func absClean(p string) string {
	clean := filepath.Clean(p)
	if abs, err := filepath.Abs(clean); err == nil {
		return filepath.Clean(abs)
	}
	return clean
}

func visitedKey(p string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(p)
	}
	return p
}

func isWithinAny(target string, dirs []string) bool {
	if target == "" || len(dirs) == 0 {
		return false
	}
	clean := absClean(target)
	for _, d := range dirs {
		if fileops.IsWithinDir(clean, d) {
			return true
		}
	}
	return false
}

func topComponentUnder(candidate, dir string) (string, bool) {
	if !fileops.IsWithinDir(candidate, dir) {
		return "", false
	}
	cleanCand := filepath.Clean(candidate)
	cleanDir := filepath.Clean(dir)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		cleanCand = strings.ToLower(cleanCand)
		cleanDir = strings.ToLower(cleanDir)
	}
	if cleanCand == cleanDir {
		return "", false
	}
	rel, err := filepath.Rel(cleanDir, cleanCand)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	first := rel
	if idx := strings.IndexRune(rel, filepath.Separator); idx >= 0 {
		first = rel[:idx]
	}
	return first, first != ""
}

func isAllowedHiddenHomeComponent(name string) bool {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		name = strings.ToLower(name)
	}
	return name == ".agents" || name == ".gemini" || name == ".config"
}
