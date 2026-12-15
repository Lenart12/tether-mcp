package hostagent

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/version"
)

// DesktopNotifier sends an OS desktop notification (overrideable in tests/Wails runtime).
type DesktopNotifier func(n protocol.DesktopNotifyPayload)

// Config configures the host agent tunnel client.
type Config struct {
	BrokerURL        string // Broker base or /ws/host URL
	AllowInsecureWS  bool   // Allow cleartext ws:// to non-loopback brokers (dev only)
	PairingCode      string // single-use pairing code from Tether UI for first-time pairing
	UserEmail        string // optional informational label only
	HostName         string
	IdentityPath     string
	HomeDir          string
	WorkspaceRoots   []string
	DefaultWorkspace string
	SecurityMode     SecurityMode
	AllowShell       *bool // nil defaults to true
	DirectoryRules   []DirectoryRule
	Interactive      bool // Keep Run alive waiting for UI reconfiguration when unconfigured/revoked/rejected
	OnStatusChange   func(status, message string)
	OnDesktopNotify  DesktopNotifier
	OnTokenChange    func(hasToken bool)
}

type tunnelConn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
}

func (tc *tunnelConn) sendEnvelope(ctx context.Context, msgType, reqID string, payload any) error {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		raw = b
	}
	data, err := json.Marshal(protocol.TunnelEnvelope{
		Type:      msgType,
		RequestID: reqID,
		Payload:   raw,
	})
	if err != nil {
		return err
	}
	tc.writeMu.Lock()
	defer tc.writeMu.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return tc.ws.Write(wCtx, websocket.MessageText, data)
}

var (
	errHostRevoked  = errors.New("host revoked by broker")
	errHostRejected = errors.New("host pairing rejected")
)

// Client maintains an outbound WebSocket tunnel from tether-host to tether-broker.
type Client struct {
	cfg      Config
	id       *Identity
	idPath   string
	exec     *Executor
	syncer   *ConfigSyncer
	notifier DesktopNotifier

	mu            sync.Mutex
	active        *tunnelConn
	connCancel    context.CancelFunc
	uiToken       string
	uiTokenExp    time.Time
	tokenWaiters  map[string]chan protocol.UITokenResponse
	onTokenChange func(hasToken bool)
	onActivity    func()
	inFlightTools int
	lastToolAt    time.Time
	reconfigCh    chan struct{}
}

// NewClient creates a host tunnel client, loads or creates its Ed25519 identity,
// and initializes the local tool executor and skills & rules watcher.
func NewClient(cfg Config) (*Client, error) {
	idPath := cfg.IdentityPath
	if strings.TrimSpace(idPath) == "" {
		idPath = DefaultIdentityPath()
	}
	cfg.IdentityPath = idPath
	id, err := LoadOrCreateIdentity(idPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.HostName) == "" {
		if hn, hErr := os.Hostname(); hErr == nil && hn != "" {
			cfg.HostName = hn
		} else {
			cfg.HostName = id.HostID
		}
	}
	if strings.TrimSpace(cfg.DefaultWorkspace) == "" {
		if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
			cfg.DefaultWorkspace = home
		} else {
			cfg.DefaultWorkspace = "."
		}
	}
	if len(cfg.WorkspaceRoots) == 0 {
		cfg.WorkspaceRoots = []string{cfg.DefaultWorkspace}
	}

	c := &Client{
		cfg:           cfg,
		id:            id,
		idPath:        idPath,
		notifier:      cfg.OnDesktopNotify,
		onTokenChange: cfg.OnTokenChange,
		tokenWaiters:  make(map[string]chan protocol.UITokenResponse),
		reconfigCh:    make(chan struct{}, 1),
	}
	if c.notifier == nil {
		c.notifier = sendOSNotification
	}

	secMode, err := NormalizeSecurityMode(string(cfg.SecurityMode))
	if err != nil {
		return nil, err
	}
	cfg.SecurityMode = secMode
	allowShell := true
	if cfg.AllowShell != nil {
		allowShell = *cfg.AllowShell
	}
	rules, err := NormalizeDirectoryRules(cfg.DirectoryRules, cfg.HomeDir)
	if err != nil {
		return nil, err
	}
	cfg.DirectoryRules = rules

	c.exec = NewExecutor(func(ev protocol.HostTaskEvent) {
		_ = c.sendEnvelope(context.Background(), protocol.TunnelTaskEvent, "", ev)
		c.notifyActivity()
	})
	c.exec.SetHomeDir(cfg.HomeDir)
	c.exec.SetPolicy(HostPolicy{
		SecurityMode:     secMode,
		AllowShell:       allowShell,
		HomeDir:          cfg.HomeDir,
		WorkspaceRoots:   cfg.WorkspaceRoots,
		DefaultWorkspace: cfg.DefaultWorkspace,
		DirectoryRules:   rules,
	})
	c.syncer = NewConfigSyncer(cfg.HomeDir, func(payload protocol.ConfigSyncPayload) {
		_ = c.sendEnvelope(context.Background(), protocol.TunnelConfigSync, "", payload)
	})
	c.syncer.SetOnProjectsChanged(func() {
		c.pushWorkspaces(context.Background())
	})

	return c, nil
}

