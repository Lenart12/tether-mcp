package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Lenart12/tether-mcp/internal/auth"
	"github.com/Lenart12/tether-mcp/internal/broker"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/version"
)

const (
	serverName      = "tether-mcp"
	serverTitle     = "Tether"
	protocolVersion = "2025-11-25"

	serverInstructions = `tether-mcp bridges Gemini to ephemeral Docker sandboxes and paired local desktop hosts.
Workflow:
1. Call init_workspace() with no arguments to discover available targets ("sandbox" and paired hosts) along with known persistent workspaces per target.
2. Call init_workspace(target="sandbox", title="Short task title", workspace?="...") to allocate a session_id and receive the workspace snapshot, loaded rules (AGENTS.md, GEMINI.md, rules/*.md), 1-line skill index, and available downstream MCP names. Sandbox files under /workspace are kept between sessions: pass workspace="my-project" to continue an existing project, omit it to create a new saved workspace named after the title, or pass "scratch" for a throwaway sandbox. Idle sandboxes sleep and restart on the next tool call; only /workspace survives that. title is required: a short task title (3-6 words) shown to the user. If the user pastes a prompt containing init_workspace(handoff="hof_..."), call exactly that: it opens the session where the handoff was created and returns the handoff instructions to follow.
3. All other tools (except bootstrap_guide) require a valid session_id (hard gate). Use run_command for shell commands (long-running ones auto-background as a task) and manage_task for background processes. Output over 10 KiB spills to /tmp/tether-spill/ — inspect with view_file.
4. Async events (task exit/output, user notes) are automatically appended to your next tool response, or can be drained explicitly with check_events. Call notify_user before wrapping up or whenever you want to post a summary checkpoint, highlight files to review, or alert the user in the Tether UI. Use create_handoff to continue in a new chat (compaction) or to delegate a subtask to a new chat (expect_response=true); a subtask reports back by calling create_file with path HANDOFF-RESPONSE.md, which delivers the result as a handoff_response event and ends the subtask session.
5. For onboarding, post-install checks, or pre-approving tool permissions, call bootstrap_guide() — it returns live deployment status and an ordered set of safe zero-side-effect calls covering all 11 tools.`
)

// Handler serves MCP Streamable HTTP JSON-RPC 2.0 requests on /mcp.
type Handler struct {
	broker    *broker.Broker
	publicURL string
}

// NewHandler creates a Streamable HTTP MCP handler backed by b.
// publicURL is the externally reachable broker origin used to advertise serverInfo icons and websiteUrl.
func NewHandler(b *broker.Broker, publicURL string) *Handler {
	return &Handler{
		broker:    b,
		publicURL: strings.TrimRight(strings.TrimSpace(publicURL), "/"),
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Annotations toolAnnotations `json:"annotations"`
}

type toolContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

type callToolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

const (
	maxMCPBodyBytes = 4 << 20
	maxMCPBatchSize = 8
)

var (
	nullID               = json.RawMessage("null")
	runningToolCallDelay = time.Second
)

func isSupportedProtocolVersion(v string) bool {
	switch v {
	case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25", "2026-07-28":
		return true
	default:
		return false
	}
}

// ServeHTTP handles Streamable HTTP requests at /mcp.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "stateless Streamable HTTP endpoint: use POST", http.StatusMethodNotAllowed)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	hdrVer := strings.TrimSpace(r.Header.Get("MCP-Protocol-Version"))
	if hdrVer != "" && !isSupportedProtocolVersion(hdrVer) {
		slog.Warn("mcp unsupported protocol version header", "version", hdrVer)
		writeRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      nullID,
			Error:   &rpcError{Code: -32600, Message: "unsupported MCP-Protocol-Version: " + hdrVer},
		})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBodyBytes+1))
	if err != nil {
		writeRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      nullID,
			Error:   &rpcError{Code: -32700, Message: "failed to read request body"},
		})
		return
	}
	if len(body) > maxMCPBodyBytes {
		writeRPC(w, http.StatusRequestEntityTooLarge, rpcResponse{
			JSONRPC: "2.0",
			ID:      nullID,
			Error:   &rpcError{Code: -32600, Message: "request body exceeds 4 MiB limit"},
		})
		return
	}

	trimmed := trimLeftSpace(body)
	if len(trimmed) == 0 {
		writeRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      nullID,
			Error:   &rpcError{Code: -32700, Message: "empty request body"},
		})
		return
	}

	// Support JSON-RPC batch requests on pre-2025-06-18 protocol versions.
	if trimmed[0] == '[' {
		if hdrVer != "" && hdrVer >= "2025-06-18" {
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      nullID,
				Error:   &rpcError{Code: -32600, Message: "JSON-RPC batching is not supported in MCP protocol version " + hdrVer},
			})
			return
		}
		var rawItems []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawItems); err != nil {
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      nullID,
				Error:   &rpcError{Code: -32700, Message: "invalid JSON-RPC batch"},
			})
			return
		}
		if len(rawItems) == 0 {
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      nullID,
				Error:   &rpcError{Code: -32600, Message: "empty JSON-RPC batch"},
			})
			return
		}
		if len(rawItems) > maxMCPBatchSize {
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      nullID,
				Error:   &rpcError{Code: -32600, Message: fmt.Sprintf("JSON-RPC batch exceeds maximum size of %d", maxMCPBatchSize)},
			})
			return
		}
		var resps []rpcResponse
		for _, item := range rawItems {
			var req rpcRequest
			if err := json.Unmarshal(item, &req); err != nil {
				resps = append(resps, rpcResponse{
					JSONRPC: "2.0",
					ID:      nullID,
					Error:   &rpcError{Code: -32600, Message: "invalid JSON-RPC request in batch"},
				})
				continue
			}
			if resp := h.dispatch(r.Context(), req); resp != nil {
				resps = append(resps, *resp)
			}
		}
		if len(resps) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resps)
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		writeRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      nullID,
			Error:   &rpcError{Code: -32700, Message: "invalid JSON-RPC request"},
		})
		return
	}

	resp := h.dispatch(r.Context(), req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeRPC(w, http.StatusOK, *resp)
}

