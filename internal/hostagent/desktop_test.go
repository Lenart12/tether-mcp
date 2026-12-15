package hostagent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/auth"
	"github.com/Lenart12/tether-mcp/internal/broker"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/store"
)

func TestConfigManagerPrecedenceAndPersistence(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "tether-host", "config.json")

	cm, err := NewConfigManager(
		cfgPath,
		PersistedConfig{BrokerURL: "env-broker.example.test", HostName: "env-host"},
		map[string]bool{"broker_url": true, "host_name": true},
		PersistedConfig{HostName: "cli-host", SleepMode: SleepModeAlways},
		map[string]bool{"host_name": true, "sleep_mode": true},
	)
	if err != nil {
		t.Fatalf("new config manager: %v", err)
	}

	view := cm.View()
	if view.Effective.BrokerURL != "env-broker.example.test" {
		t.Fatalf("expected env broker_url, got %q", view.Effective.BrokerURL)
	}
	if view.Effective.HostName != "cli-host" {
		t.Fatalf("expected CLI override host_name, got %q", view.Effective.HostName)
	}
	if view.Effective.SleepMode != SleepModeAlways {
		t.Fatalf("expected CLI override sleep_mode=always, got %q", view.Effective.SleepMode)
	}
	if len(view.Overrides) != 2 || view.Overrides[0] != "host_name" || view.Overrides[1] != "sleep_mode" {
		t.Fatalf("unexpected overrides list: %+v", view.Overrides)
	}

	// Patch broker_url (not CLI-overridden) and host_name (CLI-overridden).
	newBroker := "localhost:8080"
	newName := "ui-saved-host"
	keepTray := false
	updated, connChanged, err := cm.ApplyPatch(ConfigPatch{
		BrokerURL:  &newBroker,
		HostName:   &newName,
		KeepInTray: &keepTray,
	})
	if err != nil {
		t.Fatalf("apply patch: %v", err)
	}
	if !connChanged {
		t.Fatalf("expected connChanged=true when broker_url changed")
	}
	// Stored config gets UI values, while CLI override still wins in Effective for host_name.
	if updated.Stored.HostName != "ui-saved-host" {
		t.Fatalf("expected stored host_name=ui-saved-host, got %q", updated.Stored.HostName)
	}
	if updated.Effective.HostName != "cli-host" {
		t.Fatalf("expected effective host_name to remain CLI-overridden, got %q", updated.Effective.HostName)
	}
	if updated.Effective.BrokerURL != "localhost:8080" {
		t.Fatalf("expected effective broker_url=localhost:8080, got %q", updated.Effective.BrokerURL)
	}
	if updated.Effective.KeepInTray {
		t.Fatalf("expected keep_in_tray=false")
	}

	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat saved config: %v", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected config.json mode 0600, got %o", info.Mode().Perm())
	}

	// Reload without CLI/env overrides -> UI saved values persist.
	reloaded, err := NewConfigManager(cfgPath, PersistedConfig{}, nil, PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("reload config manager: %v", err)
	}
	eff := reloaded.Effective()
	if eff.BrokerURL != "localhost:8080" || eff.HostName != "ui-saved-host" || eff.KeepInTray {
		t.Fatalf("unexpected reloaded effective config: %+v", eff)
	}
}

