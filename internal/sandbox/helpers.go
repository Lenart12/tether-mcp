package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/pmezard/go-difflib/difflib"
)

const (
	MaxInlineBytes = 10 * 1024 // 10 KiB spill threshold
	SpillDir       = "/tmp/tether-spill"
	DefaultLines   = 300
)

// SanitizeWorkspaceName validates a named persistent sandbox workspace slug.
// Empty strings, "scratch", absolute paths, or unsafe names return ("", false),
// which causes the sandbox to use an ephemeral scratch /workspace instead.
func SanitizeWorkspaceName(raw string) (string, bool) {
	name := strings.TrimSpace(raw)
	if name == "" || strings.EqualFold(name, "scratch") || strings.HasPrefix(name, "/") || strings.Contains(name, "/") || strings.Contains(name, "\\") {
		return "", false
	}
	if name == "." || name == ".." || len(name) > 64 {
		return "", false
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.'
		if !ok || (i == 0 && r == '.') {
			return "", false
		}
	}
	return name, true
}

// ResolvePOSIXPath resolves a relative path against workspace using POSIX semantics.
func ResolvePOSIXPath(workspace, target string) string {
	ws := path.Clean(workspace)
	if ws == "" || ws == "." {
		ws = "/workspace"
	}
	target = strings.TrimSpace(target)
	if target == "" || target == "." {
		return ws
	}
	if strings.HasPrefix(target, "~/") {
		return path.Clean("/root/" + strings.TrimPrefix(target, "~/"))
	}
	if target == "~" {
		return "/root"
	}
	if strings.HasPrefix(target, "/") {
		return path.Clean(target)
	}
	return path.Clean(path.Join(ws, target))
}

// ParseFrontmatter extracts simple YAML key: value frontmatter from SKILL.md files.
func ParseFrontmatter(content string) map[string]string {
	meta := make(map[string]string)
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return meta
	}
	rest := normalized[len("---\n"):]
	idx := strings.Index(rest, "\n---\n")
	if idx < 0 {
		if strings.HasSuffix(rest, "\n---") {
			idx = len(rest) - len("\n---")
		} else {
			return meta
		}
	}
	block := rest[:idx]
	for _, line := range strings.Split(block, "\n") {
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:colon])
		v := strings.TrimSpace(line[colon+1:])
		v = strings.Trim(v, `"'`)
		if k != "" {
			meta[k] = v
		}
	}
	return meta
}

// FormatViewLines slices lines (1-based) and formats them with line numbers for view_file.
func FormatViewLines(filePath, content string, startLine, endLine int) string {
	var lines []string
	if content != "" {
		normalized := strings.ReplaceAll(content, "\r\n", "\n")
		normalized = strings.TrimSuffix(normalized, "\n")
		lines = strings.Split(normalized, "\n")
	}
	total := len(lines)
	if total == 0 {
		return fmt.Sprintf("File: %s (empty file, 0 lines)", filePath)
	}

	start := startLine
	if start < 1 {
		start = 1
	}
	if start > total {
		return fmt.Sprintf("File: %s (requested start_line=%d exceeds %d total lines)", filePath, start, total)
	}
	end := endLine
	if end <= 0 {
		end = min(total, start+DefaultLines-1)
	} else if end > total {
		end = total
	}
	if end < start {
		end = start
	}

	var b strings.Builder
	fmt.Fprintf(&b, "File: %s (lines %d-%d of %d)", filePath, start, end, total)
	if end < total {
		fmt.Fprintf(&b, " [more lines available; pass start_line=%d]", end+1)
	}
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "\n%4d | %s", i, lines[i-1])
	}
	return b.String()
}

// ComputeUnifiedDiff generates a unified diff with 2 lines of context.
func ComputeUnifiedDiff(filePath, original, updated string) (string, error) {
	base := path.Base(filePath)
	ud := difflib.UnifiedDiff{
		A:        difflib.SplitLines(original),
		B:        difflib.SplitLines(updated),
		FromFile: "a/" + base,
		ToFile:   "b/" + base,
		Context:  2,
	}
	return difflib.GetUnifiedDiffString(ud)
}

// TrimUTF8End truncates s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func TrimUTF8End(s string, maxBytes int) string {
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

// TrimUTF8Tail returns the last at most maxBytes of s without splitting a multi-byte UTF-8 rune.
func TrimUTF8Tail(s string, maxBytes int) string {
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

func trimUTF8StartBytes(b []byte) []byte {
	i := 0
	for i < len(b) && !utf8.RuneStart(b[i]) {
		i++
	}
	return b[i:]
}

// FormatSpilledOutput returns a UTF-8 safe head+tail preview pointing at spillPath.
func FormatSpilledOutput(text, spillPath string) string {
	head := TrimUTF8End(text, MaxInlineBytes/2)
	tail := TrimUTF8Tail(text, MaxInlineBytes/4)
	return fmt.Sprintf(
		"%s\n\n... [TRUNCATED: %d bytes total; full output saved to %s — use view_file to inspect] ...\n\n%s",
		head, len(text), spillPath, tail,
	)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