func (h *Handler) dispatch(ctx context.Context, req rpcRequest) *rpcResponse {
	if string(req.ID) == "null" {
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      nullID,
			Error:   &rpcError{Code: -32600, Message: "JSON-RPC id must not be null"},
		}
	}
	isNotification := len(req.ID) == 0
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		respID := req.ID
		if len(respID) == 0 {
			respID = nullID
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      respID,
			Error:   &rpcError{Code: -32600, Message: "invalid JSON-RPC 2.0 request"},
		}
	}

	switch req.Method {
	case "notifications/initialized", "notifications/cancelled":
		return nil

	case "initialize":
		if isNotification {
			return nil
		}
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		ver := protocolVersion
		if isSupportedProtocolVersion(p.ProtocolVersion) {
			ver = p.ProtocolVersion
		}
		slog.Info("mcp initialize", "client_version", p.ProtocolVersion, "negotiated_version", ver)
		serverInfo := map[string]any{
			"name":    serverName,
			"title":   serverTitle,
			"version": version.Version,
		}
		if h.publicURL != "" {
			serverInfo["websiteUrl"] = h.publicURL
			serverInfo["icons"] = []map[string]any{
				{
					"src":      h.publicURL + "/favicon.png",
					"mimeType": "image/png",
					"sizes":    []string{"64x64"},
				},
				{
					"src":      h.publicURL + "/tether-logo.png",
					"mimeType": "image/png",
					"sizes":    []string{"256x256"},
				},
			}
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ver,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo":   serverInfo,
				"instructions": serverInstructions,
			},
		}

	case "ping":
		if isNotification {
			return nil
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}

	case "tools/list":
		if isNotification {
			return nil
		}
		tools := registeredTools()
		slog.Info("mcp tools/list", "count", len(tools))
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": tools,
			},
		}

	case "tools/call":
		if isNotification {
			return nil
		}
		result, rpcErr := h.handleToolCall(ctx, req.Params)
		if rpcErr != nil {
			return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: rpcErr}
		}
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result}

	default:
		if isNotification {
			return nil
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func (h *Handler) handleToolCall(ctx context.Context, rawParams json.RawMessage) (*callToolResult, *rpcError) {
	user, ok := auth.UserFromContext(ctx)
	if !ok {
		return nil, &rpcError{Code: -32001, Message: "unauthenticated request"}
	}

	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &p); err != nil || p.Name == "" {
		return nil, &rpcError{Code: -32602, Message: "invalid tools/call params"}
	}
	args := p.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}

	// Peek session_id (if present) for in-flight tracking, piggyback event injection, and UI logging.
	var sessPeek struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(args, &sessPeek)
	sessionID := strings.TrimSpace(sessPeek.SessionID)

	trackedInFlight := false
	if sessionID != "" && h.broker.IsActiveSessionForUser(ctx, user.ID, sessionID) {
		h.broker.Events().BeginToolCall(sessionID)
		trackedInFlight = true
		defer h.broker.Events().EndToolCall(sessionID)
	}

	start := time.Now()
	callID := "tc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]

	var (
		runMu            sync.Mutex
		runFinished      bool
		runningPublished bool
		recorded         bool
	)
	runningLog := protocol.ToolCallLog{
		ID:        callID,
		SessionID: sessionID,
		UserID:    user.ID,
		ToolName:  p.Name,
		Arguments: string(args),
		Running:   true,
		CreatedAt: start.UTC(),
	}
	if trackedInFlight && p.Name == "run_command" {
		timer := time.AfterFunc(runningToolCallDelay, func() {
			runMu.Lock()
			defer runMu.Unlock()
			if !runFinished {
				h.broker.PublishRunningToolCall(runningLog)
				runningPublished = true
			}
		})
		defer timer.Stop()
	}
	// finishRunning ends the in-flight indicator and reports whether the UI was shown a running row.
	finishRunning := func() bool {
		runMu.Lock()
		defer runMu.Unlock()
		if !runFinished {
			runFinished = true
			if runningPublished {
				h.broker.ClearRunningToolCall(runningLog.SessionID, callID)
			}
		}
		return runningPublished
	}
	// A running row with no recorded result (RPC error, panic) would spin forever in the UI, so close it as failed.
	defer func() {
		if finishRunning() && !recorded {
			failed := runningLog
			failed.Running = false
			failed.IsError = true
			failed.Output = "Tool call ended without a result."
			failed.DurationMs = time.Since(start).Milliseconds()
			h.broker.RecordToolCall(context.WithoutCancel(ctx), failed)
		}
	}()

	res, resolvedSessionID, rpcErr := h.executeTool(ctx, user, p.Name, args)
	finishRunning()
	if rpcErr != nil {
		return nil, rpcErr
	}
	resolvedSessionID = strings.TrimSpace(resolvedSessionID)
	if resolvedSessionID != "" {
		sessionID = resolvedSessionID
	}

	// Only attach piggyback events or persist tool logs for verified active sessions owned by the caller.
	verifiedSession := trackedInFlight || (resolvedSessionID != "" && h.broker.IsActiveSessionForUser(ctx, user.ID, resolvedSessionID))

	// Piggyback any queued async events onto the next successful tool response for this session
	// (skip init_workspace, check_events, and idempotent bootstrap_guide).
	// Append as a separate text content item so Content[0].Text stays cleanly parseable JSON when applicable.
	if verifiedSession && !res.IsError && p.Name != "check_events" && p.Name != "init_workspace" && p.Name != "bootstrap_guide" && len(res.Content) > 0 {
		if drained := h.broker.DrainPiggybackEvents(ctx, user.ID, sessionID); len(drained) > 0 {
			res.Content = append(res.Content, toolContent{
				Type: "text",
				Text: strings.TrimLeft(broker.FormatPiggybackEvents(drained), "\n"),
			})
		}
	}

	// Record tool call in SQLite + push to UI SSE stream when scoped to a verified session.
	if verifiedSession && sessionID != "" {
		var outText string
		if len(res.Content) > 0 {
			outText = res.Content[0].Text
		}
		// WithoutCancel: the result must persist even when the MCP client gave up waiting (e.g. its 60s deadline).
		h.broker.RecordToolCall(context.WithoutCancel(ctx), protocol.ToolCallLog{
			ID:         callID,
			SessionID:  sessionID,
			UserID:     user.ID,
			ToolName:   p.Name,
			Arguments:  string(args),
			Output:     outText,
			IsError:    res.IsError,
			DurationMs: time.Since(start).Milliseconds(),
			CreatedAt:  start.UTC(),
		})
		recorded = true
	}

	return res, nil
}

func toolText(s string) *callToolResult {
	return &callToolResult{Content: []toolContent{{Type: "text", Text: s}}}
}

func toolImage(caption string, img *protocol.Image) *callToolResult {
	return &callToolResult{
		Content: []toolContent{
			{Type: "text", Text: caption},
			{
				Type:     "image",
				Data:     base64.StdEncoding.EncodeToString(img.Data),
				MimeType: img.MimeType,
			},
		},
	}
}

func toolJSON(v any) *callToolResult {
	b, _ := json.MarshalIndent(v, "", "  ")
	return toolText(string(b))
}

func toolError(msg string) *callToolResult {
	return &callToolResult{
		Content: []toolContent{{Type: "text", Text: msg}},
		IsError: true,
	}
}

func writeRPC(w http.ResponseWriter, status int, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

func trimLeftSpace(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r' || b[0] == '\n') {
		b = b[1:]
	}
	return b
}
