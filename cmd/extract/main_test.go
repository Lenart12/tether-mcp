package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractSearchAndListDirSubcommands(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "src", "main.go"), []byte("package main\n// FINDME\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_rsa"), []byte("FINDME secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("search subcommand grep and default denied home", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runSearch([]string{
			"-root", home,
			"-pattern", "FINDME",
			"-glob", "**/*.go",
			"-home", home,
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr = %q", code, stderr.String())
		}
		if got := stdout.String(); got != "src/main.go:2: // FINDME" {
			t.Fatalf("stdout = %q, want %q", got, "src/main.go:2: // FINDME")
		}
	})

	t.Run("search subcommand blocks denied root", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runSearch([]string{
			"-root", filepath.Join(home, ".ssh"),
			"-home", home,
		}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit code for denied root, got stdout=%q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "permission denied") {
			t.Fatalf("expected permission denied error, got %q", stderr.String())
		}
	})

	t.Run("search subcommand requires -root", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runSearch([]string{"-pattern", "foo"}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
	})

	t.Run("listdir subcommand filters denied dirs", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runListDir([]string{"-home", home, home}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr = %q", code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "src/") {
			t.Fatalf("expected src/ in listing, got %q", out)
		}
		if strings.Contains(out, ".ssh") {
			t.Fatalf("expected .ssh to be filtered out, got %q", out)
		}
	})
}
