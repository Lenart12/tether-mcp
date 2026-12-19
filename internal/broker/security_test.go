package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/auth"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/safety"
	"github.com/Lenart12/tether-mcp/internal/store"
)

func TestWorkspaceSymlinkEscapeAndCrossUserConfigGuards(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "tether.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u1, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	u2, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u2", GoogleSub: "s2", Email: "u2@test"})

	_ = st.UpsertHost(ctx, store.Host{
		ID: "host_u2_1234", UserID: u2.ID, Name: "u2-box", PublicKey: "pk2",
		Status: "approved", OS: "linux", DefaultWorkspace: "/tmp",
	})
	_ = st.UpsertHost(ctx, store.Host{
		ID: "host_u1_1234", UserID: u1.ID, Name: "u1-box", PublicKey: "pk1",
		Status: "approved", OS: "linux", DefaultWorkspace: "/tmp",
	})

	b := New(st, &mockSandbox{}, Config{DefaultWorkspace: "/workspace", IdleTTL: 15 * time.Minute, DataDir: dataDir})

	// 1. Symlink escape inside persistent workspace must be blocked across all broker workspace APIs.
	secretFile := filepath.Join(dataDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("TOP-SECRET-KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(dataDir, "workspaces", u1.ID, "my-ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "ok.txt"), []byte("safe content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretFile, filepath.Join(wsDir, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dataDir, filepath.Join(wsDir, "leakdir")); err != nil {
		t.Fatal(err)
	}

	if _, err := b.ResolveWorkspaceFile(u1.ID, "my-ws", "leak.txt"); err == nil {
		t.Fatalf("expected ResolveWorkspaceFile to reject symlink escaping workspace")
	}
	if f, _, cleanup, err := b.OpenWorkspaceFile(u1.ID, "my-ws", "leak.txt"); err == nil {
		cleanup()
		_ = f
		t.Fatalf("expected OpenWorkspaceFile to reject symlink escaping workspace")
	}
	if _, err := b.ListWorkspaceFiles(u1.ID, "my-ws", "leakdir"); err == nil {
		t.Fatalf("expected ListWorkspaceFiles to reject symlink directory escaping workspace")
	}
	// Legitimate file still opens cleanly.
	f, info, cleanup, err := b.OpenWorkspaceFile(u1.ID, "my-ws", "ok.txt")
	if err != nil || info.Name() != "ok.txt" {
		t.Fatalf("expected ok.txt to open cleanly: err=%v", err)
	}
	_ = f
	cleanup()

	// Closed persistent sandbox session ReadSessionFile must also reject symlink escape.
	now := time.Now().UTC()
	if err := st.CreateSession(ctx, protocol.SessionInfo{
		ID: "sess_closed_ws", UserID: u1.ID, Target: "sandbox", TargetKind: protocol.TargetSandbox,
		Workspace: "/workspace", WorkspaceName: "my-ws", Persistent: true, State: "closed",
		CreatedAt: now, LastActiveAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReadSessionFile(ctx, u1.ID, "sess_closed_ws", "leak.txt"); err == nil {
		t.Fatalf("expected ReadSessionFile to reject symlink escape")
	}

	// 2. Cross-user & traversal default_config_host_id must be rejected.
	if err := b.SetDefaultConfigHost(ctx, u1.ID, "../u2/host_u2_1234"); err == nil {
		t.Fatalf("expected traversal default_config_host_id to be rejected")
	}
	if err := b.SetDefaultConfigHost(ctx, u1.ID, "host_u2_1234"); err == nil {
		t.Fatalf("expected another user's host_id to be rejected")
	}
	if err := b.SetDefaultConfigHost(ctx, u1.ID, "host_u1_1234"); err != nil {
		t.Fatalf("expected own host_id to succeed, got %v", err)
	}

	// 2b. Cross-user & traversal last_selection target must be rejected; own host & sandbox merge cleanly.
	if _, err := b.SetLastSelection(ctx, u1.ID, "../u2/host_u2_1234", nil); err == nil {
		t.Fatalf("expected traversal last_selection target to be rejected")
	}
	if _, err := b.SetLastSelection(ctx, u1.ID, "host_u2_1234", nil); err == nil {
		t.Fatalf("expected another user's host in last_selection to be rejected")
	}
	wsHost := "/home/u1/proj"
	sel, err := b.SetLastSelection(ctx, u1.ID, "host_u1_1234", &wsHost)
	if err != nil || sel.Target != "host_u1_1234" || sel.Workspaces["host_u1_1234"] != wsHost {
		t.Fatalf("expected own host last_selection to succeed, got %+v err=%v", sel, err)
	}
	wsSandbox := "my-sandbox"
	sel, err = b.SetLastSelection(ctx, u1.ID, "sandbox", &wsSandbox)
	if err != nil || sel.Target != "sandbox" || sel.Workspaces["sandbox"] != wsSandbox || sel.Workspaces["host_u1_1234"] != wsHost {
		t.Fatalf("expected sandbox last_selection to preserve host workspace, got %+v err=%v", sel, err)
	}
	sel, err = b.SetLastSelection(ctx, u1.ID, "host_u1_1234", nil)
	if err != nil || sel.Target != "host_u1_1234" || sel.Workspaces["host_u1_1234"] != wsHost || sel.Workspaces["sandbox"] != wsSandbox {
		t.Fatalf("expected target-only update to preserve workspaces, got %+v err=%v", sel, err)
	}

	// 3. applyConfigSync rejects traversal host_id.
	if err := b.Hosts().applyConfigSync(u1.ID, "../u2/host_u2_1234", protocol.ConfigSyncPayload{
		Bundle: "gemini-rules",
		Files:  []protocol.ConfigSyncFile{{RelPath: "a.md", Content: []byte("hi")}},
	}); err == nil {
		t.Fatalf("expected applyConfigSync to reject traversal host_id")
	}
}

func newApprovalTestBroker(t *testing.T, waitTimeout time.Duration) (*Broker, *store.Store, *store.User, *store.User, string) {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "tether.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u1, err := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "s1", Email: "u1@test"})
	if err != nil {
		t.Fatalf("upsert u1: %v", err)
	}
	u2, err := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u2", GoogleSub: "s2", Email: "u2@test"})
	if err != nil {
		t.Fatalf("upsert u2: %v", err)
	}

	b := New(st, &mockSandbox{}, Config{DefaultWorkspace: "/workspace", IdleTTL: 15 * time.Minute, DataDir: dataDir})
	b.approvalWaitTimeout = waitTimeout

	res, err := b.InitWorkspace(ctx, u1, "sandbox", "scratch", "Approval test", "")
	if err != nil {
		t.Fatalf("init workspace: %v", err)
	}
	return b, st, u1, u2, res.Snapshot.SessionID
}

func TestCommandApprovalWaitInCallApprove(t *testing.T) {
	b, _, u1, _, sessID := newApprovalTestBroker(t, 2*time.Second)

	sseCh, unsub := b.Events().Subscribe(u1.ID)
	defer unsub()

	type runRes struct {
		out string
		err error
	}
	done := make(chan runRes, 1)
	go func() {
		out, err := b.RunCommand(context.Background(), u1.ID, protocol.RunCommandParams{
			SessionID: sessID,
			Command:   "rm -rf /",
		})
		done <- runRes{out: out, err: err}
	}()

	var approvalID string
	deadline := time.After(time.Second)
	for approvalID == "" {
		select {
		case ev := <-sseCh:
			if ev.Type == "approval_requested" {
				rec, ok := ev.Payload.(*safety.PendingApproval)
				if !ok || rec == nil {
					t.Fatalf("expected *safety.PendingApproval payload, got %T", ev.Payload)
				}
				approvalID = rec.ID
			}
		case <-deadline:
			t.Fatal("timed out waiting for approval_requested SSE event")
		}
	}

	if _, err := b.Approvals().Approve(u1.ID, approvalID); err != nil {
		t.Fatalf("approve: %v", err)
	}

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("expected command to execute after approval, got err=%v", res.err)
		}
		if !strings.Contains(res.out, "rm -rf /") {
			t.Fatalf("unexpected command output: %q", res.out)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for RunCommand to finish after approval")
	}
}

func TestCommandApprovalTimeoutAndSingleUseRetry(t *testing.T) {
	b, _, u1, _, sessID := newApprovalTestBroker(t, 50*time.Millisecond)
	cmd := "rm -rf /"

	// 1. First call times out and returns approval ID + reason.
	_, err := b.RunCommand(context.Background(), u1.ID, protocol.RunCommandParams{
		SessionID: sessID,
		Command:   cmd,
	})
	if err == nil || !strings.Contains(err.Error(), "command requires approval in Tether") {
		t.Fatalf("expected timeout approval error, got %v", err)
	}

	pending := b.Approvals().ListPending(u1.ID)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending approval, got %d", len(pending))
	}
	if !strings.Contains(err.Error(), "id="+pending[0].ID) {
		t.Fatalf("expected error to contain approval id %s, got %q", pending[0].ID, err.Error())
	}

	// 2. User approves after timeout.
	if _, err := b.Approvals().Approve(u1.ID, pending[0].ID); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// 3. Single identical retry succeeds immediately.
	out, err := b.RunCommand(context.Background(), u1.ID, protocol.RunCommandParams{
		SessionID: sessID,
		Command:   cmd,
	})
	if err != nil {
		t.Fatalf("expected approved retry to succeed, got %v", err)
	}
	if !strings.Contains(out, cmd) {
		t.Fatalf("unexpected retry output: %q", out)
	}

	// 4. Second identical retry must be blocked again (single-use approval).
	_, err = b.RunCommand(context.Background(), u1.ID, protocol.RunCommandParams{
		SessionID: sessID,
		Command:   cmd,
	})
	if err == nil || !strings.Contains(err.Error(), "command requires approval in Tether") {
		t.Fatalf("expected second retry to be blocked again, got %v", err)
	}
}

