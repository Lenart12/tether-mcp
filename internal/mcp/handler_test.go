package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/auth"
	"github.com/Lenart12/tether-mcp/internal/broker"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/sandbox"
	"github.com/Lenart12/tether-mcp/internal/store"
)

type stubRuntime struct{}

func (stubRuntime) Spawn(_ context.Context, opts sandbox.SpawnOptions) (*sandbox.SpawnResult, error) {
	return &sandbox.SpawnResult{ContainerID: "cid-1", Image: "tether-sandbox:latest", Workspace: "/workspace"}, nil
}
func (stubRuntime) Remove(context.Context, string) error { return nil }
func (stubRuntime) Snapshot(_ context.Context, _, ws, _ string) (*protocol.WorkspaceSnapshot, error) {
	return &protocol.WorkspaceSnapshot{Workspace: ws}, nil
}
func (stubRuntime) ViewFile(_ context.Context, _, _ string, p protocol.ViewFileParams) (string, *protocol.Image, error) {
	return "File: " + p.Path, nil, nil
}
func (stubRuntime) SearchFiles(_ context.Context, _, _ string, p protocol.SearchFilesParams) (string, error) {
	return "match: " + p.Pattern, nil
}
func (stubRuntime) CreateFile(_ context.Context, _, _ string, p protocol.CreateFileParams) (protocol.ToolResponse, error) {
	return protocol.ToolResponse{Output: "Wrote " + p.Path}, nil
}
func (stubRuntime) EditFile(_ context.Context, _, _ string, p protocol.EditFileParams) (protocol.ToolResponse, error) {
	return protocol.ToolResponse{Output: "Edited " + p.Path, UIOutput: "Edited " + p.Path + "\n--- a/x\n+++ b/x\n"}, nil
}
func (stubRuntime) RevertFile(context.Context, string, string, protocol.RevertFileParams) error {
	return nil
}
func (stubRuntime) RunCommand(_ context.Context, _, _, _ string, p protocol.RunCommandParams) (string, error) {
	return "exit=0\n" + p.Command, nil
}
func (stubRuntime) ReadSkill(_ context.Context, _, _, name string) (string, error) {
	return "Skill: " + name, nil
}
func (stubRuntime) ManageTask(_ context.Context, _, _, _ string, p protocol.ManageTaskParams) (string, error) {
	return `{"id":"task_1","action":"` + p.Action + `","state":"running"}`, nil
}
func (stubRuntime) ListSessionTasks(string) []protocol.TaskInfo { return nil }
func (stubRuntime) StopSessionTasks(context.Context, string)    {}
func (stubRuntime) SetTaskEventHandler(sandbox.TaskEventHandler) {
}

