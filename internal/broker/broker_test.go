package broker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/sandbox"
	"github.com/Lenart12/tether-mcp/internal/store"
)

type mockSandbox struct {
	lastSpawnOpts    sandbox.SpawnOptions
	lastSnapshotName string
	files            map[string]string
	removed          []string
	revertErr        error
	lastRevert       *protocol.RevertFileParams
}

func (m *mockSandbox) Spawn(_ context.Context, opts sandbox.SpawnOptions) (*sandbox.SpawnResult, error) {
	m.lastSpawnOpts = opts
	ws := opts.Workspace
	if ws == "" {
		ws = "/workspace"
	}
	img := "tether-sandbox:latest"
	if name, ok := sandbox.SanitizeWorkspaceName(opts.Workspace); ok {
		return &sandbox.SpawnResult{ContainerID: "cid-" + opts.SessionID, Image: img, Workspace: "/workspace", WorkspaceName: name, Persistent: true}, nil
	}
	return &sandbox.SpawnResult{ContainerID: "cid-" + opts.SessionID, Image: img, Workspace: ws}, nil
}

func (m *mockSandbox) Remove(_ context.Context, id string) error {
	m.removed = append(m.removed, id)
	return nil
}

func (m *mockSandbox) Snapshot(_ context.Context, _, ws, wsName string) (*protocol.WorkspaceSnapshot, error) {
	m.lastSnapshotName = wsName
	return &protocol.WorkspaceSnapshot{
		Workspace:     ws,
		FilesTopLevel: []string{"README.md"},
		Rules:         []protocol.RuleDoc{{Path: "/workspace/AGENTS.md", Content: "Be concise."}},
		Skills:        []protocol.SkillSummary{{Name: "go-test", Description: "Runs go tests", Path: "/root/.agents/skills/go-test/SKILL.md"}},
	}, nil
}

func (m *mockSandbox) ViewFile(_ context.Context, _, _ string, p protocol.ViewFileParams) (string, *protocol.Image, error) {
	return "File: " + p.Path + "\n   1 | " + m.files[p.Path], nil, nil
}

func (m *mockSandbox) SearchFiles(_ context.Context, _, _ string, p protocol.SearchFilesParams) (string, error) {
	return "mock-search:" + p.Pattern + ":" + p.Glob, nil
}

func (m *mockSandbox) CreateFile(_ context.Context, _, _ string, p protocol.CreateFileParams) (protocol.ToolResponse, error) {
	if m.files == nil {
		m.files = map[string]string{}
	}
	orig, existed := m.files[p.Path]
	m.files[p.Path] = p.Content
	return protocol.ToolResponse{
		Output: "Wrote " + p.Path,
		Baselines: []protocol.FileChangeBaseline{{
			Path:        p.Path,
			Existed:     existed,
			Content:     []byte(orig),
			Mode:        0o644,
			AfterSHA256: "sha-" + p.Content,
		}},
	}, nil
}

func (m *mockSandbox) EditFile(_ context.Context, _, _ string, p protocol.EditFileParams) (protocol.ToolResponse, error) {
	if m.files == nil {
		m.files = map[string]string{}
	}
	orig := m.files[p.Path]
	updated := strings.Replace(orig, p.OldText, p.NewText, 1)
	m.files[p.Path] = updated
	out := "Updated " + p.Path
	return protocol.ToolResponse{
		Output:   out,
		UIOutput: out,
		Baselines: []protocol.FileChangeBaseline{{
			Path:        p.Path,
			Existed:     true,
			Content:     []byte(orig),
			Mode:        0o644,
			AfterSHA256: "sha-" + updated,
		}},
	}, nil
}

func (m *mockSandbox) RevertFile(_ context.Context, _, _ string, p protocol.RevertFileParams) error {
	cp := p
	m.lastRevert = &cp
	if m.revertErr != nil {
		return m.revertErr
	}
	if m.files == nil {
		m.files = map[string]string{}
	}
	if p.Existed {
		m.files[p.Path] = string(p.Content)
	} else {
		delete(m.files, p.Path)
	}
	return nil
}

