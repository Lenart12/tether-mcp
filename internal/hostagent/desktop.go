package hostagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

const activeSleepGrace = 2 * time.Minute

// NotificationRecord represents a desktop notification received over the host tunnel.
type NotificationRecord struct {
	ID         string    `json:"id"`
	SessionID  string    `json:"session_id,omitempty"`
	Title      string    `json:"title"`
	Body       string    `json:"body"`
	Level      string    `json:"level"`
	ReceivedAt time.Time `json:"received_at"`
}

// LocalAuthCode holds an active standalone OAuth approval code for display in the desktop UI.
type LocalAuthCode struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
}

// HostStatusSnapshot describes the live desktop host state exposed to Wails UI & tray.
type HostStatusSnapshot struct {
	HostID           string                   `json:"host_id"`
	HostName         string                   `json:"host_name"`
	PublicKey        string                   `json:"public_key"`
	IdentityPath     string                   `json:"identity_path"`
	BrokerURL        string                   `json:"broker_url"`
	BrokerWebURL     string                   `json:"broker_web_url,omitempty"`
	Standalone       bool                     `json:"standalone"`
	DefaultWorkspace string                   `json:"default_workspace"`
	Status           string                   `json:"status"`
	Message          string                   `json:"message"`
	HasUIToken       bool                     `json:"has_ui_token"`
	SSEConnected     bool                     `json:"sse_connected"`
	SleepMode        SleepMode                `json:"sleep_mode"`
	SleepInhibited   bool                     `json:"sleep_inhibited"`
	SleepBackend     string                   `json:"sleep_backend,omitempty"`
	KeepInTray       bool                     `json:"keep_in_tray"`
	StartMinimized   bool                     `json:"start_minimized"`
	RunningTasks     int                      `json:"running_tasks"`
	ActiveSessions   int                      `json:"active_sessions"`
	Workspaces       []protocol.WorkspaceInfo `json:"workspaces"`
	Notifications    []NotificationRecord     `json:"notifications"`
	LocalAuthCode    *LocalAuthCode           `json:"local_auth_code,omitempty"`
	UpdatedAt        time.Time                `json:"updated_at"`
}

// DesktopRuntime coordinates the local host Client, persisted ConfigManager,
// 3-mode SleepInhibitor, authenticated Broker REST proxy, and Broker SSE-to-UI bridge.
type DesktopRuntime struct {
	client    *Client
	cfgMgr    *ConfigManager
	sleep     *SleepInhibitor
	httpCli   *http.Client
	sseCli    *http.Client
	sseKickCh chan struct{}

	mu                  sync.RWMutex
	status              string
	message             string
	sseConnected        bool
	sseCancel           context.CancelFunc
	standaloneActive    bool
	standaloneLocalURL  string
	standalonePublicURL string
	standaloneUIToken   string
	localAuthCode       *LocalAuthCode
	activeSessions      map[string]bool
	notifs              []NotificationRecord
	updatedAt           time.Time
	externalNotify      DesktopNotifier
	onStatusChange      func(HostStatusSnapshot)
	onConfigChange      func(ConfigView)
	onUIEvent           func(protocol.UIStreamEvent)
	onSSEState          func(bool)
}

// NewDesktopRuntime creates a unified desktop runtime around client and cfgMgr.
func NewDesktopRuntime(client *Client, cfgMgr *ConfigManager) *DesktopRuntime {
	now := time.Now().UTC()
	rt := &DesktopRuntime{
		client:         client,
		cfgMgr:         cfgMgr,
		sleep:          NewSleepInhibitor(),
		httpCli:        protocol.NewHTTPClient(30 * time.Second),
		sseCli:         protocol.NewHTTPClient(0),
		sseKickCh:      make(chan struct{}, 1),
		status:         "starting",
		message:        "Initializing host agent",
		activeSessions: make(map[string]bool),
		notifs:         []NotificationRecord{},
		updatedAt:      now,
	}
	if client != nil {
		rt.externalNotify = client.NotificationHandler()
		client.SetStatusHandler(func(st, msg string) {
			rt.SetStatus(st, msg)
		})
		client.SetNotificationHandler(func(n protocol.DesktopNotifyPayload) {
			rt.RecordNotification(n)
		})
		client.SetTokenChangeHandler(func(hasTok bool) {
			rt.kickSSE()
			rt.emitStatus()
		})
		client.SetActivityHandler(func() {
			rt.ReconcileSleep()
		})
	}
	if cfgMgr != nil {
		rt.applyPolicy(cfgMgr.Effective())
	}
	rt.ReconcileSleep()
	return rt
}

