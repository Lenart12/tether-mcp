package fileops

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/pmezard/go-difflib/difflib"
)

const (
	MaxInlineBytes = 10 * 1024        // 10 KiB inline output spill threshold
	DefaultLines   = 300              // Default line window for view_file
	MaxReadBytes   = 32 * 1024 * 1024 // 32 MiB max readable file size
)

// TrimUTF8Start drops leading UTF-8 continuation bytes so the returned slice starts on a rune boundary.
func TrimUTF8Start(b []byte) []byte {
	i := 0
	for i < len(b) && !utf8.RuneStart(b[i]) {
		i++
	}
	return b[i:]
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

// FormatViewLines slices lines (1-based) and formats them with line numbers for view_file.
// A negative startLine tails the last abs(startLine) lines.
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

	var start, end int
	if startLine < 0 {
		start = total + startLine + 1
		if start < 1 {
			start = 1
		}
		if endLine <= 0 || endLine > total {
			end = total
		} else {
			end = endLine
		}
	} else {
		start = startLine
		if start < 1 {
			start = 1
		}
		if start > total {
			return fmt.Sprintf("File: %s (requested start_line=%d exceeds %d total lines)", filePath, start, total)
		}
		end = endLine
		if end <= 0 {
			end = min(total, start+DefaultLines-1)
		} else if end > total {
			end = total
		}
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

// ReadTailLines reads r in a single pass with a ring buffer and returns the last n lines
// (with trailing CR/LF stripped) and the total line count. Handles arbitrarily long lines safely.
func ReadTailLines(r io.Reader, n int) (lines []string, total int, err error) {
	br := bufio.NewReader(r)
	// Grow lazily so a huge n can't force a huge allocation up front.
	var ring []string
	for {
		line, readErr := br.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimSuffix(line, "\n")
			line = strings.TrimSuffix(line, "\r")
			if len(ring) < n {
				ring = append(ring, line)
			} else if n > 0 {
				ring[total%n] = line
			}
			total++
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, total, readErr
		}
	}
	if n <= 0 || total == 0 {
		return nil, total, nil
	}
	if total <= n {
		out := make([]string, total)
		copy(out, ring[:total])
		return out, total, nil
	}
	out := make([]string, n)
	start := total % n
	k := copy(out, ring[start:])
	copy(out[k:], ring[:start])
	return out, total, nil
}

// ComputeUnifiedDiff generates a unified diff with 2 lines of context.
func ComputeUnifiedDiff(filePath, original, updated string) (string, error) {
	base := path.Base(strings.ReplaceAll(filePath, "\\", "/"))
	ud := difflib.UnifiedDiff{
		A:        difflib.SplitLines(original),
		B:        difflib.SplitLines(updated),
		FromFile: "a/" + base,
		ToFile:   "b/" + base,
		Context:  2,
	}
	return difflib.GetUnifiedDiffString(ud)
}

// SanitizeSpillPrefix restricts a spill filename prefix to ASCII alphanumerics, '-', and '_'.
func SanitizeSpillPrefix(prefix string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, prefix)
	if safe == "" {
		return "out"
	}
	return safe
}

// FormatSpilledOutput returns a UTF-8 safe head+tail preview pointing at spillPath.
// When spillPath is empty, the truncation banner reports that writing the spill file failed.
func FormatSpilledOutput(text, spillPath string) string {
	head := TrimUTF8End(text, MaxInlineBytes/2)
	tail := TrimUTF8Tail(text, MaxInlineBytes/4)
	if spillPath == "" {
		return fmt.Sprintf(
			"%s\n\n... [TRUNCATED: %d bytes total; spill write failed] ...\n\n%s",
			head, len(text), tail,
		)
	}
	return fmt.Sprintf(
		"%s\n\n... [TRUNCATED: %d bytes total; full output saved to %s — use view_file to inspect] ...\n\n%s",
		head, len(text), spillPath, tail,
	)
}

// RingBuffer is a thread-safe bounded byte buffer that tracks total bytes written.
type RingBuffer struct {
	mu    sync.Mutex
	cap   int
	buf   []byte
	total int64
}

// NewRingBuffer creates a RingBuffer retaining at most capacity bytes.
func NewRingBuffer(capacity int) *RingBuffer {
	if capacity < 0 {
		capacity = 0
	}
	return &RingBuffer{
		cap: capacity,
		buf: make([]byte, 0, capacity),
	}
}

// Total returns how many bytes were ever written, including bytes evicted from the buffer.
func (r *RingBuffer) Total() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// Write appends p to the buffer, evicting the oldest bytes if capacity would be exceeded.
func (r *RingBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total += int64(len(p))
	if r.cap == 0 {
		return len(p), nil
	}
	if len(p) >= r.cap {
		r.buf = append(r.buf[:0], p[len(p)-r.cap:]...)
		return len(p), nil
	}
	overflow := len(r.buf) + len(p) - r.cap
	if overflow > 0 {
		copy(r.buf, r.buf[overflow:])
		r.buf = r.buf[:len(r.buf)-overflow]
	}
	r.buf = append(r.buf, p...)
	return len(p), nil
}

// Tail returns up to maxBytes of the most recent output (or all retained bytes when maxBytes <= 0),
// the total byte count ever written, and whether output was trimmed.
func (r *RingBuffer) Tail(maxBytes int) (string, int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	trimmed := r.total > int64(len(r.buf))
	data := r.buf
	if maxBytes > 0 && len(data) > maxBytes {
		data = data[len(data)-maxBytes:]
		trimmed = true
	}
	if trimmed {
		data = TrimUTF8Start(data)
	}
	return string(data), r.total, trimmed
}

// Since returns bytes written after byte offset, the new total offset, and whether any bytes
// between offset and the retained window were evicted (gap=true).
func (r *RingBuffer) Since(offset int64) (string, int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if offset < 0 {
		offset = 0
	}
	if offset >= r.total {
		return "", r.total, false
	}
	base := r.total - int64(len(r.buf))
	if offset < base {
		return string(TrimUTF8Start(r.buf)), r.total, true
	}
	return string(r.buf[offset-base:]), r.total, false
}
