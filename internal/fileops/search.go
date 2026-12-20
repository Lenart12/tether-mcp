package fileops

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	DefaultSearchMaxResults = 100
	MaxSearchResultsCap     = 500
	DefaultSearchDuration   = 20 * time.Second
	DefaultMaxScannedBytes  = int64(64 * 1024 * 1024) // 64 MiB
	DefaultMaxFileBytes     = int64(4 * 1024 * 1024)  // 4 MiB
	MaxMatchLineRunes       = 300
	MaxListDirEntries       = 500

	binarySniffBytes = 8 * 1024
)

// ErrDeniedPath is returned when the requested root or directory is inside a denied path.
var ErrDeniedPath = errors.New("permission denied: path is in a denied directory")

var (
	errStopWalk       = errors.New("stop walk")
	errNotRegularFile = errors.New("not a regular file")
)

var defaultSkipDirNames = []string{
	".git",
	"node_modules",
	"vendor",
	"target",
	"dist",
	".venv",
	"__pycache__",
}

// SearchOptions configures a file-find or content grep traversal.
type SearchOptions struct {
	Root            string
	DisplayRoot     string
	Pattern         string
	Glob            string
	MaxResults      int
	MaxDuration     time.Duration
	MaxScannedBytes int64
	MaxFileBytes    int64
	DeniedDirs      []string
	ExtraSkipDirs   []string
}

// SearchMatch represents a single matching file (Line == 0) or matching line (Line >= 1).
type SearchMatch struct {
	Path    string
	Line    int
	Content string
}

// SearchResult holds matches, truncation state, and scan statistics for Search.
type SearchResult struct {
	Matches        []SearchMatch
	Truncated      bool
	TruncateReason string
	ScannedFiles   int
	ScannedBytes   int64
}

// Format renders SearchResult concisely for tool output.
func (r SearchResult) Format() string {
	if len(r.Matches) == 0 {
		if r.Truncated && r.TruncateReason != "" {
			return fmt.Sprintf("No matches found.\n[truncated: %s]", r.TruncateReason)
		}
		return "No matches found."
	}

	var b strings.Builder
	for i, m := range r.Matches {
		if i > 0 {
			b.WriteByte('\n')
		}
		if m.Line > 0 {
			fmt.Fprintf(&b, "%s:%d: %s", m.Path, m.Line, m.Content)
		} else {
			b.WriteString(m.Path)
		}
	}
	if r.Truncated && r.TruncateReason != "" {
		fmt.Fprintf(&b, "\n[truncated: %s]", r.TruncateReason)
	}
	return b.String()
}

// SensitiveDirs returns sensitive credential, key, and configuration paths
// (including symlink-resolved forms) that file searches and agent config walks
// must never read or traverse.
func SensitiveDirs(homeDir string) []string {
	var homes []string
	addHome := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" {
			return
		}
		clean := filepath.Clean(h)
		for _, existing := range homes {
			if existing == clean || (isCaseInsensitiveOS() && strings.EqualFold(existing, clean)) {
				return
			}
		}
		homes = append(homes, clean)
	}
	addHome(homeDir)
	if h, err := os.UserHomeDir(); err == nil {
		addHome(h)
	}

	var raw []string
	for _, h := range homes {
		raw = append(raw,
			filepath.Join(h, ".ssh"),
			filepath.Join(h, ".gnupg"),
			filepath.Join(h, ".aws"),
			filepath.Join(h, ".kube"),
			filepath.Join(h, ".docker"),
			filepath.Join(h, ".azure"),
			filepath.Join(h, ".netrc"),
			filepath.Join(h, ".git-credentials"),
			filepath.Join(h, ".config", "gh"),
			filepath.Join(h, ".config", "gcloud"),
			filepath.Join(h, ".gemini", "oauth_creds.json"),
			filepath.Join(h, ".gemini", "config", "projects"),
			filepath.Join(h, ".config", "tether-host"),
			filepath.Join(h, ".config", "tether-host-dev"),
		)
	}
	if cfgDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
		cleanCfg := filepath.Clean(cfgDir)
		raw = append(raw,
			filepath.Join(cleanCfg, "tether-host"),
			filepath.Join(cleanCfg, "tether-host-dev"),
		)
	}
	return normalizeDeniedDirs(raw)
}

