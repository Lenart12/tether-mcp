package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/Lenart12/tether-mcp/internal/fileops"
	"github.com/Lenart12/tether-mcp/internal/media"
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
func (f *fakeRuntime) ViewFile(context.Context, string, string, protocol.ViewFileParams) (string, *protocol.Image, error) {
	return "", nil, nil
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

	viewOut, _, err := mgr.ViewFile(ctx, res.ContainerID, res.Workspace, protocol.ViewFileParams{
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

func TestClampTaskWaitAndInteractiveDelta(t *testing.T) {
	if w, i := protocol.ClampTaskWait(0, 0); w != 0 || i != 0 {
		t.Fatalf("ClampTaskWait(0,0) = (%v, %v)", w, i)
	}
	if w, i := protocol.ClampTaskWait(60000, 0); w != protocol.MaxTaskWait || i != protocol.DefaultTaskIdle {
		t.Fatalf("ClampTaskWait(60000,0) = (%v, %v)", w, i)
	}
	if w, i := protocol.ClampTaskWait(200, 1000); w != 200*time.Millisecond || i != 200*time.Millisecond {
		t.Fatalf("ClampTaskWait(200,1000) = (%v, %v)", w, i)
	}

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	h := &taskHandle{
		id:        "task_wait",
		sessionID: "sess_wait",
		state:     "running",
		startedAt: time.Now().UTC(),
		stdout:    fileops.NewRingBuffer(1024),
		stderr:    fileops.NewRingBuffer(1024),
		attach:    &types.HijackedResponse{Conn: c1},
		doneCh:    make(chan struct{}),
	}
	_, _ = h.stdout.Write([]byte("old-output\n"))

	mgr := &Manager{
		tasks: map[string]map[string]*taskHandle{
			"sess_wait": {"task_wait": h},
		},
	}

	// Echo stdin to stdout asynchronously, simulating an interactive REPL.
	go func() {
		buf := make([]byte, 64)
		n, err := c2.Read(buf)
		if err == nil && n > 0 {
			_, _ = h.stdout.Write([]byte("reply:" + string(buf[:n])))
		}
	}()

	out, err := mgr.ManageTask(context.Background(), "u1", "cid", "/workspace", protocol.ManageTaskParams{
		SessionID: "sess_wait",
		Action:    "send_input",
		TaskID:    "task_wait",
		Input:     "ping\n",
		WaitMs:    2000,
		IdleMs:    60,
	})
	if err != nil {
		t.Fatalf("send_input wait: %v", err)
	}
	var snap protocol.TaskInfo
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatalf("unmarshal send_input output: %v\n%s", err, out)
	}
	if snap.Stdout != "reply:ping\n" || snap.State != "running" {
		t.Fatalf("expected delta-only stdout, got %+v", snap)
	}

	// Poll with wait_ms returns immediately when task exits with final delta.
	go func() {
		time.Sleep(30 * time.Millisecond)
		_, _ = h.stderr.Write([]byte("bye\n"))
		code := 0
		h.mu.Lock()
		h.state = "exited"
		h.exitCode = &code
		h.mu.Unlock()
		close(h.doneCh)
	}()

	pollOut, err := mgr.ManageTask(context.Background(), "u1", "cid", "/workspace", protocol.ManageTaskParams{
		SessionID: "sess_wait",
		Action:    "poll",
		TaskID:    "task_wait",
		WaitMs:    2000,
		IdleMs:    200,
	})
	if err != nil {
		t.Fatalf("poll wait: %v", err)
	}
	var pollSnap protocol.TaskInfo
	if err := json.Unmarshal([]byte(pollOut), &pollSnap); err != nil {
		t.Fatalf("unmarshal poll output: %v\n%s", err, pollOut)
	}
	if !strings.Contains(pollSnap.Stdout, "old-output") || pollSnap.Stderr != "bye\n" || pollSnap.State != "exited" {
		t.Fatalf("unexpected poll tail: %+v", pollSnap)
	}
}

type mockDockerExec struct {
	cmd      []string
	workdir  string
	exitCode int
}

type mockDockerServer struct {
	mu       sync.Mutex
	nextID   int
	execs    map[string]*mockDockerExec
	cmds     [][]string
	uploaded map[string][]byte
	files    map[string][]byte
	onExec   func(cmd []string, workdir string) (stdout, stderr string, exitCode int)
}

func newMockDockerManager(t *testing.T, onExec func(cmd []string, workdir string) (string, string, int)) (*Manager, *mockDockerServer) {
	t.Helper()

	mock := &mockDockerServer{
		execs:    make(map[string]*mockDockerExec),
		uploaded: make(map[string][]byte),
		files:    make(map[string][]byte),
		onExec:   onExec,
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exec"):
			var req container.ExecOptions
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mock.mu.Lock()
			mock.nextID++
			id := fmt.Sprintf("exec-%d", mock.nextID)
			mock.execs[id] = &mockDockerExec{cmd: req.Cmd, workdir: req.WorkingDir}
			mock.cmds = append(mock.cmds, req.Cmd)
			mock.mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": id})

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			parts := strings.Split(strings.TrimSuffix(r.URL.Path, "/start"), "/")
			id := parts[len(parts)-1]

			mock.mu.Lock()
			ex := mock.execs[id]
			mock.mu.Unlock()
			if ex == nil {
				http.Error(w, "exec not found", http.StatusNotFound)
				return
			}

			var stdout, stderr string
			var exitCode int
			if len(ex.cmd) >= 2 && ex.cmd[0] == "mkdir" {
				exitCode = 0
			} else if mock.onExec != nil {
				stdout, stderr, exitCode = mock.onExec(ex.cmd, ex.workdir)
			}

			mock.mu.Lock()
			ex.exitCode = exitCode
			mock.mu.Unlock()

			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()

			_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			if stdout != "" {
				sw := stdcopy.NewStdWriter(rw, stdcopy.Stdout)
				_, _ = sw.Write([]byte(stdout))
			}
			if stderr != "" {
				ew := stdcopy.NewStdWriter(rw, stdcopy.Stderr)
				_, _ = ew.Write([]byte(stderr))
			}
			_ = rw.Flush()

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			parts := strings.Split(strings.TrimSuffix(r.URL.Path, "/json"), "/")
			id := parts[len(parts)-1]

			mock.mu.Lock()
			ex := mock.execs[id]
			code := 0
			if ex != nil {
				code = ex.exitCode
			}
			mock.mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ID":       id,
				"Running":  false,
				"ExitCode": code,
			})

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/archive"):
			reqPath := r.URL.Query().Get("path")
			mock.mu.Lock()
			data, ok := mock.files[reqPath]
			mock.mu.Unlock()
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			statJSON, _ := json.Marshal(container.PathStat{
				Name: filepath.Base(reqPath),
				Size: int64(len(data)),
				Mode: 0o644,
			})
			w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(statJSON))
			w.Header().Set("Content-Type", "application/x-tar")
			w.WriteHeader(http.StatusOK)
			tw := tar.NewWriter(w)
			_ = tw.WriteHeader(&tar.Header{
				Name: filepath.Base(reqPath),
				Mode: 0o644,
				Size: int64(len(data)),
			})
			_, _ = tw.Write(data)
			_ = tw.Close()

		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/archive"):
			destDir := r.URL.Query().Get("path")
			tr := tar.NewReader(r.Body)
			for {
				hdr, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				data, err := io.ReadAll(tr)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				mock.mu.Lock()
				mock.uploaded[filepath.ToSlash(filepath.Join(destDir, hdr.Name))] = data
				mock.mu.Unlock()
			}
			w.WriteHeader(http.StatusOK)

		default:
			http.Error(w, "unexpected docker request: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)

	cli, err := client.NewClientWithOpts(
		client.WithHost("tcp://"+ts.Listener.Addr().String()),
		client.WithHTTPClient(ts.Client()),
		client.WithVersion("1.45"),
	)
	if err != nil {
		t.Fatalf("new mock docker client: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	return &Manager{cli: cli, cfg: Config{DefaultWorkspace: "/workspace"}}, mock
}

func TestViewFileDocumentExtraction(t *testing.T) {
	ctx := context.Background()

	t.Run("dispatches pdf to tether-extract and slices lines", func(t *testing.T) {
		var gotCmd []string
		mgr, _ := newMockDockerManager(t, func(cmd []string, _ string) (string, string, int) {
			gotCmd = append([]string(nil), cmd...)
			return "page1 line1\npage1 line2\npage2 line3\npage2 line4\n", "", 0
		})

		out, _, err := mgr.ViewFile(ctx, "cid-1", "/workspace", protocol.ViewFileParams{
			Path:      "docs/report.pdf",
			StartLine: 2,
			EndLine:   3,
		})
		if err != nil {
			t.Fatalf("ViewFile pdf: %v", err)
		}
		wantCmd := []string{"tether-extract", "/workspace/docs/report.pdf"}
		if !reflect.DeepEqual(gotCmd, wantCmd) {
			t.Fatalf("cmd = %v, want %v", gotCmd, wantCmd)
		}
		if !strings.Contains(out, "lines 2-3 of 4") || !strings.Contains(out, "   2 | page1 line2") || !strings.Contains(out, "   3 | page2 line3") {
			t.Fatalf("unexpected sliced pdf output:\n%s", out)
		}
		if strings.Contains(out, "page1 line1") || strings.Contains(out, "page2 line4") {
			t.Fatalf("unexpected out-of-range lines in output:\n%s", out)
		}
	})

	t.Run("dispatches docx and xlsx to tether-extract with slicing", func(t *testing.T) {
		cases := []struct {
			name      string
			relPath   string
			wantPath  string
			extracted string
			startLine int
			endLine   int
			wantSub   string
		}{
			{
				name:      "docx negative start_line",
				relPath:   "notes/spec.docx",
				wantPath:  "/workspace/notes/spec.docx",
				extracted: "# Title\n\nAlpha\nBeta\nGamma\n",
				startLine: -2,
				wantSub:   "   5 | Gamma",
			},
			{
				name:      "xlsx range",
				relPath:   "data/budget.xlsx",
				wantPath:  "/workspace/data/budget.xlsx",
				extracted: "## Sheet: Q1\n\n| Item | Cost |\n| --- | --- |\n| Rope | 42 |\n",
				startLine: 3,
				endLine:   5,
				wantSub:   "   5 | | Rope | 42 |",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gotCmd []string
				mgr, _ := newMockDockerManager(t, func(cmd []string, _ string) (string, string, int) {
					gotCmd = append([]string(nil), cmd...)
					return tc.extracted, "", 0
				})

				out, _, err := mgr.ViewFile(ctx, "cid-1", "/workspace", protocol.ViewFileParams{
					Path:      tc.relPath,
					StartLine: tc.startLine,
					EndLine:   tc.endLine,
				})
				if err != nil {
					t.Fatalf("ViewFile %s: %v", tc.relPath, err)
				}
				wantCmd := []string{"tether-extract", tc.wantPath}
				if !reflect.DeepEqual(gotCmd, wantCmd) {
					t.Fatalf("cmd = %v, want %v", gotCmd, wantCmd)
				}
				if !strings.Contains(out, tc.wantSub) {
					t.Fatalf("expected %q in output:\n%s", tc.wantSub, out)
				}
			})
		}
	})

	t.Run("spills large extracted document output", func(t *testing.T) {
		var large strings.Builder
		for i := 1; i <= 300; i++ {
			fmt.Fprintf(&large, "row-%03d %s\n", i, strings.Repeat("x", 60))
		}
		mgr, mock := newMockDockerManager(t, func(cmd []string, _ string) (string, string, int) {
			return large.String(), "", 0
		})

		out, _, err := mgr.ViewFile(ctx, "cid-1", "/workspace", protocol.ViewFileParams{
			Path:      "big.docx",
			StartLine: 1,
			EndLine:   300,
		})
		if err != nil {
			t.Fatalf("ViewFile large docx: %v", err)
		}
		if !strings.Contains(out, "TRUNCATED:") || !strings.Contains(out, SpillDir) {
			t.Fatalf("expected spilled output referencing %s, got:\n%s", SpillDir, out)
		}

		mock.mu.Lock()
		defer mock.mu.Unlock()
		if len(mock.uploaded) != 1 {
			t.Fatalf("expected 1 spilled file uploaded, got %d", len(mock.uploaded))
		}
		for p, data := range mock.uploaded {
			if !strings.HasPrefix(p, SpillDir+"/view-") {
				t.Fatalf("unexpected spill path: %s", p)
			}
			if !strings.Contains(string(data), "row-300") {
				t.Fatalf("spilled file missing full content")
			}
		}
	})

	t.Run("returns extractor stderr on non-zero exit", func(t *testing.T) {
		mgr, _ := newMockDockerManager(t, func(_ []string, _ string) (string, string, int) {
			return "", "Syntax Error: Couldn't read xref table\n", 1
		})

		_, _, err := mgr.ViewFile(ctx, "cid-1", "/workspace", protocol.ViewFileParams{
			Path: "broken.pdf",
		})
		if err == nil || !strings.Contains(err.Error(), "Couldn't read xref table") {
			t.Fatalf("expected stderr in error, got: %v", err)
		}
	})
}

func TestViewFileImage(t *testing.T) {
	ctx := context.Background()

	img := image.NewRGBA(image.Rect(0, 0, 24, 18))
	img.Set(0, 0, color.RGBA{R: 0, G: 128, B: 255, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	pngBytes := pngBuf.Bytes()

	oversized := make([]byte, media.MaxImageBytes+2048)
	copy(oversized, pngBytes)

	mgr, mock := newMockDockerManager(t, nil)
	mock.files["/workspace/plot.png"] = pngBytes
	mock.files["/workspace/huge.png"] = oversized

	caption, gotImg, err := mgr.ViewFile(ctx, "cid-1", "/workspace", protocol.ViewFileParams{Path: "plot.png"})
	if err != nil {
		t.Fatalf("ViewFile png: %v", err)
	}
	if gotImg == nil {
		t.Fatalf("expected non-nil protocol.Image")
	}
	if gotImg.MimeType != "image/png" || gotImg.Width != 24 || gotImg.Height != 18 || gotImg.Size != int64(len(pngBytes)) {
		t.Fatalf("unexpected image metadata: %+v", gotImg)
	}
	if !bytes.Equal(gotImg.Data, pngBytes) {
		t.Fatalf("image bytes mismatch")
	}
	if !strings.Contains(caption, "File: /workspace/plot.png [image/png 24x18,") {
		t.Fatalf("unexpected caption: %q", caption)
	}

	if _, _, err := mgr.ViewFile(ctx, "cid-1", "/workspace", protocol.ViewFileParams{Path: "huge.png"}); err == nil || !strings.Contains(err.Error(), "2 MiB") || !strings.Contains(err.Error(), "run_command") {
		t.Fatalf("expected >2 MiB resize error, got: %v", err)
	}
}
