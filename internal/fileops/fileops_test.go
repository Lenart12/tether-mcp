package fileops

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestTrimUTF8(t *testing.T) {
	t.Run("TrimUTF8Start", func(t *testing.T) {
		raw := []byte("čšž") // 2+2+2 = 6 bytes
		tests := []struct {
			name string
			in   []byte
			want string
		}{
			{"empty", nil, ""},
			{"ascii", []byte("hello"), "hello"},
			{"already aligned", raw, "čšž"},
			{"mid first rune", raw[1:], "šž"},
			{"mid second rune", raw[3:], "ž"},
			{"only continuation bytes", []byte{0x80, 0x81}, ""},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got := TrimUTF8Start(tc.in)
				if string(got) != tc.want {
					t.Fatalf("got %q, want %q", string(got), tc.want)
				}
				if !utf8.Valid(got) {
					t.Fatalf("result is not valid UTF-8: %x", got)
				}
			})
		}
	})

	t.Run("TrimUTF8End", func(t *testing.T) {
		tests := []struct {
			name string
			in   string
			max  int
			want string
		}{
			{"zero", "hello", 0, ""},
			{"negative", "hello", -5, ""},
			{"exact", "hello", 5, "hello"},
			{"larger", "hello", 10, "hello"},
			{"ascii trim", "hello", 3, "hel"},
			{"utf8 boundary exact", "čšž", 4, "čš"},
			{"utf8 mid rune", "čšž", 3, "č"},
			{"utf8 before first rune completes", "čšž", 1, ""},
			{"4-byte emoji mid", "a😀b", 3, "a"},
			{"4-byte emoji exact", "a😀b", 5, "a😀"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got := TrimUTF8End(tc.in, tc.max)
				if got != tc.want {
					t.Fatalf("TrimUTF8End(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
				}
				if !utf8.ValidString(got) {
					t.Fatalf("invalid UTF-8: %q", got)
				}
			})
		}
	})

	t.Run("TrimUTF8Tail", func(t *testing.T) {
		tests := []struct {
			name string
			in   string
			max  int
			want string
		}{
			{"zero", "hello", 0, ""},
			{"negative", "hello", -1, ""},
			{"exact", "hello", 5, "hello"},
			{"larger", "hello", 20, "hello"},
			{"ascii trim", "hello", 3, "llo"},
			{"utf8 boundary exact", "čšž", 4, "šž"},
			{"utf8 mid rune", "čšž", 3, "ž"},
			{"utf8 smaller than last rune", "čšž", 1, ""},
			{"4-byte emoji mid", "a😀b", 3, "b"},
			{"4-byte emoji exact", "a😀b", 5, "😀b"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got := TrimUTF8Tail(tc.in, tc.max)
				if got != tc.want {
					t.Fatalf("TrimUTF8Tail(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
				}
				if !utf8.ValidString(got) {
					t.Fatalf("invalid UTF-8: %q", got)
				}
			})
		}
	})
}

func TestFormatViewLines(t *testing.T) {
	manyLines := make([]string, DefaultLines+5)
	for i := range manyLines {
		manyLines[i] = fmt.Sprintf("L%d", i+1)
	}
	bigContent := strings.Join(manyLines, "\n") + "\n"

	tests := []struct {
		name      string
		path      string
		content   string
		start     int
		end       int
		wantSub   []string
		unwantSub []string
	}{
		{
			name:    "empty file",
			path:    "/workspace/empty.txt",
			content: "",
			wantSub: []string{"File: /workspace/empty.txt (empty file, 0 lines)"},
		},
		{
			name:    "crlf normalized and slice",
			path:    "/workspace/a.txt",
			content: "one\r\ntwo\r\nthree\r\n",
			start:   2,
			end:     3,
			wantSub: []string{"lines 2-3 of 3", "   2 | two", "   3 | three"},
			unwantSub: []string{
				"\r",
				"   1 | one",
				"more lines available",
			},
		},
		{
			name:    "start exceeds total",
			path:    "/workspace/a.txt",
			content: "one\ntwo\n",
			start:   5,
			end:     10,
			wantSub: []string{"requested start_line=5 exceeds 2 total lines"},
		},
		{
			name:    "end smaller than start clamped to start",
			path:    "/workspace/a.txt",
			content: "a\nb\nc\n",
			start:   2,
			end:     1,
			wantSub: []string{"lines 2-2 of 3", "   2 | b", "pass start_line=3"},
		},
		{
			name:      "default window pagination hint",
			path:      "/workspace/big.txt",
			content:   bigContent,
			start:     0,
			end:       0,
			wantSub:   []string{"lines 1-300 of 305", "pass start_line=301", "   1 | L1", " 300 | L300"},
			unwantSub: []string{" 301 | L301"},
		},
		{
			name:      "negative start_line tails last N lines",
			path:      "/workspace/big.txt",
			content:   bigContent,
			start:     -3,
			end:       0,
			wantSub:   []string{"lines 303-305 of 305", " 303 | L303", " 305 | L305"},
			unwantSub: []string{" 302 | L302", "more lines available"},
		},
		{
			name:      "negative start_line larger than file clamps to 1",
			path:      "/workspace/a.txt",
			content:   "a\nb\nc\n",
			start:     -50,
			end:       0,
			wantSub:   []string{"lines 1-3 of 3", "   1 | a", "   3 | c"},
			unwantSub: []string{"more lines available"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatViewLines(tc.path, tc.content, tc.start, tc.end)
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Fatalf("expected %q in output:\n%s", sub, got)
				}
			}
			for _, sub := range tc.unwantSub {
				if strings.Contains(got, sub) {
					t.Fatalf("did not expect %q in output:\n%s", sub, got)
				}
			}
		})
	}
}

