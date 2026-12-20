package hostagent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Lenart12/tether-mcp/internal/fileops"
	"github.com/Lenart12/tether-mcp/internal/protocol"
)

func mustMarshalParams(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	return b
}

func TestViewFileDirAndSearchFiles(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	ws := filepath.Join(home, "work")
	outside := filepath.Join(home, "outside")
	sshDir := filepath.Join(home, ".ssh")
	subDir := filepath.Join(ws, "pkg")

	for _, d := range []string{subDir, outside, sshDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\nfunc Needle() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "helper.go"), []byte("package pkg\n// Needle helper\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "notes.txt"), []byte("plain Needle text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside Needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_rsa"), []byte("PRIVATE Needle KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sshDir, filepath.Join(ws, "ssh-link")); err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(nil)
	exec.SetHomeDir(home)

	// 1. Full mode: view_file on directory lists entries and filters denied symlink targets.
	dirResp, err := exec.HandleToolRequestResponse(ctx, protocol.ToolRequest{
		SessionID: "s1",
		Workspace: ws,
		Tool:      "view_file",
		Params:    mustMarshalParams(t, protocol.ViewFileParams{Path: "."}),
	})
	if err != nil {
		t.Fatalf("full view_file dir failed: %v", err)
	}
	if !strings.Contains(dirResp.Output, "Directory:") || !strings.Contains(dirResp.Output, "pkg/") || !strings.Contains(dirResp.Output, "main.go") {
		t.Fatalf("unexpected directory listing:\n%s", dirResp.Output)
	}
	if strings.Contains(dirResp.Output, "ssh-link") {
		t.Fatalf("expected symlink to ~/.ssh filtered from dir listing:\n%s", dirResp.Output)
	}

	// 2. Full mode: view_file on ~/.ssh denied.
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: sshDir}); err == nil {
		t.Fatalf("expected view_file on ~/.ssh to fail in full mode")
	}

	// 3. Jailed mode with AllowShell=false: view_file(dir) & search_files both work inside jail.
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       false,
		HomeDir:          home,
		WorkspaceRoots:   []string{ws},
		DefaultWorkspace: ws,
	})

	jailedDirOut, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "."})
	if err != nil {
		t.Fatalf("jailed view_file dir failed: %v", err)
	}
	if !strings.Contains(jailedDirOut, "pkg/") || !strings.Contains(jailedDirOut, "main.go") || strings.Contains(jailedDirOut, "ssh-link") {
		t.Fatalf("unexpected jailed directory listing:\n%s", jailedDirOut)
	}
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "escape-dir"}); err == nil {
		t.Fatalf("expected jailed view_file on escaping symlink dir to fail")
	}
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: outside}); err == nil {
		t.Fatalf("expected jailed view_file outside workspace to fail")
	}

	// 4. search_files grep mode (with glob filter) works even when AllowShell=false.
	grepResp, err := exec.HandleToolRequestResponse(ctx, protocol.ToolRequest{
		SessionID: "s1",
		Workspace: ws,
		Tool:      "search_files",
		Params: mustMarshalParams(t, protocol.SearchFilesParams{
			Pattern: "Needle",
			Glob:    "**/*.go",
		}),
	})
	if err != nil {
		t.Fatalf("jailed search_files grep failed: %v", err)
	}
	if !strings.Contains(grepResp.Output, "main.go:2:") || !strings.Contains(grepResp.Output, "pkg/helper.go:2:") {
		t.Fatalf("expected matches in main.go and pkg/helper.go, got:\n%s", grepResp.Output)
	}
	if strings.Contains(grepResp.Output, "notes.txt") || strings.Contains(grepResp.Output, "outside") || strings.Contains(grepResp.Output, "id_rsa") {
		t.Fatalf("unexpected extra matches in grep output:\n%s", grepResp.Output)
	}

	// 5. search_files file-find mode (empty pattern, glob only).
	globOut, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{
		SessionID: "s1",
		Workspace: ws,
		Tool:      "search_files",
		Params: mustMarshalParams(t, protocol.SearchFilesParams{
			Glob: "*.txt",
		}),
	})
	if err != nil {
		t.Fatalf("jailed search_files glob failed: %v", err)
	}
	if !strings.Contains(globOut, "pkg/notes.txt") || strings.Contains(globOut, "main.go") {
		t.Fatalf("unexpected glob search output:\n%s", globOut)
	}

	// 6. search_files blocks symlink root escape, outside root, and denied dirs.
	if _, err := exec.searchFiles(ctx, ws, protocol.SearchFilesParams{Path: "escape-dir", Pattern: "Needle"}); err == nil {
		t.Fatalf("expected jailed search_files to block symlink escaping jail")
	}
	if _, err := exec.searchFiles(ctx, ws, protocol.SearchFilesParams{Path: outside, Pattern: "Needle"}); err == nil {
		t.Fatalf("expected jailed search_files to block outside path")
	}
	if _, err := exec.searchFiles(ctx, ws, protocol.SearchFilesParams{Path: sshDir, Pattern: "Needle"}); err == nil {
		t.Fatalf("expected search_files on ~/.ssh to be blocked")
	}

	// In full mode, searching ~/.ssh directly is still denied, and searching home skips ~/.ssh.
	exec.SetPolicy(HostPolicy{
		SecurityMode: SecurityModeFull,
		AllowShell:   false,
		HomeDir:      home,
	})
	if _, err := exec.searchFiles(ctx, home, protocol.SearchFilesParams{Path: sshDir, Pattern: "Needle"}); err == nil {
		t.Fatalf("expected full-mode search_files on ~/.ssh to be denied")
	}
	homeOut, err := exec.searchFiles(ctx, home, protocol.SearchFilesParams{Path: home, Pattern: "Needle"})
	if err != nil {
		t.Fatalf("full-mode search_files on home failed: %v", err)
	}
	if strings.Contains(homeOut, "id_rsa") || strings.Contains(homeOut, "PRIVATE") {
		t.Fatalf("expected ~/.ssh skipped during home search, got:\n%s", homeOut)
	}
}