func TestManageTaskSendInputCatastrophicCommandBlocked(t *testing.T) {
	b, _, u1, _, sessID := newApprovalTestBroker(t, 2*time.Second)

	sseCh, unsub := b.Events().Subscribe(u1.ID)
	defer unsub()

	errCh := make(chan error, 1)
	go func() {
		_, err := b.ManageTask(context.Background(), u1.ID, protocol.ManageTaskParams{
			SessionID: sessID,
			Action:    "send_input",
			TaskID:    "task_1",
			Input:     "rm -rf ~\n",
		})
		errCh <- err
	}()

	var approvalID string
	deadline := time.After(time.Second)
	for approvalID == "" {
		select {
		case ev := <-sseCh:
			if ev.Type == "approval_requested" {
				if rec, ok := ev.Payload.(*safety.PendingApproval); ok && rec != nil {
					approvalID = rec.ID
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for approval_requested event on manage_task send_input")
		}
	}

	if _, err := b.Approvals().Deny(u1.ID, approvalID); err != nil {
		t.Fatalf("deny: %v", err)
	}

	select {
	case err := <-errCh:
		if err == nil || err.Error() != "command denied by user in Tether" {
			t.Fatalf("expected denial error, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ManageTask denial")
	}
}

func TestApprovalsAPICSRFAndCrossUserIsolation(t *testing.T) {
	ctx := context.Background()
	b, st, u1, u2, sessID := newApprovalTestBroker(t, 50*time.Millisecond)

	const publicURL = "https://tether.test"
	authSrv, err := auth.NewServer(ctx, st, auth.Config{
		PublicURL: publicURL,
	})
	if err != nil {
		t.Fatalf("new auth server: %v", err)
	}
	mux := http.NewServeMux()
	b.RegisterAPIRoutes(mux, authSrv)

	u1CookieTok, err := authSrv.MintUISessionToken(u1)
	if err != nil {
		t.Fatalf("mint u1 token: %v", err)
	}
	u2CookieTok, err := authSrv.MintUISessionToken(u2)
	if err != nil {
		t.Fatalf("mint u2 token: %v", err)
	}

	// Trigger a pending approval for u1.
	_, err = b.RunCommand(ctx, u1.ID, protocol.RunCommandParams{
		SessionID: sessID,
		Command:   "rm -rf /",
	})
	if err == nil {
		t.Fatal("expected catastrophic command to require approval")
	}
	pending := b.Approvals().ListPending(u1.ID)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending approval, got %d", len(pending))
	}
	approvalID := pending[0].ID

	// 1. GET /api/approvals returns u1's pending approval (and empty for u2).
	req := httptest.NewRequest(http.MethodGet, publicURL+"/api/approvals", nil)
	req.AddCookie(&http.Cookie{Name: "tether_session", Value: u1CookieTok})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/approvals status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Approvals []safety.PendingApproval `json:"approvals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil || len(listResp.Approvals) != 1 || listResp.Approvals[0].ID != approvalID {
		t.Fatalf("unexpected GET /api/approvals response: %s", rec.Body.String())
	}

	// 2. CSRF: POST /api/approvals/{id}/approve with mismatched Origin must be rejected (403).
	csrfReq := httptest.NewRequest(http.MethodPost, publicURL+"/api/approvals/"+approvalID+"/approve", nil)
	csrfReq.Header.Set("Origin", "https://evil.example")
	csrfReq.AddCookie(&http.Cookie{Name: "tether_session", Value: u1CookieTok})
	csrfRec := httptest.NewRecorder()
	mux.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin CSRF POST, got %d body=%s", csrfRec.Code, csrfRec.Body.String())
	}

	// 2b. An agent's MCP access token must not be able to approve its own command.
	mcpTok, err := authSrv.MintAccessToken(u1, "mcp")
	if err != nil {
		t.Fatalf("mint mcp token: %v", err)
	}
	mcpReq := httptest.NewRequest(http.MethodPost, publicURL+"/api/approvals/"+approvalID+"/approve", nil)
	mcpReq.Header.Set("Authorization", "Bearer "+mcpTok)
	mcpRec := httptest.NewRecorder()
	mux.ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for MCP-token approve, got %d body=%s", mcpRec.Code, mcpRec.Body.String())
	}

	// 3. Cross-user isolation: u2 with valid same-origin cannot approve u1's approval (403).
	crossReq := httptest.NewRequest(http.MethodPost, publicURL+"/api/approvals/"+approvalID+"/approve", nil)
	crossReq.Header.Set("Origin", publicURL)
	crossReq.AddCookie(&http.Cookie{Name: "tether_session", Value: u2CookieTok})
	crossRec := httptest.NewRecorder()
	mux.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-user approve, got %d body=%s", crossRec.Code, crossRec.Body.String())
	}

	// 4. Legitimate same-origin approve by u1 succeeds (200) and publishes approval_resolved.
	sseCh, unsub := b.Events().Subscribe(u1.ID)
	defer unsub()

	okReq := httptest.NewRequest(http.MethodPost, publicURL+"/api/approvals/"+approvalID+"/approve", nil)
	okReq.Header.Set("Origin", publicURL)
	okReq.AddCookie(&http.Cookie{Name: "tether_session", Value: u1CookieTok})
	okRec := httptest.NewRecorder()
	mux.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for same-origin u1 approve, got %d body=%s", okRec.Code, okRec.Body.String())
	}
	var approved safety.PendingApproval
	if err := json.Unmarshal(okRec.Body.Bytes(), &approved); err != nil || approved.Status != safety.StatusApproved {
		t.Fatalf("unexpected approve response: %s", okRec.Body.String())
	}
	select {
	case ev := <-sseCh:
		if ev.Type != "approval_resolved" {
			t.Fatalf("expected approval_resolved SSE event, got %q", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for approval_resolved SSE event")
	}
}

func TestManageTaskSendInputSplitCommandBlocked(t *testing.T) {
	b, _, u1, _, sessID := newApprovalTestBroker(t, 50*time.Millisecond)
	send := func(input string) error {
		_, err := b.ManageTask(context.Background(), u1.ID, protocol.ManageTaskParams{
			SessionID: sessID,
			Action:    "send_input",
			TaskID:    "task_1",
			Input:     input,
		})
		return err
	}

	if err := send("rm -rf "); err != nil {
		t.Fatalf("first chunk: %v", err)
	}
	if err := send("~\n"); err == nil || !strings.Contains(err.Error(), "requires approval") {
		t.Fatalf("expected split command to require approval, got %v", err)
	}
	pending := b.Approvals().ListPending(u1.ID)
	if len(pending) != 1 || pending[0].Command != "rm -rf ~\n" {
		t.Fatalf("expected reassembled command in approval, got %+v", pending)
	}

	// Finishing the line clears the buffer, so a later "~" stands alone.
	if err := send("echo hi\n"); err != nil {
		t.Fatalf("harmless line: %v", err)
	}
	if err := send("~\n"); err != nil {
		t.Fatalf("buffer not cleared after newline: %v", err)
	}
}

func TestCommandApprovalDroppedCallCancelsPrompt(t *testing.T) {
	b, _, u1, _, sessID := newApprovalTestBroker(t, 2*time.Second)

	sseCh, unsub := b.Events().Subscribe(u1.ID)
	defer unsub()

	callCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := b.RunCommand(callCtx, u1.ID, protocol.RunCommandParams{
			SessionID: sessID,
			Command:   "rm -rf /",
		})
		errCh <- err
	}()

	var approvalID string
	deadline := time.After(time.Second)
	for approvalID == "" {
		select {
		case ev := <-sseCh:
			if ev.Type == "approval_requested" {
				if rec, ok := ev.Payload.(*safety.PendingApproval); ok && rec != nil {
					approvalID = rec.ID
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for approval_requested")
		}
	}

	cancel()

	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if pending := b.Approvals().ListPending(u1.ID); len(pending) != 0 {
		t.Fatalf("expected pending approval to be cleared after dropped call, got %+v", pending)
	}

	resolved := false
	deadline = time.After(time.Second)
	for !resolved {
		select {
		case ev := <-sseCh:
			if ev.Type == "approval_resolved" {
				if rec, ok := ev.Payload.(safety.PendingApproval); ok && rec.ID == approvalID && rec.Status == safety.StatusCanceled {
					resolved = true
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for approval_resolved after canceled tool call")
		}
	}
}

func TestCommandApprovalSupersededByNextCommandAndSessionClose(t *testing.T) {
	b, _, u1, _, sessID := newApprovalTestBroker(t, 40*time.Millisecond)

	sseCh, unsub := b.Events().Subscribe(u1.ID)
	defer unsub()

	// 1. Trigger a timed-out (detached) pending approval.
	if _, err := b.RunCommand(context.Background(), u1.ID, protocol.RunCommandParams{
		SessionID: sessID,
		Command:   "rm -rf /",
	}); err == nil {
		t.Fatal("expected catastrophic command to require approval")
	}
	pending := b.Approvals().ListPending(u1.ID)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending approval, got %d", len(pending))
	}
	firstID := pending[0].ID

	// 2. Issuing a subsequent different command clears the stale detached approval.
	if _, err := b.RunCommand(context.Background(), u1.ID, protocol.RunCommandParams{
		SessionID: sessID,
		Command:   "echo safe",
	}); err != nil {
		t.Fatalf("safe follow-up command failed: %v", err)
	}
	if rem := b.Approvals().ListPending(u1.ID); len(rem) != 0 {
		t.Fatalf("expected stale approval to be cleared after next command, got %+v", rem)
	}
	sawFirstResolved := false
	deadline := time.After(time.Second)
	for !sawFirstResolved {
		select {
		case ev := <-sseCh:
			if ev.Type == "approval_resolved" {
				if rec, ok := ev.Payload.(safety.PendingApproval); ok && rec.ID == firstID {
					sawFirstResolved = true
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for approval_resolved after next command")
		}
	}

	// 3. Closing the session also resolves any pending approval.
	if _, err := b.RunCommand(context.Background(), u1.ID, protocol.RunCommandParams{
		SessionID: sessID,
		Command:   "reboot",
	}); err == nil {
		t.Fatal("expected reboot to require approval")
	}
	pending = b.Approvals().ListPending(u1.ID)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending approval, got %d", len(pending))
	}
	secondID := pending[0].ID

	if _, err := b.CloseSession(context.Background(), u1.ID, sessID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if rem := b.Approvals().ListPending(u1.ID); len(rem) != 0 {
		t.Fatalf("expected approval to be cleared on session close, got %+v", rem)
	}
	sawSecondResolved := false
	deadline = time.After(time.Second)
	for !sawSecondResolved {
		select {
		case ev := <-sseCh:
			if ev.Type == "approval_resolved" {
				if rec, ok := ev.Payload.(safety.PendingApproval); ok && rec.ID == secondID {
					sawSecondResolved = true
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for approval_resolved on session close")
		}
	}
}