func postRPC(t *testing.T, h http.Handler, bearer, payload string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestMCPStreamableHTTPEndToEnd(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	authSrv, err := auth.NewServer(ctx, st, auth.Config{
		PublicURL: "https" + "://tether.test",
		DevAuth:   false,
	})
	if err != nil {
		t.Fatalf("new auth: %v", err)
	}

	u, err := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "sub1", Email: "dev@test"})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := authSrv.MintAccessToken(u, "mcp")
	if err != nil {
		t.Fatal(err)
	}

	b := broker.New(st, stubRuntime{}, broker.Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})
	mcpHandler := authSrv.RequireAuth(NewHandler(b, authSrv.PublicURL()))

	// 1. Unauthenticated /mcp returns 401
	rec := postRPC(t, mcpHandler, "", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// 2. initialize
	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"tether-mcp"`) || !strings.Contains(rec.Body.String(), `/favicon.png"`) || !strings.Contains(rec.Body.String(), `/tether-logo.png"`) {
		t.Fatalf("initialize failed: %d %s", rec.Code, rec.Body.String())
	}

	// 3. tools/list lists all 6 M1 tools
	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"init_workspace"`) || !strings.Contains(rec.Body.String(), `"read_skill"`) {
		t.Fatalf("tools/list failed: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Hard gate blocks view_file without session_id
	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"view_file","arguments":{"path":"a.txt"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"isError":true`) {
		t.Fatalf("expected hard gate error: %d %s", rec.Code, rec.Body.String())
	}

	// 5. init_workspace unknown target returns isError=true + live targets list
	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"init_workspace","arguments":{"target":"nope","title":"Test task"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"isError":true`) || !strings.Contains(rec.Body.String(), `sandbox`) {
		t.Fatalf("expected error + live target list: %d %s", rec.Code, rec.Body.String())
	}

	// 6. init_workspace(target="sandbox") allocates session_id
	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"init_workspace","arguments":{"target":"sandbox","title":"Test task"}}}`)
	var rpcResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil || rpcResp.Result.IsError {
		t.Fatalf("init_workspace sandbox failed: %s", rec.Body.String())
	}
	var snap protocol.WorkspaceSnapshot
	if err := json.Unmarshal([]byte(rpcResp.Result.Content[0].Text), &snap); err != nil || snap.SessionID == "" {
		t.Fatalf("failed to parse snapshot: %s", rpcResp.Result.Content[0].Text)
	}

	// 7. Call run_command with allocated session_id
	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"run_command","arguments":{"session_id":"`+snap.SessionID+`","command":"echo ok"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "echo ok") {
		t.Fatalf("run_command failed: %d %s", rec.Code, rec.Body.String())
	}

	// 8. Queue an async event and verify it piggybacks onto the next tool call response
	if _, err := b.AddUserNote(ctx, u.ID, snap.SessionID, "async ping from UI"); err != nil {
		t.Fatalf("add user note: %v", err)
	}
	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"view_file","arguments":{"session_id":"`+snap.SessionID+`","path":"README.md"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Queued Session Events (1)") || !strings.Contains(rec.Body.String(), "async ping from UI") {
		t.Fatalf("expected piggybacked event in view_file response: %d %s", rec.Code, rec.Body.String())
	}

	// Subsequent check_events should be empty (already drained by piggyback)
	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"check_events","arguments":{"session_id":"`+snap.SessionID+`"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `\"count\": 0`) {
		t.Fatalf("expected 0 remaining events: %d %s", rec.Code, rec.Body.String())
	}

	// 9. manage_task + create_handoff + tool call log persisted in timeline
	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"manage_task","arguments":{"session_id":"`+snap.SessionID+`","action":"start","command":"sleep 1"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "task_1") {
		t.Fatalf("manage_task failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"create_handoff","arguments":{"session_id":"`+snap.SessionID+`","title":"Hand off","summary":"Done","instructions":"Continue"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "hof_") {
		t.Fatalf("create_handoff failed: %d %s", rec.Code, rec.Body.String())
	}

	tl, err := b.GetSessionTimeline(ctx, u.ID, snap.SessionID)
	if err != nil || len(tl.ToolCalls) < 5 || len(tl.Handoffs) != 1 {
		t.Fatalf("expected recorded tool calls & handoff in timeline: err=%v calls=%d handoffs=%d", err, len(tl.ToolCalls), len(tl.Handoffs))
	}
}

