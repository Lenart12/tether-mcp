package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/store"
)

func TestHelpers(t *testing.T) {
	if got := ResolvePOSIXPath("/workspace", "src/main.go"); got != "/workspace/src/main.go" {
		t.Fatalf("unexpected relative path: %s", got)
	}
	if got := ResolvePOSIXPath("/workspace", "/etc/hosts"); got != "/etc/hosts" {
		t.Fatalf("unexpected absolute path: %s", got)
	}
	if got := ResolvePOSIXPath("/workspace", "~/skills"); got != "/root/skills" {
		t.Fatalf("unexpected tilde path: %s", got)
	}

	meta := ParseFrontmatter("---\nname: \"demo-skill\"\ndescription: 'Does demos'\n---\n# Hello\n")
	if meta["name"] != "demo-skill" || meta["description"] != "Does demos" {
		t.Fatalf("unexpected frontmatter: %+v", meta)
	}

	view := FormatViewLines("/workspace/a.txt", "line1\nline2\nline3\n", 2, 3)
	if !strings.Contains(view, "lines 2-3 of 3") || !strings.Contains(view, "   2 | line2") {
		t.Fatalf("unexpected view output:\n%s", view)
	}

	diff, err := ComputeUnifiedDiff("/workspace/a.txt", "hello\nworld\n", "hello\ntether\n")
	if err != nil || !strings.Contains(diff, "-world") || !strings.Contains(diff, "+tether") {
		t.Fatalf("unexpected diff: err=%v diff=%s", err, diff)
	}
}

type fakeRuntime struct {
	removed []string
}

func (f *fakeRuntime) Spawn(context.Context, SpawnOptions) (*SpawnResult, error) { return nil, nil }
func (f *fakeRuntime) Remove(_ context.Context, cid string) error {
	f.removed = append(f.removed, cid)
	return nil
}
func (f *fakeRuntime) Snapshot(context.Context, string, string) (*protocol.WorkspaceSnapshot, error) {
	return nil, nil
}
func (f *fakeRuntime) ViewFile(context.Context, string, string, protocol.ViewFileParams) (string, error) {
	return "", nil
}
func (f *fakeRuntime) CreateFile(context.Context, string, string, protocol.CreateFileParams) (string, error) {
	return "", nil
}
func (f *fakeRuntime) EditFile(context.Context, string, string, protocol.EditFileParams) (string, error) {
	return "", nil
}
func (f *fakeRuntime) RunCommand(context.Context, string, string, string, protocol.RunCommandParams) (string, error) {
	return "", nil
}
func (f *fakeRuntime) ReadSkill(context.Context, string, string, string) (string, error) {
	return "", nil
}
func (f *fakeRuntime) ManageTask(context.Context, string, string, string, protocol.ManageTaskParams) (string, error) {
	return "", nil
}
func (f *fakeRuntime) ListSessionTasks(string) []protocol.TaskInfo { return nil }
func (f *fakeRuntime) StopSessionTasks(context.Context, string)    {}
func (f *fakeRuntime) SetTaskEventHandler(TaskEventHandler)        {}

func TestReaperMarksIdleSessionsReaped(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "reaper.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	_, _ = st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "sub1", Email: "u@e.com"})
	old := time.Now().UTC().Add(-20 * time.Minute)
	fresh := time.Now().UTC()

	_ = st.CreateSession(ctx, protocol.SessionInfo{
		ID: "sess-old", UserID: "u1", Target: "sandbox", TargetKind: protocol.TargetSandbox,
		Workspace: "/workspace", ContainerID: "cid-old", State: "active", CreatedAt: old, LastActiveAt: old,
	})
	_ = st.CreateSession(ctx, protocol.SessionInfo{
		ID: "sess-fresh", UserID: "u1", Target: "sandbox", TargetKind: protocol.TargetSandbox,
		Workspace: "/workspace", ContainerID: "cid-fresh", State: "active", CreatedAt: fresh, LastActiveAt: fresh,
	})

	rt := &fakeRuntime{}
	reaper := NewReaper(st, rt, 10*time.Minute, time.Minute, nil)
	n, err := reaper.ReapOnce(ctx)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 reaped session, got n=%d err=%v", n, err)
	}
	if len(rt.removed) != 1 || rt.removed[0] != "cid-old" {
		t.Fatalf("expected cid-old removed, got %+v", rt.removed)
	}

	oldSess, _ := st.GetSessionForUser(ctx, "sess-old", "u1")
	freshSess, _ := st.GetSessionForUser(ctx, "sess-fresh", "u1")
	if oldSess.State != "reaped" || freshSess.State != "active" {
		t.Fatalf("unexpected states: old=%s fresh=%s", oldSess.State, freshSess.State)
	}
}