func (r *DesktopRuntime) applyPolicy(eff PersistedConfig) {
	if r.client != nil && r.client.Executor() != nil {
		r.client.Executor().SetPolicy(PolicyFromConfig(eff))
	}
}

// SetStatusListener registers a callback invoked whenever HostStatusSnapshot changes.
func (r *DesktopRuntime) SetStatusListener(fn func(HostStatusSnapshot)) {
	r.mu.Lock()
	r.onStatusChange = fn
	r.mu.Unlock()
}

// SetConfigListener registers a callback invoked whenever ConfigView changes.
func (r *DesktopRuntime) SetConfigListener(fn func(ConfigView)) {
	r.mu.Lock()
	r.onConfigChange = fn
	r.mu.Unlock()
}

// SetUIEventListener registers a callback receiving bridged Broker UIStreamEvents.
func (r *DesktopRuntime) SetUIEventListener(fn func(protocol.UIStreamEvent)) {
	r.mu.Lock()
	r.onUIEvent = fn
	r.mu.Unlock()
}

// SetSSEStateListener registers a callback invoked when the Broker SSE bridge connects or drops.
func (r *DesktopRuntime) SetSSEStateListener(fn func(bool)) {
	r.mu.Lock()
	r.onSSEState = fn
	r.mu.Unlock()
}

// SetStatus records the current tunnel/pairing status and notifies listeners.
func (r *DesktopRuntime) SetStatus(st, msg string) {
	r.mu.Lock()
	if r.standaloneActive {
		r.mu.Unlock()
		return
	}
	r.status = st
	r.message = msg
	r.updatedAt = time.Now().UTC()
	r.mu.Unlock()
	r.ReconcileSleep()
	r.emitStatus()
}

// SetStandaloneBackend routes API proxy and SSE bridge traffic to an embedded standalone server.
func (r *DesktopRuntime) SetStandaloneBackend(localBaseURL, publicWebURL, uiToken string) {
	r.mu.Lock()
	r.standaloneActive = true
	r.standaloneLocalURL = strings.TrimRight(strings.TrimSpace(localBaseURL), "/")
	r.standalonePublicURL = strings.TrimRight(strings.TrimSpace(publicWebURL), "/")
	r.standaloneUIToken = strings.TrimSpace(uiToken)
	r.status = "connected"
	r.message = "Running in standalone mode"
	r.updatedAt = time.Now().UTC()
	cancel := r.sseCancel
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	r.kickSSE()
	r.ReconcileSleep()
	r.emitStatus()
}

// SetStandaloneUIToken swaps in a renewed UI token for the running standalone backend.
func (r *DesktopRuntime) SetStandaloneUIToken(uiToken string) {
	r.mu.Lock()
	if r.standaloneActive {
		r.standaloneUIToken = strings.TrimSpace(uiToken)
	}
	r.mu.Unlock()
}

// ClearStandaloneBackend disables standalone routing and restores remote broker routing.
func (r *DesktopRuntime) ClearStandaloneBackend() {
	r.mu.Lock()
	r.standaloneActive = false
	r.standaloneLocalURL = ""
	r.standalonePublicURL = ""
	r.standaloneUIToken = ""
	r.activeSessions = make(map[string]bool)
	r.updatedAt = time.Now().UTC()
	cancel := r.sseCancel
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	r.kickSSE()
	r.ReconcileSleep()
	r.emitStatus()
}

func (r *DesktopRuntime) backendTarget() (baseURL, token string, standalone bool) {
	r.mu.RLock()
	if r.standaloneActive {
		base := r.standaloneLocalURL
		tok := r.standaloneUIToken
		r.mu.RUnlock()
		return base, tok, true
	}
	r.mu.RUnlock()
	if r.client == nil {
		return "", "", false
	}
	tok, _ := r.client.UIToken()
	return strings.TrimRight(r.client.BrokerWebURL(), "/"), tok, false
}

