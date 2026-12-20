package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/auth"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/store"
)

func TestEventHubWaitAndDrain(t *testing.T) {
	hub := NewEventHub()

	// 1. Timeout when no events arrive.
	start := time.Now()
	evs, timedOut := hub.WaitAndDrain(context.Background(), "s1", 40*time.Millisecond, 10*time.Millisecond)
	if !timedOut || len(evs) != 0 {
		t.Fatalf("expected timeout with 0 events, got timedOut=%v len=%d", timedOut, len(evs))
	}
	if time.Since(start) < 30*time.Millisecond {
		t.Fatalf("returned too early on timeout")
	}

	// 2. Broadcast wake + coalescing bursty arrivals.
	go func() {
		time.Sleep(25 * time.Millisecond)
		hub.Enqueue(protocol.SessionEvent{SessionID: "s1", UserID: "u1", Kind: "user_note", Title: "first"})
		time.Sleep(15 * time.Millisecond)
		hub.Enqueue(protocol.SessionEvent{SessionID: "s1", UserID: "u1", Kind: "user_note", Title: "second"})
	}()
	evs, timedOut = hub.WaitAndDrain(context.Background(), "s1", 500*time.Millisecond, 60*time.Millisecond)
	if timedOut || len(evs) != 2 {
		t.Fatalf("expected 2 coalesced events without timeout, got timedOut=%v len=%d", timedOut, len(evs))
	}

	// 3. Parallel piggyback drain race: waiter loops until deadline or next event.
	go func() {
		time.Sleep(20 * time.Millisecond)
		hub.Enqueue(protocol.SessionEvent{SessionID: "s2", UserID: "u1", Kind: "user_note", Title: "stolen"})
		// Simulate another tool call immediately draining via piggyback before waiter runs.
		_ = hub.Drain("s2")
		time.Sleep(30 * time.Millisecond)
		hub.Enqueue(protocol.SessionEvent{SessionID: "s2", UserID: "u1", Kind: "user_note", Title: "real"})
	}()
	evs, timedOut = hub.WaitAndDrain(context.Background(), "s2", 400*time.Millisecond, 15*time.Millisecond)
	if timedOut || len(evs) == 0 {
		t.Fatalf("expected waiter to recover after piggyback race, got timedOut=%v len=%d", timedOut, len(evs))
	}

	// 4. Context cancel does not lose queued events.
	hub.Enqueue(protocol.SessionEvent{SessionID: "s3", UserID: "u1", Kind: "user_note", Title: "keep-me"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	evs, _ = hub.WaitAndDrain(ctx, "s3", 100*time.Millisecond, 10*time.Millisecond)
	if len(evs) != 0 {
		t.Fatalf("expected 0 events on canceled ctx, got %d", len(evs))
	}
	if remaining := hub.Drain("s3"); len(remaining) != 1 || remaining[0].Title != "keep-me" {
		t.Fatalf("expected event preserved after ctx cancel, got %+v", remaining)
	}
}

func TestBrokerCheckEventsLongPollAndIdleAlertSuppression(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "poll.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	b := New(st, &mockSandbox{}, Config{})
	initRes, err := b.InitWorkspace(ctx, u, "sandbox", "my-proj", "Long poll test", "")
	if err != nil {
		t.Fatal(err)
	}
	sid := initRes.Snapshot.SessionID

	ch, unsub := b.Events().Subscribe(u.ID)
	defer unsub()

	b.Events().BeginToolCall(sid)
	go func() {
		time.Sleep(30 * time.Millisecond)
		_, _ = b.AddUserNote(ctx, u.ID, sid, "reply from composer")
	}()
	raw, err := b.CheckEvents(ctx, u.ID, protocol.CheckEventsParams{SessionID: sid, WaitMs: 500, IdleMs: 20})
	b.Events().EndToolCall(sid)
	if err != nil {
		t.Fatalf("CheckEvents: %v", err)
	}
	var resp struct {
		Count    int                     `json:"count"`
		WaitedMs int64                   `json:"waited_ms"`
		TimedOut bool                    `json:"timed_out"`
		Events   []protocol.SessionEvent `json:"events"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Count != 1 || resp.TimedOut || resp.Events[0].Body != "reply from composer" {
		t.Fatalf("unexpected check_events response: %+v", resp)
	}

	// Ensure no idle_alert fired while check_events was in-flight and drained the note.
	drainDone := false
	for !drainDone {
		select {
		case ev := <-ch:
			if ev.Type == "idle_alert" {
				t.Fatalf("unexpected idle_alert while check_events was in-flight")
			}
		default:
			drainDone = true
		}
	}
}

func TestBrokerPlanStepsAndHandoffCarryover(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	b := New(st, &mockSandbox{}, Config{})
	initRes, err := b.InitWorkspace(ctx, u, "sandbox", "demo", "Plan test", "")
	if err != nil {
		t.Fatal(err)
	}
	sid := initRes.Snapshot.SessionID

	// Reject empty message AND empty steps.
	if _, err := b.NotifyUser(ctx, u.ID, protocol.NotifyUserParams{SessionID: sid}); err == nil {
		t.Fatal("expected error when both message and steps are empty")
	}

	// Reject invalid status.
	if _, err := b.NotifyUser(ctx, u.ID, protocol.NotifyUserParams{
		SessionID: sid,
		Steps:     []protocol.PlanStep{{Title: "Step 1", Status: "failed"}},
	}); err == nil {
		t.Fatal("expected error for invalid step status")
	}

	// Silent steps-only update succeeds and is derived by GetSessionTimeline.
	steps := []protocol.PlanStep{
		{Title: "Inspect code", Status: "done"},
		{Title: "Write fix", Status: "in_progress"},
		{Title: "Run tests", Status: "pending"},
	}
	notif, err := b.NotifyUser(ctx, u.ID, protocol.NotifyUserParams{SessionID: sid, Steps: steps})
	if err != nil {
		t.Fatalf("silent steps update failed: %v", err)
	}
	if len(notif.Steps) != 3 {
		t.Fatalf("expected 3 steps on notif, got %+v", notif.Steps)
	}
	argsJSON, _ := json.Marshal(protocol.NotifyUserParams{SessionID: sid, Steps: steps})
	b.RecordToolCall(ctx, protocol.ToolCallLog{
		SessionID: sid, UserID: u.ID, ToolName: "notify_user", Arguments: string(argsJSON), Output: "{}",
	})

	tl, err := b.GetSessionTimeline(ctx, u.ID, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.Plan) != 3 || tl.Plan[1].Title != "Write fix" || tl.Plan[1].Status != "in_progress" {
		t.Fatalf("unexpected derived timeline plan: %+v", tl.Plan)
	}

	// Handoff carries parent plan into HandoffBrief and child timeline fallback.
	hof, err := b.CreateHandoff(ctx, u.ID, protocol.CreateHandoffParams{
		SessionID: sid, Title: "Continue fix", Summary: "Halfway", Instructions: "Finish tests",
	})
	if err != nil {
		t.Fatal(err)
	}
	childRes, err := b.InitWorkspace(ctx, u, "", "", "", hof.ID)
	if err != nil {
		t.Fatal(err)
	}
	if childRes.Snapshot.Handoff == nil || len(childRes.Snapshot.Handoff.Steps) != 3 {
		t.Fatalf("expected handoff brief to carry 3 steps, got %+v", childRes.Snapshot.Handoff)
	}
	childTL, err := b.GetSessionTimeline(ctx, u.ID, childRes.Snapshot.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(childTL.Plan) != 3 {
		t.Fatalf("expected child timeline to fall back to parent plan, got %+v", childTL.Plan)
	}
}

func TestBrokerBaselinesRevertAndMCPTokenRejection(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "revert.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	authSrv, err := auth.NewServer(ctx, st, auth.Config{PublicURL: "https://tether.test"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	mcpTok, err := authSrv.MintAccessToken(u, "mcp")
	if err != nil {
		t.Fatal(err)
	}

	ms := &mockSandbox{files: map[string]string{"app.go": "v0"}}
	b := New(st, ms, Config{})
	mux := http.NewServeMux()
	b.RegisterAPIRoutes(mux, authSrv)

	initRes, err := b.InitWorkspace(ctx, u, "sandbox", "my-repo", "Revert test", "")
	if err != nil {
		t.Fatal(err)
	}
	if ms.lastSnapshotName != "my-repo" {
		t.Fatalf("expected Snapshot to receive workspaceName='my-repo', got %q", ms.lastSnapshotName)
	}
	sid := initRes.Snapshot.SessionID

	if _, err := b.EditFile(ctx, u.ID, protocol.EditFileParams{SessionID: sid, Path: "app.go", OldText: "v0", NewText: "v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.EditFile(ctx, u.ID, protocol.EditFileParams{SessionID: sid, Path: "app.go", OldText: "v1", NewText: "v2"}); err != nil {
		t.Fatal(err)
	}

	// Timeline exposes baseline metadata without content.
	tl, err := b.GetSessionTimeline(ctx, u.ID, sid)
	if err != nil || len(tl.Baselines) != 1 || tl.Baselines[0].Path != "app.go" || !tl.Baselines[0].Existed {
		t.Fatalf("unexpected timeline baselines: %+v err=%v", tl.Baselines, err)
	}

	// MCP bearer token must be rejected with 403 Forbidden.
	req := httptest.NewRequest(http.MethodPost, "/api/sessions/"+sid+"/files/revert", bytes.NewBufferString(`{"path":"app.go"}`))
	req.Header.Set("Authorization", "Bearer "+mcpTok)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for MCP token revert, got %d: %s", rec.Code, rec.Body.String())
	}

	// Conflict returns ErrFileConflict and 409 via HTTP API.
	ms.revertErr = errors.New("conflict: modified externally")
	if _, err := b.RevertSessionFile(ctx, u.ID, sid, "app.go", false); !errors.Is(err, ErrFileConflict) {
		t.Fatalf("expected ErrFileConflict, got %v", err)
	}

	// Successful revert restores v0 and enqueues file_reverted event.
	ms.revertErr = nil
	res, err := b.RevertSessionFile(ctx, u.ID, sid, "app.go", true)
	if err != nil {
		t.Fatalf("RevertSessionFile: %v", err)
	}
	if res.Action != "restored" || ms.files["app.go"] != "v0" {
		t.Fatalf("unexpected revert outcome: res=%+v file=%q", res, ms.files["app.go"])
	}
	if ms.lastRevert == nil || ms.lastRevert.ExpectedSHA256 != "sha-v2" {
		t.Fatalf("expected last_after_sha256='sha-v2', got %+v", ms.lastRevert)
	}
	evs := b.Events().Drain(sid)
	if len(evs) != 1 || evs[0].Kind != "file_reverted" {
		t.Fatalf("expected file_reverted event, got %+v", evs)
	}

	// Closing session purges baselines.
	if _, err := b.CloseSession(ctx, u.ID, sid); err != nil {
		t.Fatal(err)
	}
	if meta, err := st.ListFileBaselineMeta(ctx, u.ID, sid); err != nil || len(meta) != 0 {
		t.Fatalf("expected baselines purged on close, got %+v err=%v", meta, err)
	}
}

func TestBrokerDefaultConfigHostAutoSelectionAndRevokeFallback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "defhost.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	t1 := time.Now().UTC().Add(-2 * time.Minute)
	t2 := time.Now().UTC().Add(-1 * time.Minute)
	_ = st.UpsertHost(ctx, store.Host{ID: "host-1", UserID: u.ID, Name: "laptop", PublicKey: "pk1", Status: "pending", LastSeen: &t1})
	_ = st.UpsertHost(ctx, store.Host{ID: "host-2", UserID: u.ID, Name: "desktop", PublicKey: "pk2", Status: "pending", LastSeen: &t2})

	b := New(st, nil, Config{})

	// SetDefaultConfigHost rejects pending host.
	if err := b.SetDefaultConfigHost(ctx, u.ID, "host-1"); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("expected error selecting pending host, got %v", err)
	}

	// Approving first host auto-sets DefaultConfigHostID.
	if err := b.ApproveHost(ctx, u.ID, "host-1"); err != nil {
		t.Fatal(err)
	}
	gotU, _ := st.GetUserByID(ctx, u.ID)
	if gotU.DefaultConfigHostID != "host-1" {
		t.Fatalf("expected first approved host to become default_config_host_id, got %q", gotU.DefaultConfigHostID)
	}

	// Approving second host preserves existing DefaultConfigHostID.
	if err := b.ApproveHost(ctx, u.ID, "host-2"); err != nil {
		t.Fatal(err)
	}
	gotU, _ = st.GetUserByID(ctx, u.ID)
	if gotU.DefaultConfigHostID != "host-1" {
		t.Fatalf("expected second approve to preserve host-1, got %q", gotU.DefaultConfigHostID)
	}

	// Revoking host-1 falls back to remaining approved host-2.
	if err := b.RevokeHost(ctx, u.ID, "host-1"); err != nil {
		t.Fatal(err)
	}
	gotU, _ = st.GetUserByID(ctx, u.ID)
	if gotU.DefaultConfigHostID != "host-2" {
		t.Fatalf("expected fallback to host-2, got %q", gotU.DefaultConfigHostID)
	}

	// SetDefaultConfigHost rejects revoked host.
	if err := b.SetDefaultConfigHost(ctx, u.ID, "host-1"); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("expected error selecting revoked host, got %v", err)
	}

	// Revoking last approved host clears DefaultConfigHostID to "".
	if err := b.RevokeHost(ctx, u.ID, "host-2"); err != nil {
		t.Fatal(err)
	}
	gotU, _ = st.GetUserByID(ctx, u.ID)
	if gotU.DefaultConfigHostID != "" {
		t.Fatalf("expected empty default_config_host_id when no approved hosts remain, got %q", gotU.DefaultConfigHostID)
	}
}

func TestBrokerHostV030VersionGates(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "v030.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	_ = st.UpsertHost(ctx, store.Host{ID: "h-022", UserID: u.ID, Name: "old", PublicKey: "pk", Status: "approved"})
	now := time.Now().UTC()
	_ = st.CreateSession(ctx, protocol.SessionInfo{
		ID: "s-022", UserID: u.ID, Target: "h-022", TargetKind: protocol.TargetHost,
		Workspace: "/tmp", State: "active", CreatedAt: now, LastActiveAt: now,
	})
	_, _, _ = st.UpsertFileBaseline(ctx, store.FileBaseline{
		SessionID: "s-022", Path: "a.txt", UserID: u.ID, Existed: true, Content: []byte("hi"), Mode: 0o644,
	})

	b := New(st, nil, Config{})
	b.hosts.conns["h-022"] = &hostConn{hostID: "h-022", userID: u.ID, version: "v0.2.2", closed: make(chan struct{})}

	if _, err := b.SearchFiles(ctx, u.ID, protocol.SearchFilesParams{SessionID: "s-022", Pattern: "foo"}); err == nil || !strings.Contains(err.Error(), "0.3.0") {
		t.Fatalf("expected 0.3.0 gate for search_files, got %v", err)
	}
	if _, err := b.EditFile(ctx, u.ID, protocol.EditFileParams{SessionID: "s-022", Path: "a.txt", Delete: true}); err == nil || !strings.Contains(err.Error(), "0.3.0") {
		t.Fatalf("expected 0.3.0 gate for edit_file delete, got %v", err)
	}
	if _, err := b.EditFile(ctx, u.ID, protocol.EditFileParams{SessionID: "s-022", Path: "a.txt", MoveTo: "b.txt"}); err == nil || !strings.Contains(err.Error(), "0.3.0") {
		t.Fatalf("expected 0.3.0 gate for edit_file move_to, got %v", err)
	}
	if _, err := b.EditFile(ctx, u.ID, protocol.EditFileParams{
		SessionID: "s-022",
		Files:     []protocol.EditFileParams{{Path: "a.txt", OldText: "a", NewText: "b"}},
	}); err == nil || !strings.Contains(err.Error(), "0.3.0") {
		t.Fatalf("expected 0.3.0 gate for edit_file files batch, got %v", err)
	}
	if _, err := b.RevertSessionFile(ctx, u.ID, "s-022", "a.txt", false); err == nil || !strings.Contains(err.Error(), "0.3.0") {
		t.Fatalf("expected 0.3.0 gate for revert_file, got %v", err)
	}
}

func TestBrokerAuditRegressions(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	ms := &mockSandbox{files: map[string]string{"dst.go": "moved-body"}}
	b := New(st, ms, Config{})
	initRes, err := b.InitWorkspace(ctx, u, "sandbox", "audit-proj", "Audit regressions", "")
	if err != nil {
		t.Fatal(err)
	}
	sid := initRes.Snapshot.SessionID

	// 1. Silent steps-only notify_user rejects blocked_on_user=true and level="done".
	steps := []protocol.PlanStep{{Title: "Step 1", Status: "in_progress"}}
	if _, err := b.NotifyUser(ctx, u.ID, protocol.NotifyUserParams{SessionID: sid, Steps: steps, BlockedOnUser: true}); err == nil {
		t.Fatal("expected error for silent notify_user with blocked_on_user=true")
	}
	if _, err := b.NotifyUser(ctx, u.ID, protocol.NotifyUserParams{SessionID: sid, Steps: steps, Level: "done"}); err == nil {
		t.Fatal("expected error for silent notify_user with level=done")
	}

	// 2. Clear() immediately terminates active WaitAndDrain.
	hub := NewEventHub()
	done := make(chan struct{})
	go func() {
		defer close(done)
		evs, timedOut := hub.WaitAndDrain(context.Background(), "s-close", 5*time.Second, 10*time.Millisecond)
		if timedOut || len(evs) != 0 {
			t.Errorf("expected immediate non-timeout return on Clear, got timedOut=%v len=%d", timedOut, len(evs))
		}
	}()
	time.Sleep(25 * time.Millisecond)
	hub.Clear("s-close")
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("WaitAndDrain did not exit promptly after Clear()")
	}

	// 3. Skipped first-write tombstone blocks subsequent small writes from creating a baseline.
	sess, _ := st.GetSessionForUser(ctx, sid, u.ID)
	b.recordFileBaselines(ctx, u.ID, sess, []protocol.FileChangeBaseline{
		{Path: "big.bin", Existed: true, Skipped: true, AfterSHA256: "sha1"},
	})
	b.recordFileBaselines(ctx, u.ID, sess, []protocol.FileChangeBaseline{
		{Path: "big.bin", Existed: true, Content: []byte("small"), Mode: 0o644, AfterSHA256: "sha2"},
	})
	if _, err := st.GetFileBaseline(ctx, u.ID, sid, "big.bin"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected skipped tombstone to remain non-revertable, got err=%v", err)
	}

	// 4. Linked move destination revert restores source first and deletes destination.
	b.recordFileBaselines(ctx, u.ID, sess, []protocol.FileChangeBaseline{
		{Path: "src.go", Existed: true, Content: []byte("moved-body"), Mode: 0o644, AfterSHA256: ""},
		{Path: "dst.go", Existed: false, LinkedPath: "src.go", AfterSHA256: "sha-dst"},
	})
	if _, err := b.RevertSessionFile(ctx, u.ID, sid, "dst.go", true); err != nil {
		t.Fatalf("RevertSessionFile on linked move dst failed: %v", err)
	}
	if ms.files["src.go"] != "moved-body" {
		t.Fatalf("expected src.go restored, got %q", ms.files["src.go"])
	}
	if _, exists := ms.files["dst.go"]; exists {
		t.Fatalf("expected dst.go deleted after move revert")
	}
}