func TestReadTailLines(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		lines, total, err := ReadTailLines(strings.NewReader(""), 5)
		if err != nil || total != 0 || len(lines) != 0 {
			t.Fatalf("got (%v, %d, %v)", lines, total, err)
		}
	})

	t.Run("wrap around and CRLF", func(t *testing.T) {
		lines, total, err := ReadTailLines(strings.NewReader("l1\r\nl2\r\nl3\r\nl4\r\nl5"), 3)
		if err != nil || total != 5 {
			t.Fatalf("got (%v, %d, %v)", lines, total, err)
		}
		if strings.Join(lines, ",") != "l3,l4,l5" {
			t.Fatalf("unexpected tail lines: %v", lines)
		}
	})

	t.Run("fewer lines than n", func(t *testing.T) {
		lines, total, err := ReadTailLines(strings.NewReader("a\nb\n"), 10)
		if err != nil || total != 2 || strings.Join(lines, ",") != "a,b" {
			t.Fatalf("got (%v, %d, %v)", lines, total, err)
		}
	})

	t.Run("long line over 100 KiB", func(t *testing.T) {
		long := strings.Repeat("x", 128*1024)
		lines, total, err := ReadTailLines(strings.NewReader("first\n"+long+"\nlast\n"), 2)
		if err != nil || total != 3 || len(lines) != 2 || lines[0] != long || lines[1] != "last" {
			t.Fatalf("long line tail failed: total=%d len=%d err=%v", total, len(lines), err)
		}
	})
}

func TestComputeUnifiedDiff(t *testing.T) {
	tests := []struct {
		name     string
		filePath string
		orig     string
		updated  string
		wantSub  []string
	}{
		{
			name:     "posix path change",
			filePath: "/workspace/dir/main.go",
			orig:     "a\nb\nc\n",
			updated:  "a\nB\nc\n",
			wantSub:  []string{"--- a/main.go", "+++ b/main.go", "-b", "+B"},
		},
		{
			name:     "windows path basename",
			filePath: `C:\repo\src\app.ts`,
			orig:     "x\n",
			updated:  "y\n",
			wantSub:  []string{"--- a/app.ts", "+++ b/app.ts", "-x", "+y"},
		},
		{
			name:     "no change",
			filePath: "same.txt",
			orig:     "same\n",
			updated:  "same\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ComputeUnifiedDiff(tc.filePath, tc.orig, tc.updated)
			if err != nil {
				t.Fatalf("ComputeUnifiedDiff: %v", err)
			}
			if len(tc.wantSub) == 0 && got != "" {
				t.Fatalf("expected empty diff, got %q", got)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Fatalf("expected %q in diff:\n%s", sub, got)
				}
			}
		})
	}
}