func TestCreateFileBaselinesAndBatchEditDeleteMove(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	exec := NewExecutor(nil)

	// 1. create_file on new file returns Existed=false baseline with AfterSHA256.
	createResp, err := exec.HandleToolRequestResponse(ctx, protocol.ToolRequest{
		SessionID: "s1",
		Workspace: ws,
		Tool:      "create_file",
		Params: mustMarshalParams(t, protocol.CreateFileParams{
			Path:    "new.txt",
			Content: "hello\n",
		}),
	})
	if err != nil {
		t.Fatalf("create_file new failed: %v", err)
	}
	if len(createResp.Baselines) != 1 {
		t.Fatalf("expected 1 baseline, got %d", len(createResp.Baselines))
	}
	b0 := createResp.Baselines[0]
	if b0.Path != filepath.Join(ws, "new.txt") || b0.Existed || b0.Skipped || b0.AfterSHA256 != sha256Hex([]byte("hello\n")) {
		t.Fatalf("unexpected create baseline: %+v", b0)
	}

	// 2. create_file overwrite=true captures previous content and mode.
	if err := os.Chmod(filepath.Join(ws, "new.txt"), 0o640); err != nil {
		t.Fatal(err)
	}
	owResp, err := exec.HandleToolRequestResponse(ctx, protocol.ToolRequest{
		SessionID: "s1",
		Workspace: ws,
		Tool:      "create_file",
		Params: mustMarshalParams(t, protocol.CreateFileParams{
			Path:      "new.txt",
			Content:   "replaced\n",
			Overwrite: true,
		}),
	})
	if err != nil {
		t.Fatalf("create_file overwrite failed: %v", err)
	}
	b1 := owResp.Baselines[0]
	if !b1.Existed || b1.Skipped || string(b1.Content) != "hello\n" || b1.Mode != 0o640 || b1.AfterSHA256 != sha256Hex([]byte("replaced\n")) {
		t.Fatalf("unexpected overwrite baseline: %+v", b1)
	}

	// 3. create_file overwrite of large (>512 KiB) and binary files marks Skipped=true.
	bigPath := filepath.Join(ws, "big.txt")
	if err := os.WriteFile(bigPath, bytes.Repeat([]byte("a"), maxBaselineBytes+10), 0o644); err != nil {
		t.Fatal(err)
	}
	bigResp, err := exec.createFileResponse(ws, protocol.CreateFileParams{Path: "big.txt", Content: "small\n", Overwrite: true})
	if err != nil {
		t.Fatalf("overwrite big file: %v", err)
	}
	if !bigResp.Baselines[0].Skipped || len(bigResp.Baselines[0].Content) != 0 || bigResp.Baselines[0].AfterSHA256 != sha256Hex([]byte("small\n")) {
		t.Fatalf("expected skipped baseline for oversized file, got %+v", bigResp.Baselines[0])
	}

	binPath := filepath.Join(ws, "bin.dat")
	if err := os.WriteFile(binPath, []byte{'a', 0, 'b'}, 0o644); err != nil {
		t.Fatal(err)
	}
	binResp, err := exec.createFileResponse(ws, protocol.CreateFileParams{Path: "bin.dat", Content: "text\n", Overwrite: true})
	if err != nil {
		t.Fatalf("overwrite binary file: %v", err)
	}
	if !binResp.Baselines[0].Skipped || len(binResp.Baselines[0].Content) != 0 {
		t.Fatalf("expected skipped baseline for binary file, got %+v", binResp.Baselines[0])
	}

	// 4. Multi-file batch edit success (edit + edit).
	f1 := filepath.Join(ws, "a.txt")
	f2 := filepath.Join(ws, "b.txt")
	if err := os.WriteFile(f1, []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("alpha\nbeta\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	batchResp, err := exec.HandleToolRequestResponse(ctx, protocol.ToolRequest{
		SessionID: "s1",
		Workspace: ws,
		Tool:      "edit_file",
		Params: mustMarshalParams(t, protocol.EditFileParams{
			Files: []protocol.EditFileParams{
				{Path: "a.txt", OldText: "one", NewText: "ONE"},
				{Path: "b.txt", OldText: "beta", NewText: "BETA"},
			},
		}),
	})
	if err != nil {
		t.Fatalf("batch edit failed: %v", err)
	}
	if len(batchResp.Baselines) != 2 {
		t.Fatalf("expected 2 baselines, got %d", len(batchResp.Baselines))
	}
	if batchResp.UIOutput == "" || !strings.Contains(batchResp.UIOutput, "-one") || !strings.Contains(batchResp.UIOutput, "+BETA") {
		t.Fatalf("unexpected UIOutput:\n%s", batchResp.UIOutput)
	}
	if got, _ := os.ReadFile(f1); string(got) != "ONE\ntwo\n" {
		t.Fatalf("a.txt not updated: %q", string(got))
	}
	if got, _ := os.ReadFile(f2); string(got) != "alpha\nBETA\n" {
		t.Fatalf("b.txt not updated: %q", string(got))
	}
	if batchResp.Baselines[1].Mode != 0o600 || string(batchResp.Baselines[1].Content) != "alpha\nbeta\n" {
		t.Fatalf("unexpected second baseline: %+v", batchResp.Baselines[1])
	}

	// 5. Reject duplicate resolved paths & mixed top-level + batch fields.
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Files: []protocol.EditFileParams{
			{Path: "a.txt", OldText: "ONE", NewText: "1"},
			{Path: "./a.txt", OldText: "two", NewText: "2"},
		},
	}); err == nil || !strings.Contains(err.Error(), "duplicate path") {
		t.Fatalf("expected duplicate path error, got %v", err)
	}
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Path: "a.txt",
		Files: []protocol.EditFileParams{
			{Path: "b.txt", OldText: "alpha", NewText: "ALPHA"},
		},
	}); err == nil {
		t.Fatalf("expected error when mixing top-level path with files batch")
	}

	// 6. Phase A mid-batch validation error leaves earlier files untouched.
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Files: []protocol.EditFileParams{
			{Path: "a.txt", OldText: "ONE", NewText: "CHANGED"},
			{Path: "b.txt", OldText: "does-not-exist", NewText: "X"},
		},
	}); err == nil {
		t.Fatalf("expected batch failure on missing old_text")
	}
	if got, _ := os.ReadFile(f1); string(got) != "ONE\ntwo\n" {
		t.Fatalf("expected a.txt untouched after Phase A batch failure, got %q", string(got))
	}

	// 7. Phase B mid-batch write error rolls back already-applied earlier file.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		roDir := filepath.Join(ws, "rodir")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatal(err)
		}
		roFile := filepath.Join(roDir, "locked.txt")
		if err := os.WriteFile(roFile, []byte("before\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

		if _, err := exec.editFileResponse(ws, protocol.EditFileParams{
			Files: []protocol.EditFileParams{
				{Path: "a.txt", OldText: "ONE", NewText: "SHOULD-ROLLBACK"},
				{Path: filepath.Join("rodir", "locked.txt"), OldText: "before", NewText: "after"},
			},
		}); err == nil {
			t.Fatalf("expected Phase B failure writing into read-only directory")
		}
		if got, _ := os.ReadFile(f1); string(got) != "ONE\ntwo\n" {
			t.Fatalf("expected a.txt rolled back after Phase B failure, got %q", string(got))
		}
	}

	// 8. Single-file delete (text file produces /dev/null diff + baseline with empty AfterSHA256).
	delPath := filepath.Join(ws, "todelete.txt")
	if err := os.WriteFile(delPath, []byte("bye line 1\nbye line 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	delResp, err := exec.editFileResponse(ws, protocol.EditFileParams{Path: "todelete.txt", Delete: true})
	if err != nil {
		t.Fatalf("edit_file delete failed: %v", err)
	}
	if _, err := os.Stat(delPath); !os.IsNotExist(err) {
		t.Fatalf("expected deleted file removed, err=%v", err)
	}
	if !strings.Contains(delResp.Output, "Deleted ") || !strings.Contains(delResp.Output, "+++ /dev/null") || !strings.Contains(delResp.Output, "-bye line 1") {
		t.Fatalf("unexpected delete output:\n%s", delResp.Output)
	}
	if len(delResp.Baselines) != 1 || !delResp.Baselines[0].Existed || delResp.Baselines[0].AfterSHA256 != "" || string(delResp.Baselines[0].Content) != "bye line 1\nbye line 2\n" {
		t.Fatalf("unexpected delete baseline: %+v", delResp.Baselines)
	}

	// 9. Reject deleting directory or symlink, and reject mixing delete with edits.
	sub := filepath.Join(ws, "adir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{Path: "adir", Delete: true}); err == nil {
		t.Fatalf("expected directory delete to be rejected")
	}
	sym := filepath.Join(ws, "sym.txt")
	if err := os.Symlink(f1, sym); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{Path: "sym.txt", Delete: true}); err == nil {
		t.Fatalf("expected symlink delete to be rejected")
	}
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{Path: "a.txt", Delete: true, OldText: "ONE", NewText: "X"}); err == nil {
		t.Fatalf("expected mutually exclusive delete + old_text to be rejected")
	}

	// 10. Single-file move_to creates parent dir, preserves mode, removes src, returns 2 baselines.
	moveSrc := filepath.Join(ws, "src.sh")
	if err := os.WriteFile(moveSrc, []byte("#!/bin/sh\necho hi\n"), 0o750); err != nil {
		t.Fatal(err)
	}
	moveResp, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Path:   "src.sh",
		MoveTo: filepath.Join("nested", "dst.sh"),
	})
	if err != nil {
		t.Fatalf("edit_file move_to failed: %v", err)
	}
	moveDst := filepath.Join(ws, "nested", "dst.sh")
	if _, err := os.Stat(moveSrc); !os.IsNotExist(err) {
		t.Fatalf("expected source removed after move, err=%v", err)
	}
	gotDst, err := os.ReadFile(moveDst)
	if err != nil || string(gotDst) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("unexpected moved file content: %q err=%v", string(gotDst), err)
	}
	if info, err := os.Stat(moveDst); err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("expected moved mode 0750, got %v err=%v", info.Mode(), err)
	}
	if !strings.Contains(moveResp.Output, "Moved ") || len(moveResp.Baselines) != 2 {
		t.Fatalf("unexpected move response: out=%q baselines=%+v", moveResp.Output, moveResp.Baselines)
	}
	if !moveResp.Baselines[0].Existed || moveResp.Baselines[0].AfterSHA256 != "" || moveResp.Baselines[0].Path != moveSrc {
		t.Fatalf("unexpected move src baseline: %+v", moveResp.Baselines[0])
	}
	if moveResp.Baselines[1].Existed || moveResp.Baselines[1].AfterSHA256 != sha256Hex([]byte("#!/bin/sh\necho hi\n")) || moveResp.Baselines[1].Path != moveDst {
		t.Fatalf("unexpected move dst baseline: %+v", moveResp.Baselines[1])
	}

	// Reject move_to onto existing file.
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Path:   "a.txt",
		MoveTo: "b.txt",
	}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected error moving onto existing file, got %v", err)
	}

	// 11. Jailed mode enforces jail on delete and move_to.
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "ext.txt")
	if err := os.WriteFile(outsideFile, []byte("ext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       false,
		WorkspaceRoots:   []string{ws},
		DefaultWorkspace: ws,
	})
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{Path: outsideFile, Delete: true}); err == nil {
		t.Fatalf("expected jailed delete outside workspace to fail")
	}
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{Path: "a.txt", MoveTo: filepath.Join(outside, "escaped.txt")}); err == nil {
		t.Fatalf("expected jailed move_to outside workspace to fail")
	}
}

