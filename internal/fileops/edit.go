package fileops

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/pmezard/go-difflib/difflib"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

// EditHunk aliases protocol.EditHunk so callers can pass EditFileParams.Edits directly.
type EditHunk = protocol.EditHunk

const utf8BOM = "\xef\xbb\xbf"

// NormalizeEditHunks validates and normalizes either single-hunk (old_text/new_text)
// or multi-hunk (edits) input into a non-empty slice of EditHunk.
func NormalizeEditHunks(oldText, newText string, replaceAll bool, edits []EditHunk) ([]EditHunk, error) {
	if len(edits) > 0 {
		if oldText != "" {
			return nil, errors.New("provide either old_text or edits, not both")
		}
		for i, h := range edits {
			if h.OldText == "" {
				if len(edits) > 1 {
					return nil, fmt.Errorf("edits[%d]: old_text must not be empty", i)
				}
				return nil, errors.New("old_text must not be empty")
			}
		}
		return edits, nil
	}
	if oldText == "" {
		return nil, errors.New("old_text must not be empty (or provide non-empty edits)")
	}
	return []EditHunk{{
		OldText:    oldText,
		NewText:    newText,
		ReplaceAll: replaceAll,
	}}, nil
}

// ApplyEdits applies hunks sequentially in memory while preserving a UTF-8 BOM and
// adapting LF hunks to CRLF files when needed. Returns the updated content, a single
// unified diff, and the total replacement count.
func ApplyEdits(filePath, original string, hunks []EditHunk) (updated string, diff string, totalReplaced int, err error) {
	if len(hunks) == 0 {
		return "", "", 0, errors.New("no edits provided")
	}

	hasBOM := strings.HasPrefix(original, utf8BOM)
	work := strings.TrimPrefix(original, utf8BOM)
	nl := strings.IndexByte(work, '\n')
	crlfFile := nl > 0 && work[nl-1] == '\r'

	for i, h := range hunks {
		prefix := ""
		if len(hunks) > 1 {
			prefix = fmt.Sprintf("edits[%d]: ", i)
		}
		if h.OldText == "" {
			return "", "", 0, fmt.Errorf("%sold_text must not be empty", prefix)
		}

		oldText := h.OldText
		newText := h.NewText
		if crlfFile {
			newText = strings.ReplaceAll(strings.ReplaceAll(newText, "\r\n", "\n"), "\n", "\r\n")
		}
		count := strings.Count(work, oldText)

		if count == 0 && strings.Contains(work, "\r\n") && !strings.Contains(oldText, "\r\n") {
			crlfOld := strings.ReplaceAll(oldText, "\n", "\r\n")
			if c2 := strings.Count(work, crlfOld); c2 > 0 {
				oldText = crlfOld
				count = c2
			}
		}

		if count == 0 {
			hint := buildEditMissHint(work, h.OldText)
			return "", "", 0, fmt.Errorf("%sold_text not found in %s%s", prefix, filePath, hint)
		}
		if count > 1 && !h.ReplaceAll {
			return "", "", 0, fmt.Errorf("%sold_text matched %d times in %s; provide more context or set replace_all=true", prefix, count, filePath)
		}

		if h.ReplaceAll {
			work = strings.ReplaceAll(work, oldText, newText)
			totalReplaced += count
		} else {
			work = strings.Replace(work, oldText, newText, 1)
			totalReplaced++
		}
	}

	updated = work
	if hasBOM {
		updated = utf8BOM + work
	}
	diff, err = ComputeUnifiedDiff(filePath, original, updated)
	if err != nil {
		return "", "", 0, err
	}
	return updated, diff, totalReplaced, nil
}

func splitNormalizedLines(s string) []string {
	if s == "" {
		return nil
	}
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	normalized = strings.TrimSuffix(normalized, "\n")
	return strings.Split(normalized, "\n")
}

func normalizeLineWS(line string) string {
	return strings.Join(strings.Fields(line), " ")
}

type fuzzyCandidate struct {
	startLine int
	endLine   int
	ratio     float64
}