func TestDesktopRuntimeProxySSETokenRefreshAndRevocation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	brokerDataDir := t.TempDir()
	st, err := store.Open(filepath.Join(brokerDataDir, "tether.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	user, err := st.UpsertUserByGoogleSub(ctx, store.User{
		ID:        "usr_desktop",
		GoogleSub: "sub_desktop",
		Email:     "desktop@example.org",
		Name:      "Desktop User",
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	brk := broker.New(st, nil, broker.Config{
		DefaultWorkspace: "/workspace",
		IdleTTL:          15 * time.Minute,
		DataDir:          brokerDataDir,
	})

	var authSrv *auth.Server
	mux := http.NewServeMux()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	authSrv, err = auth.NewServer(ctx, st, auth.Config{
		PublicURL: srv.URL,
		DevAuth:   true,
	})
	if err != nil {
		t.Fatalf("new auth server: %v", err)
	}
	authSrv.RegisterRoutes(mux)
	brk.RegisterAPIRoutes(mux, authSrv)
	mux.HandleFunc("GET /ws/host", brk.Hosts().HandleHostWS)
	mux.Handle("/mcp", authSrv.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))

	pairCodeRes, err := brk.CreateHostPairingCode(ctx, user.ID)
	if err != nil {
		t.Fatalf("create pairing code: %v", err)
	}

	hostHome := t.TempDir()
	cfgMgr, err := NewConfigManager(filepath.Join(hostHome, "config.json"), PersistedConfig{}, nil, PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("new config manager: %v", err)
	}
	// Keep sleep inhibitor off in unit tests so we never grab a real system logind lock.
	off := string(SleepModeOff)
	if _, _, err := cfgMgr.ApplyPatch(ConfigPatch{SleepMode: &off}); err != nil {
		t.Fatalf("set sleep off: %v", err)
	}

	client, err := NewClient(Config{
		BrokerURL:        srv.URL,
		PairingCode:      pairCodeRes.Code,
		HostName:         "desktop-unified",
		IdentityPath:     filepath.Join(hostHome, "identity.json"),
		HomeDir:          hostHome,
		DefaultWorkspace: hostHome,
		Interactive:      true,
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	rt := NewDesktopRuntime(client, cfgMgr)
	defer rt.Close()

	uiEvents := make(chan protocol.UIStreamEvent, 16)
	rt.SetUIEventListener(func(ev protocol.UIStreamEvent) {
		select {
		case uiEvents <- ev:
		default:
		}
	})

	go client.Run(ctx)
	go rt.RunBackground(ctx)

	// Wait for pending host registration and approve it.
	var hostID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		hosts, lErr := brk.ListHosts(ctx, user.ID)
		if lErr == nil && len(hosts) == 1 && hosts[0].Status == "pending" {
			hostID = hosts[0].ID
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if hostID == "" {
		t.Fatalf("timed out waiting for pending host")
	}

	if err := brk.ApproveHost(ctx, user.ID, hostID); err != nil {
		t.Fatalf("approve host: %v", err)
	}

	// Wait until host receives UI JWT over tunnel.
	tokDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(tokDeadline) {
		if client.HasUIToken() {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !client.HasUIToken() {
		t.Fatalf("expected host client to receive host-bound UI JWT upon approval")
	}

	// 1. Proxy /api/me must succeed with the host-bound UI token.
	proxy := rt.BrokerProxyHandler()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected proxy /api/me 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var me map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || me["email"] != "desktop@example.org" {
		t.Fatalf("unexpected /api/me payload: %s", rec.Body.String())
	}

	// 2. Host UI JWT must be STRICTLY rejected on /mcp (distinct /ui audience).
	tok, _ := client.UIToken()
	mcpReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", nil)
	mcpReq.Header.Set("Authorization", "Bearer "+tok)
	mcpResp, err := http.DefaultClient.Do(mcpReq)
	if err != nil {
		t.Fatalf("call /mcp: %v", err)
	}
	_ = mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected host UI JWT to be rejected on /mcp with 401, got %d", mcpResp.StatusCode)
	}

	// 3. SSE bridge must receive connected event and subsequent published UI events.
	gotConnected := false
	sseDeadline := time.After(5 * time.Second)
	for !gotConnected {
		select {
		case ev := <-uiEvents:
			if ev.Type == "connected" {
				gotConnected = true
			}
		case <-sseDeadline:
			t.Fatalf("timed out waiting for SSE connected event via DesktopRuntime bridge")
		}
	}

	brk.Events().Publish(user.ID, protocol.UIStreamEvent{
		Type:      "host_updated",
		Payload:   map[string]string{"host_id": hostID, "note": "bridge-test"},
		Timestamp: time.Now().UTC(),
	})
	gotCustom := false
	evDeadline := time.After(5 * time.Second)
	for !gotCustom {
		select {
		case ev := <-uiEvents:
			if ev.Type == "host_updated" {
				gotCustom = true
			}
		case <-evDeadline:
			t.Fatalf("timed out waiting for bridged host_updated SSE event")
		}
	}

	// 4. RefreshUIToken over /ws/host returns a fresh valid JWT.
	refreshedTok, _, err := client.RefreshUIToken(ctx)
	if err != nil || refreshedTok == "" || refreshedTok == tok {
		t.Fatalf("expected distinct refreshed UI token, got err=%v same=%v", err, refreshedTok == tok)
	}

	// 5. Revoking the host immediately invalidates previously minted host UI tokens on /api/me!
	if err := brk.RevokeHost(ctx, user.ID, hostID); err != nil {
		t.Fatalf("revoke host: %v", err)
	}

	apiReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/me", nil)
	apiReq.Header.Set("Authorization", "Bearer "+refreshedTok)
	apiResp, err := http.DefaultClient.Do(apiReq)
	if err != nil {
		t.Fatalf("call /api/me after revoke: %v", err)
	}
	_ = apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected revoked host UI token to fail /api/me immediately with 401, got %d", apiResp.StatusCode)
	}

	// Host client clears its RAM UI token upon receiving revoked status.
	clearDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(clearDeadline) {
		if !client.HasUIToken() {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if client.HasUIToken() {
		t.Fatalf("expected client to clear UI token upon revocation")
	}
}

func TestToWSURLTLSGuardrails(t *testing.T) {
	if u, err := toWSURL("localhost:8080", false); err != nil || !strings.HasPrefix(u, "ws"+"://localhost:8080/ws/host") {
		t.Fatalf("expected loopback schemeless URL to use ws, got u=%q err=%v", u, err)
	}
	if u, err := toWSURL("broker.example.test", false); err != nil || !strings.HasPrefix(u, "wss"+"://broker.example.test/ws/host") {
		t.Fatalf("expected remote schemeless URL to use wss, got u=%q err=%v", u, err)
	}
	if _, err := toWSURL("http"+"://broker.example.test", false); err == nil {
		t.Fatalf("expected cleartext http to non-loopback broker to be refused")
	}
	if u, err := toWSURL("http"+"://broker.example.test", true); err != nil || !strings.HasPrefix(u, "ws"+"://broker.example.test/ws/host") {
		t.Fatalf("expected allowInsecure=true to allow ws, got u=%q err=%v", u, err)
	}
}

func TestDesktopRuntimeStandaloneBackend(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cm, err := NewConfigManager(cfgPath, PersistedConfig{}, nil, PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("new config manager: %v", err)
	}
	standaloneTrue := true
	listen := "127.0.0.1:9999"
	pub := "https://tether.example.test"
	if _, _, err := cm.ApplyPatch(ConfigPatch{
		Standalone:          &standaloneTrue,
		StandaloneListen:    &listen,
		StandalonePublicURL: &pub,
	}); err != nil {
		t.Fatalf("apply standalone patch: %v", err)
	}
	reloaded, err := NewConfigManager(cfgPath, PersistedConfig{}, nil, PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("reload config manager: %v", err)
	}
	eff := reloaded.Effective()
	if !eff.Standalone || eff.StandaloneListen != listen || eff.StandalonePublicURL != pub {
		t.Fatalf("unexpected reloaded standalone config: %+v", eff)
	}

	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	rt := NewDesktopRuntime(nil, cm)
	defer rt.Close()

	rt.SetStandaloneBackend(ts.URL, pub, "standalone-jwt")
	snap := rt.Snapshot()
	if snap.Status != "connected" || !snap.HasUIToken || !snap.Standalone || snap.BrokerWebURL != pub {
		t.Fatalf("unexpected standalone snapshot: %+v", snap)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	rec := httptest.NewRecorder()
	rt.BrokerProxyHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotAuth != "Bearer standalone-jwt" {
		t.Fatalf("unexpected proxy result: code=%d auth=%q", rec.Code, gotAuth)
	}

	rt.ClearStandaloneBackend()
	rt.SetStatus("unconfigured", "disconnected")
	snap = rt.Snapshot()
	if snap.Standalone || snap.HasUIToken || snap.Status != "unconfigured" {
		t.Fatalf("unexpected cleared snapshot: %+v", snap)
	}
}