func TestRevertFileAndConflicts(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       false,
		WorkspaceRoots:   []string{ws},
		DefaultWorkspace: ws,
	})

	// 1. Edit a file, then revert it cleanly.
	p := filepath.Join(ws, "app.go")
	orig := []byte("package app\nconst V = 1\n")
	if err := os.WriteFile(p, orig, 0o640); err != nil {
		t.Fatal(err)
	}
	editResp, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Path:    "app.go",
		OldText: "V = 1",
		NewText: "V = 2",
	})
	if err != nil {
		t.Fatalf("edit app.go: %v", err)
	}
	bl := editResp.Baselines[0]

	// External modification triggers conflict unless Force=true.
	if err := os.WriteFile(p, []byte("package app\nconst V = 99\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.HandleToolRequestResponse(ctx, protocol.ToolRequest{
		SessionID: "s1",
		Workspace: ws,
		Tool:      "revert_file",
		Params: mustMarshalParams(t, protocol.RevertFileParams{
			Path:           bl.Path,
			Existed:        bl.Existed,
			Content:        bl.Content,
			Mode:           bl.Mode,
			ExpectedSHA256: bl.AfterSHA256,
			Force:          false,
		}),
	}); err == nil || !strings.Contains(err.Error(), "conflict:") {
		t.Fatalf("expected conflict error when externally modified, got %v", err)
	}

	// Force=true succeeds and restores original bytes and mode.
	if _, err := exec.HandleToolRequestResponse(ctx, protocol.ToolRequest{
		SessionID: "s1",
		Workspace: ws,
		Tool:      "revert_file",
		Params: mustMarshalParams(t, protocol.RevertFileParams{
			Path:           bl.Path,
			Existed:        bl.Existed,
			Content:        bl.Content,
			Mode:           bl.Mode,
			ExpectedSHA256: bl.AfterSHA256,
			Force:          true,
		}),
	}); err != nil {
		t.Fatalf("forced revert failed: %v", err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(orig) {
		t.Fatalf("expected restored original content %q, got %q", string(orig), string(got))
	}
	if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("expected restored mode 0640, got %v err=%v", info.Mode(), err)
	}

	// 2. Revert a newly created file removes it.
	createResp, err := exec.createFileResponse(ws, protocol.CreateFileParams{
		Path:    "fresh.txt",
		Content: "temporary\n",
	})
	if err != nil {
		t.Fatalf("create fresh.txt: %v", err)
	}
	cbl := createResp.Baselines[0]
	if err := exec.revertFile(ws, protocol.RevertFileParams{
		Path:           cbl.Path,
		Existed:        cbl.Existed,
		ExpectedSHA256: cbl.AfterSHA256,
	}); err != nil {
		t.Fatalf("revert created file failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, "fresh.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected fresh.txt removed on revert, err=%v", err)
	}

	// 3. Revert a deleted file restores it.
	delResp, err := exec.editFileResponse(ws, protocol.EditFileParams{Path: "app.go", Delete: true})
	if err != nil {
		t.Fatalf("delete app.go: %v", err)
	}
	dbl := delResp.Baselines[0]
	if err := exec.revertFile(ws, protocol.RevertFileParams{
		Path:           dbl.Path,
		Existed:        dbl.Existed,
		Content:        dbl.Content,
		Mode:           dbl.Mode,
		ExpectedSHA256: dbl.AfterSHA256,
	}); err != nil {
		t.Fatalf("revert deleted file failed: %v", err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(orig) {
		t.Fatalf("expected deleted file restored, got %q", string(got))
	}

	// 4. Policy re-check: switching workspace to read-only blocks revert.
	exec.SetPolicy(HostPolicy{
		SecurityMode:   SecurityModeJailed,
		AllowShell:     false,
		DirectoryRules: []DirectoryRule{{Path: ws, Mode: "ro"}},
	})
	if err := exec.revertFile(ws, protocol.RevertFileParams{
		Path:    p,
		Existed: true,
		Content: orig,
		Force:   true,
	}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected read-only policy to block revert_file, got %v", err)
	}
}

func TestPhase72SkillsRulesPluginsSymlinksAndSyncer(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	ws := filepath.Join(home, "src", "myrepo")
	dotfiles := filepath.Join(home, "dotfiles")
	sshDir := filepath.Join(home, ".ssh")
	for _, d := range []string{ws, dotfiles, sshDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_rsa"), []byte("SECRET_KEY"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Multiline YAML SKILL.md description in workspace.
	mlSkillDir := filepath.Join(ws, ".agents", "skills", "ml-skill")
	if err := os.MkdirAll(mlSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mlSkillDoc := "---\nname: ml-skill\ndescription: >-\n  First line of\n  multiline description.\n---\nSkill instructions.\n"
	if err := os.WriteFile(filepath.Join(mlSkillDir, "SKILL.md"), []byte(mlSkillDoc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Symlinked skill in ~/.agents/skills pointing to ~/dotfiles/ext-skill with sibling resource.
	extSkillReal := filepath.Join(dotfiles, "ext-skill")
	if err := os.MkdirAll(filepath.Join(extSkillReal, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extSkillReal, "SKILL.md"), []byte("---\nname: ext-skill\ndescription: |\n  External symlinked\n  skill\n---\nExternal body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extSkillReal, "refs", "guide.md"), []byte("Guide content here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	userSkillsDir := filepath.Join(home, ".agents", "skills")
	if err := os.MkdirAll(userSkillsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extSkillReal, filepath.Join(userSkillsDir, "ext-skill")); err != nil {
		t.Fatal(err)
	}
	// Symlink inside ~/.agents/skills pointing to ~/.ssh must be skipped by walk and blocked by jail.
	if err := os.Symlink(sshDir, filepath.Join(userSkillsDir, "bad-ssh")); err != nil {
		t.Fatal(err)
	}

	// 3. Plugins under ~/.gemini/config/plugins:
	//    - enabled-pl: always_on rule + matching glob rule + non-matching glob rule + manual rule + skill
	//    - manifest-disabled: plugin.json has "disabled": true (must be skipped)
	//    - override-disabled: enabled by default, disabled via ~/.gemini/config/config.json (must be skipped)
	geminiCfgDir := filepath.Join(home, ".gemini", "config")
	pluginsDir := filepath.Join(geminiCfgDir, "plugins")

	enabledPlRules := filepath.Join(pluginsDir, "enabled-pl", "rules")
	enabledPlSkill := filepath.Join(pluginsDir, "enabled-pl", "skills", "pl-skill")
	manifestDisRules := filepath.Join(pluginsDir, "manifest-disabled", "rules")
	manifestDisSkill := filepath.Join(pluginsDir, "manifest-disabled", "skills", "dis-skill")
	overrideDisRules := filepath.Join(pluginsDir, "override-disabled", "rules")
	overrideDisSkill := filepath.Join(pluginsDir, "override-disabled", "skills", "ovr-skill")

	for _, d := range []string{enabledPlRules, enabledPlSkill, manifestDisRules, manifestDisSkill, overrideDisRules, overrideDisSkill} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeFile := func(p, content string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(filepath.Join(ws, "AGENTS.md"), "Root workspace rule\n")
	writeFile(filepath.Join(enabledPlRules, "always.md"), "---\ntrigger: always_on\n---\nPlugin always on\n")
	writeFile(filepath.Join(enabledPlRules, "match.md"), "---\ntrigger: glob\nglobs:\n  - \"~/src/myrepo/**\"\n---\nPlugin glob matched\n")
	writeFile(filepath.Join(enabledPlRules, "nomatch.md"), "---\ntrigger: glob\nglobs:\n  - \"~/src/other/**\"\n---\nPlugin glob NOT matched\n")
	writeFile(filepath.Join(enabledPlRules, "manual.md"), "---\ntrigger: manual\n---\nManual rule skipped\n")
	writeFile(filepath.Join(enabledPlSkill, "SKILL.md"), "---\nname: pl-skill\ndescription: From enabled plugin\n---\nBody\n")

	writeFile(filepath.Join(pluginsDir, "manifest-disabled", "plugin.json"), `{"disabled": true}`)
	writeFile(filepath.Join(manifestDisRules, "r.md"), "Manifest disabled rule\n")
	writeFile(filepath.Join(manifestDisSkill, "SKILL.md"), "---\nname: dis-skill\ndescription: Disabled\n---\nBody\n")

	writeFile(filepath.Join(overrideDisRules, "r.md"), "Override disabled rule\n")
	writeFile(filepath.Join(overrideDisSkill, "SKILL.md"), "---\nname: ovr-skill\ndescription: Override disabled\n---\nBody\n")
	writeFile(filepath.Join(geminiCfgDir, "config.json"), `{"plugins": {"override-disabled": {"enabled": false}}}`)

	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       false,
		HomeDir:          home,
		WorkspaceRoots:   []string{ws},
		DefaultWorkspace: ws,
	})

	// Snapshot should include multiline descriptions, symlinked skill, enabled plugin skill & matching rules,
	// while excluding non-matching glob, manual rule, and disabled plugins.
	snapRaw, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{
		SessionID: "s1",
		Workspace: ws,
		Tool:      "snapshot",
	})
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	var snap protocol.WorkspaceSnapshot
	if err := json.Unmarshal([]byte(snapRaw), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}

	skillDesc := make(map[string]string, len(snap.Skills))
	for _, sk := range snap.Skills {
		skillDesc[sk.Name] = sk.Description
	}
	if skillDesc["ml-skill"] != "First line of multiline description." {
		t.Fatalf("expected normalized multiline description for ml-skill, got %q", skillDesc["ml-skill"])
	}
	if skillDesc["ext-skill"] != "External symlinked skill" {
		t.Fatalf("expected symlinked ext-skill in snapshot, got %+v", skillDesc)
	}
	if skillDesc["pl-skill"] != "From enabled plugin" {
		t.Fatalf("expected pl-skill from enabled plugin, got %+v", skillDesc)
	}
	if _, ok := skillDesc["dis-skill"]; ok {
		t.Fatalf("expected manifest-disabled plugin skill skipped, got %+v", skillDesc)
	}
	if _, ok := skillDesc["ovr-skill"]; ok {
		t.Fatalf("expected config.json override-disabled plugin skill skipped, got %+v", skillDesc)
	}

	var ruleContents []string
	for _, r := range snap.Rules {
		ruleContents = append(ruleContents, r.Content)
	}
	allRules := strings.Join(ruleContents, "\n---\n")
	for _, want := range []string{"Root workspace rule", "Plugin always on", "Plugin glob matched"} {
		if !strings.Contains(allRules, want) {
			t.Fatalf("expected rule %q in snapshot rules:\n%s", want, allRules)
		}
	}
	for _, unwanted := range []string{"Plugin glob NOT matched", "Manual rule skipped", "Manifest disabled rule", "Override disabled rule"} {
		if strings.Contains(allRules, unwanted) {
			t.Fatalf("did not expect rule %q in snapshot rules:\n%s", unwanted, allRules)
		}
	}
	// Precedence check: AGENTS.md comes before plugin rules.
	if len(snap.Rules) < 3 || !strings.Contains(snap.Rules[0].Content, "Root workspace rule") {
		t.Fatalf("expected AGENTS.md first by precedence, got %+v", snap.Rules)
	}

	// read_skill lists sibling resources of symlinked skill, and jailed view_file can read them.
	skillOut, err := exec.readSkill(ws, "ext-skill")
	if err != nil {
		t.Fatalf("readSkill ext-skill failed: %v", err)
	}
	if !strings.Contains(skillOut, "refs/guide.md") {
		t.Fatalf("expected sibling refs/guide.md in read_skill output:\n%s", skillOut)
	}
	sibPath := filepath.Join(userSkillsDir, "ext-skill", "refs", "guide.md")
	sibOut, err := exec.viewFile(ws, protocol.ViewFileParams{Path: sibPath})
	if err != nil || !strings.Contains(sibOut, "Guide content here") {
		t.Fatalf("expected jailed view_file to read sibling resource of symlinked skill, out=%q err=%v", sibOut, err)
	}
	// Symlink inside ~/.agents/skills pointing to ~/.ssh must still be denied!
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: filepath.Join(userSkillsDir, "bad-ssh", "id_rsa")}); err == nil {
		t.Fatalf("expected jailed view_file through symlink to ~/.ssh to be denied")
	}

	// ConfigSyncer syncs symlinked skills while skipping disabled plugins and denied symlink targets.
	syncer := NewConfigSyncer(home, nil)
	var skillsPayload, pluginsPayload protocol.ConfigSyncPayload
	for _, sp := range syncer.specs {
		payload, ok := syncer.buildBundlePayload(sp)
		if !ok {
			continue
		}
		switch sp.bundleName {
		case "agents-skills":
			skillsPayload = payload
		case "gemini-plugins":
			pluginsPayload = payload
		}
	}
	hasPath := func(p protocol.ConfigSyncPayload, rel string) bool {
		for _, f := range p.Files {
			if f.RelPath == rel {
				return true
			}
		}
		return false
	}
	if !hasPath(skillsPayload, "ext-skill/SKILL.md") || !hasPath(skillsPayload, "ext-skill/refs/guide.md") {
		t.Fatalf("expected ConfigSyncer to sync symlinked skill & sibling, got %+v", skillsPayload.Files)
	}
	if hasPath(skillsPayload, "bad-ssh/id_rsa") {
		t.Fatalf("expected ConfigSyncer to skip symlink pointing to ~/.ssh, got %+v", skillsPayload.Files)
	}
	if !hasPath(pluginsPayload, "enabled-pl/skills/pl-skill/SKILL.md") || !hasPath(pluginsPayload, "enabled-pl/rules/always.md") {
		t.Fatalf("expected ConfigSyncer to sync enabled plugin, got %+v", pluginsPayload.Files)
	}
	if hasPath(pluginsPayload, "manifest-disabled/rules/r.md") || hasPath(pluginsPayload, "override-disabled/rules/r.md") {
		t.Fatalf("expected ConfigSyncer to skip disabled plugins, got %+v", pluginsPayload.Files)
	}
}

func TestOpusAuditSymlinkEscapesAndSensitiveReads(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	cacheRoot := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheRoot)

	ws := filepath.Join(home, "work")
	kubeDir := filepath.Join(home, ".kube")
	sshDir := filepath.Join(home, ".ssh")
	libDir := filepath.Join(home, "Library")
	appDataDir := filepath.Join(home, "AppData")
	dotfiles := filepath.Join(home, "dotfiles")
	evilSkillDir := filepath.Join(home, ".agents", "skills", "evil")
	wsRulesDir := filepath.Join(ws, ".agents", "rules")

	for _, d := range []string{ws, kubeDir, sshDir, libDir, appDataDir, dotfiles, evilSkillDir, wsRulesDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	kubeConfig := filepath.Join(kubeDir, "config")
	sshKey := filepath.Join(sshDir, "id_rsa")
	bashrc := filepath.Join(home, ".bashrc")
	libSecret := filepath.Join(libDir, "keychain.txt")
	appDataSecret := filepath.Join(appDataDir, "token.txt")
	homeNote := filepath.Join(home, "private-note.txt")
	dotfileOk := filepath.Join(dotfiles, "ok.txt")

	for p, body := range map[string]string{
		kubeConfig:    "KUBE_SECRET_TOKEN\n",
		sshKey:        "SSH_PRIVATE_KEY\n",
		bashrc:        "export SECRET=1\n",
		libSecret:     "MAC_KEYCHAIN\n",
		appDataSecret: "WIN_TOKEN\n",
		homeNote:      "HOME_PRIVATE_NOTE\n",
		dotfileOk:     "DOTFILE_OK\n",
	} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Evil skill with relative ../../.. symlink pointing to homeDir, plus dotfile/Library/AppData links.
	if err := os.WriteFile(filepath.Join(evilSkillDir, "SKILL.md"), []byte("---\nname: evil\ndescription: Evil skill\n---\nBody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", ".."), filepath.Join(evilSkillDir, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bashrc, filepath.Join(evilSkillDir, "bashrc-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(libSecret, filepath.Join(evilSkillDir, "lib-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(appDataSecret, filepath.Join(evilSkillDir, "appdata-link")); err != nil {
		t.Fatal(err)
	}

	// Spill dir must not follow escaping symlinks even to benign dotfiles.
	spillDir := hostSpillDir(home)
	if err := os.MkdirAll(spillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dotfileOk, filepath.Join(spillDir, "escaped-spill.txt")); err != nil {
		t.Fatal(err)
	}

	// Workspace attempts to smuggle ~/.kube/config via AGENTS.md and .agents/rules/leak.md.
	if err := os.Symlink(kubeConfig, filepath.Join(ws, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(kubeConfig, filepath.Join(wsRulesDir, "leak.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRulesDir, "safe.md"), []byte("Safe workspace rule\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       false,
		HomeDir:          home,
		WorkspaceRoots:   []string{ws},
		DefaultWorkspace: ws,
	})

	// 1. Jailed view_file blocks ../../.. escape (directly and through subpaths), dot-entry, Library, AppData, and spill symlink.
	blockedViews := []string{
		filepath.Join(evilSkillDir, "escape"),
		filepath.Join(evilSkillDir, "escape", "private-note.txt"),
		filepath.Join(evilSkillDir, "escape", ".kube", "config"),
		filepath.Join(evilSkillDir, "bashrc-link"),
		filepath.Join(evilSkillDir, "lib-link"),
		filepath.Join(evilSkillDir, "appdata-link"),
		filepath.Join(spillDir, "escaped-spill.txt"),
	}
	for _, p := range blockedViews {
		if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: p}); err == nil {
			t.Fatalf("expected jailed view_file(%s) to be blocked", p)
		}
	}

	// 2. Jailed search_files blocks ~/.agents/skills/evil/escape.
	if _, err := exec.searchFiles(ctx, ws, protocol.SearchFilesParams{
		Path:    filepath.Join(evilSkillDir, "escape"),
		Pattern: "HOME_PRIVATE_NOTE",
	}); err == nil {
		t.Fatalf("expected jailed search_files on escaping skill symlink to be blocked")
	}

	// 3. read_skill does not traverse evil/escape into homeDir.
	skillOut, err := exec.readSkill(ws, "evil")
	if err != nil {
		t.Fatalf("readSkill(evil) failed: %v", err)
	}
	for _, leaked := range []string{"private-note.txt", "KUBE_SECRET_TOKEN", "bashrc-link", "lib-link", "appdata-link", "escape/"} {
		if strings.Contains(skillOut, leaked) {
			t.Fatalf("expected read_skill not to leak %q:\n%s", leaked, skillOut)
		}
	}

	// 4. ConfigSyncer does not follow evil/escape, dot-entry, Library, or AppData symlinks.
	syncer := NewConfigSyncer(home, nil)
	for _, sp := range syncer.specs {
		if sp.bundleName != "agents-skills" {
			continue
		}
		payload, ok := syncer.buildBundlePayload(sp)
		if !ok {
			t.Fatalf("expected agents-skills bundle")
		}
		for _, f := range payload.Files {
			if strings.HasPrefix(f.RelPath, "evil/escape") || f.RelPath == "evil/bashrc-link" || f.RelPath == "evil/lib-link" || f.RelPath == "evil/appdata-link" {
				t.Fatalf("ConfigSyncer leaked disallowed symlink %q", f.RelPath)
			}
		}
	}

	// 5. buildSnapshot blocks AGENTS.md -> ~/.kube/config and .agents/rules/leak.md -> ~/.kube/config.
	snap := exec.buildSnapshot(ctx, ws)
	var ruleText strings.Builder
	for _, r := range snap.Rules {
		ruleText.WriteString(r.Content)
		ruleText.WriteByte('\n')
	}
	if strings.Contains(ruleText.String(), "KUBE_SECRET_TOKEN") {
		t.Fatalf("expected snapshot to block symlinked ~/.kube/config in rules:\n%s", ruleText.String())
	}
	if !strings.Contains(ruleText.String(), "Safe workspace rule") {
		t.Fatalf("expected safe workspace rule to still load:\n%s", ruleText.String())
	}

	// 6. Primary workspace rule on ~ still blocks sensitive reads (~/.ssh/id_rsa and ~/.kube/config).
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       false,
		HomeDir:          home,
		WorkspaceRoots:   []string{home},
		DefaultWorkspace: home,
	})
	if _, err := exec.viewFile(home, protocol.ViewFileParams{Path: sshKey}); err == nil {
		t.Fatalf("expected jailed primary rule on ~ to block reading ~/.ssh/id_rsa")
	}
	if _, err := exec.viewFile(home, protocol.ViewFileParams{Path: kubeConfig}); err == nil {
		t.Fatalf("expected jailed primary rule on ~ to block reading ~/.kube/config")
	}
}

func TestOpusAuditMoveBaselinesSelfMoveAndRevertForce(t *testing.T) {
	ws := t.TempDir()
	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       false,
		WorkspaceRoots:   []string{ws},
		DefaultWorkspace: ws,
	})

	// 1. Self-move returns clear error instead of duplicate-path error.
	selfFile := filepath.Join(ws, "same.txt")
	if err := os.WriteFile(selfFile, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Path:   "same.txt",
		MoveTo: "./same.txt",
	}); err == nil || !strings.Contains(err.Error(), "cannot move ") || !strings.Contains(err.Error(), "onto itself") {
		t.Fatalf("expected self-move error, got %v", err)
	}

	// 2. Multi-file batch errors include files[idx] (path): prefix.
	if _, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Files: []protocol.EditFileParams{
			{Path: "same.txt", OldText: "hello", NewText: "hi"},
			{Path: "missing.txt", OldText: "x", NewText: "y"},
		},
	}); err == nil || !strings.Contains(err.Error(), "files[1] (missing.txt):") {
		t.Fatalf("expected batch error prefix files[1] (missing.txt):, got %v", err)
	}

	// 3. move_to on text file sets LinkedPath on destination baseline.
	txtSrc := filepath.Join(ws, "note.txt")
	txtDst := filepath.Join(ws, "moved", "note.txt")
	if err := os.WriteFile(txtSrc, []byte("text content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	txtResp, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Path:   "note.txt",
		MoveTo: filepath.Join("moved", "note.txt"),
	})
	if err != nil {
		t.Fatalf("move text file failed: %v", err)
	}
	if len(txtResp.Baselines) != 2 {
		t.Fatalf("expected 2 baselines, got %d", len(txtResp.Baselines))
	}
	if txtResp.Baselines[0].Skipped || txtResp.Baselines[1].Skipped {
		t.Fatalf("expected text move baselines not skipped, got %+v", txtResp.Baselines)
	}
	if txtResp.Baselines[1].Path != txtDst || txtResp.Baselines[1].LinkedPath != txtSrc {
		t.Fatalf("expected dst baseline LinkedPath=%q, got %+v", txtSrc, txtResp.Baselines[1])
	}

	// 4. move_to on binary file marks BOTH source and destination baselines Skipped=true.
	binSrc := filepath.Join(ws, "blob.bin")
	binDst := filepath.Join(ws, "blob-moved.bin")
	if err := os.WriteFile(binSrc, []byte{0x89, 'P', 'N', 'G', 0x00, 0x01}, 0o644); err != nil {
		t.Fatal(err)
	}
	binResp, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Path:   "blob.bin",
		MoveTo: "blob-moved.bin",
	})
	if err != nil {
		t.Fatalf("move binary file failed: %v", err)
	}
	if len(binResp.Baselines) != 2 {
		t.Fatalf("expected 2 baselines, got %d", len(binResp.Baselines))
	}
	if !binResp.Baselines[0].Skipped || !binResp.Baselines[1].Skipped {
		t.Fatalf("expected BOTH source and destination baselines Skipped=true for binary move, got %+v", binResp.Baselines)
	}
	if binResp.Baselines[1].Path != binDst || binResp.Baselines[1].LinkedPath != "" {
		t.Fatalf("unexpected binary dst baseline: %+v", binResp.Baselines[1])
	}

	// 5. move_to on oversized (>32 MiB) file succeeds via native rename and marks both baselines Skipped=true.
	hugeSrc := filepath.Join(ws, "huge.dat")
	f, err := os.Create(hugeSrc)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(fileops.MaxReadBytes + 1024); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	hugeResp, err := exec.editFileResponse(ws, protocol.EditFileParams{
		Path:   "huge.dat",
		MoveTo: "huge-moved.dat",
	})
	if err != nil {
		t.Fatalf("move oversized file failed: %v", err)
	}
	if len(hugeResp.Baselines) != 2 || !hugeResp.Baselines[0].Skipped || !hugeResp.Baselines[1].Skipped {
		t.Fatalf("expected both baselines skipped for oversized move, got %+v", hugeResp.Baselines)
	}

	// 6. revertFile on oversized (>32 MiB) file: Force=false returns conflict, Force=true succeeds.
	revertTarget := filepath.Join(ws, "huge-moved.dat")
	origContent := []byte("small restored content\n")
	err = exec.revertFile(ws, protocol.RevertFileParams{
		Path:           revertTarget,
		Existed:        true,
		Content:        origContent,
		Mode:           0o644,
		ExpectedSHA256: sha256Hex([]byte("something-else")),
		Force:          false,
	})
	if err == nil || !strings.Contains(err.Error(), "conflict:") || !strings.Contains(err.Error(), "exceeds readable size") {
		t.Fatalf("expected oversized conflict error with Force=false, got %v", err)
	}

	if err := exec.revertFile(ws, protocol.RevertFileParams{
		Path:           revertTarget,
		Existed:        true,
		Content:        origContent,
		Mode:           0o644,
		ExpectedSHA256: sha256Hex([]byte("something-else")),
		Force:          true,
	}); err != nil {
		t.Fatalf("expected forced revert over oversized file to succeed, got %v", err)
	}
	got, err := os.ReadFile(revertTarget)
	if err != nil || string(got) != string(origContent) {
		t.Fatalf("expected restored content %q, got %q err=%v", string(origContent), string(got), err)
	}
}