// DefaultDeniedSearchDirs returns sensitive directories that must always be excluded from
// file search and directory listings, including resolved symlink variants.
func DefaultDeniedSearchDirs(homeDir string) []string {
	return SensitiveDirs(homeDir)
}

// Search walks opts.Root (directory or single file) in file-find mode (Pattern == "")
// or RE2 grep mode (Pattern != ""), skipping symlinks, special files, denied paths,
// default skipped child directories, and binary files.
func Search(ctx context.Context, opts SearchOptions) (SearchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	rawRoot := strings.TrimSpace(opts.Root)
	if rawRoot == "" {
		return SearchResult{}, errors.New("search root is required")
	}

	var re *regexp.Regexp
	if opts.Pattern != "" {
		var err error
		re, err = regexp.Compile(opts.Pattern)
		if err != nil {
			return SearchResult{}, fmt.Errorf("invalid regex pattern: %w", err)
		}
	}

	var gm *globMatcher
	if strings.TrimSpace(opts.Glob) != "" {
		var err error
		gm, err = compileGlob(opts.Glob)
		if err != nil {
			return SearchResult{}, fmt.Errorf("invalid glob pattern: %w", err)
		}
	}

	maxResults := opts.MaxResults
	if maxResults <= 0 {
		maxResults = DefaultSearchMaxResults
	} else if maxResults > MaxSearchResultsCap {
		maxResults = MaxSearchResultsCap
	}

	maxDuration := opts.MaxDuration
	if maxDuration <= 0 {
		maxDuration = DefaultSearchDuration
	}

	maxScannedBytes := opts.MaxScannedBytes
	if maxScannedBytes <= 0 {
		maxScannedBytes = DefaultMaxScannedBytes
	}

	maxFileBytes := opts.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = DefaultMaxFileBytes
	}

	absRoot, err := filepath.Abs(rawRoot)
	if err != nil {
		return SearchResult{}, fmt.Errorf("resolve search root: %w", err)
	}
	absRoot = filepath.Clean(absRoot)
	resolvedRoot := evalSymlinksBestEffort(absRoot)

	denied := normalizeDeniedDirs(opts.DeniedDirs)
	if isPathDenied(absRoot, resolvedRoot, denied) {
		return SearchResult{}, fmt.Errorf("%w: %s", ErrDeniedPath, opts.Root)
	}

	walkRoot := absRoot
	rootInfo, err := os.Lstat(absRoot)
	if err != nil {
		return SearchResult{}, err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 {
		// Check symlink target against denied dirs before resolving.
		if target, ok := readlinkAbs(absRoot); ok && isPathDenied(target, evalSymlinksBestEffort(target), denied) {
			return SearchResult{}, fmt.Errorf("%w: %s", ErrDeniedPath, opts.Root)
		}
		evalTarget, err := filepath.EvalSymlinks(absRoot)
		if err != nil {
			return SearchResult{}, err
		}
		evalTarget = filepath.Clean(evalTarget)
		if isPathDenied(absRoot, evalTarget, denied) {
			return SearchResult{}, fmt.Errorf("%w: %s", ErrDeniedPath, opts.Root)
		}
		targetInfo, err := os.Stat(evalTarget)
		if err != nil {
			return SearchResult{}, err
		}
		if !targetInfo.IsDir() {
			return SearchResult{}, nil
		}
		walkRoot = evalTarget
		resolvedRoot = evalTarget
		rootInfo = targetInfo
	}

	skipDirs := make(map[string]struct{}, len(defaultSkipDirNames)+len(opts.ExtraSkipDirs))
	for _, name := range defaultSkipDirNames {
		skipDirs[name] = struct{}{}
	}
	for _, name := range opts.ExtraSkipDirs {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			skipDirs[trimmed] = struct{}{}
		}
	}

	displayRoot := strings.TrimRight(filepath.ToSlash(strings.TrimSpace(opts.DisplayRoot)), "/")
	rootIsDir := rootInfo.IsDir()
	deadline := time.Now().Add(maxDuration)

	var res SearchResult

	checkTime := func() error {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				res.Truncated = true
				res.TruncateReason = "time_limit"
				return errStopWalk
			}
			return err
		}
		if time.Now().After(deadline) {
			res.Truncated = true
			res.TruncateReason = "time_limit"
			return errStopWalk
		}
		return nil
	}

	walkErr := filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, err error) error {
		if tErr := checkTime(); tErr != nil {
			return tErr
		}
		if err != nil {
			if p == walkRoot {
				return err
			}
			return nil
		}

		// Never follow symlinks during traversal.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}

		var rel string
		var resolvedPath string
		if p == walkRoot {
			resolvedPath = resolvedRoot
		} else {
			rel, err = filepath.Rel(walkRoot, p)
			if err != nil {
				return nil
			}
			resolvedPath = filepath.Join(resolvedRoot, rel)
		}

		if d.IsDir() {
			if isPathDenied(p, resolvedPath, denied) || isPathDenied(p, evalSymlinksBestEffort(p), denied) {
				return filepath.SkipDir
			}
			if p != walkRoot {
				if _, skip := skipDirs[d.Name()]; skip {
					return filepath.SkipDir
				}
			}
			return nil
		}

		// Skip special files (FIFOs, sockets, device nodes, etc.).
		if !d.Type().IsRegular() {
			return nil
		}

		if isPathDenied(p, resolvedPath, denied) {
			return nil
		}

		var relSlash string
		var displayPath string
		if rootIsDir {
			relSlash = filepath.ToSlash(rel)
			if displayRoot == "" {
				displayPath = relSlash
			} else if strings.TrimSpace(opts.DisplayRoot) == "/" {
				displayPath = "/" + relSlash
			} else {
				displayPath = displayRoot + "/" + relSlash
			}
		} else {
			relSlash = filepath.Base(walkRoot)
			if strings.TrimSpace(opts.DisplayRoot) != "" {
				displayPath = filepath.ToSlash(strings.TrimSpace(opts.DisplayRoot))
			} else {
				displayPath = relSlash
			}
		}

		if gm != nil && !gm.Match(relSlash) {
			return nil
		}

		// File-find mode.
		if re == nil {
			if len(res.Matches) >= maxResults {
				res.Truncated = true
				res.TruncateReason = "max_results"
				return errStopWalk
			}
			res.Matches = append(res.Matches, SearchMatch{Path: displayPath})
			return nil
		}

		// Grep mode.
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		if info.Size() <= 0 || info.Size() > maxFileBytes {
			return nil
		}

		if res.ScannedBytes >= maxScannedBytes {
			res.Truncated = true
			res.TruncateReason = "scan_limit"
			return errStopWalk
		}

		return grepFile(p, displayPath, re, maxFileBytes, maxScannedBytes, maxResults, denied, checkTime, &res)
	})

	if walkErr != nil && !errors.Is(walkErr, errStopWalk) {
		return res, walkErr
	}
	return res, nil
}