// Identity returns the host's ML-DSA-87 identity.
func (c *Client) Identity() *Identity {
	return c.id
}

// IdentityPath returns the filesystem path of the persisted ML-DSA-87 identity JSON.
func (c *Client) IdentityPath() string {
	return c.idPath
}

// ConfigSnapshot returns a safe copy of the client's current runtime configuration.
func (c *Client) ConfigSnapshot() Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := c.cfg
	cp.WorkspaceRoots = append([]string(nil), c.cfg.WorkspaceRoots...)
	cp.DirectoryRules = append([]DirectoryRule(nil), c.cfg.DirectoryRules...)
	return cp
}

func (c *Client) pushWorkspaces(ctx context.Context) {
	cfgSnap := c.ConfigSnapshot()
	ws := DiscoverHostWorkspaces(cfgSnap.WorkspaceRoots, cfgSnap.HomeDir)
	_ = c.sendEnvelope(ctx, protocol.TunnelWorkspacesUpdate, "", protocol.WorkspacesUpdatePayload{
		Workspaces: ws,
	})
}

// BrokerWebURL returns the HTTP(S) base URL of the configured broker, or "".
func (c *Client) BrokerWebURL() string {
	c.mu.Lock()
	raw := c.cfg.BrokerURL
	c.mu.Unlock()
	return brokerWebURL(raw)
}

// Executor returns the host's local tool executor.
func (c *Client) Executor() *Executor {
	return c.exec
}

// UIToken returns the current host-bound UI JWT (in RAM only) and its expiry timestamp.
func (c *Client) UIToken() (string, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.uiToken, c.uiTokenExp
}

// HasUIToken reports whether the client holds a non-empty host UI JWT.
func (c *Client) HasUIToken() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.uiToken != ""
}

// ClearUIToken clears the in-memory host UI JWT and notifies listeners.
func (c *Client) ClearUIToken() {
	c.setUIToken("", time.Time{})
}

// ResetTaskEventCallback restores the default tunnel task event callback on the executor.
func (c *Client) ResetTaskEventCallback() {
	if c.exec == nil {
		return
	}
	c.exec.SetTaskEventCallback(func(ev protocol.HostTaskEvent) {
		_ = c.sendEnvelope(context.Background(), protocol.TunnelTaskEvent, "", ev)
		c.notifyActivity()
	})
}

func (c *Client) setUIToken(tok string, exp time.Time) {
	c.mu.Lock()
	prev := c.uiToken != ""
	c.uiToken = tok
	c.uiTokenExp = exp
	now := c.uiToken != ""
	fn := c.onTokenChange
	c.mu.Unlock()
	if fn != nil && (prev != now || now) {
		fn(now)
	}
}

// SetTokenChangeHandler registers a callback invoked when the host UI JWT becomes available, refreshes, or clears.
func (c *Client) SetTokenChangeHandler(fn func(hasToken bool)) {
	c.mu.Lock()
	c.onTokenChange = fn
	c.mu.Unlock()
}

// SetActivityHandler registers a callback invoked when tool execution or background task state changes.
func (c *Client) SetActivityHandler(fn func()) {
	c.mu.Lock()
	c.onActivity = fn
	c.mu.Unlock()
}