func (m *mockSandbox) RunCommand(_ context.Context, _, _, _ string, p protocol.RunCommandParams) (string, error) {
	return "exit=0\n" + p.Command, nil
}

func (m *mockSandbox) ReadSkill(_ context.Context, _, _, name string) (string, error) {
	return "Skill body for " + name, nil
}
func (m *mockSandbox) ManageTask(_ context.Context, _, _, _ string, p protocol.ManageTaskParams) (string, error) {
	return `{"id":"task_mock","action":"` + p.Action + `","state":"running"}`, nil
}
func (m *mockSandbox) ListSessionTasks(string) []protocol.TaskInfo { return nil }
func (m *mockSandbox) StopSessionTasks(context.Context, string)    {}
func (m *mockSandbox) SetTaskEventHandler(sandbox.TaskEventHandler) {
}

func TestBrokerDiscoveryHardGateAndIsolation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "broker.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u1, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	u2, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u2", GoogleSub: "s2", Email: "u2@test"})
	_ = st.UpsertHost(ctx, store.Host{
		ID: "host-desktop", UserID: u1.ID, Name: "alice-desktop", PublicKey: "pk",
		Status: "approved", OS: "linux", DefaultWorkspace: "/home/alice/src", Online: false,
	})
	_ = st.SetUserDefaultConfigHost(ctx, u1.ID, "host-desktop")
	u1, _ = st.GetUserByID(ctx, u1.ID)

	ms := &mockSandbox{}
	b := New(st, ms, Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})

	// 1. Discovery mode lists sandbox + u1's paired host
	res, err := b.InitWorkspace(ctx, u1, "", "", "Test task", "")
	if err != nil || res.Discovery == nil || len(res.Discovery.Targets) != 2 {
		t.Fatalf("unexpected discovery: %+v err=%v", res, err)
	}

	// 2. Offline host target returns TargetUnavailableError WITH live target list
	_, err = b.InitWorkspace(ctx, u1, "alice-desktop", "", "Test task", "")
	var targetErr *TargetUnavailableError
	if !errors.As(err, &targetErr) || len(targetErr.Targets) != 2 {
		t.Fatalf("expected TargetUnavailableError with 2 targets, got %v", err)
	}

	// 3. Hard gate rejects missing session_id
	if _, _, err := b.ViewFile(ctx, u1.ID, protocol.ViewFileParams{Path: "a.txt"}); err == nil {
		t.Fatalf("expected hard gate error for missing session_id")
	}

	// 4. Allocate sandbox session for u1 (inherits default_config_host_id)
	res, err = b.InitWorkspace(ctx, u1, "sandbox", "/workspace", "Test task", "")
	if err != nil || res.Snapshot == nil || res.Snapshot.SessionID == "" {
		t.Fatalf("expected valid snapshot, got %+v err=%v", res, err)
	}
	if ms.lastSpawnOpts.DefaultConfigHostID != "host-desktop" {
		t.Fatalf("expected DefaultConfigHostID=host-desktop, got %q", ms.lastSpawnOpts.DefaultConfigHostID)
	}
	sessID := res.Snapshot.SessionID

	// 5. u1 can execute tools on sessID
	if _, err := b.CreateFile(ctx, u1.ID, protocol.CreateFileParams{SessionID: sessID, Path: "hi.txt", Content: "hello"}); err != nil {
		t.Fatalf("create_file: %v", err)
	}
	viewOut, _, err := b.ViewFile(ctx, u1.ID, protocol.ViewFileParams{SessionID: sessID, Path: "hi.txt"})
	if err != nil || !strings.Contains(viewOut, "hello") {
		t.Fatalf("view_file: %v out=%s", err, viewOut)
	}

	// 6. Per-user isolation: u2 cannot use u1's session_id
	if _, _, err := b.ViewFile(ctx, u2.ID, protocol.ViewFileParams{SessionID: sessID, Path: "hi.txt"}); err == nil {
		t.Fatalf("expected error when u2 uses u1 session_id")
	}

	// 7. Reaped session is blocked by hard gate
	_ = st.UpdateSessionState(ctx, sessID, "reaped")
	if _, _, err := b.ViewFile(ctx, u1.ID, protocol.ViewFileParams{SessionID: sessID, Path: "hi.txt"}); err == nil {
		t.Fatalf("expected error for reaped session")
	}
}