func grepFile(
	fullPath, displayPath string,
	re *regexp.Regexp,
	maxFileBytes, maxScannedBytes int64,
	maxResults int,
	denied []string,
	checkTime func() error,
	res *SearchResult,
) error {
	if len(denied) > 0 && isPathDenied(fullPath, evalSymlinksBestEffort(fullPath), denied) {
		return nil
	}
	f, err := openRegularNoFollow(fullPath)
	if err != nil {
		return nil
	}
	defer f.Close()

	if len(denied) > 0 && isPathDenied(fullPath, evalSymlinksBestEffort(fullPath), denied) {
		return nil
	}

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxFileBytes {
		return nil
	}

	remBudget := maxScannedBytes - res.ScannedBytes
	if remBudget <= 0 {
		res.Truncated = true
		res.TruncateReason = "scan_limit"
		return errStopWalk
	}

	// Read up to 8 KiB (bounded by remaining scan budget + 1 to detect budget overflow).
	sniffCap := int64(binarySniffBytes)
	if remBudget+1 < sniffCap {
		sniffCap = remBudget + 1
	}
	sniff := make([]byte, sniffCap)
	n, sniffErr := io.ReadFull(f, sniff)
	if sniffErr != nil && !errors.Is(sniffErr, io.EOF) && !errors.Is(sniffErr, io.ErrUnexpectedEOF) {
		return nil
	}
	sniff = sniff[:n]

	hitScanLimit := false
	if int64(len(sniff)) > remBudget {
		sniff = sniff[:remBudget]
		hitScanLimit = true
	}
	res.ScannedBytes += int64(len(sniff))
	res.ScannedFiles++

	// Binary check: NUL byte in first 8 KiB.
	if bytes.IndexByte(sniff, 0) >= 0 {
		if hitScanLimit {
			res.Truncated = true
			res.TruncateReason = "scan_limit"
			return errStopWalk
		}
		return nil
	}

	var reader io.Reader = bytes.NewReader(sniff)
	var restCounter *budgetReader
	if !hitScanLimit && sniffErr == nil {
		remAfterSniff := maxScannedBytes - res.ScannedBytes
		fileRem := maxFileBytes - int64(len(sniff))
		limit := remAfterSniff
		if fileRem < limit {
			limit = fileRem
		}
		if limit > 0 {
			restCounter = &budgetReader{
				r:         f,
				limit:     limit,
				scanLimit: remAfterSniff,
			}
			reader = io.MultiReader(bytes.NewReader(sniff), restCounter)
		} else if remAfterSniff <= 0 {
			// Probe 1 byte to see whether the file actually has unread bytes past the scan budget.
			var probe [1]byte
			if pn, _ := f.Read(probe[:]); pn > 0 {
				hitScanLimit = true
			}
		}
	}

	br := bufio.NewReader(reader)
	lineNum := 0
	for {
		if lineNum&0xff == 0 {
			if tErr := checkTime(); tErr != nil {
				if restCounter != nil {
					res.ScannedBytes += restCounter.readBytes
				}
				return tErr
			}
		}

		line, readErr := br.ReadString('\n')
		if len(line) > 0 {
			lineNum++
			trimmed := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			if re.MatchString(trimmed) {
				if len(res.Matches) >= maxResults {
					if restCounter != nil {
						res.ScannedBytes += restCounter.readBytes
					}
					res.Truncated = true
					res.TruncateReason = "max_results"
					return errStopWalk
				}
				res.Matches = append(res.Matches, SearchMatch{
					Path:    displayPath,
					Line:    lineNum,
					Content: trimRunes(trimmed, MaxMatchLineRunes),
				})
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			if restCounter != nil {
				res.ScannedBytes += restCounter.readBytes
			}
			return nil
		}
	}

	if restCounter != nil {
		res.ScannedBytes += restCounter.readBytes
		if restCounter.hitScanLimit {
			hitScanLimit = true
		}
	}
	if hitScanLimit {
		res.Truncated = true
		res.TruncateReason = "scan_limit"
		return errStopWalk
	}
	return nil
}

type budgetReader struct {
	r            io.Reader
	limit        int64
	scanLimit    int64
	readBytes    int64
	hitScanLimit bool
}

func (b *budgetReader) Read(p []byte) (int, error) {
	rem := b.limit - b.readBytes
	if rem <= 0 {
		if b.readBytes >= b.scanLimit {
			var probe [1]byte
			if pn, _ := b.r.Read(probe[:]); pn > 0 {
				b.hitScanLimit = true
			}
		}
		return 0, io.EOF
	}
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := b.r.Read(p)
	b.readBytes += int64(n)
	return n, err
}

// ListDir reads a single directory level, filtering denied paths and symlinks pointing into denied paths.
func ListDir(dirPath string, deniedDirs []string) (string, error) {
	raw := strings.TrimSpace(dirPath)
	if raw == "" {
		return "", errors.New("directory path is required")
	}
	absDir, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve directory path: %w", err)
	}
	absDir = filepath.Clean(absDir)
	denied := normalizeDeniedDirs(deniedDirs)

	if isPathDenied(absDir, evalSymlinksBestEffort(absDir), denied) {
		return "", fmt.Errorf("%w: %s", ErrDeniedPath, dirPath)
	}
	if info, lErr := os.Lstat(absDir); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
		if target, ok := readlinkAbs(absDir); ok && isPathDenied(target, evalSymlinksBestEffort(target), denied) {
			return "", fmt.Errorf("%w: %s", ErrDeniedPath, dirPath)
		}
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		return "", err
	}
	return FormatDirListing(dirPath, entries, denied), nil
}