func (c *Client) notifyActivity() {
	c.mu.Lock()
	fn := c.onActivity
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// HasLocalActivity reports whether tools are executing, background tasks are running, or a tool ran within grace.
func (c *Client) HasLocalActivity(grace time.Duration) bool {
	if c.exec != nil && c.exec.RunningTaskCount() > 0 {
		return true
	}
	c.mu.Lock()
	inFlight := c.inFlightTools
	last := c.lastToolAt
	c.mu.Unlock()
	if inFlight > 0 {
		return true
	}
	if !last.IsZero() && grace > 0 && time.Since(last) < grace {
		return true
	}
	return false
}

// RefreshUIToken requests a fresh host-bound UI JWT over the active WebSocket tunnel.
func (c *Client) RefreshUIToken(ctx context.Context) (string, time.Time, error) {
	tc := c.getActiveConn()
	if tc == nil {
		return "", time.Time{}, errors.New("host tunnel not connected")
	}
	reqID := "tok_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	ch := make(chan protocol.UITokenResponse, 1)

	c.mu.Lock()
	c.tokenWaiters[reqID] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.tokenWaiters, reqID)
		c.mu.Unlock()
	}()

	if err := tc.sendEnvelope(ctx, protocol.TunnelUITokenRefresh, reqID, nil); err != nil {
		return "", time.Time{}, err
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case resp := <-ch:
		if resp.Error != "" {
			return "", time.Time{}, errors.New(resp.Error)
		}
		if resp.Token == "" {
			return "", time.Time{}, errors.New("broker returned empty ui token")
		}
		var exp time.Time
		if resp.ExpiresAt != nil {
			exp = *resp.ExpiresAt
		} else {
			exp = time.Now().UTC().Add(15 * time.Minute)
		}
		c.setUIToken(resp.Token, exp)
		return resp.Token, exp, nil
	case <-waitCtx.Done():
		return "", time.Time{}, waitCtx.Err()
	}
}

// UpdateConfig updates runtime configuration fields and optionally forces an immediate tunnel reconnect.
func (c *Client) UpdateConfig(brokerURL, hostName, defaultWorkspace string, workspaceRoots []string, homeDir string, allowInsecure bool, pairingCode string, reconnect bool) {
	c.mu.Lock()
	prevBroker := c.cfg.BrokerURL
	c.cfg.BrokerURL = strings.TrimSpace(brokerURL)
	if strings.TrimSpace(hostName) != "" {
		c.cfg.HostName = strings.TrimSpace(hostName)
	}
	if strings.TrimSpace(defaultWorkspace) != "" {
		c.cfg.DefaultWorkspace = strings.TrimSpace(defaultWorkspace)
	}
	if len(workspaceRoots) > 0 {
		c.cfg.WorkspaceRoots = append([]string(nil), workspaceRoots...)
	} else if c.cfg.DefaultWorkspace != "" {
		c.cfg.WorkspaceRoots = []string{c.cfg.DefaultWorkspace}
	}
	if strings.TrimSpace(homeDir) != "" {
		c.cfg.HomeDir = strings.TrimSpace(homeDir)
		if c.exec != nil {
			c.exec.SetHomeDir(c.cfg.HomeDir)
		}
	}
	c.cfg.AllowInsecureWS = allowInsecure
	if strings.TrimSpace(pairingCode) != "" {
		c.cfg.PairingCode = strings.TrimSpace(pairingCode)
	}
	cancel := c.connCancel
	c.mu.Unlock()

	if prevBroker != strings.TrimSpace(brokerURL) {
		c.setUIToken("", time.Time{})
	}
	if reconnect {
		if cancel != nil {
			cancel()
		}
		c.signalReconfig()
	}
}

// Reconnect cancels any current connection attempt or backoff and immediately reconnects.
func (c *Client) Reconnect() {
	c.mu.Lock()
	cancel := c.connCancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.signalReconfig()
}

func (c *Client) signalReconfig() {
	select {
	case c.reconfigCh <- struct{}{}:
	default:
	}
}

// SetStatusHandler updates the status callback and invokes any configured external handler.
func (c *Client) SetStatusHandler(fn func(status, message string)) {
	c.mu.Lock()
	orig := c.cfg.OnStatusChange
	c.cfg.OnStatusChange = func(status, message string) {
		if fn != nil {
			fn(status, message)
		}
		if orig != nil {
			orig(status, message)
		}
	}
	c.mu.Unlock()
}

// NotificationHandler returns the current desktop notification handler safely.
func (c *Client) NotificationHandler() DesktopNotifier {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.notifier
}