func TestBrokerEventsIdleAlertAndHandoff(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u1, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	b := New(st, &mockSandbox{}, Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})

	res, err := b.InitWorkspace(ctx, u1, "sandbox", "/workspace", "Test task", "")
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	sessID := res.Snapshot.SessionID

	subCh, unsub := b.Events().Subscribe(u1.ID)
	defer unsub()

	// 1. Enqueue while idle triggers both session_event and idle_alert
	if _, err := b.AddUserNote(ctx, u1.ID, sessID, "Please check failing tests"); err != nil {
		t.Fatalf("add note: %v", err)
	}

	gotTypes := map[string]bool{}
	for range 2 {
		select {
		case ev := <-subCh:
			gotTypes[ev.Type] = true
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for SSE events, got=%v", gotTypes)
		}
	}
	if !gotTypes["session_event"] || !gotTypes["idle_alert"] {
		t.Fatalf("expected session_event and idle_alert, got %v", gotTypes)
	}

	// 2. CheckEvents drains queue
	evOut, err := b.CheckEvents(ctx, u1.ID, protocol.CheckEventsParams{SessionID: sessID})
	if err != nil || !strings.Contains(evOut, "Please check failing tests") {
		t.Fatalf("check_events failed: err=%v out=%s", err, evOut)
	}
	evOut2, _ := b.CheckEvents(ctx, u1.ID, protocol.CheckEventsParams{SessionID: sessID})
	if !strings.Contains(evOut2, `"count": 0`) {
		t.Fatalf("expected drained queue, got %s", evOut2)
	}

	// 3. CreateHandoff persists card & publishes SSE handoff event
	card, err := b.CreateHandoff(ctx, u1.ID, protocol.CreateHandoffParams{
		SessionID:    sessID,
		Title:        "M2 Complete",
		Summary:      "Backend done.",
		Instructions: "Build the UI.",
	})
	if err != nil || card.ID == "" {
		t.Fatalf("create_handoff failed: err=%v card=%+v", err, card)
	}

	select {
	case ev := <-subCh:
		if ev.Type != "handoff" {
			t.Fatalf("expected handoff SSE event, got %s", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for handoff SSE event")
	}

	tl, err := b.GetSessionTimeline(ctx, u1.ID, sessID)
	if err != nil || len(tl.Handoffs) != 1 || tl.Handoffs[0].Title != "M2 Complete" {
		t.Fatalf("unexpected timeline handoffs: err=%v tl=%+v", err, tl)
	}

	// 4. NotifyUser publishes user_notification SSE event
	notif, err := b.NotifyUser(ctx, u1.ID, protocol.NotifyUserParams{
		SessionID:     sessID,
		Message:       "All tests passed.",
		Level:         "done",
		PathsToReview: []string{"internal/broker/broker.go"},
	})
	if err != nil || notif.ID == "" || notif.Level != "done" {
		t.Fatalf("notify_user failed: err=%v notif=%+v", err, notif)
	}
	select {
	case ev := <-subCh:
		if ev.Type != "user_notification" {
			t.Fatalf("expected user_notification SSE event, got %s", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for user_notification SSE event")
	}
}

func TestBrokerWorkspacesDiscoveryAndFiles(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "broker.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u1, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	wsDir := filepath.Join(dataDir, "workspaces", u1.ID, "my-app")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "report.txt"), []byte("hello artifact"), 0o644); err != nil {
		t.Fatal(err)
	}

	b := New(st, &mockSandbox{}, Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute, DataDir: dataDir})
	targets, err := b.ListTargets(ctx, u1.ID)
	if err != nil || len(targets) != 1 || len(targets[0].Workspaces) != 1 || targets[0].Workspaces[0].Name != "my-app" {
		t.Fatalf("expected sandbox target with my-app workspace, got %+v err=%v", targets, err)
	}

	entries, err := b.ListWorkspaceFiles(u1.ID, "my-app", "")
	if err != nil || len(entries) != 1 || entries[0].Name != "report.txt" {
		t.Fatalf("unexpected workspace entries: %+v err=%v", entries, err)
	}
	if _, err := b.ResolveWorkspaceFile(u1.ID, "my-app", "../../etc/passwd"); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
	if err := b.DeleteWorkspace(u1.ID, "my-app"); err != nil {
		t.Fatalf("delete workspace: %v", err)
	}
	remaining, _ := b.ListUserWorkspaces(u1.ID)
	if len(remaining) != 0 {
		t.Fatalf("expected 0 workspaces after delete, got %+v", remaining)
	}
	created, err := b.CreateUserWorkspace(u1.ID, "fresh-proj")
	if err != nil || created.Name != "fresh-proj" {
		t.Fatalf("create workspace: %+v err=%v", created, err)
	}
	if _, err := b.CreateUserWorkspace(u1.ID, "fresh-proj"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected duplicate workspace rejection, got %v", err)
	}
	if _, err := b.CreateUserWorkspace(u1.ID, "../bad"); err == nil {
		t.Fatalf("expected invalid workspace name rejection")
	}
}

func TestHandoffParentSessionLinkAndBootstrapGuide(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "handoff_link.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u1, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	b := New(st, &mockSandbox{}, Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})

	parentRes, err := b.InitWorkspace(ctx, u1, "sandbox", "/workspace", "Test task", "")
	if err != nil || parentRes.Snapshot == nil {
		t.Fatalf("init parent: %v", err)
	}
	parentID := parentRes.Snapshot.SessionID

	card, err := b.CreateHandoff(ctx, u1.ID, protocol.CreateHandoffParams{
		SessionID:    parentID,
		Title:        "Continue Work",
		Summary:      "Step 1 done.",
		Instructions: "Resume Step 2.",
	})
	if err != nil || card.Prompt != `Continue Work: call init_workspace(handoff="`+card.ID+`") using Tether MCP.` {
		t.Fatalf("expected one-line handoff prompt: err=%v card=%+v", err, card)
	}
	if len(parentRes.Snapshot.Guide) == 0 {
		t.Fatalf("expected init_workspace to return the session guide")
	}

	childRes, err := b.InitWorkspace(ctx, u1, "", "", "", card.ID)
	if err != nil || childRes.Snapshot == nil {
		t.Fatalf("claim handoff: %v", err)
	}
	if childRes.Snapshot.ParentSessionID != parentID || childRes.Snapshot.Title != "Continue Work" {
		t.Fatalf("expected child linked to %q with handoff title, got %+v", parentID, childRes.Snapshot)
	}
	if h := childRes.Snapshot.Handoff; h == nil || h.Instructions != "Resume Step 2." || h.Respond != "" {
		t.Fatalf("expected handoff brief without respond instructions, got %+v", h)
	}
	if b.IsActiveSessionForUser(ctx, u1.ID, parentID) {
		t.Fatalf("continuation handoff should end the parent session")
	}

	persistedChild, err := st.GetSessionForUser(ctx, childRes.Snapshot.SessionID, u1.ID)
	if err != nil || persistedChild.ParentSessionID != parentID {
		t.Fatalf("expected persisted child parent_session_id=%q, got %+v err=%v", parentID, persistedChild, err)
	}

	guide := b.BootstrapGuide(ctx, u1.ID, childRes.Snapshot.SessionID)
	if guide.ActiveSession == nil || guide.ActiveSession.ID != childRes.Snapshot.SessionID {
		t.Fatalf("expected active session in bootstrap guide, got %+v", guide.ActiveSession)
	}
	if len(guide.Features) == 0 || len(guide.Limitations) == 0 || len(guide.DeploymentCheckSteps) == 0 || len(guide.OnboardingFlow) == 0 || len(guide.SafeToolCalls) != 12 || len(guide.NextIdeas) == 0 {
		t.Fatalf("unexpected bootstrap guide payload: %+v", guide)
	}
	if !strings.Contains(strings.ToLower(strings.Join(guide.Limitations, "\n")), "single reply") {
		t.Fatalf("expected multi-turn limitation in bootstrap guide: %+v", guide.Limitations)
	}
	if !guide.QuickStatus.SandboxAvailable || !guide.QuickStatus.HasActiveSession {
		t.Fatalf("unexpected quick status: %+v", guide.QuickStatus)
	}
	if !strings.Contains(guide.AssistantInstructions, "Never expose internal MCP tool names") {
		t.Fatalf("expected assistant instructions to hide internal tool names from user-facing onboarding: %q", guide.AssistantInstructions)
	}
	if !strings.Contains(strings.ToLower(guide.PermissionPrompt), "permission") {
		t.Fatalf("unexpected permission prompt: %q", guide.PermissionPrompt)
	}
}

func TestSessionTitleRequired(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "title.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	u1, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	b := New(st, &mockSandbox{}, Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})

	if _, err := b.InitWorkspace(ctx, u1, "sandbox", "", "  ", ""); err == nil || !strings.Contains(err.Error(), "title is required") {
		t.Fatalf("expected title error, got %v", err)
	}
	res, err := b.InitWorkspace(ctx, u1, "sandbox", "", "Fix login redirect", "")
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	sess, _ := st.GetSessionForUser(ctx, res.Snapshot.SessionID, u1.ID)
	if sess.Title != "Fix login redirect" {
		t.Fatalf("expected persisted title, got %q", sess.Title)
	}
}

func TestSubtaskHandoffResponse(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "subtask.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	u1, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	rt := &mockSandbox{}
	b := New(st, rt, Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})

	parentRes, _ := b.InitWorkspace(ctx, u1, "sandbox", "", "Parent", "")
	parentID := parentRes.Snapshot.SessionID
	card, err := b.CreateHandoff(ctx, u1.ID, protocol.CreateHandoffParams{
		SessionID: parentID, Title: "Write tests", Summary: "s", Instructions: "Add tests.", ExpectResponse: true,
	})
	if err != nil {
		t.Fatalf("create handoff: %v", err)
	}

	childRes, err := b.InitWorkspace(ctx, u1, "", "", "", card.ID)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	childID := childRes.Snapshot.SessionID
	if childRes.Snapshot.Handoff.Respond == "" || !b.IsActiveSessionForUser(ctx, u1.ID, parentID) {
		t.Fatalf("subtask should get respond instructions and keep the parent running")
	}
	child, _ := st.GetSessionForUser(ctx, childID, u1.ID)
	parent, _ := st.GetSessionForUser(ctx, parentID, u1.ID)
	if child.ContainerID != parent.ContainerID {
		t.Fatalf("expected child to share the parent's container: %q vs %q", child.ContainerID, parent.ContainerID)
	}
	// Pasting the prompt again moves the handoff to the new chat and ends the first claimer.
	again, err := b.InitWorkspace(ctx, u1, "", "", "", card.ID)
	if err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	if b.IsActiveSessionForUser(ctx, u1.ID, childID) {
		t.Fatalf("first claimer should end when the handoff moves")
	}
	childID = again.Snapshot.SessionID

	out, err := b.CreateFile(ctx, u1.ID, protocol.CreateFileParams{SessionID: childID, Path: "HANDOFF-RESPONSE.md", Content: "All tests pass."})
	if err != nil || !strings.Contains(out, "delivered") {
		t.Fatalf("expected delivery, got out=%q err=%v", out, err)
	}
	if _, wrote := rt.files["HANDOFF-RESPONSE.md"]; wrote {
		t.Fatalf("response file must not be written to the workspace")
	}
	if b.IsActiveSessionForUser(ctx, u1.ID, childID) {
		t.Fatalf("subtask session should end after responding")
	}
	if len(rt.removed) != 0 {
		t.Fatalf("shared container must survive while the parent is active, removed=%v", rt.removed)
	}
	pending := b.events.Peek(parentID)
	if len(pending) != 1 || pending[0].Kind != "handoff_response" || pending[0].Body != "All tests pass." {
		t.Fatalf("expected handoff_response event on parent, got %+v", pending)
	}
	if _, err := b.InitWorkspace(ctx, u1, "", "", "", card.ID); err == nil {
		t.Fatalf("expected claim of an answered handoff to fail")
	}
}