func TestMCPJSONRPC20EdgeCasesAndBootstrapGuide(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "mcp_rpc.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	authSrv, err := auth.NewServer(ctx, st, auth.Config{
		PublicURL: "https" + "://tether.test",
	})
	if err != nil {
		t.Fatalf("new auth: %v", err)
	}
	u, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "sub1", Email: "dev@test"})
	tok, _ := authSrv.MintAccessToken(u, "mcp")

	b := broker.New(st, stubRuntime{}, broker.Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})
	mcpHandler := authSrv.RequireAuth(NewHandler(b, authSrv.PublicURL()))

	// 1. Parse error includes `"id":null`
	rec := postRPC(t, mcpHandler, tok, `{bad json`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"id":null`) || !strings.Contains(rec.Body.String(), `-32700`) {
		t.Fatalf("expected 400 with id:null and -32700: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Empty batch [] returns -32600
	rec = postRPC(t, mcpHandler, tok, `[]`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `-32600`) {
		t.Fatalf("expected 400 -32600 on empty batch: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Unknown tool returns -32602 (Invalid params)
	rec = postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"does_not_exist"}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `-32602`) {
		t.Fatalf("expected -32602 for unknown tool: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Unsupported MCP-Protocol-Version header returns 400; 2025-11-25 succeeds
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("MCP-Protocol-Version", "1999-01-01")
	rec = httptest.NewRecorder()
	mcpHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported protocol version, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	rec = httptest.NewRecorder()
	mcpHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"2025-11-25"`) {
		t.Fatalf("expected 200 negotiating 2025-11-25, got %d %s", rec.Code, rec.Body.String())
	}

	// 5. bootstrap_guide is idempotent (does not drain queued events) and returns clean JSON
	initRec := postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"init_workspace","arguments":{"target":"sandbox","title":"Test task"}}}`)
	var initWrap struct {
		Result struct {
			Content []struct{ Text string } `json:"content"`
		} `json:"result"`
	}
	_ = json.Unmarshal(initRec.Body.Bytes(), &initWrap)
	var snap protocol.WorkspaceSnapshot
	_ = json.Unmarshal([]byte(initWrap.Result.Content[0].Text), &snap)

	_, _ = b.AddUserNote(ctx, u.ID, snap.SessionID, "must survive bootstrap_guide")

	bgRec := postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"bootstrap_guide","arguments":{"session_id":"`+snap.SessionID+`"}}}`)
	if bgRec.Code != http.StatusOK || strings.Contains(bgRec.Body.String(), "must survive bootstrap_guide") {
		t.Fatalf("bootstrap_guide must not drain piggybacked events: %d %s", bgRec.Code, bgRec.Body.String())
	}
	var bgWrap struct {
		Result struct {
			Content []struct{ Text string } `json:"content"`
		} `json:"result"`
	}
	_ = json.Unmarshal(bgRec.Body.Bytes(), &bgWrap)
	var guide broker.BootstrapGuidePayload
	if err := json.Unmarshal([]byte(bgWrap.Result.Content[0].Text), &guide); err != nil || guide.ActiveSession == nil {
		t.Fatalf("expected valid bootstrap_guide JSON with ActiveSession: err=%v body=%s", err, bgRec.Body.String())
	}
	// Verify queued note is still pending
	ceRec := postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"check_events","arguments":{"session_id":"`+snap.SessionID+`"}}}`)
	if !strings.Contains(ceRec.Body.String(), "must survive bootstrap_guide") {
		t.Fatalf("expected queued event still present after bootstrap_guide: %s", ceRec.Body.String())
	}

	// 6. Every registered MCP tool must appear in bootstrap_guide.safe_tool_calls and execute with isError=false
	registered := registeredTools()
	covered := make(map[string]bool, len(guide.SafeToolCalls))
	for _, spec := range guide.SafeToolCalls {
		covered[spec.Tool] = true
	}
	for _, td := range registered {
		if !covered[td.Name] {
			t.Fatalf("registered MCP tool %q missing from bootstrap_guide.safe_tool_calls", td.Name)
		}
	}

	// Execute every safe_tool_call in order against /mcp and assert zero errors.
	warmupSessID := ""
	for i, spec := range guide.SafeToolCalls {
		argsCopy := make(map[string]any, len(spec.Arguments))
		for k, v := range spec.Arguments {
			if k == "session_id" && warmupSessID != "" {
				argsCopy[k] = warmupSessID
			} else {
				argsCopy[k] = v
			}
		}
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      100 + i,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      spec.Tool,
				"arguments": argsCopy,
			},
		})
		rec := postRPC(t, mcpHandler, tok, string(payload))
		if rec.Code != http.StatusOK {
			t.Fatalf("safe_tool_call[%d] %s returned HTTP %d: %s", i, spec.Tool, rec.Code, rec.Body.String())
		}
		var callWrap struct {
			Error  any `json:"error"`
			Result struct {
				Content []struct{ Text string } `json:"content"`
				IsError bool                    `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &callWrap); err != nil || callWrap.Error != nil || callWrap.Result.IsError {
			t.Fatalf("safe_tool_call[%d] %s failed: err=%v body=%s", i, spec.Tool, err, rec.Body.String())
		}
		if spec.Tool == "init_workspace" && len(callWrap.Result.Content) > 0 {
			var s protocol.WorkspaceSnapshot
			if err := json.Unmarshal([]byte(callWrap.Result.Content[0].Text), &s); err == nil && s.SessionID != "" {
				warmupSessID = s.SessionID
			}
		}
	}
	if warmupSessID == "" {
		t.Fatalf("expected warmup init_workspace to allocate a session_id")
	}
}

