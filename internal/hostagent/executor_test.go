package hostagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

func TestExecutorTaskConcurrencyTimeoutUTF8AndParity(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	// Create executable script to verify editFile preserves +x bits.
	scriptPath := filepath.Join(ws, "run.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Create nested skill with CRLF frontmatter + sibling resource.
	skillDir := filepath.Join(ws, ".agents", "skills", "nested", "my-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\r\nname: my-skill\r\ndescription: CRLF skill\r\n---\r\nBody here\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "helper.txt"), []byte("aux"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create rule in .agents/rules/
	rulesDir := filepath.Join(ws, ".agents", "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "r1.md"), []byte("Rule one"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(nil)

	// 1. Snapshot fails on nonexistent workspace and succeeds on valid workspace with nested skills + rules.
	if _, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{
		SessionID: "s1", Workspace: filepath.Join(ws, "missing-dir"), Tool: "snapshot",
	}); err == nil {
		t.Fatalf("expected error for nonexistent workspace")
	}
	snapRaw, err := exec.HandleToolRequest(ctx, protocol.ToolRequest{
		SessionID: "s1", Workspace: ws, Tool: "snapshot",
	})
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	var snap protocol.WorkspaceSnapshot
	if err := json.Unmarshal([]byte(snapRaw), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	foundSkill := false
	for _, sk := range snap.Skills {
		if sk.Name == "my-skill" && sk.Description == "CRLF skill" {
			foundSkill = true
		}
	}
	if !foundSkill {
		t.Fatalf("expected nested CRLF skill in snapshot, got %+v", snap.Skills)
	}
	foundRule := false
	for _, r := range snap.Rules {
		if strings.Contains(r.Content, "Rule one") {
			foundRule = true
		}
	}
	if !foundRule {
		t.Fatalf("expected .agents/rules/r1.md in snapshot, got %+v", snap.Rules)
	}

	// 2. read_skill excludes SKILL.md from sibling listing and includes helper.txt.
	skillOut, err := exec.readSkill(ws, "MY-SKILL")
	if err != nil || !strings.Contains(skillOut, "helper.txt") || strings.Contains(skillOut, "--- Sibling resources (2)") {
		t.Fatalf("unexpected read_skill output: err=%v out=%q", err, skillOut)
	}

	// 3. edit_file preserves executable permission bit.
	if _, err := exec.editFile(ws, protocol.EditFileParams{
		Path: "run.sh", OldText: "echo old", NewText: "echo new",
	}); err != nil {
		t.Fatalf("edit_file: %v", err)
	}
	info, err := os.Stat(scriptPath)
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected +x bit preserved after edit_file, got mode=%v err=%v", info.Mode(), err)
	}

	// 4. run_command timeout with backgrounded child returns promptly with exit=124.
	start := time.Now()
	out, err := exec.runCommand(ctx, ws, protocol.RunCommandParams{
		Command: "sleep 30 & echo started",
		Timeout: 1,
	})
	elapsed := time.Since(start)
	if err != nil || elapsed > 5*time.Second || !strings.Contains(out, "exit=124") {
		t.Fatalf("expected prompt exit=124 timeout, elapsed=%s err=%v out=%q", elapsed, err, out)
	}

	// 5. Concurrent manage_task start/poll/list/send_input/stop under -race.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := exec.manageTask(ctx, "sess_race", ws, protocol.ManageTaskParams{
				Action:  "start",
				Command: "echo čšž && sleep 5",
			})
			if err != nil {
				t.Errorf("start task: %v", err)
				return
			}
			var ti protocol.TaskInfo
			if err := json.Unmarshal([]byte(res), &ti); err != nil {
				t.Errorf("unmarshal task: %v", err)
				return
			}
			_, _ = exec.manageTask(ctx, "sess_race", ws, protocol.ManageTaskParams{Action: "poll", TaskID: ti.ID})
			_, _ = exec.manageTask(ctx, "sess_race", ws, protocol.ManageTaskParams{Action: "send_input", TaskID: ti.ID, Input: "hi\n"})
			_, _ = exec.manageTask(ctx, "sess_race", ws, protocol.ManageTaskParams{Action: "list"})
			stopOut, err := exec.manageTask(ctx, "sess_race", ws, protocol.ManageTaskParams{Action: "stop", TaskID: ti.ID})
			if err != nil {
				t.Errorf("stop task: %v", err)
				return
			}
			var stopped protocol.TaskInfo
			if err := json.Unmarshal([]byte(stopOut), &stopped); err == nil && stopped.State != "stopped" {
				t.Errorf("expected stopped state, got %q", stopped.State)
			}
		}()
	}
	wg.Wait()

	// 6. UTF-8 ringBuffer truncation keeps valid UTF-8.
	rb := newRingBuffer(16)
	_, _ = rb.Write([]byte("čšžčšžčšžčšžčšž"))
	tail, _, trimmed := rb.Tail(7)
	if !trimmed || !utf8.ValidString(tail) {
		t.Fatalf("expected valid UTF-8 trimmed tail, got trimmed=%v tail=%q", trimmed, tail)
	}

	// 7. ConfigSyncer skips .git directories.
	syncHome := t.TempDir()
	rulesRoot := filepath.Join(syncHome, ".gemini", "config", "rules")
	gitDir := filepath.Join(rulesRoot, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(rulesRoot, "ok.md"), []byte("rule"), 0o644)
	_ = os.WriteFile(filepath.Join(gitDir, "config"), []byte("git internal"), 0o644)
	payload, ok := buildBundlePayload(bundleSpec{bundleName: "gemini-rules", localDir: rulesRoot})
	if !ok || len(payload.Files) != 1 || payload.Files[0].RelPath != "ok.md" {
		t.Fatalf("expected .git skipped in ConfigSyncer, got ok=%v files=%+v", ok, payload.Files)
	}
}

func TestAntigravityProjectsSync(t *testing.T) {
	home := t.TempDir()
	defaultWS := filepath.Join(home, "src")

	created, err := CreateAntigravityProject(home, defaultWS, "demo-app", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	wantPath := filepath.Join(defaultWS, "demo-app")
	if created.Name != "demo-app" || created.Path != wantPath {
		t.Fatalf("unexpected created project: %+v", created)
	}
	if st, err := os.Stat(wantPath); err != nil || !st.IsDir() {
		t.Fatalf("expected project dir created on disk: %v", err)
	}

	found := DiscoverAntigravityProjects(home)
	if len(found) != 1 || found[0].Name != "demo-app" || found[0].Path != wantPath {
		t.Fatalf("expected discovered antigravity project, got %+v", found)
	}

	// Removing unlists the project without deleting files on disk.
	if err := RemoveAntigravityProject(home, wantPath); err != nil {
		t.Fatalf("remove project: %v", err)
	}
	if after := DiscoverAntigravityProjects(home); len(after) != 0 {
		t.Fatalf("expected 0 antigravity projects after remove, got %+v", after)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("expected local project directory preserved on disk: %v", err)
	}
}
