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