// FormatDirListing formats 1-level directory entries with directories sorted first,
// filtering any entry in deniedDirs or symlink pointing into deniedDirs, capped at 500 entries.
func FormatDirListing(dirPath string, entries []os.DirEntry, deniedDirs []string) string {
	denied := normalizeDeniedDirs(deniedDirs)
	absDir := dirPath
	if abs, err := filepath.Abs(dirPath); err == nil {
		absDir = filepath.Clean(abs)
	}

	visible := make([]os.DirEntry, 0, len(entries))
	for _, entry := range entries {
		full := filepath.Join(absDir, entry.Name())
		if isPathDenied(full, evalSymlinksBestEffort(full), denied) {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			if target, ok := readlinkAbs(full); ok && isPathDenied(target, evalSymlinksBestEffort(target), denied) {
				continue
			}
		}
		visible = append(visible, entry)
	}

	sort.Slice(visible, func(i, j int) bool {
		iDir := visible[i].IsDir()
		jDir := visible[j].IsDir()
		if iDir != jDir {
			return iDir
		}
		return visible[i].Name() < visible[j].Name()
	})

	total := len(visible)
	shown := visible
	truncated := false
	if total > MaxListDirEntries {
		shown = visible[:MaxListDirEntries]
		truncated = true
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Directory: %s (%d entries)", dirPath, total)
	for _, entry := range shown {
		b.WriteByte('\n')
		name := entry.Name()
		mode := entry.Type()
		switch {
		case mode&os.ModeSymlink != 0:
			fmt.Fprintf(&b, "%s -> symlink", name)
		case entry.IsDir():
			fmt.Fprintf(&b, "%s/", name)
		case mode.IsRegular():
			if info, err := entry.Info(); err == nil {
				fmt.Fprintf(&b, "%s (%s)", name, formatByteSize(info.Size()))
			} else {
				b.WriteString(name)
			}
		default:
			b.WriteString(name)
		}
	}
	if truncated {
		fmt.Fprintf(&b, "\n[showing first %d of %d entries]", MaxListDirEntries, total)
	}
	return b.String()
}

// MatchGlob reports whether relPath matches glob pattern.
// Supports ** (zero or more path segments), *, ?, and [...], normalizing \ to /.
// If pattern has no /, it matches against the base filename as well as relPath.
func MatchGlob(pattern, relPath string) (bool, error) {
	gm, err := compileGlob(pattern)
	if err != nil {
		return false, err
	}
	return gm.Match(relPath), nil
}

type globMatcher struct {
	matchBase bool
	segs      []string
}

func compileGlob(pattern string) (*globMatcher, error) {
	norm := strings.ReplaceAll(strings.TrimSpace(pattern), "\\", "/")
	for strings.HasPrefix(norm, "./") {
		norm = strings.TrimPrefix(norm, "./")
	}
	norm = strings.TrimPrefix(norm, "/")
	if norm == "" {
		return nil, errors.New("empty glob pattern")
	}

	matchBase := !strings.Contains(norm, "/")
	rawSegs := strings.Split(norm, "/")
	segs := make([]string, 0, len(rawSegs))
	for _, raw := range rawSegs {
		if raw == "" || raw == "." {
			continue
		}
		if raw == "**" {
			if len(segs) > 0 && segs[len(segs)-1] == "**" {
				continue
			}
			segs = append(segs, "**")
			continue
		}
		seg := normalizeGlobSegment(strings.ReplaceAll(raw, "**", "*"))
		if _, err := path.Match(seg, ""); err != nil {
			return nil, err
		}
		segs = append(segs, seg)
	}
	if len(segs) == 0 {
		return nil, errors.New("empty glob pattern")
	}
	return &globMatcher{matchBase: matchBase, segs: segs}, nil
}

func (g *globMatcher) Match(relPath string) bool {
	norm := strings.ReplaceAll(relPath, "\\", "/")
	for strings.HasPrefix(norm, "./") {
		norm = strings.TrimPrefix(norm, "./")
	}
	norm = strings.TrimPrefix(norm, "/")
	if norm == "" {
		return false
	}

	sSegs := strings.Split(norm, "/")
	if matchGlobSegments(g.segs, sSegs) {
		return true
	}
	if g.matchBase && len(sSegs) > 1 {
		return matchGlobSegments(g.segs, sSegs[len(sSegs)-1:])
	}
	return false
}

func matchGlobSegments(pSegs, sSegs []string) bool {
	dp := make([]bool, len(sSegs)+1)
	dp[0] = true
	for _, p := range pSegs {
		next := make([]bool, len(sSegs)+1)
		if p == "**" {
			matched := false
			for j := 0; j <= len(sSegs); j++ {
				if dp[j] {
					matched = true
				}
				next[j] = matched
			}
		} else {
			for j := 0; j < len(sSegs); j++ {
				if !dp[j] {
					continue
				}
				if ok, _ := path.Match(p, sSegs[j]); ok {
					next[j+1] = true
				}
			}
		}
		dp = next
	}
	return dp[len(sSegs)]
}

func normalizeGlobSegment(seg string) string {
	if !strings.Contains(seg, "[!") {
		return seg
	}
	var b strings.Builder
	b.Grow(len(seg))
	inClass := false
	classStart := -1
	for i := 0; i < len(seg); i++ {
		if !inClass && seg[i] == '[' {
			inClass = true
			classStart = i
			b.WriteByte('[')
			if i+1 < len(seg) && seg[i+1] == '!' {
				b.WriteByte('^')
				i++
				classStart = i
			}
			continue
		}
		if inClass && seg[i] == ']' && i > classStart+1 {
			inClass = false
		}
		b.WriteByte(seg[i])
	}
	return b.String()
}

func normalizeDeniedDirs(dirs []string) []string {
	if len(dirs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(dirs)*2)
	out := make([]string, 0, len(dirs)*2)
	add := func(p string) {
		clean := filepath.Clean(p)
		key := clean
		if isCaseInsensitiveOS() {
			key = strings.ToLower(clean)
		}
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		out = append(out, clean)
	}
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" || d == "." {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		clean := filepath.Clean(d)
		add(clean)
		if resolved := evalSymlinksBestEffort(clean); resolved != clean {
			add(resolved)
		}
	}
	return out
}