// RecordNotification appends a desktop notification (capped at 100 items) and forwards it to the OS notifier.
func (r *DesktopRuntime) RecordNotification(n protocol.DesktopNotifyPayload) {
	rec := NotificationRecord{
		ID:         fmt.Sprintf("notif_%d", time.Now().UTC().UnixNano()),
		SessionID:  n.SessionID,
		Title:      strings.TrimSpace(n.Title),
		Body:       strings.TrimSpace(n.Body),
		Level:      strings.TrimSpace(n.Level),
		ReceivedAt: time.Now().UTC(),
	}
	if rec.Title == "" {
		rec.Title = "Tether Notification"
	}
	if rec.Level == "" {
		rec.Level = "info"
	}

	r.mu.Lock()
	r.notifs = append([]NotificationRecord{rec}, r.notifs...)
	if len(r.notifs) > 100 {
		r.notifs = r.notifs[:100]
	}
	r.updatedAt = rec.ReceivedAt
	fn := r.externalNotify
	r.mu.Unlock()

	if fn != nil {
		go fn(n)
	}
	r.emitStatus()
}

// ClearNotifications clears the recorded desktop notification history.
func (r *DesktopRuntime) ClearNotifications() {
	r.mu.Lock()
	r.notifs = []NotificationRecord{}
	r.updatedAt = time.Now().UTC()
	r.mu.Unlock()
	r.emitStatus()
}

// ConfigView returns the current stored + CLI-overridden config view.
func (r *DesktopRuntime) ConfigView() ConfigView {
	if r.cfgMgr == nil {
		return ConfigView{}
	}
	return r.cfgMgr.View()
}

// ApplyConfigPatch saves config updates, applies them to the tunnel client & sleep inhibitor, and notifies UI/tray.
func (r *DesktopRuntime) ApplyConfigPatch(p ConfigPatch) (ConfigView, error) {
	if r.cfgMgr == nil {
		return ConfigView{}, errors.New("config manager not initialized")
	}
	view, connChanged, err := r.cfgMgr.ApplyPatch(p)
	if err != nil {
		return ConfigView{}, err
	}
	if r.client != nil && connChanged {
		eff := view.Effective
		r.client.UpdateConfig(
			eff.BrokerURL,
			eff.HostName,
			eff.DefaultWorkspace,
			eff.WorkspaceRoots,
			eff.HomeDir,
			eff.AllowInsecureWS,
			p.PairingCode,
			true,
		)
	}
	r.applyPolicy(view.Effective)
	r.ReconcileSleep()
	r.emitConfig(view)
	r.emitStatus()
	return view, nil
}

// SetSleepMode updates sleep_mode in config.json and immediately reconciles the OS sleep inhibitor.
func (r *DesktopRuntime) SetSleepMode(mode SleepMode) (ConfigView, error) {
	m := string(mode)
	return r.ApplyConfigPatch(ConfigPatch{SleepMode: &m})
}

// ReconcileSleep evaluates the effective SleepMode and acquires or releases the OS sleep lock.
func (r *DesktopRuntime) ReconcileSleep() {
	if r.sleep == nil {
		return
	}
	mode := SleepModeOff
	if r.cfgMgr != nil {
		mode = r.cfgMgr.Effective().SleepMode
	}

	r.mu.RLock()
	activeSessCount := len(r.activeSessions)
	r.mu.RUnlock()

	want := false
	reason := ""
	switch mode {
	case SleepModeAlways:
		want = true
		reason = "Tether Host running (Always Awake)"
	case SleepModeWhileActive:
		localBusy := r.client != nil && r.client.HasLocalActivity(activeSleepGrace)
		if localBusy || activeSessCount > 0 {
			want = true
			reason = "Tether Host active session or background task"
		}
	default:
		want = false
	}

	prev := r.sleep.Active()
	now := r.sleep.SetActive(want, reason)
	if prev != now {
		r.emitStatus()
	}
}

// Close releases OS sleep locks.
func (r *DesktopRuntime) Close() {
	if r.sleep != nil {
		r.sleep.Close()
	}
}

// SetLocalAuthCode publishes an active standalone OAuth approval code to the desktop UI.
func (r *DesktopRuntime) SetLocalAuthCode(code string, expiresAt time.Time) {
	r.mu.Lock()
	r.localAuthCode = &LocalAuthCode{
		Code:      strings.TrimSpace(code),
		ExpiresAt: expiresAt.UTC(),
	}
	r.updatedAt = time.Now().UTC()
	r.mu.Unlock()
	r.emitStatus()
}

// ClearLocalAuthCode removes any displayed standalone OAuth approval code.
func (r *DesktopRuntime) ClearLocalAuthCode() {
	r.mu.Lock()
	if r.localAuthCode == nil {
		r.mu.Unlock()
		return
	}
	r.localAuthCode = nil
	r.updatedAt = time.Now().UTC()
	r.mu.Unlock()
	r.emitStatus()
}