type blockingRuntime struct {
	stubRuntime
	blockCh chan struct{}
	panics  bool
}

func (r *blockingRuntime) RunCommand(_ context.Context, _, _, _ string, p protocol.RunCommandParams) (string, error) {
	if r.blockCh != nil {
		<-r.blockCh
	}
	if r.panics {
		panic("runtime blew up")
	}
	return "exit=0\n" + p.Command, nil
}

func TestRunCommandRunningIndicatorDelay(t *testing.T) {
	origDelay := runningToolCallDelay
	runningToolCallDelay = 40 * time.Millisecond
	t.Cleanup(func() { runningToolCallDelay = origDelay })

	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "mcp-running.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	authSrv, err := auth.NewServer(ctx, st, auth.Config{PublicURL: "https" + "://tether.test"})
	if err != nil {
		t.Fatalf("new auth: %v", err)
	}
	u, err := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "sub1", Email: "dev@test"})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := authSrv.MintAccessToken(u, "mcp")
	if err != nil {
		t.Fatal(err)
	}

	rt := &blockingRuntime{}
	b := broker.New(st, rt, broker.Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})
	mcpHandler := authSrv.RequireAuth(NewHandler(b, authSrv.PublicURL()))

	initRes, err := b.InitWorkspace(ctx, u, "sandbox", "", "Test running", "")
	if err != nil {
		t.Fatalf("init_workspace: %v", err)
	}
	sid := initRes.Snapshot.SessionID

	subCh, unsub := b.Events().Subscribe(u.ID)
	defer unsub()

	// 1. Fast run_command (< delay) emits only a single completed tool_call (Running=false).
	rec := postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_command","arguments":{"session_id":"`+sid+`","command":"echo fast"}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("fast run_command failed: %d %s", rec.Code, rec.Body.String())
	}
	var ev protocol.UIStreamEvent
	select {
	case ev = <-subCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for fast tool_call event")
	}
	tc, ok := ev.Payload.(protocol.ToolCallLog)
	if !ok || tc.Running || tc.ToolName != "run_command" {
		t.Fatalf("expected completed tool_call for fast command, got %+v", ev)
	}

	// 2. Slow run_command (> delay) emits Running=true, appears in GetSessionTimeline, then emits Running=false with the same ID.
	rt.blockCh = make(chan struct{})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run_command","arguments":{"session_id":"`+sid+`","command":"sleep 5"}}}`)
	}()

	var runningCall protocol.ToolCallLog
	select {
	case ev = <-subCh:
		runningCall, ok = ev.Payload.(protocol.ToolCallLog)
		if !ok || !runningCall.Running || runningCall.ToolName != "run_command" {
			t.Fatalf("expected running tool_call after delay, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for running tool_call event")
	}

	tl, err := b.GetSessionTimeline(ctx, u.ID, sid)
	if err != nil {
		t.Fatalf("GetSessionTimeline: %v", err)
	}
	foundRunning := false
	for _, c := range tl.ToolCalls {
		if c.ID == runningCall.ID && c.Running {
			foundRunning = true
		}
	}
	if !foundRunning {
		t.Fatalf("expected running call %s in GetSessionTimeline, got %+v", runningCall.ID, tl.ToolCalls)
	}

	close(rt.blockCh)
	rec = <-done
	if rec.Code != http.StatusOK {
		t.Fatalf("slow run_command failed: %d %s", rec.Code, rec.Body.String())
	}

	select {
	case ev = <-subCh:
		completed, ok := ev.Payload.(protocol.ToolCallLog)
		if !ok || completed.Running || completed.ID != runningCall.ID {
			t.Fatalf("expected completed tool_call matching ID %s, got %+v", runningCall.ID, ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for completed tool_call event")
	}
	if len(b.RunningToolCalls(sid)) != 0 {
		t.Fatalf("expected running calls cleared after completion")
	}

	// 3. A slow run_command that panics still replaces its running row with a failed result.
	rt.blockCh = make(chan struct{})
	rt.panics = true
	go func() {
		defer func() { _ = recover() }()
		postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"run_command","arguments":{"session_id":"`+sid+`","command":"boom"}}}`)
	}()
	select {
	case ev = <-subCh:
		runningCall, ok = ev.Payload.(protocol.ToolCallLog)
		if !ok || !runningCall.Running {
			t.Fatalf("expected running tool_call before panic, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for running tool_call before panic")
	}
	close(rt.blockCh)
	select {
	case ev = <-subCh:
		failed, ok := ev.Payload.(protocol.ToolCallLog)
		if !ok || failed.Running || !failed.IsError || failed.ID != runningCall.ID {
			t.Fatalf("expected failed tool_call matching ID %s after panic, got %+v", runningCall.ID, ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for failed tool_call after panic")
	}
	if len(b.RunningToolCalls(sid)) != 0 {
		t.Fatalf("expected running calls cleared after panic")
	}
}

func TestMCPBatchHardening(t *testing.T) {
	h := NewHandler(nil, "")

	makeBatch := func(n int) string {
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, i+1)
		}
		return "[" + strings.Join(items, ",") + "]"
	}

	postBatch := func(version, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		if version != "" {
			req.Header.Set("MCP-Protocol-Version", version)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, ver := range []string{"2025-06-18", "2025-11-25"} {
		rec := postBatch(ver, makeBatch(1))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("version %s: expected 400, got %d (%s)", ver, rec.Code, rec.Body.String())
		}
		var resp rpcResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Error == nil || resp.Error.Code != -32600 {
			t.Fatalf("version %s: expected -32600 error, got %s", ver, rec.Body.String())
		}
		if !strings.Contains(resp.Error.Message, ver) {
			t.Fatalf("version %s: expected error message to mention version, got %q", ver, resp.Error.Message)
		}
	}

	for _, ver := range []string{"", "2025-03-26"} {
		rec := postBatch(ver, makeBatch(maxMCPBatchSize))
		if rec.Code != http.StatusOK {
			t.Fatalf("version %q batch of %d: expected 200, got %d (%s)", ver, maxMCPBatchSize, rec.Code, rec.Body.String())
		}
		var resps []rpcResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resps); err != nil || len(resps) != maxMCPBatchSize {
			t.Fatalf("version %q batch of %d: expected %d responses, err=%v body=%s", ver, maxMCPBatchSize, maxMCPBatchSize, err, rec.Body.String())
		}

		rec = postBatch(ver, makeBatch(maxMCPBatchSize+1))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("version %q batch of %d: expected 400, got %d (%s)", ver, maxMCPBatchSize+1, rec.Code, rec.Body.String())
		}
		var resp rpcResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Error == nil || resp.Error.Code != -32600 {
			t.Fatalf("version %q batch of %d: expected -32600 error, got %s", ver, maxMCPBatchSize+1, rec.Body.String())
		}
		if !strings.Contains(resp.Error.Message, "exceeds maximum size of 8") {
			t.Fatalf("version %q batch of %d: unexpected error message %q", ver, maxMCPBatchSize+1, resp.Error.Message)
		}
	}
}

type imageStubRuntime struct {
	stubRuntime
	caption string
	img     *protocol.Image
}

func (r imageStubRuntime) ViewFile(_ context.Context, _, _ string, _ protocol.ViewFileParams) (string, *protocol.Image, error) {
	return r.caption, r.img, nil
}

func TestMCPViewFileImageAndPiggyback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "img.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	authSrv, err := auth.NewServer(ctx, st, auth.Config{PublicURL: "https" + "://tether.test"})
	if err != nil {
		t.Fatalf("new auth: %v", err)
	}
	u, err := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "sub1", Email: "dev@test"})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := authSrv.MintAccessToken(u, "mcp")
	if err != nil {
		t.Fatal(err)
	}

	rawPNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	wantB64 := base64.StdEncoding.EncodeToString(rawPNG)
	caption := "File: /workspace/screen.png [image/png 1280x720, 12 B]"
	rt := imageStubRuntime{
		caption: caption,
		img: &protocol.Image{
			Data:     rawPNG,
			MimeType: "image/png",
			Width:    1280,
			Height:   720,
			Size:     int64(len(rawPNG)),
		},
	}

	b := broker.New(st, rt, broker.Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})
	mcpHandler := authSrv.RequireAuth(NewHandler(b, authSrv.PublicURL()))

	initRec := postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"init_workspace","arguments":{"target":"sandbox","title":"Image test"}}}`)
	if initRec.Code != http.StatusOK {
		t.Fatalf("init_workspace failed: %d %s", initRec.Code, initRec.Body.String())
	}
	var initResp struct {
		Result callToolResult `json:"result"`
	}
	if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("decode init_workspace: %v", err)
	}
	var snap protocol.WorkspaceSnapshot
	if err := json.Unmarshal([]byte(initResp.Result.Content[0].Text), &snap); err != nil || snap.SessionID == "" {
		t.Fatalf("decode snapshot: %v", err)
	}

	// Queue a user note to verify piggybacked events append as Content[2].
	if _, err := b.AddUserNote(ctx, u.ID, snap.SessionID, "Check the header alignment"); err != nil {
		t.Fatalf("add user note: %v", err)
	}

	rec := postRPC(t, mcpHandler, tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"view_file","arguments":{"session_id":%q,"path":"screen.png"}}}`, snap.SessionID))
	if rec.Code != http.StatusOK {
		t.Fatalf("view_file failed: %d %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Result callToolResult `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode view_file: %v", err)
	}
	if resp.Result.IsError {
		t.Fatalf("unexpected tool error: %+v", resp.Result)
	}
	if len(resp.Result.Content) != 3 {
		t.Fatalf("expected 3 content blocks (caption, image, piggyback), got %d: %+v", len(resp.Result.Content), resp.Result.Content)
	}
	if resp.Result.Content[0].Type != "text" || resp.Result.Content[0].Text != caption {
		t.Fatalf("Content[0] = %+v, want text caption %q", resp.Result.Content[0], caption)
	}
	if resp.Result.Content[1].Type != "image" || resp.Result.Content[1].MimeType != "image/png" || resp.Result.Content[1].Data != wantB64 {
		t.Fatalf("Content[1] = %+v, want image/png with base64 %q", resp.Result.Content[1], wantB64)
	}
	if resp.Result.Content[2].Type != "text" || !strings.Contains(resp.Result.Content[2].Text, "Check the header alignment") {
		t.Fatalf("Content[2] = %+v, want piggybacked user note", resp.Result.Content[2])
	}

	// Verify SQLite tool call log stores only the caption and no base64 image data.
	logs, err := st.ListToolCallsBySession(ctx, u.ID, snap.SessionID, 10)
	if err != nil {
		t.Fatalf("list tool calls: %v", err)
	}
	var viewLog *protocol.ToolCallLog
	for i := range logs {
		if logs[i].ToolName == "view_file" {
			viewLog = &logs[i]
			break
		}
	}
	if viewLog == nil {
		t.Fatalf("view_file tool call not recorded in SQLite")
	}
	if viewLog.Output != caption {
		t.Fatalf("stored SQLite output = %q, want %q", viewLog.Output, caption)
	}
	if strings.Contains(viewLog.Output, wantB64) {
		t.Fatalf("stored SQLite output must not contain base64 image data")
	}
}

