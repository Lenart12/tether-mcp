package fileops

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestNormalizeEditHunks(t *testing.T) {
	hunks, err := NormalizeEditHunks("a", "b", true, nil)
	if err != nil || len(hunks) != 1 || hunks[0].OldText != "a" || hunks[0].NewText != "b" || !hunks[0].ReplaceAll {
		t.Fatalf("single mode failed: hunks=%+v err=%v", hunks, err)
	}

	multi := []EditHunk{{OldText: "a", NewText: "b"}, {OldText: "c", NewText: "d"}}
	hunks, err = NormalizeEditHunks("", "", false, multi)
	if err != nil || len(hunks) != 2 {
		t.Fatalf("multi mode failed: hunks=%+v err=%v", hunks, err)
	}

	if _, err := NormalizeEditHunks("", "", false, nil); err == nil {
		t.Fatalf("expected error when both old_text and edits are empty")
	}
	if _, err := NormalizeEditHunks("a", "b", false, multi); err == nil {
		t.Fatalf("expected error when both old_text and edits are provided")
	}
	if _, err := NormalizeEditHunks("", "", false, []EditHunk{{OldText: "a", NewText: "b"}, {OldText: "", NewText: "x"}}); err == nil || !strings.Contains(err.Error(), "edits[1]") {
		t.Fatalf("expected edits[1] error, got %v", err)
	}
}

func TestApplyEditsMultiHunkCRLFAndBOM(t *testing.T) {
	t.Run("multi-hunk sequential with single diff", func(t *testing.T) {
		orig := "alpha\nbeta\ngamma\nbeta\n"
		updated, diff, replaced, err := ApplyEdits("/workspace/app.txt", orig, []EditHunk{
			{OldText: "alpha", NewText: "ALPHA"},
			{OldText: "beta", NewText: "BETA", ReplaceAll: true},
		})
		if err != nil {
			t.Fatalf("ApplyEdits: %v", err)
		}
		want := "ALPHA\nBETA\ngamma\nBETA\n"
		if updated != want || replaced != 3 {
			t.Fatalf("got updated=%q replaced=%d, want %q / 3", updated, replaced, want)
		}
		if !strings.Contains(diff, "-alpha") || !strings.Contains(diff, "+ALPHA") || !strings.Contains(diff, "+BETA") {
			t.Fatalf("unexpected diff:\n%s", diff)
		}
	})

	t.Run("preserves UTF-8 BOM", func(t *testing.T) {
		orig := utf8BOM + "first line\nsecond line\n"
		updated, diff, replaced, err := ApplyEdits("bom.txt", orig, []EditHunk{
			{OldText: "first line", NewText: "FIRST LINE"},
		})
		if err != nil {
			t.Fatalf("ApplyEdits BOM: %v", err)
		}
		if !strings.HasPrefix(updated, utf8BOM) {
			t.Fatalf("BOM lost: %q", updated)
		}
		if updated != utf8BOM+"FIRST LINE\nsecond line\n" || replaced != 1 {
			t.Fatalf("unexpected updated=%q replaced=%d", updated, replaced)
		}
		if !strings.Contains(diff, "FIRST LINE") {
			t.Fatalf("unexpected diff:\n%s", diff)
		}
	})

	t.Run("CRLF adaptation for LF hunk", func(t *testing.T) {
		orig := "line1\r\nline2\r\nline3\r\n"
		updated, diff, replaced, err := ApplyEdits("win.txt", orig, []EditHunk{
			{OldText: "line1\nline2", NewText: "LINE1\nLINE2"},
		})
		if err != nil {
			t.Fatalf("ApplyEdits CRLF: %v", err)
		}
		want := "LINE1\r\nLINE2\r\nline3\r\n"
		if updated != want || replaced != 1 {
			t.Fatalf("got %q (replaced=%d), want %q", updated, replaced, want)
		}
		if !strings.Contains(diff, "+LINE1") {
			t.Fatalf("unexpected diff:\n%s", diff)
		}
	})
}

func TestApplyEditsCRLFNewTextOnly(t *testing.T) {
	updated, _, _, err := ApplyEdits("f.txt", "a\r\nb\r\nc\r\n", []EditHunk{{OldText: "b", NewText: "x\ny"}})
	if err != nil || updated != "a\r\nx\r\ny\r\nc\r\n" {
		t.Fatalf("got %q, %v", updated, err)
	}
}

func TestApplyEditsMissHintBudget(t *testing.T) {
	var file strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&file, "line %d: some moderately long source text to compare against\n", i)
	}
	needle := strings.Repeat("nothing here matches anything in the file at all\n", 35)
	start := time.Now()
	if _, _, _, err := ApplyEdits("f.txt", file.String(), []EditHunk{{OldText: needle, NewText: "x"}}); err == nil {
		t.Fatal("expected miss")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("miss hint took %s", d)
	}
}

func TestApplyEditsMissHints(t *testing.T) {
	t.Run("whitespace mismatch hint with multi-hunk index", func(t *testing.T) {
		orig := "func main() {\n\t\tfmt.Println(\"hello\")\n}\n"
		_, _, _, err := ApplyEdits("main.go", orig, []EditHunk{
			{OldText: "func main() {", NewText: "func run() {"},
			{OldText: "  fmt.Println(\"hello\")", NewText: "  fmt.Println(\"hi\")"},
		})
		if err == nil {
			t.Fatalf("expected miss error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "edits[1]:") || !strings.Contains(msg, "whitespace-only mismatch") || !strings.Contains(msg, "line 2") {
			t.Fatalf("unexpected miss hint: %s", msg)
		}
	})

	t.Run("fuzzy closest match hint", func(t *testing.T) {
		orig := "const alphaValue = 100\nconst betaValue = 200\nconst gammaValue = 300\n"
		_, _, _, err := ApplyEdits("vals.go", orig, []EditHunk{
			{OldText: "const betaValue = 201", NewText: "const betaValue = 202"},
		})
		if err == nil {
			t.Fatalf("expected miss error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "Closest match") || !strings.Contains(msg, "line 2") {
			t.Fatalf("unexpected fuzzy hint: %s", msg)
		}
	})
}