// SetNotificationHandler sets the desktop notification handler used for incoming tunnel alerts.
func (c *Client) SetNotificationHandler(fn DesktopNotifier) {
	c.mu.Lock()
	c.notifier = fn
	c.mu.Unlock()
}

// SyncConfigsNow pushes all skills & rules directories immediately if connected.
func (c *Client) SyncConfigsNow() {
	c.mu.Lock()
	s := c.syncer
	c.mu.Unlock()
	if s != nil {
		s.SyncAll()
	}
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func toWSURL(raw string, allowInsecure bool) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", fmt.Errorf("server address is required")
	}
	if !strings.Contains(u, "://") {
		hostOnly := u
		if idx := strings.Index(hostOnly, "/"); idx >= 0 {
			hostOnly = hostOnly[:idx]
		}
		if h, _, err := net.SplitHostPort(hostOnly); err == nil {
			hostOnly = h
		}
		if isLoopbackHost(hostOnly) {
			u = "ws" + "://" + u
		} else {
			u = "wss" + "://" + u
		}
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" {
		return "", fmt.Errorf("invalid broker URL %q", raw)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	case "wss", "ws":
		parsed.Scheme = strings.ToLower(parsed.Scheme)
	default:
		return "", fmt.Errorf("unsupported broker URL scheme %q", parsed.Scheme)
	}
	if parsed.Scheme == "ws" && !allowInsecure && !isLoopbackHost(parsed.Hostname()) {
		return "", fmt.Errorf("refusing cleartext ws connection to non-loopback broker %q (use https/wss or pass --allow-insecure-ws)", parsed.Host)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	if !strings.HasSuffix(parsed.Path, "/ws/host") {
		parsed.Path += "/ws/host"
	}
	return parsed.String(), nil
}

// brokerWebURL derives a browser-openable HTTP(S) URL for the Broker UI from BrokerURL.
func brokerWebURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	if !strings.Contains(u, "://") {
		hostOnly := u
		if idx := strings.Index(hostOnly, "/"); idx >= 0 {
			hostOnly = hostOnly[:idx]
		}
		if h, _, err := net.SplitHostPort(hostOnly); err == nil {
			hostOnly = h
		}
		if isLoopbackHost(hostOnly) {
			u = "http" + "://" + u
		} else {
			u = "https" + "://" + u
		}
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" {
		return ""
	}
	switch strings.ToLower(parsed.Scheme) {
	case "wss":
		parsed.Scheme = "https"
	case "ws":
		parsed.Scheme = "http"
	case "http", "https":
		parsed.Scheme = strings.ToLower(parsed.Scheme)
	default:
		return ""
	}
	parsed.Path = strings.TrimSuffix(strings.TrimRight(parsed.Path, "/"), "/ws/host")
	if parsed.Path == "" {
		parsed.Path = "/"
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func (c *Client) setActiveConn(tc *tunnelConn) {
	c.mu.Lock()
	c.active = tc
	c.mu.Unlock()
}

func (c *Client) getActiveConn() *tunnelConn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active
}

func (c *Client) sendEnvelope(ctx context.Context, msgType, reqID string, payload any) error {
	tc := c.getActiveConn()
	if tc == nil {
		return fmt.Errorf("not connected to broker")
	}
	return tc.sendEnvelope(ctx, msgType, reqID, payload)
}

func (c *Client) reportStatus(status, msg string) {
	c.mu.Lock()
	fn := c.cfg.OnStatusChange
	c.mu.Unlock()
	if fn != nil {
		fn(status, msg)
	}
}

