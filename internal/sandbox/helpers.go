package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"path"
	"strings"

	"github.com/Lenart12/tether-mcp/internal/agentcfg"
	"github.com/Lenart12/tether-mcp/internal/fileops"
)

const (
	MaxInlineBytes = fileops.MaxInlineBytes
	SpillDir       = "/tmp/tether-spill"
	DefaultLines   = fileops.DefaultLines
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

// ParseFrontmatter extracts YAML frontmatter metadata from markdown files such as SKILL.md.
func ParseFrontmatter(content string) map[string]string {
	fm := agentcfg.ParseFrontmatter(content)
	meta := make(map[string]string)
	if fm.Name != "" {
		meta["name"] = fm.Name
	}
	if fm.Description != "" {
		meta["description"] = fm.Description
	}
	if fm.Trigger != "" {
		meta["trigger"] = fm.Trigger
	}
	if len(fm.Globs) > 0 {
		meta["globs"] = strings.Join(fm.Globs, ", ")
	}
	return meta
}

// FormatViewLines slices lines (1-based) and formats them with line numbers for view_file.
func FormatViewLines(filePath, content string, startLine, endLine int) string {
	return fileops.FormatViewLines(filePath, content, startLine, endLine)
}

// ComputeUnifiedDiff generates a unified diff with 2 lines of context.
func ComputeUnifiedDiff(filePath, original, updated string) (string, error) {
	return fileops.ComputeUnifiedDiff(filePath, original, updated)
}

// TrimUTF8End truncates s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func TrimUTF8End(s string, maxBytes int) string {
	return fileops.TrimUTF8End(s, maxBytes)
}

// TrimUTF8Tail returns the last at most maxBytes of s without splitting a multi-byte UTF-8 rune.
func TrimUTF8Tail(s string, maxBytes int) string {
	return fileops.TrimUTF8Tail(s, maxBytes)
}

// FormatSpilledOutput returns a UTF-8 safe head+tail preview pointing at spillPath.
func FormatSpilledOutput(text, spillPath string) string {
	return fileops.FormatSpilledOutput(text, spillPath)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
