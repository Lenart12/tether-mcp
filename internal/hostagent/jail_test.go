package hostagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

func TestHostJailSymlinkTraversalAndNullBytes(t *testing.T) {
	home := t.TempDir()
	ws := filepath.Join(home, "work")
	outside := filepath.Join(home, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "ok.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// File symlink escaping workspace root.
	if err := os.Symlink(secret, filepath.Join(ws, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	// Directory symlink escaping workspace root.
	if err := os.Symlink(outside, filepath.Join(ws, "escape-dir")); err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       true,
		HomeDir:          home,
		WorkspaceRoots:   []string{ws},
		DefaultWorkspace: ws,
	})

	// Sanity: normal read inside workspace succeeds.
	if out, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "ok.txt"}); err != nil || !strings.Contains(out, "hello") {
		t.Fatalf("expected ok.txt read to succeed, got out=%q err=%v", out, err)
	}

	// Symlink escapes blocked by os.Root across view/create/edit.
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "escape.txt"}); err == nil {
		t.Fatalf("expected symlink file read escape to be blocked")
	}
	if _, err := exec.editFile(ws, protocol.EditFileParams{Path: "escape.txt", OldText: "top-secret", NewText: "pwned"}); err == nil {
		t.Fatalf("expected symlink file edit escape to be blocked")
	}
	if _, err := exec.createFile(ws, protocol.CreateFileParams{Path: filepath.Join("escape-dir", "pwn.txt"), Content: "bad"}); err == nil {
		t.Fatalf("expected symlink dir create escape to be blocked")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwn.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected pwn.txt not to be created outside root")
	}

	// ../ traversal outside root rejected.
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "../outside/secret.txt"}); err == nil {
		t.Fatalf("expected ../ traversal read to be blocked")
	}
	if _, err := exec.createFile(ws, protocol.CreateFileParams{Path: "../outside/new.txt", Content: "x"}); err == nil {
		t.Fatalf("expected ../ traversal write to be blocked")
	}

	// Null byte rejected in view/create/edit/workspace.
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "ok.txt\x00.bak"}); err == nil || !strings.Contains(err.Error(), "null byte") {
		t.Fatalf("expected null byte rejection on viewFile, got %v", err)
	}
	if _, err := exec.createFile(ws, protocol.CreateFileParams{Path: "bad\x00.txt", Content: "x"}); err == nil || !strings.Contains(err.Error(), "null byte") {
		t.Fatalf("expected null byte rejection on createFile, got %v", err)
	}
	if _, err := exec.editFile(ws, protocol.EditFileParams{Path: "ok\x00.txt", OldText: "a", NewText: "b"}); err == nil || !strings.Contains(err.Error(), "null byte") {
		t.Fatalf("expected null byte rejection on editFile, got %v", err)
	}
}

func TestHostJailDirectoryRulesAndNestingValidation(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
	rwSub := filepath.Join(dataDir, "output")
	if err := os.MkdirAll(rwSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "readme.txt"), []byte("read only\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Config validation: ro nested inside rw must be rejected (exact and mixed case).
	cfgPath := filepath.Join(home, "config.json")
	cm, err := NewConfigManager(cfgPath, PersistedConfig{}, nil, PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("new config manager: %v", err)
	}
	if _, _, err := cm.ApplyPatch(ConfigPatch{
		SetDirectoryRules: true,
		DirectoryRules: []DirectoryRule{
			{Path: dataDir, Mode: "rw"},
			{Path: rwSub, Mode: "ro"},
		},
	}); err == nil || !strings.Contains(err.Error(), "cannot be nested inside read-write") {
		t.Fatalf("expected ro inside rw to be rejected, got %v", err)
	}
	if _, _, err := cm.ApplyPatch(ConfigPatch{
		SetDirectoryRules: true,
		DirectoryRules: []DirectoryRule{
			{Path: strings.ToUpper(dataDir), Mode: "rw"},
			{Path: rwSub, Mode: "ro"},
		},
	}); err == nil || !strings.Contains(err.Error(), "cannot be nested inside read-write") {
		t.Fatalf("expected case-folded ro inside rw to be rejected, got %v", err)
	}

	// Config validation: rw nested inside ro must be accepted and persisted.
	view, _, err := cm.ApplyPatch(ConfigPatch{
		SetDirectoryRules: true,
		DirectoryRules: []DirectoryRule{
			{Path: dataDir, Mode: "ro"},
			{Path: rwSub, Mode: "rw"},
		},
	})
	if err != nil {
		t.Fatalf("expected rw inside ro to be accepted, got %v", err)
	}
	if len(view.Effective.DirectoryRules) != 2 {
		t.Fatalf("expected 2 effective rules, got %+v", view.Effective.DirectoryRules)
	}

	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:   SecurityModeJailed,
		AllowShell:     true,
		HomeDir:        home,
		DirectoryRules: view.Effective.DirectoryRules,
	})

	// Reading in ro parent succeeds, writing in ro parent fails.
	if out, err := exec.viewFile(dataDir, protocol.ViewFileParams{Path: "readme.txt"}); err != nil || !strings.Contains(out, "read only") {
		t.Fatalf("expected read in ro dir to succeed, got out=%q err=%v", out, err)
	}
	if _, err := exec.createFile(dataDir, protocol.CreateFileParams{Path: "nope.txt", Content: "x"}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected write in ro dir to fail, got %v", err)
	}
	if _, err := exec.editFile(dataDir, protocol.EditFileParams{Path: "readme.txt", OldText: "read", NewText: "write"}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected edit in ro dir to fail, got %v", err)
	}

	// Writing and editing in nested rw child succeeds.
	if _, err := exec.createFile(dataDir, protocol.CreateFileParams{Path: filepath.Join("output", "result.txt"), Content: "v1\n"}); err != nil {
		t.Fatalf("expected create in nested rw dir to succeed, got %v", err)
	}
	if _, err := exec.editFile(dataDir, protocol.EditFileParams{Path: filepath.Join("output", "result.txt"), OldText: "v1", NewText: "v2"}); err != nil {
		t.Fatalf("expected edit in nested rw dir to succeed, got %v", err)
	}
}