func buildEditMissHint(content, oldText string) string {
	fileLines := splitNormalizedLines(content)
	needleLines := splitNormalizedLines(oldText)
	if len(fileLines) == 0 || len(needleLines) == 0 {
		return ""
	}

	normFile := make([]string, len(fileLines))
	for i, l := range fileLines {
		normFile[i] = normalizeLineWS(l)
	}
	normNeedle := make([]string, len(needleLines))
	for i, l := range needleLines {
		normNeedle[i] = normalizeLineWS(l)
	}

	// 1. Whitespace-normalized line match (report without applying).
	w := len(normNeedle)
	if w <= len(normFile) {
		for i := 0; i <= len(normFile)-w; i++ {
			match := true
			for j := 0; j < w; j++ {
				if normFile[i+j] != normNeedle[j] {
					match = false
					break
				}
			}
			if match {
				return formatWSRangeHint(i+1, i+w, fileLines[i:i+w])
			}
		}
	}
	if w == 1 && normNeedle[0] != "" {
		for i, nf := range normFile {
			if strings.Contains(nf, normNeedle[0]) {
				return formatWSRangeHint(i+1, i+1, fileLines[i:i+1])
			}
		}
	}

	// 2. Fuzzy line-window match with difflib.SequenceMatcher.
	const (
		fuzzyHintBudget = 250 * time.Millisecond
		maxFuzzyLines   = 5000
		maxFuzzyChars   = 2000
		minSimilarity   = 0.5
	)
	if len(fileLines) > maxFuzzyLines {
		return ""
	}
	if w > len(fileLines) {
		w = len(fileLines)
	}
	needleJoined := strings.Join(needleLines, "\n")
	if len(needleJoined) > maxFuzzyChars {
		return ""
	}
	needleChars := strings.Split(needleJoined, "")

	// Hints are best-effort: stop scanning rather than burn CPU on big misses.
	deadline := time.Now().Add(fuzzyHintBudget)
	var candidates []fuzzyCandidate
	for i := 0; i <= len(fileLines)-w && time.Now().Before(deadline); i++ {
		winJoined := strings.Join(fileLines[i:i+w], "\n")
		if len(winJoined) > maxFuzzyChars*2 {
			continue
		}
		m := difflib.NewMatcher(needleChars, strings.Split(winJoined, ""))
		if m.QuickRatio() < minSimilarity {
			continue
		}
		if r := m.Ratio(); r >= minSimilarity {
			candidates = append(candidates, fuzzyCandidate{
				startLine: i + 1,
				endLine:   i + w,
				ratio:     r,
			})
		}
	}
	if len(candidates) == 0 {
		return ""
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].ratio != candidates[j].ratio {
			return candidates[i].ratio > candidates[j].ratio
		}
		return candidates[i].startLine < candidates[j].startLine
	})

	// Pick top 1-2 non-overlapping windows.
	var picked []fuzzyCandidate
	for _, c := range candidates {
		overlaps := false
		for _, p := range picked {
			if c.startLine <= p.endLine && p.startLine <= c.endLine {
				overlaps = true
				break
			}
		}
		if !overlaps {
			picked = append(picked, c)
			if len(picked) == 2 {
				break
			}
		}
	}

	var b strings.Builder
	b.WriteString("\nClosest match(es):")
	for _, c := range picked {
		fmt.Fprintf(&b, "\n  %s (%.0f%% similar): %s", formatLineRange(c.startLine, c.endLine), c.ratio*100, previewSnippet(fileLines[c.startLine-1:c.endLine]))
	}
	return b.String()
}

func formatLineRange(start, end int) string {
	if start == end {
		return fmt.Sprintf("line %d", start)
	}
	return fmt.Sprintf("lines %d-%d", start, end)
}

func formatWSRangeHint(start, end int, lines []string) string {
	return fmt.Sprintf("\nHint: whitespace-only mismatch at %s (not applied): %s", formatLineRange(start, end), previewSnippet(lines))
}

func previewSnippet(lines []string) string {
	const maxPreviewLines = 3
	const maxPreviewChars = 160
	n := min(len(lines), maxPreviewLines)
	s := strings.Join(lines[:n], " \\n ")
	if len(lines) > maxPreviewLines {
		s += " ..."
	}
	if len(s) > maxPreviewChars {
		s = TrimUTF8End(s, maxPreviewChars) + "..."
	}
	return s
}