// Run connects to the Broker WebSocket tunnel and reconnects with backoff until ctx is canceled.
func (c *Client) Run(ctx context.Context) {
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		c.syncer.Run(ctx)
	}()
	defer func() {
		<-syncDone
	}()

	const (
		initialBackoff = 500 * time.Millisecond
		maxBackoff     = 15 * time.Second
	)
	backoff := initialBackoff

	for {
		if ctx.Err() != nil {
			return
		}
		cfgSnap := c.ConfigSnapshot()
		if strings.TrimSpace(cfgSnap.BrokerURL) == "" {
			if cfgSnap.Interactive {
				c.reportStatus("unconfigured", "Enter the server address and pairing code to connect.")
				select {
				case <-ctx.Done():
					return
				case <-c.reconfigCh:
					backoff = initialBackoff
					continue
				}
			}
			c.reportStatus("error", "server address is required")
			return
		}

		wasApproved, err := c.connectOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if wasApproved {
			backoff = initialBackoff
		}
		if errors.Is(err, errHostRevoked) {
			c.setUIToken("", time.Time{})
			if c.ConfigSnapshot().Interactive {
				slog.Warn("host revoked by broker; waiting for user reconfiguration", "host_id", c.id.HostID)
				select {
				case <-ctx.Done():
					return
				case <-c.reconfigCh:
					backoff = initialBackoff
					continue
				}
			}
			slog.Warn("host revoked by broker; stopping reconnect loop", "host_id", c.id.HostID)
			return
		}
		if errors.Is(err, errHostRejected) && c.ConfigSnapshot().Interactive {
			c.setUIToken("", time.Time{})
			select {
			case <-ctx.Done():
				return
			case <-c.reconfigCh:
				backoff = initialBackoff
				continue
			}
		}
		// If a reconfiguration triggered this disconnect, reconnect immediately.
		select {
		case <-c.reconfigCh:
			backoff = initialBackoff
			continue
		default:
		}
		if err != nil {
			slog.Debug("host tunnel session ended", "host_id", c.id.HostID, "err", err)
		}
		// Apply +/-20% jitter to avoid thundering-herd reconnects.
		jitterRange := int64(backoff) / 5
		sleepDur := backoff
		if jitterRange > 0 {
			sleepDur = backoff - time.Duration(jitterRange) + time.Duration(rand.Int64N(2*jitterRange+1))
		}
		c.reportStatus("reconnecting", fmt.Sprintf("Reconnecting in %s…", sleepDur.Round(100*time.Millisecond)))

		select {
		case <-ctx.Done():
			return
		case <-c.reconfigCh:
			backoff = initialBackoff
		case <-time.After(sleepDur):
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func (c *Client) failTokenWaiters(msg string) {
	c.mu.Lock()
	waiters := c.tokenWaiters
	c.tokenWaiters = make(map[string]chan protocol.UITokenResponse)
	c.mu.Unlock()
	for _, ch := range waiters {
		select {
		case ch <- protocol.UITokenResponse{Error: msg}:
		default:
		}
	}
}

func (c *Client) connectOnce(ctx context.Context) (bool, error) {
	cfgSnap := c.ConfigSnapshot()
	wsURL, err := toWSURL(cfgSnap.BrokerURL, cfgSnap.AllowInsecureWS)
	if err != nil {
		c.reportStatus("error", err.Error())
		return false, fmt.Errorf("%w: %v", errHostRejected, err)
	}
	c.reportStatus("connecting", "Connecting…")

	connCtx, connCancel := context.WithCancel(ctx)
	c.mu.Lock()
	c.connCancel = connCancel
	c.mu.Unlock()
	defer func() {
		connCancel()
		c.mu.Lock()
		c.connCancel = nil
		c.mu.Unlock()
	}()

	dialCtx, cancelDial := context.WithTimeout(connCtx, 10*time.Second)
	ws, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: protocol.NewHTTPClient(0),
	})
	cancelDial()
	if err != nil {
		return false, err
	}
	ws.SetReadLimit(16 << 20)

	tc := &tunnelConn{ws: ws}
	defer func() {
		connCancel()
		c.mu.Lock()
		if c.active == tc {
			c.active = nil
		}
		c.mu.Unlock()
		c.failTokenWaiters("host tunnel disconnected")
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}()

	// 1. Read auth_challenge.
	_, rawChallenge, err := ws.Read(connCtx)
	if err != nil {
		return false, err
	}
	var env protocol.TunnelEnvelope
	if err := json.Unmarshal(rawChallenge, &env); err != nil || env.Type != protocol.TunnelAuthChallenge {
		return false, fmt.Errorf("expected auth_challenge, got %q", env.Type)
	}
	var chal protocol.AuthChallenge
	if err := json.Unmarshal(env.Payload, &chal); err != nil || chal.Nonce == "" {
		return false, fmt.Errorf("invalid auth_challenge payload")
	}
	nonceBytes, err := hex.DecodeString(chal.Nonce)
	if err != nil || len(nonceBytes) != 32 {
		return false, fmt.Errorf("invalid 32-byte challenge nonce hex")
	}

	// 2. Sign nonce and send auth_response.
	sigB64, err := c.id.SignChallenge(chal.Nonce)
	if err != nil {
		return false, err
	}
	workspaces := DiscoverHostWorkspaces(cfgSnap.WorkspaceRoots, cfgSnap.HomeDir)
	authResp := protocol.AuthResponse{
		HostID:           c.id.HostID,
		PairingCode:      cfgSnap.PairingCode,
		UserEmail:        cfgSnap.UserEmail,
		Name:             cfgSnap.HostName,
		PublicKey:        c.id.PublicKeyBase64(),
		Signature:        sigB64,
		OS:               runtime.GOOS,
		Arch:             runtime.GOARCH,
		Version:          version.Version,
		DefaultWorkspace: cfgSnap.DefaultWorkspace,
		Workspaces:       workspaces,
	}
	if err := tc.sendEnvelope(connCtx, protocol.TunnelAuthResponse, "", authResp); err != nil {
		return false, err
	}

	// 3. Wait for auth_status (may initially be "pending" until user approves in Broker UI).
	approved := false
	for {
		_, rawStatus, err := ws.Read(connCtx)
		if err != nil {
			return false, err
		}
		var stEnv protocol.TunnelEnvelope
		if err := json.Unmarshal(rawStatus, &stEnv); err != nil {
			continue
		}
		if stEnv.Type != protocol.TunnelAuthStatus {
			continue
		}
		var st protocol.AuthStatus
		if err := json.Unmarshal(stEnv.Payload, &st); err != nil {
			return false, err
		}
		switch st.Status {
		case "pending":
			c.mu.Lock()
			c.cfg.PairingCode = ""
			c.mu.Unlock()
			c.reportStatus("pending", st.Message)
			slog.Info("host pairing pending approval in Tether UI", "host_id", c.id.HostID)
		case "approved":
			approved = true
			c.mu.Lock()
			c.cfg.PairingCode = ""
			c.mu.Unlock()
			c.setActiveConn(tc)
			if st.UIToken != "" {
				exp := time.Now().UTC().Add(15 * time.Minute)
				if st.UITokenExpiresAt != nil {
					exp = *st.UITokenExpiresAt
				}
				c.setUIToken(st.UIToken, exp)
			}
			c.reportStatus("online", "Connected")
			slog.Info("host tunnel approved & online", "host_id", c.id.HostID, "name", cfgSnap.HostName)
			// Sync skills & rules immediately upon connecting.
			go c.SyncConfigsNow()
			// Proactive UI token refresher (~2 min before expiry).
			go func() {
				for {
					tok, exp := c.UIToken()
					if tok == "" {
						return
					}
					wait := time.Until(exp) - 2*time.Minute
					if wait < 30*time.Second {
						wait = 30 * time.Second
					}
					select {
					case <-connCtx.Done():
						return
					case <-time.After(wait):
						if _, _, rErr := c.RefreshUIToken(connCtx); rErr != nil {
							slog.Debug("host ui token refresh failed", "err", rErr)
						}
					}
				}
			}()
			// Start client-side keepalive ping loop to detect silent half-open drops.
			go func() {
				ticker := time.NewTicker(25 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-connCtx.Done():
						return
					case <-ticker.C:
						pCtx, pCancel := context.WithTimeout(connCtx, 10*time.Second)
						pErr := ws.Ping(pCtx)
						pCancel()
						if pErr != nil {
							connCancel()
							_ = ws.CloseNow()
							return
						}
					}
				}
			}()
			goto loopRead
		case "revoked":
			c.setUIToken("", time.Time{})
			c.reportStatus(st.Status, st.Message)
			return false, fmt.Errorf("%w: %s", errHostRevoked, st.Message)
		case "rejected":
			c.setUIToken("", time.Time{})
			c.reportStatus(st.Status, st.Message)
			return false, fmt.Errorf("%w: %s", errHostRejected, st.Message)
		}
	}