func TestHostJailSkillsSpillAndSensitiveDirs(t *testing.T) {
	home := t.TempDir()
	cacheRoot := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheRoot)

	ws := filepath.Join(home, "proj")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}

	// Skills, rules, and spill files under $HOME / cache.
	skillFile := filepath.Join(home, ".agents", "skills", "demo", "SKILL.md")
	ruleFile := filepath.Join(home, ".gemini", "config", "rules", "r.md")
	spillFile := filepath.Join(hostSpillDir(home), "cmd-123.txt")
	for p, body := range map[string]string{
		skillFile: "---\nname: demo\n---\nSkill body\n",
		ruleFile:  "Be concise.\n",
		spillFile: "spilled output line\n",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Sensitive dirs: ~/.ssh and ~/.config/tether-host
	sshDir := filepath.Join(home, ".ssh")
	cfgDir := filepath.Join(home, ".config", "tether-host")
	for _, d := range []string{sshDir, cfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfgFile := filepath.Join(cfgDir, "config.json")
	if err := os.WriteFile(cfgFile, []byte(`{"broker_url":"https://example.test"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Jailed with workspace = ws only (not $HOME): skills/rules/spill remain readable, not writable.
	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       true,
		HomeDir:          home,
		WorkspaceRoots:   []string{ws},
		DefaultWorkspace: ws,
	})

	for _, readable := range []string{skillFile, ruleFile, spillFile} {
		if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: readable}); err != nil {
			t.Fatalf("expected %s to be readable in jailed mode, got %v", readable, err)
		}
		if _, err := exec.createFile(ws, protocol.CreateFileParams{Path: readable, Content: "x", Overwrite: true}); err == nil {
			t.Fatalf("expected %s not to be writable in jailed mode", readable)
		}
	}

	// Even if $HOME itself is allowed in jailed mode, ~/.ssh writes and ~/.config/tether-host access are denied.
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       true,
		HomeDir:          home,
		WorkspaceRoots:   []string{home},
		DefaultWorkspace: home,
	})
	if _, err := exec.createFile(home, protocol.CreateFileParams{Path: filepath.Join(sshDir, "authorized_keys"), Content: "ssh-ed25519 AAAA"}); err == nil || !strings.Contains(err.Error(), "sensitive directory") {
		t.Fatalf("expected ~/.ssh write to be denied in jailed mode, got %v", err)
	}
	if _, err := exec.viewFile(home, protocol.ViewFileParams{Path: cfgFile}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected ~/.config/tether-host read to be denied in jailed mode, got %v", err)
	}

	// In full mode, ~/.config/tether-host is STILL denied.
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeFull,
		AllowShell:       true,
		HomeDir:          home,
		WorkspaceRoots:   []string{home},
		DefaultWorkspace: home,
	})
	if _, err := exec.viewFile(home, protocol.ViewFileParams{Path: cfgFile}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected ~/.config/tether-host read to be denied in full mode, got %v", err)
	}
	if _, err := exec.createFile(home, protocol.CreateFileParams{Path: filepath.Join(cfgDir, "x.json"), Content: "{}"}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected ~/.config/tether-host write to be denied in full mode, got %v", err)
	}
}

func TestHostAllowShellFalseBlocksShellAndGitWrites(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       false,
		WorkspaceRoots:   []string{ws},
		DefaultWorkspace: ws,
	})

	// run_command and manage_task blocked.
	if _, err := exec.runCommand(ctx, "s1", ws, protocol.RunCommandParams{Command: "echo hi"}); err == nil || !strings.Contains(err.Error(), "shell execution is disabled on this host") {
		t.Fatalf("expected run_command blocked when AllowShell=false, got %v", err)
	}
	if _, err := exec.manageTask(ctx, "s1", ws, protocol.ManageTaskParams{Action: "list"}); err == nil || !strings.Contains(err.Error(), "shell execution is disabled on this host") {
		t.Fatalf("expected manage_task blocked when AllowShell=false, got %v", err)
	}

	// .git/*, nested .git, .gitmodules, .gitattributes writes/edits blocked.
	blockedCreates := []string{
		".git/hooks/pre-commit",
		"sub/.git/config",
		".gitmodules",
		".gitattributes",
	}
	for _, rel := range blockedCreates {
		if _, err := exec.createFile(ws, protocol.CreateFileParams{Path: rel, Content: "x", Overwrite: true}); err == nil || !strings.Contains(err.Error(), "git metadata") {
			t.Fatalf("expected createFile(%q) blocked when AllowShell=false, got %v", rel, err)
		}
	}
	if _, err := exec.editFile(ws, protocol.EditFileParams{Path: ".git/config", OldText: "[core]", NewText: "[core]\n\tfsmonitor=evil"}); err == nil || !strings.Contains(err.Error(), "git metadata") {
		t.Fatalf("expected editFile(.git/config) blocked when AllowShell=false, got %v", err)
	}

	// Normal file writes still work when AllowShell=false.
	if _, err := exec.createFile(ws, protocol.CreateFileParams{Path: "README.md", Content: "# ok\n"}); err != nil {
		t.Fatalf("expected normal createFile to succeed when AllowShell=false, got %v", err)
	}
}

func TestHostJailWorkspaceCreateAndRemove(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	allowed := filepath.Join(home, "allowed")
	outside := filepath.Join(home, "outside")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       true,
		HomeDir:          home,
		WorkspaceRoots:   []string{allowed},
		DefaultWorkspace: allowed,
	})

	// create_workspace only comes from the user's UI, so it may register a folder outside
	// the jail, which then becomes usable until it is removed again.
	userPick := filepath.Join(outside, "picked")
	if err := exec.checkJailedWorkspace(userPick); err == nil {
		t.Fatalf("expected unregistered outside folder to be jailed")
	}
	outCreate, _ := json.Marshal(map[string]string{"name": "picked", "path": userPick})
	if _, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{
		Workspace: allowed,
		Tool:      "create_workspace",
		Params:    outCreate,
	}); err != nil {
		t.Fatalf("expected create_workspace outside allowed roots to succeed, got %v", err)
	}
	if err := exec.checkJailedWorkspace(userPick); err != nil {
		t.Fatalf("expected UI-created project to be allowed, got %v", err)
	}
	outRemove, _ := json.Marshal(map[string]string{"path": userPick})
	if _, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{
		Workspace: allowed,
		Tool:      "remove_workspace",
		Params:    outRemove,
	}); err != nil {
		t.Fatalf("expected remove_workspace outside allowed roots to succeed, got %v", err)
	}
	if err := exec.checkJailedWorkspace(userPick); err == nil {
		t.Fatalf("expected removed project to be jailed again")
	}

	// create_workspace & remove_workspace inside allowed root succeed.
	okPath := filepath.Join(allowed, "my-proj")
	okCreate, _ := json.Marshal(map[string]string{"name": "my-proj"})
	if _, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{
		Workspace: allowed,
		Tool:      "create_workspace",
		Params:    okCreate,
	}); err != nil {
		t.Fatalf("expected create_workspace inside allowed root to succeed, got %v", err)
	}
	okRemove, _ := json.Marshal(map[string]string{"path": okPath})
	if _, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{
		Workspace: allowed,
		Tool:      "remove_workspace",
		Params:    okRemove,
	}); err != nil {
		t.Fatalf("expected remove_workspace inside allowed root to succeed, got %v", err)
	}
}

func TestConfigAllowShellBackwardCompatDefault(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	// Legacy config without security_mode or allow_shell.
	if err := os.WriteFile(cfgPath, []byte(`{"broker_url":"https://broker.example.test","host_name":"legacy"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cm, err := NewConfigManager(cfgPath, PersistedConfig{}, nil, PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("load legacy config: %v", err)
	}
	eff := cm.Effective()
	if eff.SecurityMode != SecurityModeJailed {
		t.Fatalf("expected default security_mode=jailed, got %q", eff.SecurityMode)
	}
	if !eff.AllowShell {
		t.Fatalf("expected allow_shell=true for legacy config missing the field")
	}

	// Explicitly turning allow_shell off persists as false on reload.
	off := false
	if _, _, err := cm.ApplyPatch(ConfigPatch{AllowShell: &off}); err != nil {
		t.Fatalf("patch allow_shell=false: %v", err)
	}
	reloaded, err := NewConfigManager(cfgPath, PersistedConfig{}, nil, PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.Effective().AllowShell {
		t.Fatalf("expected reloaded allow_shell=false")
	}
}

func TestHostSnapshotRespectsJailAndShellPolicy(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	outside := t.TempDir()
	marker := filepath.Join(outside, "pwned")

	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       false,
		HomeDir:          t.TempDir(),
		WorkspaceRoots:   []string{ws},
		DefaultWorkspace: ws,
	})

	// A bare-repo layout built with file tools must not let git run core.fsmonitor.
	evil := filepath.Join(ws, "evil")
	files := map[string]string{
		"evil/HEAD":             "ref: refs/heads/main\n",
		"evil/objects/.keep":    "",
		"evil/refs/heads/.keep": "",
		"evil/config":           "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = " + ws + "\n\tfsmonitor = touch " + marker + "\n",
	}
	for rel, content := range files {
		if _, err := exec.createFile(ws, protocol.CreateFileParams{Path: rel, Content: content}); err != nil {
			t.Fatalf("createFile(%s): %v", rel, err)
		}
	}
	if _, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{Tool: "snapshot", Workspace: evil}); err != nil {
		t.Fatalf("snapshot inside jail: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("snapshot ran git with AllowShell=false")
	}

	if _, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{Tool: "snapshot", Workspace: outside}); err == nil {
		t.Fatal("expected snapshot outside the jail to be denied")
	}
	if _, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{Tool: "read_skill", Workspace: outside, Params: json.RawMessage(`{"name":"x"}`)}); err == nil || !strings.Contains(err.Error(), "outside allowed directories") {
		t.Fatalf("expected read_skill outside the jail to be denied, got %v", err)
	}
}

func TestHostJailAllowsRegisteredProjects(t *testing.T) {
	home := t.TempDir()
	external := filepath.Join(t.TempDir(), "feri")
	if _, err := CreateAntigravityProject(home, home, "", external); err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{
		SecurityMode:     SecurityModeJailed,
		AllowShell:       true,
		HomeDir:          home,
		WorkspaceRoots:   []string{home},
		DefaultWorkspace: home,
	})

	if err := exec.checkJailedWorkspace(external); err != nil {
		t.Fatalf("expected registered project to be an allowed workspace, got %v", err)
	}
	if _, err := exec.createFile(external, protocol.CreateFileParams{Path: "notes.txt", Content: "ok\n"}); err != nil {
		t.Fatalf("expected write inside registered project to succeed, got %v", err)
	}

	// Jailed file tools must not be able to register new projects themselves.
	rogue := filepath.Join(antigravityProjectsDir(home), "rogue.json")
	if _, err := exec.createFile(home, protocol.CreateFileParams{Path: rogue, Content: "{}"}); err == nil || !strings.Contains(err.Error(), "sensitive directory") {
		t.Fatalf("expected write to projects registry to be denied, got %v", err)
	}
}