// Snapshot returns a thread-safe HostStatusSnapshot for the UI and tray.
func (r *DesktopRuntime) Snapshot() HostStatusSnapshot {
	r.mu.RLock()
	status := r.status
	msg := r.message
	sseConn := r.sseConnected
	activeSess := len(r.activeSessions)
	updatedAt := r.updatedAt
	notifs := append([]NotificationRecord(nil), r.notifs...)
	standaloneActive := r.standaloneActive
	standalonePublicURL := r.standalonePublicURL
	var localCode *LocalAuthCode
	if r.localAuthCode != nil && time.Now().UTC().Before(r.localAuthCode.ExpiresAt) {
		cp := *r.localAuthCode
		localCode = &cp
	}
	r.mu.RUnlock()

	snap := HostStatusSnapshot{
		Status:         status,
		Message:        msg,
		SSEConnected:   sseConn,
		ActiveSessions: activeSess,
		Notifications:  notifs,
		LocalAuthCode:  localCode,
		UpdatedAt:      updatedAt,
	}
	if r.cfgMgr != nil {
		eff := r.cfgMgr.Effective()
		snap.SleepMode = eff.SleepMode
		snap.KeepInTray = eff.KeepInTray
		snap.StartMinimized = eff.StartMinimized
		snap.BrokerURL = eff.BrokerURL
		snap.HostName = eff.HostName
		snap.DefaultWorkspace = eff.DefaultWorkspace
	}
	if r.sleep != nil {
		snap.SleepInhibited = r.sleep.Active()
		snap.SleepBackend = r.sleep.Backend()
	}
	if r.client != nil {
		cfg := r.client.ConfigSnapshot()
		snap.HostID = r.client.Identity().HostID
		snap.PublicKey = r.client.Identity().PublicKeyBase64()
		snap.IdentityPath = r.client.IdentityPath()
		snap.HostName = cfg.HostName
		snap.BrokerURL = cfg.BrokerURL
		snap.BrokerWebURL = r.client.BrokerWebURL()
		snap.DefaultWorkspace = cfg.DefaultWorkspace
		snap.HasUIToken = r.client.HasUIToken()
		snap.Workspaces = DiscoverHostWorkspaces(cfg.WorkspaceRoots, cfg.HomeDir)
		if r.client.Executor() != nil {
			snap.RunningTasks = r.client.Executor().RunningTaskCount()
		}
	}
	if standaloneActive {
		snap.Status = "connected"
		snap.HasUIToken = true
		snap.BrokerWebURL = standalonePublicURL
		snap.Standalone = true
	}
	return snap
}

func (r *DesktopRuntime) emitStatus() {
	r.mu.RLock()
	fn := r.onStatusChange
	r.mu.RUnlock()
	if fn != nil {
		fn(r.Snapshot())
	}
}

func (r *DesktopRuntime) emitConfig(v ConfigView) {
	r.mu.RLock()
	fn := r.onConfigChange
	r.mu.RUnlock()
	if fn != nil {
		fn(v)
	}
}

func (r *DesktopRuntime) kickSSE() {
	baseURL, tok, _ := r.backendTarget()
	if baseURL == "" || tok == "" {
		r.mu.RLock()
		cancel := r.sseCancel
		r.mu.RUnlock()
		if cancel != nil {
			cancel()
		}
	}
	select {
	case r.sseKickCh <- struct{}{}:
	default:
	}
}

// RunBackground runs the periodic sleep reconciler and Broker SSE-to-UI event bridge until ctx is canceled.
func (r *DesktopRuntime) RunBackground(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		r.runSleepLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		r.RunSSEBridge(ctx)
	}()
	wg.Wait()
}

func (r *DesktopRuntime) runSleepLoop(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.ReconcileSleep()
		}
	}
}

