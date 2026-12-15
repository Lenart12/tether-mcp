package hostagent

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Lenart12/tether-mcp/internal/fileops"
	"github.com/Lenart12/tether-mcp/internal/media"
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

	// 4. Long-running run_command auto-promotes to a background task instead of timing out.
	start := time.Now()
	out, err := exec.runCommand(ctx, "sess_promo", ws, protocol.RunCommandParams{
		Command: "echo started; sleep 30",
		Timeout: 1,
	})
	elapsed := time.Since(start)
	if err != nil || elapsed > 5*time.Second || !strings.Contains(out, "status=backgrounded") || !strings.Contains(out, "started") {
		t.Fatalf("expected prompt auto-promotion, elapsed=%s err=%v out=%q", elapsed, err, out)
	}
	promoTasks := exec.ListSessionTasks("sess_promo")
	if len(promoTasks) != 1 || promoTasks[0].State != "running" {
		t.Fatalf("expected 1 running promoted task, got %+v", promoTasks)
	}
	if _, err := exec.manageTask(ctx, "sess_promo", ws, protocol.ManageTaskParams{
		Action: "stop",
		TaskID: promoTasks[0].ID,
	}); err != nil {
		t.Fatalf("stop promoted task: %v", err)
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
	rb := fileops.NewRingBuffer(16)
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

func TestRunCommandAutoPromotion(t *testing.T) {
	ws := t.TempDir()
	ctx := context.Background()

	var evMu sync.Mutex
	var events []protocol.HostTaskEvent
	exitCh := make(chan protocol.HostTaskEvent, 4)

	exec := NewExecutor(func(ev protocol.HostTaskEvent) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
		if ev.Kind == "task_exited" {
			exitCh <- ev
		}
	})
	t.Cleanup(exec.StopAllTasks)

	// 1. Fast command finishes inline with zero task registration or events.
	out, err := exec.runCommand(ctx, "sess_fast", ws, protocol.RunCommandParams{
		Command: "echo fast-ok",
		Timeout: 5,
	})
	if err != nil || !strings.Contains(out, "exit=0") || !strings.Contains(out, "fast-ok") {
		t.Fatalf("fast run_command failed: err=%v out=%q", err, out)
	}
	if tasks := exec.ListSessionTasks("sess_fast"); len(tasks) != 0 {
		t.Fatalf("expected no tasks for fast command, got %+v", tasks)
	}
	evMu.Lock()
	evCount := len(events)
	evMu.Unlock()
	if evCount != 0 {
		t.Fatalf("expected 0 events for fast command, got %d", evCount)
	}

	// 2. Slow interactive command promotes on timeout, preserves stdout, accepts stdin, and emits task_started -> task_exited.
	promoOut, err := exec.runCommand(ctx, "sess_interactive", ws, protocol.RunCommandParams{
		Command: `echo ready; read line; echo "GOT:$line"`,
		Timeout: 1,
	})
	if err != nil || !strings.Contains(promoOut, "status=backgrounded") || !strings.Contains(promoOut, "ready") {
		t.Fatalf("expected promoted output with initial stdout, err=%v out=%q", err, promoOut)
	}

	tasks := exec.ListSessionTasks("sess_interactive")
	if len(tasks) != 1 || tasks[0].State != "running" {
		t.Fatalf("expected 1 running task after promotion, got %+v", tasks)
	}
	taskID := tasks[0].ID
	if !strings.Contains(promoOut, "task_id="+taskID) {
		t.Fatalf("expected task_id=%s in promoted output, got %q", taskID, promoOut)
	}

	if _, err := exec.manageTask(ctx, "sess_interactive", ws, protocol.ManageTaskParams{
		Action: "send_input",
		TaskID: taskID,
		Input:  "hello-promoted\n",
	}); err != nil {
		t.Fatalf("send_input to promoted task: %v", err)
	}

	select {
	case ev := <-exitCh:
		if ev.Task.ID != taskID || ev.Task.State != "exited" || !strings.Contains(ev.Task.Stdout, "GOT:hello-promoted") {
			t.Fatalf("unexpected task_exited event: %+v", ev.Task)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for promoted task_exited event")
	}

	evMu.Lock()
	if len(events) < 2 || events[0].Kind != "task_started" || events[len(events)-1].Kind != "task_exited" {
		t.Fatalf("expected task_started first and task_exited last, got %+v", events)
	}
	for _, ev := range events[1 : len(events)-1] {
		if ev.Kind != "task_updated" {
			t.Fatalf("expected only task_updated between start and exit, got %+v", events)
		}
	}
	evMu.Unlock()

	pollOut, err := exec.manageTask(ctx, "sess_interactive", ws, protocol.ManageTaskParams{
		Action: "poll",
		TaskID: taskID,
	})
	if err != nil || !strings.Contains(pollOut, "GOT:hello-promoted") || !strings.Contains(pollOut, `"state": "exited"`) {
		t.Fatalf("unexpected poll output: err=%v out=%q", err, pollOut)
	}

	// 3. Context cancellation before wait window expires stops process without promoting.
	cancelCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	_, err = exec.runCommand(cancelCtx, "sess_cancel", ws, protocol.RunCommandParams{
		Command: "sleep 30",
		Timeout: 5,
	})
	if err == nil {
		t.Fatalf("expected error on cancelled context")
	}
	if tasks := exec.ListSessionTasks("sess_cancel"); len(tasks) != 0 {
		t.Fatalf("expected no promoted tasks after context cancel, got %+v", tasks)
	}
}

func TestTaskOutputStreaming(t *testing.T) {
	origInterval := taskStreamInterval
	taskStreamInterval = 20 * time.Millisecond
	t.Cleanup(func() { taskStreamInterval = origInterval })

	ws := t.TempDir()
	ctx := context.Background()
	var evMu sync.Mutex
	events := map[string][]protocol.HostTaskEvent{}
	exitCh := make(chan string, 4)
	exec := NewExecutor(func(ev protocol.HostTaskEvent) {
		evMu.Lock()
		events[ev.SessionID] = append(events[ev.SessionID], ev)
		evMu.Unlock()
		if ev.Kind == "task_exited" {
			exitCh <- ev.SessionID
		}
	})
	t.Cleanup(exec.StopAllTasks)

	for _, sid := range []string{"sess_chatty", "sess_silent"} {
		cmd := "for i in 1 2 3; do echo tick$i; sleep 0.1; done"
		if sid == "sess_silent" {
			cmd = "sleep 0.3"
		}
		if _, err := exec.manageTask(ctx, sid, ws, protocol.ManageTaskParams{Action: "start", Command: cmd}); err != nil {
			t.Fatalf("start %s: %v", sid, err)
		}
	}
	for range 2 {
		select {
		case <-exitCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for task_exited")
		}
	}

	evMu.Lock()
	defer evMu.Unlock()
	chatty := events["sess_chatty"]
	if chatty[len(chatty)-1].Kind != "task_exited" {
		t.Fatalf("expected task_exited last, got %+v", chatty)
	}
	streamed := false
	for _, ev := range chatty[1 : len(chatty)-1] {
		if ev.Kind != "task_updated" || ev.Task.State != "running" {
			t.Fatalf("expected only running task_updated between start and exit, got %+v", ev)
		}
		streamed = streamed || strings.Contains(ev.Task.Stdout, "tick1")
	}
	if !streamed {
		t.Fatalf("expected a live task_updated carrying output, got %+v", chatty)
	}
	if silent := events["sess_silent"]; len(silent) != 2 {
		t.Fatalf("expected no task_updated for a task without output, got %+v", silent)
	}
}

func TestHostDenyConfigDir(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "tether-host")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	idFile := filepath.Join(cfgDir, "identity.json")
	if err := os.WriteFile(idFile, []byte(`{"secret":"key"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(nil)
	exec.SetHomeDir(home)

	// Direct access to config dir files must be denied across view/create/edit.
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: idFile}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected permission denied on direct viewFile, got %v", err)
	}
	if _, err := exec.createFile(ws, protocol.CreateFileParams{Path: filepath.Join(cfgDir, "new.json"), Content: "x"}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected permission denied on direct createFile, got %v", err)
	}
	if _, err := exec.editFile(ws, protocol.EditFileParams{Path: idFile, OldText: "key", NewText: "pwn"}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected permission denied on direct editFile, got %v", err)
	}

	// Symlink to an existing file inside config dir must also be denied.
	fileLink := filepath.Join(ws, "link-id.json")
	if err := os.Symlink(idFile, fileLink); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "link-id.json"}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected permission denied on symlinked viewFile, got %v", err)
	}
	if _, err := exec.editFile(ws, protocol.EditFileParams{Path: "link-id.json", OldText: "key", NewText: "pwn"}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected permission denied on symlinked editFile, got %v", err)
	}

	// Symlink to the config dir itself must block creating new files inside it.
	dirLink := filepath.Join(ws, "cfg-link")
	if err := os.Symlink(cfgDir, dirLink); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.createFile(ws, protocol.CreateFileParams{Path: filepath.Join("cfg-link", "injected.json"), Content: "bad"}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected permission denied on createFile through dir symlink, got %v", err)
	}
}

func TestHostSpillDirectoryInUserCache(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheRoot)

	exec := NewExecutor(nil)
	big := strings.Repeat("A", fileops.MaxInlineBytes+512)
	out := exec.spillIfLarge(big, "cmd")

	wantDir := filepath.Join(cacheRoot, "tether-host", "spill")
	if !strings.Contains(out, wantDir) {
		t.Fatalf("expected spill path inside %s, got:\n%s", wantDir, out)
	}
	info, err := os.Stat(wantDir)
	if err != nil {
		t.Fatalf("stat spill dir: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("expected spill dir mode 0700, got %04o", perm)
	}
	entries, err := os.ReadDir(wantDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 spill file in %s, got entries=%v err=%v", wantDir, entries, err)
	}
	finfo, err := entries[0].Info()
	if err != nil || finfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected spill file mode 0600, got %v err=%v", finfo.Mode().Perm(), err)
	}
}

func TestHostViewFileReadCap(t *testing.T) {
	ws := t.TempDir()
	huge := filepath.Join(ws, "huge.bin")
	f, err := os.Create(huge)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(fileops.MaxReadBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	exec := NewExecutor(nil)
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "huge.bin"}); err == nil || !strings.Contains(err.Error(), "exceeds maximum readable size") {
		t.Fatalf("expected max readable size error, got %v", err)
	}
}

func TestHostAtomicFileWrites(t *testing.T) {
	ws := t.TempDir()
	exec := NewExecutor(nil)

	if _, err := exec.createFile(ws, protocol.CreateFileParams{
		Path:    "data.txt",
		Content: "line1\nline2\n",
	}); err != nil {
		t.Fatalf("createFile: %v", err)
	}
	target := filepath.Join(ws, "data.txt")
	if err := os.Chmod(target, 0o750); err != nil {
		t.Fatal(err)
	}

	if _, err := exec.editFile(ws, protocol.EditFileParams{
		Path:    "data.txt",
		OldText: "line2",
		NewText: "line2-updated",
	}); err != nil {
		t.Fatalf("editFile: %v", err)
	}

	got, err := os.ReadFile(target)
	if err != nil || string(got) != "line1\nline2-updated\n" {
		t.Fatalf("unexpected content after edit: %q err=%v", string(got), err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("expected preserved mode 0750, got %04o err=%v", info.Mode().Perm(), err)
	}

	entries, err := os.ReadDir(ws)
	if err != nil || len(entries) != 1 || entries[0].Name() != "data.txt" {
		t.Fatalf("expected no leftover temp files in %s, got %v err=%v", ws, entries, err)
	}
}

func TestHostEditFileMultiHunkCRLFAndHints(t *testing.T) {
	ws := t.TempDir()
	exec := NewExecutor(nil)

	target := filepath.Join(ws, "multi.txt")
	orig := "alpha\r\nbeta\r\ngamma\r\ndelta\r\n"
	if err := os.WriteFile(target, []byte(orig), 0o640); err != nil {
		t.Fatal(err)
	}

	// Atomic rollback when a later hunk fails, with whitespace/fuzzy miss hint.
	_, err := exec.editFile(ws, protocol.EditFileParams{
		Path: "multi.txt",
		Edits: []protocol.EditHunk{
			{OldText: "alpha", NewText: "ALPHA"},
			{OldText: "  beta  ", NewText: "BETA"},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "edits[1]:") || !strings.Contains(err.Error(), "whitespace-only mismatch") {
		t.Fatalf("expected edits[1] whitespace miss hint error, got %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != orig {
		t.Fatalf("expected file unchanged after failed multi-hunk edit, got %q err=%v", string(got), err)
	}

	// Multi-hunk edit with LF hunks on a CRLF file preserves CRLF and file mode.
	out, err := exec.editFile(ws, protocol.EditFileParams{
		Path: "multi.txt",
		Edits: []protocol.EditHunk{
			{OldText: "alpha\nbeta", NewText: "ALPHA\nBETA"},
			{OldText: "delta", NewText: "DELTA"},
		},
	})
	if err != nil {
		t.Fatalf("multi-hunk edit failed: %v", err)
	}
	if !strings.Contains(out, "(2 replacement(s))") || !strings.Contains(out, "-alpha") || !strings.Contains(out, "+ALPHA") {
		t.Fatalf("unexpected edit output:\n%s", out)
	}
	got, err = os.ReadFile(target)
	want := "ALPHA\r\nBETA\r\ngamma\r\nDELTA\r\n"
	if err != nil || string(got) != want {
		t.Fatalf("expected CRLF-preserved content %q, got %q err=%v", want, string(got), err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("expected preserved mode 0640, got %04o err=%v", info.Mode().Perm(), err)
	}
}

func TestHostManageTaskWaitIdleAndUnbuffered(t *testing.T) {
	ws := t.TempDir()
	ctx := context.Background()
	exec := NewExecutor(nil)
	t.Cleanup(exec.StopAllTasks)

	// 1. PYTHONUNBUFFERED=1 is set in shell commands.
	envOut, err := exec.runCommand(ctx, "sess_env", ws, protocol.RunCommandParams{
		Command: `printf "PY=%s" "$PYTHONUNBUFFERED"`,
		Timeout: 5,
	})
	if err != nil || !strings.Contains(envOut, "PY=1") {
		t.Fatalf("expected PYTHONUNBUFFERED=1 in shell env, err=%v out=%q", err, envOut)
	}

	// 2. Interactive send_input with wait_ms + idle_ms returns only delta output.
	startRaw, err := exec.manageTask(ctx, "sess_wait", ws, protocol.ManageTaskParams{
		Action:  "start",
		Command: `while IFS= read -r line; do echo "ECHO:$line"; done`,
	})
	if err != nil {
		t.Fatalf("start interactive task: %v", err)
	}
	var started protocol.TaskInfo
	if err := json.Unmarshal([]byte(startRaw), &started); err != nil {
		t.Fatalf("unmarshal start: %v", err)
	}

	firstRaw, err := exec.manageTask(ctx, "sess_wait", ws, protocol.ManageTaskParams{
		Action: "send_input",
		TaskID: started.ID,
		Input:  "one\n",
		WaitMs: 3000,
		IdleMs: 100,
	})
	if err != nil {
		t.Fatalf("first send_input: %v", err)
	}
	var firstSnap protocol.TaskInfo
	if err := json.Unmarshal([]byte(firstRaw), &firstSnap); err != nil {
		t.Fatalf("unmarshal first send_input: %v", err)
	}
	if firstSnap.State != "running" || !strings.Contains(firstSnap.Stdout, "ECHO:one") {
		t.Fatalf("expected ECHO:one in first delta, got %+v", firstSnap)
	}

	secondRaw, err := exec.manageTask(ctx, "sess_wait", ws, protocol.ManageTaskParams{
		Action: "send_input",
		TaskID: started.ID,
		Input:  "two\n",
		WaitMs: 3000,
		IdleMs: 100,
	})
	if err != nil {
		t.Fatalf("second send_input: %v", err)
	}
	var secondSnap protocol.TaskInfo
	if err := json.Unmarshal([]byte(secondRaw), &secondSnap); err != nil {
		t.Fatalf("unmarshal second send_input: %v", err)
	}
	if !strings.Contains(secondSnap.Stdout, "ECHO:two") || strings.Contains(secondSnap.Stdout, "ECHO:one") {
		t.Fatalf("expected only ECHO:two in second delta, got %+v", secondSnap)
	}

	// 3. poll with wait_ms + idle_ms captures delayed output delta.
	pollStartRaw, err := exec.manageTask(ctx, "sess_poll_wait", ws, protocol.ManageTaskParams{
		Action:  "start",
		Command: `echo initial; sleep 0.15; echo delayed-delta; sleep 5`,
	})
	if err != nil {
		t.Fatalf("start poll task: %v", err)
	}
	var pollTask protocol.TaskInfo
	if err := json.Unmarshal([]byte(pollStartRaw), &pollTask); err != nil {
		t.Fatalf("unmarshal poll start: %v", err)
	}
	// Let "initial" flush first, then wait for "delayed-delta".
	time.Sleep(50 * time.Millisecond)
	pollDeltaRaw, err := exec.manageTask(ctx, "sess_poll_wait", ws, protocol.ManageTaskParams{
		Action: "poll",
		TaskID: pollTask.ID,
		WaitMs: 3000,
		IdleMs: 100,
	})
	if err != nil {
		t.Fatalf("poll with wait_ms: %v", err)
	}
	var pollDelta protocol.TaskInfo
	if err := json.Unmarshal([]byte(pollDeltaRaw), &pollDelta); err != nil {
		t.Fatalf("unmarshal poll delta: %v", err)
	}
	if !strings.Contains(pollDelta.Stdout, "delayed-delta") {
		t.Fatalf("expected delayed-delta in poll wait output, got %+v", pollDelta)
	}
}

func TestHostViewFileNegativeTailAndLargeSeek(t *testing.T) {
	ws := t.TempDir()
	exec := NewExecutor(nil)

	// 1. Normal file (<= 32 MiB) negative start_line returns exact line numbers.
	smallPath := filepath.Join(ws, "log.txt")
	if err := os.WriteFile(smallPath, []byte("l1\nl2\nl3\nl4\nl5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "log.txt", StartLine: -2})
	if err != nil {
		t.Fatalf("tail small file: %v", err)
	}
	if !strings.Contains(out, "(lines 4-5 of 5)") || !strings.Contains(out, "4 | l4") || !strings.Contains(out, "5 | l5") || strings.Contains(out, "l3") {
		t.Fatalf("unexpected small tail output:\n%s", out)
	}

	// 2. Large (> 32 MiB) sparse file seeks to final 2 MiB chunk and drops partial first line.
	hugePath := filepath.Join(ws, "huge.log")
	f, err := os.Create(hugePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(fileops.MaxReadBytes + 1024); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 2); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if _, err := f.WriteString("\ntail-a\ntail-b\ntail-c\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	hugeOut, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "huge.log", StartLine: -2})
	if err != nil {
		t.Fatalf("tail huge file: %v", err)
	}
	if !strings.Contains(hugeOut, "final 2 MiB tail chunk") || !strings.Contains(hugeOut, "tail-b") || !strings.Contains(hugeOut, "tail-c") || strings.Contains(hugeOut, "tail-a") {
		t.Fatalf("unexpected huge tail output:\n%s", hugeOut)
	}
}

func writeMinimalDOCX(t *testing.T, path string, paragraphs []string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	b.WriteString(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`)
	for _, p := range paragraphs {
		b.WriteString(`<w:p><w:r><w:t>`)
		b.WriteString(p)
		b.WriteString(`</w:t></w:r></w:p>`)
	}
	b.WriteString(`</w:body></w:document>`)
	if _, err := w.Write([]byte(b.String())); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHostViewFileDocumentExtraction(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	docxPath := filepath.Join(ws, "spec.docx")
	writeMinimalDOCX(t, docxPath, []string{"First heading", "Second paragraph", "Third line"})

	secretDocx := filepath.Join(outside, "secret.docx")
	writeMinimalDOCX(t, secretDocx, []string{"Top secret"})
	escapeLink := filepath.Join(ws, "escape.docx")
	if err := os.Symlink(secretDocx, escapeLink); err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(nil)
	exec.extractFunc = func(ctx context.Context, path string) (string, error) {
		return media.ExtractFile(ctx, path, media.DefaultLimits())
	}
	exec.SetPolicy(HostPolicy{
		SecurityMode:   SecurityModeJailed,
		AllowShell:     false,
		HomeDir:        t.TempDir(),
		WorkspaceRoots: []string{ws},
	})

	out, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "spec.docx"})
	if err != nil {
		t.Fatalf("viewFile docx: %v", err)
	}
	if !strings.Contains(out, "First heading") || !strings.Contains(out, "Second paragraph") || !strings.Contains(out, "Third line") {
		t.Fatalf("unexpected docx view output:\n%s", out)
	}

	tailOut, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "spec.docx", StartLine: -3})
	if err != nil {
		t.Fatalf("viewFile docx tail: %v", err)
	}
	if !strings.Contains(tailOut, "Second paragraph") || !strings.Contains(tailOut, "Third line") || strings.Contains(tailOut, "First heading") {
		t.Fatalf("unexpected docx tail output:\n%s", tailOut)
	}

	// Jailed mode must block symlink escaping the workspace before invoking extractor.
	if _, err := exec.viewFile(ws, protocol.ViewFileParams{Path: "escape.docx"}); err == nil {
		t.Fatalf("expected jailed mode to block symlinked escape.docx")
	}
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestHostViewFileImage(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	pngBytes := makeTestPNG(t, 16, 12)
	pngPath := filepath.Join(ws, "logo.png")
	if err := os.WriteFile(pngPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Build an oversized (> 2 MiB) PNG by appending trailing bytes after a valid PNG header.
	bigBytes := make([]byte, media.MaxImageBytes+1024)
	copy(bigBytes, pngBytes)
	bigPath := filepath.Join(ws, "huge.png")
	if err := os.WriteFile(bigPath, bigBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(nil)

	params, _ := json.Marshal(protocol.ViewFileParams{Path: "logo.png"})
	resp, err := exec.HandleToolRequestResponse(ctx, protocol.ToolRequest{
		Workspace: ws,
		Tool:      "view_file",
		Params:    params,
	})
	if err != nil {
		t.Fatalf("HandleToolRequestResponse png: %v", err)
	}
	if resp.Image == nil {
		t.Fatalf("expected non-nil Image in ToolResponse")
	}
	if resp.Image.MimeType != "image/png" || resp.Image.Width != 16 || resp.Image.Height != 12 || resp.Image.Size != int64(len(pngBytes)) {
		t.Fatalf("unexpected image metadata: %+v", resp.Image)
	}
	if !bytes.Equal(resp.Image.Data, pngBytes) {
		t.Fatalf("image bytes mismatch")
	}
	if !strings.Contains(resp.Output, "image/png 16x12") {
		t.Fatalf("unexpected image caption: %q", resp.Output)
	}

	bigParams, _ := json.Marshal(protocol.ViewFileParams{Path: "huge.png"})
	if _, err := exec.HandleToolRequestResponse(ctx, protocol.ToolRequest{
		Workspace: ws,
		Tool:      "view_file",
		Params:    bigParams,
	}); err == nil || !strings.Contains(err.Error(), "2 MiB") || !strings.Contains(err.Error(), "run_command") {
		t.Fatalf("expected >2 MiB resize error, got: %v", err)
	}
}

func TestHostStopTaskWithBlockedStdin(t *testing.T) {
	ws := t.TempDir()
	ctx := context.Background()
	exec := NewExecutor(nil)
	t.Cleanup(exec.StopAllTasks)

	startRaw, err := exec.manageTask(ctx, "sess_block", ws, protocol.ManageTaskParams{Action: "start", Command: "sleep 30"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var started protocol.TaskInfo
	if err := json.Unmarshal([]byte(startRaw), &started); err != nil {
		t.Fatal(err)
	}

	// More than a pipe buffer to a process that never reads stdin blocks the write.
	go func() {
		_, _ = exec.manageTask(ctx, "sess_block", ws, protocol.ManageTaskParams{Action: "send_input", TaskID: started.ID, Input: strings.Repeat("x", 1<<20)})
	}()
	time.Sleep(200 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		_, _ = exec.manageTask(ctx, "sess_block", ws, protocol.ManageTaskParams{Action: "stop", TaskID: started.ID})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop hung behind a blocked send_input")
	}
}