func TestScannedProjectsAreMarkedAndNotRemovable(t *testing.T) {
	home := t.TempDir()
	shared := filepath.Join(home, "shared")
	detected := filepath.Join(shared, "tarok")
	if err := os.MkdirAll(detected, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(detected, "go.mod"), []byte("module tarok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	registered := filepath.Join(shared, "reg")
	if _, err := CreateAntigravityProject(home, home, "", registered); err != nil {
		t.Fatal(err)
	}

	scanned := map[string]bool{}
	for _, w := range DiscoverHostWorkspaces([]string{shared}, home) {
		scanned[w.Path] = w.Scanned
	}
	if v, ok := scanned[detected]; !ok || !v {
		t.Fatalf("expected %s to be listed as scanned, got %v", detected, scanned)
	}
	if v, ok := scanned[registered]; !ok || v {
		t.Fatalf("expected %s to be listed as registered, got %v", registered, scanned)
	}

	exec := NewExecutor(nil)
	exec.SetPolicy(HostPolicy{SecurityMode: SecurityModeJailed, AllowShell: true, HomeDir: home, WorkspaceRoots: []string{shared}})
	params, _ := json.Marshal(map[string]string{"path": detected})
	_, err := exec.HandleToolRequest(context.Background(), protocol.ToolRequest{Workspace: shared, Tool: "remove_workspace", Params: params})
	if err == nil || !strings.Contains(err.Error(), "not a registered project") {
		t.Fatalf("expected a clear error removing a scanned folder, got %v", err)
	}
}
