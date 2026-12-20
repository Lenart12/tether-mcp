package fileops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"**/*.go", "main.go", true},
		{"**/*.go", "a/main.go", true},
		{"**/*.go", "a/b/c/main.go", true},
		{"**/*.go", "a/b/main.go.bak", false},
		{"*.ts", "app.ts", true},
		{"*.ts", "src/components/app.ts", true},
		{"*.ts", "src/components/app.tsx", false},
		{"internal/**/*.go", "internal/foo.go", true},
		{"internal/**/*.go", "internal/a/b/foo.go", true},
		{"internal/**/*.go", "cmd/internal/foo.go", false},
		{`internal\**\*.go`, `internal\fileops\search.go`, true},
		{"./**/*.md", "docs/readme.md", true},
		{"a/**/b/**/c.txt", "a/b/c.txt", true},
		{"a/**/b/**/c.txt", "a/x/b/y/z/c.txt", true},
		{"a/**/b/**/c.txt", "a/x/c.txt", false},
		{"dir/**", "dir/a.txt", true},
		{"dir/**", "dir/sub/b.txt", true},
		{"dir/**", "other/dir/a.txt", false},
		{"file?.txt", "file1.txt", true},
		{"file?.txt", "sub/fileA.txt", true},
		{"file?.txt", "file12.txt", false},
		{"[a-c].txt", "b.txt", true},
		{"[a-c].txt", "d.txt", false},
		{"[!a-c].txt", "d.txt", true},
		{"[!a-c].txt", "a.txt", false},
	}

	for _, tc := range cases {
		got, err := MatchGlob(tc.pattern, tc.path)
		if err != nil {
			t.Errorf("MatchGlob(%q, %q) unexpected error: %v", tc.pattern, tc.path, err)
			continue
		}
		if got != tc.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}

	if _, err := MatchGlob("[unclosed", "a.txt"); err == nil {
		t.Fatal("expected error for malformed glob pattern")
	}
}