// TestDockerSandboxIntegration runs a real end-to-end Docker sandbox test when TETHER_DOCKER_INTEGRATION=1.
func TestDockerSandboxIntegration(t *testing.T) {
	if os.Getenv("TETHER_DOCKER_INTEGRATION") != "1" {
		t.Skip("set TETHER_DOCKER_INTEGRATION=1 to run live Docker sandbox integration test")
	}

	ctx := context.Background()
	dataDir := t.TempDir()

	// Seed synced skills & rules for user u1 / host h1
	skillDir := filepath.Join(dataDir, "configs", "u1", "h1", "agents-skills", "hello-skill")
	rulesDir := filepath.Join(dataDir, "configs", "u1", "h1", "gemini-rules")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: hello-skill\ndescription: Greets the sandbox\n---\n# Hello Skill\nSay hi.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(skillDir, "notes.txt"), []byte("sibling note"), 0o644)
	_ = os.WriteFile(filepath.Join(rulesDir, "style.md"), []byte("Always keep commits atomic.\n"), 0o644)

	img := os.Getenv("TETHER_SANDBOX_IMAGE")
	if img == "" {
		img = "tether-sandbox:latest"
	}

	mgr, err := NewManager(Config{
		DefaultImage:     img,
		DefaultWorkspace: "/workspace",
		IdleTTL:          5 * time.Minute,
		DataDir:          dataDir,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	res, err := mgr.Spawn(ctx, SpawnOptions{
		SessionID:           "sess_integ_" + randomHex(4),
		UserID:              "u1",
		DefaultConfigHostID: "h1",
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Remove(context.Background(), res.ContainerID) })

	// 1. Snapshot verifies read-only synced rules & skills
	snap, err := mgr.Snapshot(ctx, res.ContainerID, res.Workspace)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snap.Rules) == 0 || !strings.Contains(snap.Rules[0].Content, "atomic") {
		t.Fatalf("expected synced rule in snapshot, got %+v", snap.Rules)
	}
	if len(snap.Skills) != 1 || snap.Skills[0].Name != "hello-skill" {
		t.Fatalf("expected hello-skill in snapshot, got %+v", snap.Skills)
	}

	// 2. read_skill returns body + sibling resource
	skOut, err := mgr.ReadSkill(ctx, res.ContainerID, res.Workspace, "hello-skill")
	if err != nil || !strings.Contains(skOut, "Say hi.") || !strings.Contains(skOut, "notes.txt") {
		t.Fatalf("read_skill failed: err=%v out=%s", err, skOut)
	}

	// 3. create_file -> view_file -> edit_file -> run_command
	if _, err := mgr.CreateFile(ctx, res.ContainerID, res.Workspace, protocol.CreateFileParams{
		Path:    "app/hello.txt",
		Content: "line 1\nhello world\nline 3\n",
	}); err != nil {
		t.Fatalf("create_file: %v", err)
	}

	// Overwrite blocked by default
	if _, err := mgr.CreateFile(ctx, res.ContainerID, res.Workspace, protocol.CreateFileParams{
		Path:    "app/hello.txt",
		Content: "nope",
	}); err == nil {
		t.Fatalf("expected overwrite protection error")
	}

	editOut, err := mgr.EditFile(ctx, res.ContainerID, res.Workspace, protocol.EditFileParams{
		Path:    "app/hello.txt",
		OldText: "hello world",
		NewText: "hello tether",
	})
	if err != nil || !strings.Contains(editOut, "+hello tether") {
		t.Fatalf("edit_file failed: err=%v out=%s", err, editOut)
	}

	viewOut, err := mgr.ViewFile(ctx, res.ContainerID, res.Workspace, protocol.ViewFileParams{
		Path:      "app/hello.txt",
		StartLine: 1,
		EndLine:   3,
	})
	if err != nil || !strings.Contains(viewOut, "   2 | hello tether") {
		t.Fatalf("view_file failed: err=%v out=%s", err, viewOut)
	}

	// 4. run_command including >10 KiB spill-to-disk
	cmdOut, err := mgr.RunCommand(ctx, "u1", res.ContainerID, res.Workspace, protocol.RunCommandParams{
		SessionID: "sess_cmd",
		Command:   `python3 -c "print('X' * 15000)" 2>/dev/null || head -c 15000 /dev/zero | tr '\0' 'X'`,
	})
	if err != nil || !strings.Contains(cmdOut, "TRUNCATED:") || !strings.Contains(cmdOut, SpillDir) {
		t.Fatalf("expected spilled run_command output, got err=%v out=%s", err, cmdOut)
	}
	if len(mgr.ListSessionTasks("sess_cmd")) != 0 {
		t.Fatalf("fast run_command should not register a background task")
	}

	// 4b. long-running run_command auto-promotes to a background task
	promoOut, err := mgr.RunCommand(ctx, "u1", res.ContainerID, res.Workspace, protocol.RunCommandParams{
		SessionID: "sess_promo",
		Command:   `echo promo-started; sleep 30`,
		Timeout:   1,
	})
	if err != nil || !strings.Contains(promoOut, "status=backgrounded") || !strings.Contains(promoOut, "promo-started") {
		t.Fatalf("expected promoted run_command output, got err=%v out=%s", err, promoOut)
	}
	promoTasks := mgr.ListSessionTasks("sess_promo")
	if len(promoTasks) != 1 || promoTasks[0].State != "running" {
		t.Fatalf("expected 1 running promoted task, got %+v", promoTasks)
	}
	if _, err := mgr.ManageTask(ctx, "u1", res.ContainerID, res.Workspace, protocol.ManageTaskParams{
		SessionID: "sess_promo",
		Action:    "stop",
		TaskID:    promoTasks[0].ID,
	}); err != nil {
		t.Fatalf("stop promoted task: %v", err)
	}

	// 5. manage_task: start interactive task -> send_input -> poll -> task_exited event callback
	exitCh := make(chan TaskEvent, 4)
	mgr.SetTaskEventHandler(func(ev TaskEvent) {
		if ev.Kind == "task_exited" {
			exitCh <- ev
		}
	})

	sessID := "sess_task_" + randomHex(4)
	startOut, err := mgr.ManageTask(ctx, "u1", res.ContainerID, res.Workspace, protocol.ManageTaskParams{
		SessionID: sessID,
		Action:    "start",
		Command:   `read line; echo "ECHO:$line"`,
	})
	if err != nil || !strings.Contains(startOut, `"state": "running"`) {
		t.Fatalf("manage_task start failed: err=%v out=%s", err, startOut)
	}

	tasks := mgr.ListSessionTasks(sessID)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	taskID := tasks[0].ID

	if _, err := mgr.ManageTask(ctx, "u1", res.ContainerID, res.Workspace, protocol.ManageTaskParams{
		SessionID: sessID,
		Action:    "send_input",
		TaskID:    taskID,
		Input:     "hello-stdin\n",
	}); err != nil {
		t.Fatalf("manage_task send_input failed: %v", err)
	}

	select {
	case ev := <-exitCh:
		if ev.Task.ID != taskID || !strings.Contains(ev.Task.Stdout, "ECHO:hello-stdin") {
			t.Fatalf("unexpected task_exited event: %+v", ev.Task)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for task_exited callback")
	}

	pollOut, err := mgr.ManageTask(ctx, "u1", res.ContainerID, res.Workspace, protocol.ManageTaskParams{
		SessionID: sessID,
		Action:    "poll",
		TaskID:    taskID,
	})
	if err != nil || !strings.Contains(pollOut, "ECHO:hello-stdin") || !strings.Contains(pollOut, `"state": "exited"`) {
		t.Fatalf("manage_task poll failed: err=%v out=%s", err, pollOut)
	}

	// 5b. A chatty background task streams live task_updated output before task_exited.
	origInterval := taskStreamInterval
	taskStreamInterval = 20 * time.Millisecond
	var streamMu sync.Mutex
	var streamed []TaskEvent
	streamExit := make(chan struct{}, 1)
	mgr.SetTaskEventHandler(func(ev TaskEvent) {
		streamMu.Lock()
		streamed = append(streamed, ev)
		streamMu.Unlock()
		if ev.Kind == "task_exited" {
			streamExit <- struct{}{}
		}
	})
	if _, err := mgr.ManageTask(ctx, "u1", res.ContainerID, res.Workspace, protocol.ManageTaskParams{
		SessionID: "sess_stream_" + randomHex(4),
		Action:    "start",
		Command:   "for i in 1 2 3; do echo tick$i; sleep 0.2; done",
	}); err != nil {
		t.Fatalf("start streaming task: %v", err)
	}
	select {
	case <-streamExit:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for streaming task to exit")
	}
	taskStreamInterval = origInterval
	streamMu.Lock()
	liveOutput := false
	for _, ev := range streamed[:len(streamed)-1] {
		if ev.Kind != "task_updated" || ev.Task.State != "running" {
			t.Fatalf("expected only running task_updated before task_exited, got %+v", ev)
		}
		liveOutput = liveOutput || strings.Contains(ev.Task.Stdout, "tick1")
	}
	streamMu.Unlock()
	if !liveOutput {
		t.Fatalf("expected live task_updated carrying output, got %+v", streamed)
	}

	// 6. manage_task stop kills long-running task
	_, err = mgr.ManageTask(ctx, "u1", res.ContainerID, res.Workspace, protocol.ManageTaskParams{
		SessionID: sessID,
		Action:    "start",
		Command:   `sleep 60`,
	})
	if err != nil {
		t.Fatalf("start sleep task: %v", err)
	}
	allTasks := mgr.ListSessionTasks(sessID)
	sleepTaskID := allTasks[len(allTasks)-1].ID
	stopOut, err := mgr.ManageTask(ctx, "u1", res.ContainerID, res.Workspace, protocol.ManageTaskParams{
		SessionID: sessID,
		Action:    "stop",
		TaskID:    sleepTaskID,
	})
	if err != nil || !strings.Contains(stopOut, `"state": "stopped"`) {
		t.Fatalf("manage_task stop failed: err=%v out=%s", err, stopOut)
	}
}

func TestParseLabels(t *testing.T) {
	got, err := ParseLabels("")
	if err != nil || got != nil {
		t.Fatalf("empty labels: got=%v err=%v", got, err)
	}

	got, err = ParseLabels("app.skip, env = prod , foo=bar=baz,")
	if err != nil {
		t.Fatalf("ParseLabels valid: %v", err)
	}
	if len(got) != 3 || got["app.skip"] != "" || got["env"] != "prod" || got["foo"] != "bar=baz" {
		t.Fatalf("unexpected parsed labels: %+v", got)
	}

	if _, err := ParseLabels("=value"); err == nil {
		t.Fatalf("expected error for empty label key")
	}
	if _, err := ParseLabels("tether.managed=false"); err == nil {
		t.Fatalf("expected error for reserved tether.* label")
	}
}

func TestBuildContainerLabels(t *testing.T) {
	labels := buildContainerLabels(
		map[string]string{
			"app.skip":       "true",
			"tether.managed": "false",
			"custom.team":    "ops",
		},
		SpawnOptions{SessionID: "sess_1", UserID: "u1"},
		"my-proj",
	)
	if labels["app.skip"] != "true" || labels["custom.team"] != "ops" {
		t.Fatalf("missing custom labels: %+v", labels)
	}
	if labels["tether.managed"] != "true" || labels["tether.session_id"] != "sess_1" || labels["tether.user_id"] != "u1" || labels["tether.workspace"] != "my-proj" {
		t.Fatalf("internal labels not preserved: %+v", labels)
	}
}