// BrokerProxyHandler returns an http.Handler for Wails AssetServer.Handler that proxies
// /api/* requests to the configured Tether Broker with the RAM-only host UI Bearer JWT.
func (r *DesktopRuntime) BrokerProxyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.URL.Path, "/api/") {
			http.NotFound(w, req)
			return
		}
		baseURL, tok, isStandalone := r.backendTarget()
		if !isStandalone && r.client == nil {
			writeProxyError(w, http.StatusServiceUnavailable, "host client not initialized")
			return
		}
		if baseURL == "" {
			writeProxyError(w, http.StatusServiceUnavailable, "broker URL not configured")
			return
		}
		if tok == "" {
			writeProxyError(w, http.StatusUnauthorized, "host is not paired or approved yet")
			return
		}

		// Buffer small request bodies so we can seamlessly retry once on 401 token expiry.
		var bodyBytes []byte
		if req.Body != nil {
			var err error
			bodyBytes, err = io.ReadAll(io.LimitReader(req.Body, 4<<20))
			if err != nil {
				writeProxyError(w, http.StatusBadRequest, "failed to read request body")
				return
			}
		}

		targetURL := baseURL + req.URL.RequestURI()
		doReq := func(bearer string) (*http.Response, error) {
			var bodyReader io.Reader
			if len(bodyBytes) > 0 {
				bodyReader = bytes.NewReader(bodyBytes)
			}
			upReq, err := http.NewRequestWithContext(req.Context(), req.Method, targetURL, bodyReader)
			if err != nil {
				return nil, err
			}
			if ct := req.Header.Get("Content-Type"); ct != "" {
				upReq.Header.Set("Content-Type", ct)
			}
			if acc := req.Header.Get("Accept"); acc != "" {
				upReq.Header.Set("Accept", acc)
			}
			upReq.Header.Set("Authorization", "Bearer "+bearer)
			return r.httpCli.Do(upReq)
		}

		resp, err := doReq(tok)
		if err != nil {
			writeProxyError(w, http.StatusBadGateway, fmt.Sprintf("broker unreachable: %v", err))
			return
		}
		if resp.StatusCode == http.StatusUnauthorized {
			_ = resp.Body.Close()
			if !isStandalone && r.client != nil {
				if freshTok, _, rErr := r.client.RefreshUIToken(req.Context()); rErr == nil && freshTok != "" {
					resp, err = doReq(freshTok)
					if err != nil {
						writeProxyError(w, http.StatusBadGateway, fmt.Sprintf("broker unreachable: %v", err))
						return
					}
				} else {
					writeProxyError(w, http.StatusUnauthorized, "host UI session expired or revoked")
					return
				}
			} else {
				writeProxyError(w, http.StatusUnauthorized, "host UI session expired or revoked")
				return
			}
		}
		defer resp.Body.Close()

		for k, vals := range resp.Header {
			lk := strings.ToLower(k)
			if lk == "connection" || lk == "keep-alive" || lk == "transfer-encoding" || lk == "set-cookie" {
				continue
			}
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
}