func isCaseInsensitiveOS() bool {
	return runtime.GOOS == "windows" || runtime.GOOS == "darwin"
}

func isPathDenied(cleanPath, resolvedPath string, deniedDirs []string) bool {
	if len(deniedDirs) == 0 {
		return false
	}
	for _, dir := range deniedDirs {
		if IsWithinDir(cleanPath, dir) || (resolvedPath != "" && IsWithinDir(resolvedPath, dir)) {
			return true
		}
	}
	return false
}

// IsWithinDir reports whether candidate is equal to or nested inside dir,
// folding path case on case-insensitive operating systems (macOS and Windows).
func IsWithinDir(candidate, dir string) bool {
	if candidate == "" || dir == "" {
		return false
	}
	cleanCandidate := filepath.Clean(candidate)
	cleanDir := filepath.Clean(dir)
	if isCaseInsensitiveOS() {
		cleanCandidate = strings.ToLower(cleanCandidate)
		cleanDir = strings.ToLower(cleanDir)
	}
	if cleanCandidate == cleanDir {
		return true
	}
	rel, err := filepath.Rel(cleanDir, cleanCandidate)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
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
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func readlinkAbs(linkPath string) (string, bool) {
	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(linkPath), target)
	}
	return filepath.Clean(target), true
}

func trimRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		count := 0
		for i := range s {
			if count == maxRunes {
				return s[:i]
			}
			count++
		}
		return s
	}
	limit := maxRunes - 3
	count := 0
	for i := range s {
		if count == limit {
			return s[:i] + "..."
		}
		count++
	}
	return s
}

func formatByteSize(n int64) string {
	switch {
	case n >= 1024*1024*1024:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1024*1024*1024))
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}