loopRead:
	for {
		_, data, err := ws.Read(connCtx)
		if err != nil {
			return approved, err
		}
		var msg protocol.TunnelEnvelope
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case protocol.TunnelToolRequest:
			var req protocol.ToolRequest
			if err := json.Unmarshal(msg.Payload, &req); err != nil {
				_ = tc.sendEnvelope(connCtx, protocol.TunnelToolResponse, msg.RequestID, protocol.ToolResponse{
					Error: "invalid tool_request payload",
				})
				continue
			}
			go func(reqID string, tr protocol.ToolRequest) {
				c.mu.Lock()
				c.inFlightTools++
				c.lastToolAt = time.Now()
				c.mu.Unlock()
				c.notifyActivity()
				defer func() {
					c.mu.Lock()
					if c.inFlightTools > 0 {
						c.inFlightTools--
					}
					c.lastToolAt = time.Now()
					c.mu.Unlock()
					c.notifyActivity()
				}()

				resp, tErr := c.exec.HandleToolRequestResponse(connCtx, tr)
				if connCtx.Err() != nil {
					return
				}
				if tErr == nil && (tr.Tool == "create_workspace" || tr.Tool == "remove_workspace") {
					c.pushWorkspaces(connCtx)
				}
				if tErr != nil {
					resp = protocol.ToolResponse{Error: tErr.Error()}
				}
				_ = tc.sendEnvelope(connCtx, protocol.TunnelToolResponse, reqID, resp)
			}(msg.RequestID, req)

		case protocol.TunnelDesktopNotify:
			var dn protocol.DesktopNotifyPayload
			if err := json.Unmarshal(msg.Payload, &dn); err == nil {
				c.mu.Lock()
				fn := c.notifier
				c.mu.Unlock()
				if fn != nil {
					fn(dn)
				}
			}

		case protocol.TunnelUITokenResponse:
			var tr protocol.UITokenResponse
			if err := json.Unmarshal(msg.Payload, &tr); err != nil {
				tr = protocol.UITokenResponse{Error: "malformed ui_token_response"}
			}
			c.mu.Lock()
			ch, ok := c.tokenWaiters[msg.RequestID]
			if ok {
				delete(c.tokenWaiters, msg.RequestID)
			}
			c.mu.Unlock()
			if ok {
				select {
				case ch <- tr:
				default:
				}
			}

		case protocol.TunnelAuthStatus:
			var st protocol.AuthStatus
			if err := json.Unmarshal(msg.Payload, &st); err == nil && st.Status == "revoked" {
				c.setUIToken("", time.Time{})
				c.reportStatus("revoked", st.Message)
				return approved, fmt.Errorf("%w: %s", errHostRevoked, st.Message)
			}
		}
	}
}