// DownloadWorkspaceFile downloads a file from a persistent sandbox workspace on the Broker
// using the host UI Bearer JWT and writes it atomically to destPath.
func (r *DesktopRuntime) DownloadWorkspaceFile(ctx context.Context, workspace, relPath, destPath string) error {
	baseURL, tok, isStandalone := r.backendTarget()
	if !isStandalone && r.client == nil {
		return errors.New("host client not initialized")
	}
	if baseURL == "" {
		return errors.New("broker URL not configured")
	}
	if tok == "" {
		return errors.New("host is not connected to broker")
	}
	dlURL := fmt.Sprintf("%s/api/workspaces/%s/download?path=%s",
		baseURL, url.PathEscape(workspace), url.QueryEscape(relPath))

	fetch := func(bearer string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		return r.httpCli.Do(req)
	}

	resp, err := fetch(tok)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		if isStandalone || r.client == nil {
			return errors.New("unauthorized downloading workspace file")
		}
		freshTok, _, rErr := r.client.RefreshUIToken(ctx)
		if rErr != nil || freshTok == "" {
			return errors.New("unauthorized downloading workspace file")
		}
		resp, err = fetch(freshTok)
		if err != nil {
			return err
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("download failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tether-dl-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// RunSSEBridge connects to the Broker's /api/events/stream with the host UI Bearer JWT
// and forwards UIStreamEvents to the registered UI listener while tracking active host sessions.
func (r *DesktopRuntime) RunSSEBridge(ctx context.Context) {
	backoff := 500 * time.Millisecond
	const maxBackoff = 10 * time.Second

	for {
		if ctx.Err() != nil {
			r.setSSEState(false)
			return
		}
		baseURL, tok, _ := r.backendTarget()
		if baseURL == "" || tok == "" {
			r.setSSEState(false)
			select {
			case <-ctx.Done():
				return
			case <-r.sseKickCh:
				backoff = 500 * time.Millisecond
				continue
			case <-time.After(2 * time.Second):
				continue
			}
		}

		connected, err := r.streamSSEOnce(ctx)
		r.setSSEState(false)
		if ctx.Err() != nil {
			return
		}
		if connected {
			backoff = 500 * time.Millisecond
		}
		if err != nil {
			slog.Debug("desktop SSE bridge disconnected", "err", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-r.sseKickCh:
			backoff = 500 * time.Millisecond
		case <-time.After(backoff):
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func (r *DesktopRuntime) setSSEState(connected bool) {
	r.mu.Lock()
	changed := r.sseConnected != connected
	r.sseConnected = connected
	fn := r.onSSEState
	r.mu.Unlock()
	if changed {
		if fn != nil {
			fn(connected)
		}
		r.emitStatus()
	}
}

func (r *DesktopRuntime) streamSSEOnce(ctx context.Context) (bool, error) {
	baseURL, tok, isStandalone := r.backendTarget()
	if baseURL == "" || tok == "" {
		return false, errors.New("missing broker URL or UI token")
	}

	streamCtx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.sseCancel = cancel
	r.mu.Unlock()
	defer func() {
		cancel()
		r.mu.Lock()
		r.sseCancel = nil
		r.mu.Unlock()
	}()

	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, baseURL+"/api/events/stream", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "text/event-stream")

	resp, err := r.sseCli.Do(req)
	if err != nil {
		return false, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		if !isStandalone && r.client != nil {
			if _, _, rErr := r.client.RefreshUIToken(ctx); rErr != nil {
				return false, rErr
			}
			return false, errors.New("ui token refreshed after 401")
		}
		return false, errors.New("unauthorized SSE stream")
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return false, fmt.Errorf("SSE stream returned HTTP %d", resp.StatusCode)
	}
	defer resp.Body.Close()

	// Refresh active sessions snapshot for SleepModeWhileActive tracking.
	go r.refreshActiveHostSessions(ctx)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var eventName string
	var dataLines []string
	connected := false

	dispatch := func() {
		if len(dataLines) == 0 {
			eventName = ""
			return
		}
		raw := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		evType := eventName
		eventName = ""

		var ev protocol.UIStreamEvent
		if uErr := json.Unmarshal([]byte(raw), &ev); uErr != nil {
			return
		}
		if ev.Type == "" {
			ev.Type = evType
		}
		if ev.Type == "connected" {
			connected = true
			r.setSSEState(true)
		}
		r.trackSessionEvent(ev)

		r.mu.RLock()
		cb := r.onUIEvent
		r.mu.RUnlock()
		if cb != nil {
			cb(ev)
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			dispatch()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	dispatch()
	return connected, scanner.Err()
}

func (r *DesktopRuntime) refreshActiveHostSessions(ctx context.Context) {
	baseURL, tok, _ := r.backendTarget()
	if baseURL == "" || tok == "" || r.client == nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/sessions", nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := r.httpCli.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return
	}
	defer resp.Body.Close()

	var body struct {
		Sessions []protocol.SessionInfo `json:"sessions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return
	}
	myHostID := r.client.Identity().HostID
	next := make(map[string]bool)
	for _, s := range body.Sessions {
		if s.State == "active" && s.TargetKind == protocol.TargetHost && s.Target == myHostID {
			next[s.ID] = true
		}
	}
	r.mu.Lock()
	r.activeSessions = next
	r.mu.Unlock()
	r.ReconcileSleep()
}

func (r *DesktopRuntime) trackSessionEvent(ev protocol.UIStreamEvent) {
	if ev.Type != "session_updated" || r.client == nil {
		return
	}
	raw, err := json.Marshal(ev.Payload)
	if err != nil {
		return
	}
	var s protocol.SessionInfo
	if err := json.Unmarshal(raw, &s); err != nil || s.ID == "" {
		return
	}
	if s.TargetKind != protocol.TargetHost || s.Target != r.client.Identity().HostID {
		return
	}
	r.mu.Lock()
	if s.State == "active" {
		r.activeSessions[s.ID] = true
	} else {
		delete(r.activeSessions, s.ID)
	}
	r.mu.Unlock()
	r.ReconcileSleep()
}

func writeProxyError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// OpenInBrowser opens targetURL in the desktop browser if available.
func OpenInBrowser(targetURL string) {
	if strings.TrimSpace(targetURL) == "" {
		return
	}
	switch {
	case hasCmd("xdg-open"):
		startAndReap(exec.Command("xdg-open", targetURL))
	case hasCmd("open"):
		startAndReap(exec.Command("open", targetURL))
	case hasCmd("cmd"):
		cmd := exec.Command("cmd", "/c", "start", "", targetURL)
		hideSubprocessWindow(cmd)
		startAndReap(cmd)
	}
}

func hasCmd(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}
