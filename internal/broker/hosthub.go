package broker

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/sandbox"
	"github.com/Lenart12/tether-mcp/internal/store"
	"github.com/Lenart12/tether-mcp/internal/version"
)

// LocalHostExecutor executes tool requests in-process without a WebSocket tunnel.
type LocalHostExecutor interface {
	HandleToolRequestResponse(ctx context.Context, req protocol.ToolRequest) (protocol.ToolResponse, error)
	ListWorkspaces() []protocol.WorkspaceInfo
}

var allowedConfigBundles = map[string]bool{
	"agents-skills":  true,
	"gemini-skills":  true,
	"gemini-rules":   true,
	"gemini-plugins": true,
}

type hostConn struct {
	hostID     string
	userID     string
	name       string
	version    string
	ws         *websocket.Conn
	localExec  LocalHostExecutor
	localNotif func(protocol.DesktopNotifyPayload)
	writeMu    sync.Mutex
	rpcMu      sync.Mutex
	pendingRPC map[string]chan protocol.ToolResponse
	approvedCh chan bool
	closed     chan struct{}
}

func (hc *hostConn) send(ctx context.Context, env protocol.TunnelEnvelope) error {
	data, err := json.Marshal(env)
	if err != nil {
		return err
	}
	hc.writeMu.Lock()
	defer hc.writeMu.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return hc.ws.Write(wCtx, websocket.MessageText, data)
}

func (hc *hostConn) sendTyped(ctx context.Context, msgType, reqID string, payload any) error {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		raw = b
	}
	return hc.send(ctx, protocol.TunnelEnvelope{
		Type:      msgType,
		RequestID: reqID,
		Payload:   raw,
	})
}

func (hc *hostConn) failAllPending(msg string) {
	hc.rpcMu.Lock()
	defer hc.rpcMu.Unlock()
	for id, ch := range hc.pendingRPC {
		select {
		case ch <- protocol.ToolResponse{Error: msg}:
		default:
		}
		delete(hc.pendingRPC, id)
	}
}

var validHostIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{1,63}$`)

func isValidHostID(id string) bool {
	return validHostIDRe.MatchString(id) && !strings.Contains(id, "..")
}

// HostHub manages live outbound WebSocket tunnels from paired tether-host desktop machines.
type HostHub struct {
	broker      *Broker
	mu          sync.Mutex
	conns       map[string]*hostConn // hostID -> active approved conn
	pending     map[string]*hostConn // hostID -> pending approval conn
	pairLimiter map[string]pairRateWindow
	syncLocks   map[string]*sync.Mutex
	wg          sync.WaitGroup
}

type pairRateWindow struct {
	count   int
	resetAt time.Time
}

func NewHostHub(b *Broker) *HostHub {
	return &HostHub{
		broker:      b,
		conns:       make(map[string]*hostConn),
		pending:     make(map[string]*hostConn),
		pairLimiter: make(map[string]pairRateWindow),
		syncLocks:   make(map[string]*sync.Mutex),
	}
}

func (h *HostHub) bundleMutex(key string) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	m, ok := h.syncLocks[key]
	if !ok {
		m = &sync.Mutex{}
		h.syncLocks[key] = m
	}
	return m
}

// CloseAll forcibly closes all active and pending host WebSocket connections and waits for handlers to exit.
func (h *HostHub) CloseAll() {
	h.mu.Lock()
	var sockets []*websocket.Conn
	for _, hc := range h.pending {
		if hc.ws != nil {
			sockets = append(sockets, hc.ws)
		}
	}
	for _, hc := range h.conns {
		if hc.ws != nil {
			sockets = append(sockets, hc.ws)
		}
	}
	h.mu.Unlock()

	for _, ws := range sockets {
		_ = ws.CloseNow()
	}
	h.wg.Wait()
}

func (h *HostHub) allowPairAttempt(remoteAddr string) bool {
	host := remoteAddr
	if ip, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = ip
	}
	now := time.Now().UTC()

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pairLimiter) > 2048 {
		for k, v := range h.pairLimiter {
			if now.After(v.resetAt) {
				delete(h.pairLimiter, k)
			}
		}
	}
	w, ok := h.pairLimiter[host]
	if !ok || now.After(w.resetAt) {
		h.pairLimiter[host] = pairRateWindow{count: 1, resetAt: now.Add(10 * time.Minute)}
		return true
	}
	if w.count >= 30 {
		return false
	}
	w.count++
	h.pairLimiter[host] = w
	return true
}

// RegisterLocal registers an in-process local host executor so tool calls dispatch directly
// without a WebSocket tunnel, and persists the host as approved and online in SQLite.
func (h *HostHub) RegisterLocal(hostID, userID, name, osName, arch, defaultWS string, workspaces []protocol.WorkspaceInfo, exec LocalHostExecutor) error {
	now := time.Now().UTC()
	if h.broker != nil && h.broker.store != nil {
		if err := h.broker.store.UpsertHost(context.Background(), store.Host{
			ID:               hostID,
			UserID:           userID,
			Name:             name,
			PublicKey:        "local",
			Status:           "approved",
			OS:               osName,
			Arch:             arch,
			DefaultWorkspace: defaultWS,
			Workspaces:       workspaces,
			Online:           true,
			LastSeen:         &now,
		}); err != nil {
			return err
		}
	}

	hc := &hostConn{
		hostID:     hostID,
		userID:     userID,
		name:       name,
		version:    version.Version,
		localExec:  exec,
		pendingRPC: make(map[string]chan protocol.ToolResponse),
		approvedCh: make(chan bool, 1),
		closed:     make(chan struct{}),
	}

	h.mu.Lock()
	prev := h.conns[hostID]
	h.conns[hostID] = hc
	h.mu.Unlock()
	if prev != nil && prev != hc && prev.ws != nil {
		_ = prev.ws.CloseNow()
	}
	return nil
}

// SetLocalNotifier attaches a desktop notification callback for a registered local host.
func (h *HostHub) SetLocalNotifier(hostID string, fn func(protocol.DesktopNotifyPayload)) {
	h.mu.Lock()
	if hc, ok := h.conns[hostID]; ok {
		hc.localNotif = fn
	}
	h.mu.Unlock()
}

// HandleLocalTaskEvent forwards a task lifecycle event from an in-process local host executor to the Broker.
func (h *HostHub) HandleLocalTaskEvent(hostID string, te protocol.HostTaskEvent) {
	h.mu.Lock()
	hc, ok := h.conns[hostID]
	h.mu.Unlock()
	if !ok || h.broker == nil {
		return
	}
	sess, err := h.broker.store.GetSessionForUser(context.Background(), te.SessionID, hc.userID)
	if err != nil || sess.TargetKind != protocol.TargetHost || sess.Target != hc.hostID {
		return
	}
	h.broker.HandleTaskEvent(sandbox.TaskEvent{
		UserID:    hc.userID,
		SessionID: te.SessionID,
		Kind:      te.Kind,
		Task:      te.Task,
	})
}

// IsOnline reports whether hostID has an active approved WebSocket tunnel or local executor.
func (h *HostHub) IsOnline(hostID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.conns[hostID]
	return ok
}

// HostVersion returns the reported build version of an online host, or "".
func (h *HostHub) HostVersion(hostID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if hc, ok := h.conns[hostID]; ok {
		return hc.version
	}
	return ""
}

// NotifyApproved promotes a waiting pending host connection to approved+online immediately.
// Keep hc tracked in h.pending until HandleHostWS atomically moves it into h.conns so a
// concurrent NotifyRevoked cannot miss it during the promotion window.
func (h *HostHub) NotifyApproved(hostID string) {
	h.mu.Lock()
	hc, ok := h.pending[hostID]
	h.mu.Unlock()
	if ok {
		select {
		case hc.approvedCh <- true:
		default:
		}
	}
}

// NotifyRevoked disconnects an active or pending host immediately upon revocation.
func (h *HostHub) NotifyRevoked(hostID string) {
	h.mu.Lock()
	pendingHC := h.pending[hostID]
	if pendingHC != nil {
		delete(h.pending, hostID)
	}
	activeHC := h.conns[hostID]
	if activeHC != nil {
		delete(h.conns, hostID)
	}
	h.mu.Unlock()

	if pendingHC != nil {
		select {
		case pendingHC.approvedCh <- false:
		default:
		}
		if pendingHC.ws != nil {
			_ = pendingHC.ws.CloseNow()
		}
	}
	if activeHC != nil && activeHC.ws != nil {
		_ = activeHC.sendTyped(context.Background(), protocol.TunnelAuthStatus, "", protocol.AuthStatus{
			Status:  "revoked",
			HostID:  hostID,
			Message: "host access was revoked",
		})
		_ = activeHC.ws.Close(websocket.StatusPolicyViolation, "revoked")
	}
}

func (h *HostHub) updateWorkspaces(hc *hostConn, ws []protocol.WorkspaceInfo) {
	if err := h.broker.store.UpdateHostWorkspaces(context.Background(), hc.hostID, ws); err != nil {
		slog.Warn("update host workspaces failed", "host_id", hc.hostID, "err", err)
		return
	}
	h.broker.events.Publish(hc.userID, protocol.UIStreamEvent{
		Type:      "host_updated",
		Payload:   map[string]any{"host_id": hc.hostID},
		Timestamp: time.Now().UTC(),
	})
}

// CallToolResponse dispatches a tool request over the WebSocket tunnel to hostID and awaits the full ToolResponse.
func (h *HostHub) CallToolResponse(ctx context.Context, hostID string, req protocol.ToolRequest) (protocol.ToolResponse, error) {
	h.mu.Lock()
	hc, ok := h.conns[hostID]
	h.mu.Unlock()
	if !ok {
		return protocol.ToolResponse{}, fmt.Errorf("host %q is not connected", hostID)
	}
	if hc.localExec != nil {
		resp, err := hc.localExec.HandleToolRequestResponse(ctx, req)
		if err != nil {
			return protocol.ToolResponse{}, err
		}
		if resp.Error != "" {
			return protocol.ToolResponse{}, errors.New(resp.Error)
		}
		// A tunneled host pushes its new list itself; the in-process one has no tunnel to push over.
		if req.Tool == "create_workspace" || req.Tool == "remove_workspace" {
			h.updateWorkspaces(hc, hc.localExec.ListWorkspaces())
		}
		return resp, nil
	}

	reqID := "rpc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	respCh := make(chan protocol.ToolResponse, 1)

	hc.rpcMu.Lock()
	hc.pendingRPC[reqID] = respCh
	hc.rpcMu.Unlock()

	defer func() {
		hc.rpcMu.Lock()
		delete(hc.pendingRPC, reqID)
		hc.rpcMu.Unlock()
	}()

	if err := hc.sendTyped(ctx, protocol.TunnelToolRequest, reqID, req); err != nil {
		return protocol.ToolResponse{}, fmt.Errorf("send tool request to host %q: %w", hostID, err)
	}

	select {
	case resp := <-respCh:
		if resp.Error != "" {
			return protocol.ToolResponse{}, errors.New(resp.Error)
		}
		return resp, nil
	case <-hc.closed:
		return protocol.ToolResponse{}, fmt.Errorf("host %q disconnected while executing %s", hostID, req.Tool)
	case <-ctx.Done():
		return protocol.ToolResponse{}, ctx.Err()
	}
}

// CallTool dispatches a tool request over the WebSocket tunnel to hostID and awaits its text output.
func (h *HostHub) CallTool(ctx context.Context, hostID string, req protocol.ToolRequest) (string, error) {
	resp, err := h.CallToolResponse(ctx, hostID, req)
	if err != nil {
		return "", err
	}
	return resp.Output, nil
}

// PushDesktopNotify sends an OS desktop notification payload to all connected hosts for userID.
func (h *HostHub) PushDesktopNotify(userID string, n protocol.DesktopNotifyPayload) {
	h.mu.Lock()
	type target struct {
		hc    *hostConn
		local func(protocol.DesktopNotifyPayload)
	}
	var targets []target
	for _, hc := range h.conns {
		if hc.userID == userID {
			targets = append(targets, target{hc, hc.localNotif})
		}
	}
	h.mu.Unlock()

	for _, t := range targets {
		hc := t.hc
		if t.local != nil {
			go t.local(n)
			continue
		}
		if hc.ws == nil {
			continue
		}
		go func(c *hostConn) {
			_ = c.sendTyped(context.Background(), protocol.TunnelDesktopNotify, "", n)
		}(hc)
	}
}

// HandleHostWS upgrades /ws/host, authenticates via ML-DSA-87 challenge-response, and serves the tunnel.
func (h *HostHub) HandleHostWS(w http.ResponseWriter, r *http.Request) {
	h.wg.Add(1)
	defer h.wg.Done()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Native desktop clients connect without browser Origin; auth is ML-DSA-87 challenge-response.
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(16 << 20) // 16 MiB for config sync bundles and tool outputs

	ctx, cancelConn := context.WithCancel(r.Context())
	defer cancelConn()

	hc := &hostConn{
		ws:         ws,
		pendingRPC: make(map[string]chan protocol.ToolResponse),
		approvedCh: make(chan bool, 2),
		closed:     make(chan struct{}),
	}
	defer func() {
		close(hc.closed)
		hc.failAllPending("host disconnected")
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}()

	// 1. Send random 32-byte ML-DSA-87 challenge.
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		_ = ws.Close(websocket.StatusInternalError, "rand failed")
		return
	}
	nonceHex := hex.EncodeToString(nonce)
	if err := hc.sendTyped(ctx, protocol.TunnelAuthChallenge, "", protocol.AuthChallenge{
		Nonce: nonceHex,
	}); err != nil {
		return
	}

	// 2. Read and verify signed AuthResponse.
	authCtx, cancelAuth := context.WithTimeout(ctx, 15*time.Second)
	_, rawMsg, err := ws.Read(authCtx)
	cancelAuth()
	if err != nil {
		return
	}

	var env protocol.TunnelEnvelope
	if err := json.Unmarshal(rawMsg, &env); err != nil || env.Type != protocol.TunnelAuthResponse {
		_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "expected auth_response"})
		return
	}
	var resp protocol.AuthResponse
	if err := json.Unmarshal(env.Payload, &resp); err != nil {
		_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "invalid auth_response payload"})
		return
	}
	resp.HostID = strings.TrimSpace(resp.HostID)
	resp.Name = strings.TrimSpace(resp.Name)
	resp.PairingCode = strings.TrimSpace(resp.PairingCode)
	if resp.HostID == "" || resp.Name == "" || resp.PublicKey == "" || resp.Signature == "" {
		_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "missing required auth fields"})
		return
	}
	if !isValidHostID(resp.HostID) {
		_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "invalid host_id format"})
		return
	}

	pubBytes, err := base64.StdEncoding.DecodeString(resp.PublicKey)
	if err != nil || len(pubBytes) != mldsa87.PublicKeySize {
		_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "invalid ml-dsa-87 public_key"})
		return
	}
	var pubKey mldsa87.PublicKey
	if err := pubKey.UnmarshalBinary(pubBytes); err != nil {
		_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "invalid ml-dsa-87 public_key"})
		return
	}
	sigBytes, err := base64.StdEncoding.DecodeString(resp.Signature)
	authMsg := protocol.HostAuthSigningMessage(nonceHex, resp.HostID, resp.PublicKey)
	if err != nil || len(sigBytes) != mldsa87.SignatureSize || !mldsa87.Verify(&pubKey, authMsg, nil, sigBytes) {
		_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "invalid signature"})
		return
	}

	// 3. Resolve existing host or register a new pending host via single-use pairing code.
	now := time.Now().UTC()
	existing, err := h.broker.store.GetHostByID(ctx, resp.HostID)
	var hostRec store.Host
	if err == nil {
		if existing.PublicKey != resp.PublicKey {
			_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "public key mismatch for host_id"})
			return
		}
		hostRec = *existing
		hostRec.Name = resp.Name
		hostRec.OS = resp.OS
		hostRec.Arch = resp.Arch
		hostRec.DefaultWorkspace = resp.DefaultWorkspace
		hostRec.Workspaces = resp.Workspaces
		hostRec.LastSeen = &now
	} else if errors.Is(err, store.ErrNotFound) {
		if !h.allowPairAttempt(r.RemoteAddr) {
			_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "too many pairing attempts; try again later"})
			return
		}
		codeHash := hashPairingCode(resp.PairingCode)
		if codeHash == "" {
			_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "That pairing code is invalid or expired. Create a new one in Tether on the web under Machines."})
			return
		}
		ownerUserID, cErr := h.broker.store.ConsumeHostPairingCode(ctx, codeHash)
		if cErr != nil {
			_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "invalid or expired pairing code"})
			return
		}
		hostRec = store.Host{
			ID:               resp.HostID,
			UserID:           ownerUserID,
			Name:             resp.Name,
			PublicKey:        resp.PublicKey,
			Status:           "pending",
			OS:               resp.OS,
			Arch:             resp.Arch,
			DefaultWorkspace: resp.DefaultWorkspace,
			Workspaces:       resp.Workspaces,
			Online:           false,
			LastSeen:         &now,
		}
	} else {
		_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "database error"})
		return
	}

	if hostRec.Status == "revoked" {
		_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "revoked", HostID: hostRec.ID, Message: "host has been revoked"})
		return
	}

	hc.hostID = hostRec.ID
	hc.userID = hostRec.UserID
	hc.name = hostRec.Name
	hc.version = strings.TrimSpace(resp.Version)

	// Spawn a continuous reader goroutine so Pong frames and peer disconnects are always processed,
	// including during pendingWait and while keepalive pings run.
	type wsFrame struct {
		data []byte
		err  error
	}
	readCh := make(chan wsFrame, 16)
	go func() {
		defer close(readCh)
		for {
			_, data, rErr := ws.Read(ctx)
			if rErr != nil {
				select {
				case readCh <- wsFrame{err: rErr}:
				case <-ctx.Done():
				}
				return
			}
			select {
			case readCh <- wsFrame{data: data}:
			case <-ctx.Done():
				return
			}
		}
	}()

	// Periodic WebSocket keepalive ping for both pending and approved states (keeps reverse proxies alive
	// and detects silent half-open TCP drops).
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pCtx, pCancel := context.WithTimeout(ctx, 10*time.Second)
				pErr := ws.Ping(pCtx)
				pCancel()
				if pErr != nil {
					cancelConn()
					_ = ws.CloseNow()
					return
				}
			}
		}
	}()

	if hostRec.Status == "pending" {
		if err := h.broker.store.UpsertHost(ctx, hostRec); err != nil {
			_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "rejected", Message: "failed to register host"})
			return
		}
		h.mu.Lock()
		prevPending := h.pending[hostRec.ID]
		h.pending[hostRec.ID] = hc
		h.mu.Unlock()
		if prevPending != nil && prevPending != hc && prevPending.ws != nil {
			_ = prevPending.ws.CloseNow()
		}
		defer func() {
			h.mu.Lock()
			if h.pending[hostRec.ID] == hc {
				delete(h.pending, hostRec.ID)
			}
			h.mu.Unlock()
		}()

		h.broker.events.Publish(hostRec.UserID, protocol.UIStreamEvent{
			Type:      "host_updated",
			Payload:   map[string]string{"host_id": hostRec.ID, "status": "pending", "name": hostRec.Name},
			Timestamp: now,
		})
		if err := hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{
			Status:  "pending",
			HostID:  hostRec.ID,
			Message: "Waiting for approval in Tether on the web (Machines)",
		}); err != nil {
			return
		}

		// Wait until user approves or revokes in UI, or peer disconnects.
	pendingWait:
		for {
			select {
			case approved := <-hc.approvedCh:
				if !approved {
					_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "revoked", HostID: hostRec.ID, Message: "pairing request revoked"})
					return
				}
				hostRec.Status = "approved"
				break pendingWait
			case frame, ok := <-readCh:
				if !ok || frame.err != nil {
					return
				}
				// Ignore unexpected data frames while pending.
			case <-ctx.Done():
				return
			}
		}
	}

	// 4. Approved: atomically verify host is STILL approved in SQLite (prevents revocation resurrection),
	// mark online, and promote into h.conns.
	if err := h.broker.store.MarkHostOnlineIfApproved(ctx, hostRec); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_ = hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{Status: "revoked", HostID: hostRec.ID, Message: "host has been revoked"})
		}
		return
	}

	h.mu.Lock()
	if h.pending[hostRec.ID] == hc {
		delete(h.pending, hostRec.ID)
	}
	prev := h.conns[hostRec.ID]
	h.conns[hostRec.ID] = hc
	h.mu.Unlock()
	if prev != nil && prev != hc && prev.ws != nil {
		_ = prev.ws.CloseNow()
	}

	defer func() {
		h.mu.Lock()
		removed := h.conns[hostRec.ID] == hc
		if removed {
			delete(h.conns, hostRec.ID)
		}
		h.mu.Unlock()
		if removed {
			_ = h.broker.store.SetHostOnline(context.Background(), hostRec.ID, false)
			h.broker.events.Publish(hostRec.UserID, protocol.UIStreamEvent{
				Type:      "host_updated",
				Payload:   map[string]any{"host_id": hostRec.ID, "online": false},
				Timestamp: time.Now().UTC(),
			})
		}
	}()

	uiTok, uiExp, _ := h.mintHostUIToken(ctx, hostRec.UserID, hostRec.ID)
	if err := hc.sendTyped(ctx, protocol.TunnelAuthStatus, "", protocol.AuthStatus{
		Status:           "approved",
		HostID:           hostRec.ID,
		Message:          "connected",
		UIToken:          uiTok,
		UITokenExpiresAt: uiExp,
	}); err != nil {
		return
	}

	h.broker.events.Publish(hostRec.UserID, protocol.UIStreamEvent{
		Type:      "host_updated",
		Payload:   map[string]any{"host_id": hostRec.ID, "status": "approved", "online": true},
		Timestamp: time.Now().UTC(),
	})

	slog.Info("tether-host connected", "host_id", hostRec.ID, "name", hostRec.Name, "user_id", hostRec.UserID, "version", hc.version)

	// Offload disk-heavy config_sync writes to a serialized per-connection worker so the WS read loop
	// never blocks incoming tool_response frames.
	configCh := make(chan protocol.ConfigSyncPayload, 8)
	var configWG sync.WaitGroup
	configWG.Add(1)
	go func() {
		defer configWG.Done()
		for cs := range configCh {
			if err := h.applyConfigSync(hc.userID, hc.hostID, cs); err != nil {
				slog.Warn("config sync failed", "host_id", hc.hostID, "bundle", cs.Bundle, "err", err)
			}
		}
	}()
	defer func() {
		close(configCh)
		configWG.Wait()
	}()

	// 5. Main tunnel read loop.
	for {
		select {
		case <-ctx.Done():
			return
		case frame, ok := <-readCh:
			if !ok || frame.err != nil {
				return
			}
			var msg protocol.TunnelEnvelope
			if err := json.Unmarshal(frame.data, &msg); err != nil {
				continue
			}
			switch msg.Type {
			case protocol.TunnelToolResponse:
				var tr protocol.ToolResponse
				if err := json.Unmarshal(msg.Payload, &tr); err != nil {
					tr = protocol.ToolResponse{Error: "malformed tool_response"}
				}
				hc.rpcMu.Lock()
				ch, exists := hc.pendingRPC[msg.RequestID]
				if exists {
					delete(hc.pendingRPC, msg.RequestID)
				}
				hc.rpcMu.Unlock()
				if exists {
					select {
					case ch <- tr:
					default:
					}
				}

			case protocol.TunnelTaskEvent:
				var te protocol.HostTaskEvent
				if err := json.Unmarshal(msg.Payload, &te); err == nil {
					sess, sErr := h.broker.store.GetSessionForUser(ctx, te.SessionID, hc.userID)
					if sErr != nil || sess.TargetKind != protocol.TargetHost || sess.Target != hc.hostID {
						slog.Warn("dropped task_event for unauthorized or mismatched session", "host_id", hc.hostID, "session_id", te.SessionID)
						continue
					}
					h.broker.HandleTaskEvent(sandbox.TaskEvent{
						UserID:    hc.userID,
						SessionID: te.SessionID,
						Kind:      te.Kind,
						Task:      te.Task,
					})
				}

			case protocol.TunnelConfigSync:
				var cs protocol.ConfigSyncPayload
				if err := json.Unmarshal(msg.Payload, &cs); err == nil {
					select {
					case configCh <- cs:
					default:
						slog.Warn("dropping config_sync due to full queue", "host_id", hc.hostID, "bundle", cs.Bundle)
					}
				}

			case protocol.TunnelWorkspacesUpdate:
				var wu protocol.WorkspacesUpdatePayload
				if err := json.Unmarshal(msg.Payload, &wu); err == nil {
					h.updateWorkspaces(hc, wu.Workspaces)
				}

			case protocol.TunnelUITokenRefresh:
				hostNow, hErr := h.broker.store.GetHostByID(ctx, hc.hostID)
				if hErr != nil || hostNow.UserID != hc.userID || hostNow.Status != "approved" {
					_ = hc.sendTyped(ctx, protocol.TunnelUITokenResponse, msg.RequestID, protocol.UITokenResponse{
						Error: "host is revoked or not approved",
					})
					return
				}
				tok, exp, tErr := h.mintHostUIToken(ctx, hc.userID, hc.hostID)
				if tErr != nil {
					_ = hc.sendTyped(ctx, protocol.TunnelUITokenResponse, msg.RequestID, protocol.UITokenResponse{
						Error: tErr.Error(),
					})
				} else {
					_ = hc.sendTyped(ctx, protocol.TunnelUITokenResponse, msg.RequestID, protocol.UITokenResponse{
						Token:     tok,
						ExpiresAt: exp,
					})
				}
			}
		}
	}
}

func (h *HostHub) mintHostUIToken(ctx context.Context, userID, hostID string) (string, *time.Time, error) {
	authSrv := h.broker.getAuthServer()
	if authSrv == nil {
		return "", nil, nil
	}
	user, err := h.broker.store.GetUserByID(ctx, userID)
	if err != nil {
		return "", nil, err
	}
	tok, exp, err := authSrv.MintHostUIToken(user, hostID, 0)
	if err != nil {
		return "", nil, err
	}
	return tok, &exp, nil
}

func (h *HostHub) applyConfigSync(userID, hostID string, cs protocol.ConfigSyncPayload) error {
	if h.broker.cfg.DataDir == "" {
		return errors.New("broker DataDir not configured")
	}
	if !isValidHostID(hostID) {
		return fmt.Errorf("invalid host_id %q", hostID)
	}
	if !allowedConfigBundles[cs.Bundle] {
		return fmt.Errorf("disallowed config bundle %q", cs.Bundle)
	}
	userConfigsBase := filepath.Clean(filepath.Join(h.broker.cfg.DataDir, "configs", userID))
	destDir := filepath.Clean(filepath.Join(userConfigsBase, hostID, cs.Bundle))
	if !strings.HasPrefix(destDir, userConfigsBase+string(filepath.Separator)) {
		return errors.New("config sync destination escapes user config directory")
	}

	mu := h.bundleMutex(userID + "/" + hostID + "/" + cs.Bundle)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}

	// Sync files in-place atomically per file so destDir inode stays stable for existing bind mounts.
	keep := make(map[string]struct{}, len(cs.Files))
	for _, f := range cs.Files {
		rel := filepath.Clean(filepath.FromSlash(strings.TrimLeft(f.RelPath, "/")))
		if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			continue
		}
		target := filepath.Join(destDir, rel)
		if !strings.HasPrefix(target, destDir+string(filepath.Separator)) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		tmpFile, err := os.CreateTemp(filepath.Dir(target), ".sync-*.tmp")
		if err != nil {
			return err
		}
		tmpName := tmpFile.Name()
		if _, err := tmpFile.Write(f.Content); err != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpName)
			return err
		}
		if err := tmpFile.Chmod(0o644); err != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpName)
			return err
		}
		if err := tmpFile.Close(); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		if err := os.Rename(tmpName, target); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		keep[rel] = struct{}{}
	}

	// Prune stale files and empty subdirectories no longer present in the bundle.
	var staleDirs []string
	_ = filepath.WalkDir(destDir, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil || p == destDir {
			return nil
		}
		rel, rErr := filepath.Rel(destDir, p)
		if rErr != nil {
			return nil
		}
		if d.IsDir() {
			staleDirs = append(staleDirs, p)
			return nil
		}
		if _, ok := keep[rel]; !ok {
			_ = os.Remove(p)
		}
		return nil
	})
	for i := len(staleDirs) - 1; i >= 0; i-- {
		_ = os.Remove(staleDirs[i]) // only removes if empty
	}
	return nil
}