func startAndReap(cmd *exec.Cmd) {
	if err := cmd.Start(); err != nil {
		return
	}
	go func() {
		_ = cmd.Wait()
	}()
}

func sendOSNotification(n protocol.DesktopNotifyPayload) {
	title := strings.TrimSpace(n.Title)
	if title == "" {
		title = "Tether"
	}
	body := strings.TrimSpace(n.Body)
	slog.Info("desktop notification", "title", title, "body", body, "level", n.Level)

	switch runtime.GOOS {
	case "linux":
		if path, err := exec.LookPath("notify-send"); err == nil {
			timeoutMs := "8000"
			if strings.EqualFold(n.Level, "attention") || strings.EqualFold(n.Level, "warning") {
				timeoutMs = "12000"
			}
			startAndReap(exec.Command(path, "-u", "normal", "-t", timeoutMs, "-a", "Tether", "-i", "tether-host", "-h", "string:desktop-entry:tether-host", "--", title, body))
		}
	case "darwin":
		if path, err := exec.LookPath("osascript"); err == nil {
			cmd := exec.Command(path,
				"-e", "on run argv",
				"-e", "display notification item 1 of argv with title item 2 of argv",
				"-e", "end run",
				"--", body, title,
			)
			startAndReap(cmd)
		}
	case "windows":
		if path, err := exec.LookPath("powershell"); err == nil {
			// Toasts need a registered AppUserModelID; borrow PowerShell's so they aren't silently dropped.
			ps := `$null=[Windows.UI.Notifications.ToastNotificationManager,Windows.UI.Notifications,ContentType=WindowsRuntime];` +
				`$x=[Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent(1);$t=$x.GetElementsByTagName('text');` +
				`$null=$t.Item(0).AppendChild($x.CreateTextNode($env:TETHER_NOTIFY_TITLE));$null=$t.Item(1).AppendChild($x.CreateTextNode($env:TETHER_NOTIFY_BODY));` +
				`[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier('{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe').Show([Windows.UI.Notifications.ToastNotification]::new($x))`
			cmd := exec.Command(path, "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps)
			cmd.Env = append(os.Environ(),
				"TETHER_NOTIFY_TITLE="+title,
				"TETHER_NOTIFY_BODY="+body,
			)
			startAndReap(cmd)
		}
	}
}