type missingFileRuntime struct{ stubRuntime }

func (missingFileRuntime) ViewFile(_ context.Context, _, _ string, p protocol.ViewFileParams) (string, *protocol.Image, error) {
	if p.Path == "missing.txt" {
		return "", nil, errors.New("no such file")
	}
	return fmt.Sprintf("File: %s L%d-%d", p.Path, p.StartLine, p.EndLine), nil, nil
}

func TestMCPViewFileBatch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "batch.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	authSrv, err := auth.NewServer(ctx, st, auth.Config{PublicURL: "https" + "://tether.test"})
	if err != nil {
		t.Fatalf("new auth: %v", err)
	}
	u, err := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "sub1", Email: "dev@test"})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := authSrv.MintAccessToken(u, "mcp")
	if err != nil {
		t.Fatal(err)
	}
	b := broker.New(st, missingFileRuntime{}, broker.Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})
	mcpHandler := authSrv.RequireAuth(NewHandler(b, authSrv.PublicURL()))

	initRec := postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"init_workspace","arguments":{"target":"sandbox","title":"Batch test"}}}`)
	var initResp struct {
		Result callToolResult `json:"result"`
	}
	if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("decode init_workspace: %v", err)
	}
	var snap protocol.WorkspaceSnapshot
	if err := json.Unmarshal([]byte(initResp.Result.Content[0].Text), &snap); err != nil || snap.SessionID == "" {
		t.Fatalf("decode snapshot: %v", err)
	}

	call := func(files string) callToolResult {
		rec := postRPC(t, mcpHandler, tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"view_file","arguments":{"session_id":%q,"files":%s}}}`, snap.SessionID, files))
		var resp struct {
			Result callToolResult `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode view_file: %v", err)
		}
		return resp.Result
	}

	res := call(`[{"path":"a.go","start_line":5,"end_line":9},{"path":"missing.txt"},{"path":"b.go"}]`)
	want := "File: a.go L5-9\n\nError reading missing.txt: no such file\n\nFile: b.go L0-0"
	if res.IsError || res.Content[0].Text != want {
		t.Fatalf("partial batch = %+v, want text %q", res, want)
	}
	if res = call(`[{"path":"missing.txt"}]`); !res.IsError {
		t.Fatalf("all-failed batch should be an error: %+v", res)
	}
	if res = call(`[` + strings.Repeat(`{"path":"a.go"},`, maxViewFiles) + `{"path":"a.go"}]`); !res.IsError {
		t.Fatalf("oversized batch should be rejected: %+v", res)
	}
}

type spilledDiffRuntime struct{ stubRuntime }

func (spilledDiffRuntime) EditFile(_ context.Context, _, _ string, p protocol.EditFileParams) (protocol.ToolResponse, error) {
	return protocol.ToolResponse{
		Output:   "spilled-preview",
		UIOutput: "full-unspilled-diff-for-ui",
	}, nil
}

func TestMCPSearchFilesEditLogOutputAndLongPollRunningRow(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "caps.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	authSrv, err := auth.NewServer(ctx, st, auth.Config{PublicURL: "https://tether.test"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := st.UpsertUserByGoogleSub(ctx, store.User{ID: "u1", GoogleSub: "sub1", Email: "dev@test"})
	tok, _ := authSrv.MintAccessToken(u, "mcp")

	b := broker.New(st, spilledDiffRuntime{}, broker.Config{DefaultWorkspace: "/workspace", IdleTTL: 30 * time.Minute})
	mcpHandler := authSrv.RequireAuth(NewHandler(b, authSrv.PublicURL()))

	// Verify 12 tools registered including search_files.
	if got := len(registeredTools()); got != 12 {
		t.Fatalf("expected 12 registered tools, got %d", got)
	}

	initRec := postRPC(t, mcpHandler, tok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"init_workspace","arguments":{"target":"sandbox","title":"Caps test"}}}`)
	var initResp struct {
		Result callToolResult `json:"result"`
	}
	_ = json.Unmarshal(initRec.Body.Bytes(), &initResp)
	var snap protocol.WorkspaceSnapshot
	_ = json.Unmarshal([]byte(initResp.Result.Content[0].Text), &snap)

	// 1. search_files executes cleanly.
	sRec := postRPC(t, mcpHandler, tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search_files","arguments":{"session_id":%q,"pattern":"hello"}}}`, snap.SessionID))
	if sRec.Code != http.StatusOK || !strings.Contains(sRec.Body.String(), "match: hello") {
		t.Fatalf("search_files failed: %d %s", sRec.Code, sRec.Body.String())
	}

	// 2. edit_file returns spilled Output to LLM while persisting unspilled UIOutput in ToolCallLog.
	eRec := postRPC(t, mcpHandler, tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"edit_file","arguments":{"session_id":%q,"path":"a.go","old_text":"a","new_text":"b"}}}`, snap.SessionID))
	if eRec.Code != http.StatusOK || !strings.Contains(eRec.Body.String(), "spilled-preview") || strings.Contains(eRec.Body.String(), "full-unspilled-diff-for-ui") {
		t.Fatalf("unexpected edit_file MCP response: %d %s", eRec.Code, eRec.Body.String())
	}
	logs, err := st.ListToolCallsBySession(ctx, u.ID, snap.SessionID, 20)
	if err != nil {
		t.Fatal(err)
	}
	var editLog *protocol.ToolCallLog
	for i := range logs {
		if logs[i].ToolName == "edit_file" {
			editLog = &logs[i]
		}
	}
	if editLog == nil || editLog.Output != "full-unspilled-diff-for-ui" {
		t.Fatalf("expected ToolCallLog to store unspilled UIOutput, got %+v", editLog)
	}

	// 3. check_events(wait_ms>0) publishes a running row while waiting.
	sub, unsub := b.Events().Subscribe(u.ID)
	defer unsub()
	doneCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		doneCh <- postRPC(t, mcpHandler, tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"check_events","arguments":{"session_id":%q,"wait_ms":400,"idle_ms":20}}}`, snap.SessionID))
	}()

	sawRunning := false
	deadline := time.After(600 * time.Millisecond)
	for !sawRunning {
		select {
		case ev := <-sub:
			if ev.Type == "tool_call" {
				if tc, ok := ev.Payload.(protocol.ToolCallLog); ok && tc.ToolName == "check_events" && tc.Running {
					sawRunning = true
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for running tool_call SSE for check_events(wait_ms>0)")
		}
	}
	ceRec := <-doneCh
	var ceResp struct {
		Result callToolResult `json:"result"`
	}
	if err := json.Unmarshal(ceRec.Body.Bytes(), &ceResp); err != nil || ceRec.Code != http.StatusOK || len(ceResp.Result.Content) == 0 || !strings.Contains(ceResp.Result.Content[0].Text, `"timed_out": true`) {
		t.Fatalf("unexpected check_events long-poll response: %d %s", ceRec.Code, ceRec.Body.String())
	}
}
