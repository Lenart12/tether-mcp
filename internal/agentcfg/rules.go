package agentcfg

import (
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

const (
	MaxRuleFileBytes   = 24 * 1024
	MaxTotalRulesBytes = 64 * 1024

	ruleTruncationNotice = "\n... [truncated — use view_file to read full rule]"
	omittedRuleStub      = "Omitted due to init_workspace rules budget — use view_file to read."
)

// RuleCandidate is a discovered rule document awaiting filtering and budgeting.
// Lower Precedence values have higher priority; ties preserve input order.
type RuleCandidate struct {
	Path          string
	CanonicalPath string
	Content       string
	Precedence    int
}

// ShouldInjectRule reports whether a rule with the given frontmatter should be
// automatically injected into init_workspace for the given workspace candidates.
func ShouldInjectRule(fm Frontmatter, candidates []string, homeDir string) bool {
	if !fm.HasFrontmatter {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(fm.Trigger)) {
	case "", "always_on":
		return true
	case "glob":
		return MatchesAnyGlob(fm.Globs, candidates, homeDir)
	default:
		return false
	}
}

// TruncateRuleContent trims content to at most maxBytes on a valid UTF-8 and
// line boundary, appending a truncation notice when shortened.
func TruncateRuleContent(content string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(content) <= maxBytes {
		return content
	}
	if maxBytes <= len(ruleTruncationNotice) {
		return trimUTF8Bytes(content, maxBytes)
	}

	limit := maxBytes - len(ruleTruncationNotice)
	head := trimUTF8Bytes(content, limit)

	// Snap back to the previous newline unless head already stops at a line boundary.
	if len(head) < len(content) && content[len(head)] != '\n' {
		if strings.HasSuffix(head, "\n") {
			head = strings.TrimSuffix(head, "\n")
		} else if idx := strings.LastIndexByte(head, '\n'); idx > 0 {
			head = head[:idx]
		}
	} else {
		head = strings.TrimSuffix(head, "\n")
	}

	return head + ruleTruncationNotice
}

// SelectRules orders rule candidates by precedence, deduplicates by canonical
// path, filters by frontmatter trigger/globs, truncates individual rules to
// MaxRuleFileBytes, and demotes rules that exceed MaxTotalRulesBytes to stubs.
func SelectRules(candidates []RuleCandidate, matchPaths []string, homeDir string) []protocol.RuleDoc {
	if len(candidates) == 0 {
		return nil
	}

	ordered := make([]RuleCandidate, len(candidates))
	copy(ordered, candidates)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Precedence < ordered[j].Precedence
	})

	seen := make(map[string]struct{}, len(ordered))
	var out []protocol.RuleDoc
	totalBytes := 0
	budgetExhausted := false

	for _, c := range ordered {
		dedupKey := strings.TrimSpace(c.CanonicalPath)
		if dedupKey != "" {
			dedupKey = filepath.Clean(dedupKey)
		} else if p := strings.TrimSpace(c.Path); p != "" {
			dedupKey = filepath.Clean(p)
		}
		if dedupKey != "" {
			if _, dup := seen[dedupKey]; dup {
				continue
			}
			seen[dedupKey] = struct{}{}
		}

		fm := ParseFrontmatter(c.Content)
		if !ShouldInjectRule(fm, matchPaths, homeDir) {
			continue
		}

		content := TruncateRuleContent(c.Content, MaxRuleFileBytes)
		if budgetExhausted || totalBytes+len(content) > MaxTotalRulesBytes {
			budgetExhausted = true
			out = append(out, protocol.RuleDoc{
				Path:    c.Path,
				Content: omittedRuleStub,
			})
			continue
		}

		totalBytes += len(content)
		out = append(out, protocol.RuleDoc{
			Path:    c.Path,
			Content: content,
		})
	}

	return out
}

func trimUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