func TestWorkspaceSlug(t *testing.T) {
	for in, want := range map[string]string{
		"my-project":             "my-project",
		"/workspace/my-project":  "my-project",
		"/workspace":             "",
		"My Project!":            "my-project",
		"  Fix login redirect  ": "fix-login-redirect",
		"../etc":                 "etc",
	} {
		if got := workspaceSlug(in); got != want {
			t.Errorf("workspaceSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSandboxSleepWakeAndExpiry(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "sleep.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	u1, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	rt := &mockSandbox{}
	b := New(st, rt, Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})

	res, err := b.InitWorkspace(ctx, u1, "sandbox", "", "Fix login redirect", "")
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	if rt.lastSpawnOpts.Workspace != "fix-login-redirect" {
		t.Fatalf("expected workspace named after the title, got %q", rt.lastSpawnOpts.Workspace)
	}
	sid := res.Snapshot.SessionID

	_ = st.UpdateSessionState(ctx, sid, "sleeping")
	if _, err := b.RunCommand(ctx, u1.ID, protocol.RunCommandParams{SessionID: sid, Command: "ls"}); err != nil {
		t.Fatalf("tool call should wake a sleeping session: %v", err)
	}
	if !b.IsActiveSessionForUser(ctx, u1.ID, sid) || rt.lastSpawnOpts.Workspace != "fix-login-redirect" {
		t.Fatalf("expected session active on the same workspace after waking")
	}
	if ev := b.events.Peek(sid); len(ev) == 0 || ev[0].Kind != "sandbox_woke" {
		t.Fatalf("expected a sandbox_woke event, got %+v", ev)
	}

	_ = st.UpdateSessionState(ctx, sid, "reaped")
	if _, err := b.RunCommand(ctx, u1.ID, protocol.RunCommandParams{SessionID: sid, Command: "ls"}); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expiry error, got %v", err)
	}
}

func TestHostVersionComparisonAndGate(t *testing.T) {
	tests := []struct {
		hostVer string
		minVer  string
		want    bool
	}{
		{"", "v0.2.0", false},
		{"dev", "v0.2.0", true},
		{"v0.2.0", "v0.2.0", true},
		{"0.2.0", "v0.2.0", true},
		{"v0.2.1", "v0.2.0", true},
		{"v1.0.0", "v0.9.9", true},
		{"v0.1.9", "v0.2.0", false},
		{"v0.2.0-rc1", "v0.2.0", false},
		{"v0.2.0-rc2", "v0.2.0-rc1", true},
		{"v0.2.0-3-gabcdef", "v0.2.0", true},
		{"v0.2.0-dirty", "v0.2.0", true},
		{"v0.1.9-dirty", "v0.2.0", false},
		{"not-a-version", "v0.2.0", false},
	}
	for _, tc := range tests {
		if got := hostVersionAtLeast(tc.hostVer, tc.minVer); got != tc.want {
			t.Errorf("hostVersionAtLeast(%q, %q) = %v, want %v", tc.hostVer, tc.minVer, got, tc.want)
		}
	}

	b := &Broker{}
	b.hosts = NewHostHub(b)
	b.hosts.conns["h-old"] = &hostConn{hostID: "h-old", version: "v0.1.0"}
	b.hosts.conns["h-new"] = &hostConn{hostID: "h-new", version: "v0.3.0"}
	b.hosts.conns["h-dev"] = &hostConn{hostID: "h-dev", version: "dev"}
	b.hosts.conns["h-empty"] = &hostConn{hostID: "h-empty", version: ""}

	if err := b.requireHostMinVersion("h-new", "v0.2.0", "search_files"); err != nil {
		t.Fatalf("expected h-new allowed, got %v", err)
	}
	if err := b.requireHostMinVersion("h-dev", "v0.2.0", "search_files"); err != nil {
		t.Fatalf("expected h-dev allowed, got %v", err)
	}
	if err := b.requireHostMinVersion("h-old", "v0.2.0", "search_files"); err == nil || !strings.Contains(err.Error(), "v0.1.0") || !strings.Contains(err.Error(), "update tether-host") {
		t.Fatalf("expected actionable version error for h-old, got %v", err)
	}
	if err := b.requireHostMinVersion("h-empty", "v0.2.0", "search_files"); err == nil || !strings.Contains(err.Error(), "did not report a version") {
		t.Fatalf("expected missing-version error for h-empty, got %v", err)
	}
	if err := b.requireHostMinVersion("h-unknown", "v0.2.0", "search_files"); err == nil || !strings.Contains(err.Error(), "did not report a version") {
		t.Fatalf("expected missing-version error for offline host, got %v", err)
	}

	// Verify host tool version gates reject v0.1.0 for 0.2.0 features.
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "vergate.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	u1, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	_ = st.UpsertHost(ctx, store.Host{ID: "h-old", UserID: u1.ID, Name: "old-host", PublicKey: "pk", Status: "approved", OS: "linux", DefaultWorkspace: "/tmp"})
	now := time.Now().UTC()
	_ = st.CreateSession(ctx, protocol.SessionInfo{
		ID: "sess-host-old", UserID: u1.ID, Target: "h-old", TargetKind: protocol.TargetHost,
		Workspace: "/tmp", State: "active", CreatedAt: now, LastActiveAt: now,
	})

	b2 := New(st, nil, Config{})
	b2.hosts.conns["h-old"] = &hostConn{hostID: "h-old", userID: u1.ID, version: "v0.1.0", closed: make(chan struct{})}

	if _, _, err := b2.ViewFile(ctx, u1.ID, protocol.ViewFileParams{SessionID: "sess-host-old", Path: "a.txt", StartLine: -10}); err == nil || !strings.Contains(err.Error(), "view_file start_line<0") {
		t.Fatalf("expected view_file start_line<0 version gate error, got %v", err)
	}
	if _, err := b2.EditFile(ctx, u1.ID, protocol.EditFileParams{SessionID: "sess-host-old", Path: "a.txt", Edits: []protocol.EditHunk{{OldText: "a", NewText: "b"}}}); err == nil || !strings.Contains(err.Error(), "edit_file edits") {
		t.Fatalf("expected edit_file edits version gate error, got %v", err)
	}
	if _, err := b2.ManageTask(ctx, u1.ID, protocol.ManageTaskParams{SessionID: "sess-host-old", Action: "poll", TaskID: "t1", WaitMs: 1000}); err == nil || !strings.Contains(err.Error(), "manage_task wait_ms") {
		t.Fatalf("expected manage_task wait_ms version gate error, got %v", err)
	}
}