func TestSearchGrepAndGlobModes(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "main.go"), []byte("package main\nfunc Hello() {}\n"))
	writeTestFile(t, filepath.Join(root, "internal", "sub", "util.go"), []byte("package sub\n// Hello world\nconst x = 1\n"))
	writeTestFile(t, filepath.Join(root, "web", "app.ts"), []byte("export const Hello = 42;\n"))
	writeTestFile(t, filepath.Join(root, "README.md"), []byte("no match here\n"))

	t.Run("grep mode across files", func(t *testing.T) {
		res, err := Search(context.Background(), SearchOptions{
			Root:    root,
			Pattern: `Hello`,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if res.Truncated {
			t.Fatalf("unexpected truncation: %+v", res)
		}
		if len(res.Matches) != 3 {
			t.Fatalf("got %d matches, want 3: %+v", len(res.Matches), res.Matches)
		}
		want := strings.Join([]string{
			"internal/sub/util.go:2: // Hello world",
			"main.go:2: func Hello() {}",
			"web/app.ts:1: export const Hello = 42;",
		}, "\n")
		if got := res.Format(); got != want {
			t.Fatalf("Format() =\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("glob-only mode with doublestar", func(t *testing.T) {
		res, err := Search(context.Background(), SearchOptions{
			Root: root,
			Glob: "**/*.go",
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		want := "internal/sub/util.go\nmain.go"
		if got := res.Format(); got != want {
			t.Fatalf("Format() =\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("glob-only mode with basename pattern", func(t *testing.T) {
		res, err := Search(context.Background(), SearchOptions{
			Root: root,
			Glob: "*.ts",
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if got := res.Format(); got != "web/app.ts" {
			t.Fatalf("Format() = %q, want %q", got, "web/app.ts")
		}
	})

	t.Run("combined grep and glob with display root", func(t *testing.T) {
		res, err := Search(context.Background(), SearchOptions{
			Root:        root,
			DisplayRoot: "/workspace",
			Pattern:     `Hello`,
			Glob:        "internal/**/*.go",
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		want := "/workspace/internal/sub/util.go:2: // Hello world"
		if got := res.Format(); got != want {
			t.Fatalf("Format() = %q, want %q", got, want)
		}
	})

	t.Run("single file root", func(t *testing.T) {
		res, err := Search(context.Background(), SearchOptions{
			Root:        filepath.Join(root, "main.go"),
			DisplayRoot: "/workspace/main.go",
			Pattern:     `Hello`,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		want := "/workspace/main.go:2: func Hello() {}"
		if got := res.Format(); got != want {
			t.Fatalf("Format() = %q, want %q", got, want)
		}
	})

	t.Run("no matches message", func(t *testing.T) {
		res, err := Search(context.Background(), SearchOptions{
			Root:    root,
			Pattern: `DefinitelyNotPresent12345`,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if got := res.Format(); got != "No matches found." {
			t.Fatalf("Format() = %q, want %q", got, "No matches found.")
		}
	})

	t.Run("long minified line trimmed to 300 runes", func(t *testing.T) {
		longLine := "MATCH_" + strings.Repeat("č", 450)
		writeTestFile(t, filepath.Join(root, "minified.js"), []byte(longLine+"\n"))
		res, err := Search(context.Background(), SearchOptions{
			Root:    root,
			Pattern: `MATCH_`,
			Glob:    "minified.js",
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if len(res.Matches) != 1 {
			t.Fatalf("got %d matches, want 1", len(res.Matches))
		}
		content := res.Matches[0].Content
		if gotRunes := utf8.RuneCountInString(content); gotRunes != MaxMatchLineRunes {
			t.Fatalf("trimmed rune count = %d, want %d", gotRunes, MaxMatchLineRunes)
		}
		if !strings.HasSuffix(content, "...") {
			t.Fatalf("expected trimmed line to end with ..., got %q", content[len(content)-10:])
		}
	})
}

func TestSearchDeniedDirsRootAndNested(t *testing.T) {
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, "notes.txt"), []byte("secret-token public\n"))
	writeTestFile(t, filepath.Join(home, ".ssh", "id_ed25519"), []byte("secret-token ssh-key\n"))
	writeTestFile(t, filepath.Join(home, ".gnupg", "secring.gpg"), []byte("secret-token gpg\n"))
	writeTestFile(t, filepath.Join(home, ".aws", "credentials"), []byte("secret-token aws\n"))
	writeTestFile(t, filepath.Join(home, ".gemini", "config", "projects", "p.json"), []byte("secret-token proj\n"))
	writeTestFile(t, filepath.Join(home, ".config", "tether-host", "config.json"), []byte("secret-token tether\n"))

	denied := DefaultDeniedSearchDirs(home)

	// 1. Blocked at root directly.
	for _, blockedRoot := range []string{
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".ssh", "id_ed25519"),
		filepath.Join(home, ".config", "tether-host"),
		filepath.Join(home, ".gemini", "config", "projects"),
	} {
		_, err := Search(context.Background(), SearchOptions{
			Root:       blockedRoot,
			Pattern:    "secret-token",
			DeniedDirs: denied,
		})
		if !errors.Is(err, ErrDeniedPath) {
			t.Fatalf("Search(%s) err = %v, want ErrDeniedPath", blockedRoot, err)
		}
	}

	// 2. Blocked when symlink at root points to a denied dir.
	linkToSSH := filepath.Join(home, "ssh-link")
	if err := os.Symlink(filepath.Join(home, ".ssh"), linkToSSH); err == nil {
		_, err := Search(context.Background(), SearchOptions{
			Root:       linkToSSH,
			Pattern:    "secret-token",
			DeniedDirs: denied,
		})
		if !errors.Is(err, ErrDeniedPath) {
			t.Fatalf("Search(symlink to .ssh) err = %v, want ErrDeniedPath", err)
		}
	}

	// 3. Blocked at nested child depth when searching parent home dir.
	res, err := Search(context.Background(), SearchOptions{
		Root:       home,
		Pattern:    "secret-token",
		DeniedDirs: denied,
	})
	if err != nil {
		t.Fatalf("Search(home) unexpected error: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0].Path != "notes.txt" {
		t.Fatalf("expected only notes.txt, got %+v", res.Matches)
	}

	// 4. Same in file-find mode: denied child files must never appear.
	findRes, err := Search(context.Background(), SearchOptions{
		Root:       home,
		DeniedDirs: denied,
	})
	if err != nil {
		t.Fatalf("Search(home file-find) unexpected error: %v", err)
	}
	if len(findRes.Matches) != 1 || findRes.Matches[0].Path != "notes.txt" {
		t.Fatalf("expected only notes.txt in file-find, got %+v", findRes.Matches)
	}
}

func TestSearchSkipsSymlinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")

	writeTestFile(t, filepath.Join(root, "real.txt"), []byte("needle real\n"))
	writeTestFile(t, filepath.Join(outside, "ext.txt"), []byte("needle outside-file\n"))
	writeTestFile(t, filepath.Join(outside, "dir", "deep.txt"), []byte("needle outside-dir\n"))

	if err := os.Symlink(filepath.Join(outside, "ext.txt"), filepath.Join(root, "link_file.txt")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(root, "link_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	// File-find mode must skip both symlinked file and symlinked dir.
	findRes, err := Search(context.Background(), SearchOptions{Root: root})
	if err != nil {
		t.Fatalf("file-find error: %v", err)
	}
	if got := findRes.Format(); got != "real.txt" {
		t.Fatalf("file-find got %q, want %q", got, "real.txt")
	}

	// Grep mode must skip both symlinked file and symlinked dir.
	grepRes, err := Search(context.Background(), SearchOptions{Root: root, Pattern: "needle"})
	if err != nil {
		t.Fatalf("grep error: %v", err)
	}
	if len(grepRes.Matches) != 1 || grepRes.Matches[0].Path != "real.txt" {
		t.Fatalf("grep got %+v, want only real.txt", grepRes.Matches)
	}
}

func TestSearchSkipsBinaryFiles(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "text.txt"), []byte("needle in text\n"))
	// NUL right at start.
	writeTestFile(t, filepath.Join(root, "bin1.dat"), []byte("\x00needle in bin1\n"))
	// NUL near the end of first 8 KiB.
	bin2 := append([]byte("needle in bin2\n"), make([]byte, 7000)...)
	bin2[6999] = 0
	writeTestFile(t, filepath.Join(root, "bin2.dat"), bin2)

	res, err := Search(context.Background(), SearchOptions{
		Root:    root,
		Pattern: "needle",
	})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0].Path != "text.txt" {
		t.Fatalf("expected only text.txt, got %+v", res.Matches)
	}
}

func TestSearchDefaultSkipDirsAndExplicitRoot(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "src", "app.go"), []byte("needle app\n"))
	writeTestFile(t, filepath.Join(root, ".git", "config"), []byte("needle git\n"))
	writeTestFile(t, filepath.Join(root, "node_modules", "pkg", "index.js"), []byte("needle nm\n"))
	writeTestFile(t, filepath.Join(root, "vendor", "lib.go"), []byte("needle vendor\n"))
	writeTestFile(t, filepath.Join(root, "custom_skip", "x.txt"), []byte("needle extra\n"))

	// Default search skips .git, node_modules, vendor, and ExtraSkipDirs.
	res, err := Search(context.Background(), SearchOptions{
		Root:          root,
		Pattern:       "needle",
		ExtraSkipDirs: []string{"custom_skip"},
	})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0].Path != "src/app.go" {
		t.Fatalf("expected only src/app.go, got %+v", res.Matches)
	}

	// Explicitly passing .git or node_modules as Root makes them searchable!
	gitRes, err := Search(context.Background(), SearchOptions{
		Root:    filepath.Join(root, ".git"),
		Pattern: "needle",
	})
	if err != nil {
		t.Fatalf("Search(.git) error: %v", err)
	}
	if len(gitRes.Matches) != 1 || gitRes.Matches[0].Path != "config" {
		t.Fatalf("expected .git/config match when explicit Root, got %+v", gitRes.Matches)
	}

	nmRes, err := Search(context.Background(), SearchOptions{
		Root:    filepath.Join(root, "node_modules"),
		Pattern: "needle",
	})
	if err != nil {
		t.Fatalf("Search(node_modules) error: %v", err)
	}
	if len(nmRes.Matches) != 1 || nmRes.Matches[0].Path != "pkg/index.js" {
		t.Fatalf("expected node_modules/pkg/index.js match when explicit Root, got %+v", nmRes.Matches)
	}
}

func TestSearchTruncationLimits(t *testing.T) {
	t.Run("max_results truncation in grep and file-find", func(t *testing.T) {
		root := t.TempDir()
		for i := 0; i < 5; i++ {
			writeTestFile(t, filepath.Join(root, fmt.Sprintf("f%d.txt", i)), []byte("hit\nhit\n"))
		}

		res, err := Search(context.Background(), SearchOptions{
			Root:       root,
			Pattern:    "hit",
			MaxResults: 3,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if len(res.Matches) != 3 || !res.Truncated || res.TruncateReason != "max_results" {
			t.Fatalf("unexpected result: len=%d truncated=%v reason=%q", len(res.Matches), res.Truncated, res.TruncateReason)
		}
		if !strings.HasSuffix(res.Format(), "\n[truncated: max_results]") {
			t.Fatalf("missing truncation marker: %s", res.Format())
		}

		// Exact match count equal to MaxResults must NOT mark Truncated.
		exactRes, err := Search(context.Background(), SearchOptions{
			Root:       root,
			MaxResults: 5,
		})
		if err != nil {
			t.Fatalf("exact Search error: %v", err)
		}
		if len(exactRes.Matches) != 5 || exactRes.Truncated {
			t.Fatalf("expected exact 5 non-truncated matches, got len=%d truncated=%v", len(exactRes.Matches), exactRes.Truncated)
		}
	})

	t.Run("scan_limit truncation", func(t *testing.T) {
		root := t.TempDir()
		payload := strings.Repeat("a", 500) + "\n"
		for i := 0; i < 5; i++ {
			writeTestFile(t, filepath.Join(root, fmt.Sprintf("b%d.txt", i)), []byte(payload))
		}

		res, err := Search(context.Background(), SearchOptions{
			Root:            root,
			Pattern:         "notfound",
			MaxScannedBytes: 800,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if !res.Truncated || res.TruncateReason != "scan_limit" {
			t.Fatalf("expected scan_limit truncation, got truncated=%v reason=%q scanned=%d", res.Truncated, res.TruncateReason, res.ScannedBytes)
		}
		if res.ScannedBytes > 800 {
			t.Fatalf("ScannedBytes = %d, exceeded cap 800", res.ScannedBytes)
		}
		if !strings.Contains(res.Format(), "[truncated: scan_limit]") {
			t.Fatalf("missing scan_limit marker: %s", res.Format())
		}

		// Also exercise budgetReader beyond the 8 KiB binary sniff buffer.
		bigRoot := t.TempDir()
		writeTestFile(t, filepath.Join(bigRoot, "big.txt"), []byte(strings.Repeat("line0123456789\n", 1500)))
		bigRes, err := Search(context.Background(), SearchOptions{
			Root:            bigRoot,
			Pattern:         "notfound",
			MaxScannedBytes: 10 * 1024,
		})
		if err != nil {
			t.Fatalf("big Search error: %v", err)
		}
		if !bigRes.Truncated || bigRes.TruncateReason != "scan_limit" {
			t.Fatalf("expected scan_limit on >8KiB file, got truncated=%v reason=%q scanned=%d", bigRes.Truncated, bigRes.TruncateReason, bigRes.ScannedBytes)
		}
		if bigRes.ScannedBytes > 10*1024 {
			t.Fatalf("ScannedBytes = %d, exceeded cap 10240", bigRes.ScannedBytes)
		}
	})

	t.Run("max_results hard cap at 500", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "many.txt"), []byte(strings.Repeat("hit\n", 550)))

		res, err := Search(context.Background(), SearchOptions{
			Root:       root,
			Pattern:    "hit",
			MaxResults: 1000,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if len(res.Matches) != MaxSearchResultsCap || !res.Truncated || res.TruncateReason != "max_results" {
			t.Fatalf("expected cap at %d, got len=%d truncated=%v reason=%q", MaxSearchResultsCap, len(res.Matches), res.Truncated, res.TruncateReason)
		}
	})

	t.Run("time_limit truncation", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "a.txt"), []byte("hello\n"))

		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		res, err := Search(ctx, SearchOptions{
			Root:    root,
			Pattern: "hello",
		})
		if err != nil {
			t.Fatalf("Search with expired deadline returned err: %v", err)
		}
		if !res.Truncated || res.TruncateReason != "time_limit" {
			t.Fatalf("expected time_limit truncation, got truncated=%v reason=%q", res.Truncated, res.TruncateReason)
		}
		if !strings.Contains(res.Format(), "[truncated: time_limit]") {
			t.Fatalf("missing time_limit marker: %s", res.Format())
		}
	})

	t.Run("max_file_bytes skips oversized file", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "small.txt"), []byte("needle small\n"))
		writeTestFile(t, filepath.Join(root, "big.txt"), []byte("needle "+strings.Repeat("x", 2048)+"\n"))

		res, err := Search(context.Background(), SearchOptions{
			Root:         root,
			Pattern:      "needle",
			MaxFileBytes: 1024,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if len(res.Matches) != 1 || res.Matches[0].Path != "small.txt" {
			t.Fatalf("expected only small.txt, got %+v", res.Matches)
		}
	})
}

func TestListDirFormattingAndDeniedFiltering(t *testing.T) {
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, "zeta.txt"), []byte("hello"))
	writeTestFile(t, filepath.Join(home, "alpha.bin"), make([]byte, 2048))
	if err := os.MkdirAll(filepath.Join(home, "b_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "a_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Denied directory and symlink into denied directory (both live and dangling).
	writeTestFile(t, filepath.Join(home, ".ssh", "id_rsa"), []byte("key"))
	if err := os.Symlink(filepath.Join(home, ".ssh", "id_rsa"), filepath.Join(home, "sneaky_key")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(filepath.Join(home, ".ssh", "nonexistent"), filepath.Join(home, "sneaky_dangling")); err != nil {
		t.Fatal(err)
	}
	// Benign symlink should stay visible with -> symlink indicator.
	if err := os.Symlink(filepath.Join(home, "zeta.txt"), filepath.Join(home, "good_link")); err != nil {
		t.Fatal(err)
	}

	denied := DefaultDeniedSearchDirs(home)

	// Listing denied dir itself must fail with ErrDeniedPath.
	if _, err := ListDir(filepath.Join(home, ".ssh"), denied); !errors.Is(err, ErrDeniedPath) {
		t.Fatalf("ListDir(.ssh) err = %v, want ErrDeniedPath", err)
	}

	out, err := ListDir(home, denied)
	if err != nil {
		t.Fatalf("ListDir(home) error: %v", err)
	}
	wantLines := []string{
		fmt.Sprintf("Directory: %s (5 entries)", home),
		"a_dir/",
		"b_dir/",
		"alpha.bin (2.0 KiB)",
		"good_link -> symlink",
		"zeta.txt (5 B)",
	}
	want := strings.Join(wantLines, "\n")
	if out != want {
		t.Fatalf("ListDir output =\n%s\nwant:\n%s", out, want)
	}
}

func TestListDirCapAt500Entries(t *testing.T) {
	dir := t.TempDir()
	const total = 510
	for i := 0; i < total; i++ {
		writeTestFile(t, filepath.Join(dir, fmt.Sprintf("file_%04d.txt", i)), []byte("x"))
	}

	out, err := ListDir(dir, nil)
	if err != nil {
		t.Fatalf("ListDir error: %v", err)
	}
	lines := strings.Split(out, "\n")
	// 1 header + 500 entries + 1 truncation note = 502 lines.
	if len(lines) != 502 {
		t.Fatalf("got %d lines, want 502", len(lines))
	}
	if lines[0] != fmt.Sprintf("Directory: %s (510 entries)", dir) {
		t.Fatalf("unexpected header: %q", lines[0])
	}
	if lines[len(lines)-1] != "[showing first 500 of 510 entries]" {
		t.Fatalf("unexpected footer: %q", lines[len(lines)-1])
	}
}

func TestSensitiveDirsCoverage(t *testing.T) {
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, "safe.txt"), []byte("secret-token safe\n"))

	sensitivePaths := []string{
		filepath.Join(home, ".kube", "config"),
		filepath.Join(home, ".docker", "config.json"),
		filepath.Join(home, ".azure", "accessTokens.json"),
		filepath.Join(home, ".netrc"),
		filepath.Join(home, ".git-credentials"),
		filepath.Join(home, ".config", "gh", "hosts.yml"),
		filepath.Join(home, ".config", "gcloud", "credentials.db"),
		filepath.Join(home, ".gemini", "oauth_creds.json"),
		filepath.Join(home, ".config", "tether-host-dev", "config.json"),
	}
	for _, p := range sensitivePaths {
		writeTestFile(t, p, []byte("secret-token sensitive\n"))
	}

	denied := SensitiveDirs(home)
	for _, p := range sensitivePaths {
		if _, err := Search(context.Background(), SearchOptions{
			Root:       p,
			Pattern:    "secret-token",
			DeniedDirs: denied,
		}); !errors.Is(err, ErrDeniedPath) {
			t.Fatalf("Search(%s) err = %v, want ErrDeniedPath", p, err)
		}
	}

	res, err := Search(context.Background(), SearchOptions{
		Root:       home,
		Pattern:    "secret-token",
		DeniedDirs: denied,
	})
	if err != nil {
		t.Fatalf("Search(home) unexpected error: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0].Path != "safe.txt" {
		t.Fatalf("expected only safe.txt, got %+v", res.Matches)
	}
}

func TestSearchSymlinkedWorkspaceRoot(t *testing.T) {
	base := t.TempDir()
	realWS := filepath.Join(base, "real-workspace")
	outside := filepath.Join(base, "outside")
	fakeHome := filepath.Join(base, "home")

	writeTestFile(t, filepath.Join(realWS, "main.go"), []byte("package main\n// needle root\n"))
	writeTestFile(t, filepath.Join(realWS, "sub", "util.go"), []byte("package sub\n// needle sub\n"))
	writeTestFile(t, filepath.Join(outside, "ext.go"), []byte("package ext\n// needle outside\n"))
	writeTestFile(t, filepath.Join(fakeHome, ".ssh", "id_ed25519"), []byte("needle ssh\n"))

	linkWS := filepath.Join(base, "ws-link")
	if err := os.Symlink(realWS, linkWS); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	// Child symlinks inside the resolved workspace must still be skipped.
	if err := os.Symlink(filepath.Join(outside, "ext.go"), filepath.Join(realWS, "child_link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(realWS, "child_dir_link")); err != nil {
		t.Fatal(err)
	}
	linkDenied := filepath.Join(base, "denied-ws-link")
	if err := os.Symlink(filepath.Join(fakeHome, ".ssh"), linkDenied); err != nil {
		t.Fatal(err)
	}

	denied := SensitiveDirs(fakeHome)

	// Grep through symlinked workspace root finds real files with clean relative paths and skips child symlinks.
	grepRes, err := Search(context.Background(), SearchOptions{
		Root:        linkWS,
		DisplayRoot: "/workspace",
		Pattern:     "needle",
		DeniedDirs:  denied,
	})
	if err != nil {
		t.Fatalf("Search(symlinked root) error: %v", err)
	}
	wantGrep := "/workspace/main.go:2: // needle root\n/workspace/sub/util.go:2: // needle sub"
	if got := grepRes.Format(); got != wantGrep {
		t.Fatalf("grep Format() =\n%s\nwant:\n%s", got, wantGrep)
	}

	// File-find through symlinked workspace root also returns relative paths and skips child symlinks.
	findRes, err := Search(context.Background(), SearchOptions{
		Root:       linkWS,
		DeniedDirs: denied,
	})
	if err != nil {
		t.Fatalf("Search(symlinked root file-find) error: %v", err)
	}
	wantFind := "main.go\nsub/util.go"
	if got := findRes.Format(); got != wantFind {
		t.Fatalf("file-find Format() =\n%s\nwant:\n%s", got, wantFind)
	}

	// Symlinked root pointing into a denied dir is blocked with ErrDeniedPath.
	if _, err := Search(context.Background(), SearchOptions{
		Root:       linkDenied,
		Pattern:    "needle",
		DeniedDirs: denied,
	}); !errors.Is(err, ErrDeniedPath) {
		t.Fatalf("Search(symlink to .ssh) err = %v, want ErrDeniedPath", err)
	}

	// openRegularNoFollow refuses symlinks directly.
	if f, err := openRegularNoFollow(filepath.Join(realWS, "child_link.go")); err == nil {
		_ = f.Close()
		t.Fatal("openRegularNoFollow unexpectedly opened a symlink")
	}
}