func TestSanitizeSpillPrefix(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", "out"},
		{"view", "view"},
		{"skill-my_tool", "skill-my_tool"},
		{"../evil/path name!", "___evil_path_name_"},
		{"čšž", "___"},
	}
	for _, tc := range tests {
		if got := SanitizeSpillPrefix(tc.in); got != tc.want {
			t.Fatalf("SanitizeSpillPrefix(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFormatSpilledOutput(t *testing.T) {
	text := strings.Repeat("č", MaxInlineBytes) // 20 KiB valid UTF-8
	got := FormatSpilledOutput(text, "/cache/spill/out.txt")
	if !utf8.ValidString(got) {
		t.Fatalf("spilled output is not valid UTF-8")
	}
	if !strings.Contains(got, "full output saved to /cache/spill/out.txt") {
		t.Fatalf("expected spill path in output: %s", got)
	}
	if !strings.Contains(got, fmt.Sprintf("%d bytes total", len(text))) {
		t.Fatalf("expected byte count in output: %s", got)
	}

	failed := FormatSpilledOutput(text, "")
	if !strings.Contains(failed, "spill write failed") || !utf8.ValidString(failed) {
		t.Fatalf("unexpected failed spill output: %s", failed)
	}
}

func TestRingBufferTailAndSince(t *testing.T) {
	t.Run("empty buffer", func(t *testing.T) {
		rb := NewRingBuffer(16)
		if got, total, trimmed := rb.Tail(8); got != "" || total != 0 || trimmed {
			t.Fatalf("empty Tail = (%q, %d, %v)", got, total, trimmed)
		}
		if got, next, gap := rb.Since(0); got != "" || next != 0 || gap {
			t.Fatalf("empty Since(0) = (%q, %d, %v)", got, next, gap)
		}
	})

	t.Run("incremental Since without overflow", func(t *testing.T) {
		rb := NewRingBuffer(32)
		_, _ = rb.Write([]byte("hello "))
		chunk, off, gap := rb.Since(0)
		if chunk != "hello " || off != 6 || gap {
			t.Fatalf("first Since = (%q, %d, %v)", chunk, off, gap)
		}
		// Calling again at current offset returns empty.
		chunk, off2, gap := rb.Since(off)
		if chunk != "" || off2 != 6 || gap {
			t.Fatalf("idle Since = (%q, %d, %v)", chunk, off2, gap)
		}
		_, _ = rb.Write([]byte("world"))
		chunk, off, gap = rb.Since(off)
		if chunk != "world" || off != 11 || gap {
			t.Fatalf("second Since = (%q, %d, %v)", chunk, off, gap)
		}
		// Negative offset clamps to 0.
		chunk, off, gap = rb.Since(-5)
		if chunk != "hello world" || off != 11 || gap {
			t.Fatalf("negative Since = (%q, %d, %v)", chunk, off, gap)
		}
		// Offset past total returns empty at total.
		chunk, off, gap = rb.Since(99)
		if chunk != "" || off != 11 || gap {
			t.Fatalf("future Since = (%q, %d, %v)", chunk, off, gap)
		}
	})

	t.Run("overflow and gap detection", func(t *testing.T) {
		rb := NewRingBuffer(4)
		_, _ = rb.Write([]byte("ab"))
		_, _ = rb.Write([]byte("cdef")) // total=6, retained="cdef", base=2

		tests := []struct {
			offset   int64
			wantData string
			wantNext int64
			wantGap  bool
		}{
			{0, "cdef", 6, true},
			{1, "cdef", 6, true},
			{2, "cdef", 6, false},
			{4, "ef", 6, false},
			{6, "", 6, false},
		}
		for _, tc := range tests {
			got, next, gap := rb.Since(tc.offset)
			if got != tc.wantData || next != tc.wantNext || gap != tc.wantGap {
				t.Fatalf("Since(%d) = (%q, %d, %v), want (%q, %d, %v)", tc.offset, got, next, gap, tc.wantData, tc.wantNext, tc.wantGap)
			}
		}

		tail, total, trimmed := rb.Tail(0)
		if tail != "cdef" || total != 6 || !trimmed {
			t.Fatalf("Tail(0) = (%q, %d, %v)", tail, total, trimmed)
		}
		tail, total, trimmed = rb.Tail(2)
		if tail != "ef" || total != 6 || !trimmed {
			t.Fatalf("Tail(2) = (%q, %d, %v)", tail, total, trimmed)
		}
	})

	t.Run("UTF-8 safety on eviction and Tail", func(t *testing.T) {
		rb := NewRingBuffer(5) // "čšž" is 6 bytes -> keeps 5 bytes starting mid-"č"
		_, _ = rb.Write([]byte("čšž"))

		data, next, gap := rb.Since(0)
		if !gap || next != 6 || data != "šž" || !utf8.ValidString(data) {
			t.Fatalf("Since(0) = (%q, %d, %v), want (\"šž\", 6, true)", data, next, gap)
		}

		tail, total, trimmed := rb.Tail(3)
		if !trimmed || total != 6 || tail != "ž" || !utf8.ValidString(tail) {
			t.Fatalf("Tail(3) = (%q, %d, %v), want (\"ž\", 6, true)", tail, total, trimmed)
		}
	})

	t.Run("concurrent writers and readers", func(t *testing.T) {
		rb := NewRingBuffer(64)
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 100; j++ {
					_, _ = rb.Write([]byte("čšž12345"))
				}
			}()
		}
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var off int64
				for j := 0; j < 100; j++ {
					_, off, _ = rb.Since(off)
					s, _, _ := rb.Tail(32)
					if !utf8.ValidString(s) {
						t.Errorf("invalid UTF-8 from Tail: %q", s)
					}
					_ = rb.Total()
				}
			}()
		}
		wg.Wait()
		if got := rb.Total(); got != 4*100*int64(len("čšž12345")) {
			t.Fatalf("Total() = %d, want %d", got, 4*100*len("čšž12345"))
		}
	})
}

func TestReadTailLinesHugeN(t *testing.T) {
	lines, total, err := ReadTailLines(strings.NewReader("a\nb\n"), 1<<40)
	if err != nil || total != 2 || strings.Join(lines, ",") != "a,b" {
		t.Fatalf("got (%v, %d, %v)", lines, total, err)
	}
}
