package hostagent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/broker"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/store"
	"github.com/Lenart12/tether-mcp/internal/version"
)

func TestHostPairingConfigSyncRemoteExecAndNotify(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	brokerDataDir := t.TempDir()
	st, err := store.Open(filepath.Join(brokerDataDir, "tether.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	user, err := st.UpsertUserByGoogleSub(ctx, store.User{
		ID:        "usr_alice",
		GoogleSub: "sub_alice",
		Email:     "alice@example.org",
		Name:      "Lenart",
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	brk := broker.New(st, nil, broker.Config{
		DefaultWorkspace: "/workspace",
		IdleTTL:          15 * time.Minute,
		DataDir:          brokerDataDir,
	})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/host", brk.Hosts().HandleHostWS)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Set up local host workspaces and skills & rules directories.
	hostHome := t.TempDir()
	wsDir := filepath.Join(hostHome, "src", "demo-proj")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("# Demo Project\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rulesDir := filepath.Join(hostHome, ".gemini", "config", "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "style.md"), []byte("Use concise Go.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	notifyCh := make(chan protocol.DesktopNotifyPayload, 4)
	statusCh := make(chan string, 8)

	// 0. Connecting an unknown host without a pairing code must be rejected.
	unpairedStatusCh := make(chan string, 4)
	unpairedCtx, cancelUnpaired := context.WithCancel(ctx)
	unpairedClient, err := NewClient(Config{
		BrokerURL:    srv.URL,
		HostName:     "rogue-host",
		IdentityPath: filepath.Join(hostHome, "rogue-identity.json"),
		HomeDir:      hostHome,
		OnStatusChange: func(status, _ string) {
			select {
			case unpairedStatusCh <- status:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("new unpaired client: %v", err)
	}
	go unpairedClient.Run(unpairedCtx)
	unpairedDeadline := time.After(3 * time.Second)
	for {
		select {
		case st := <-unpairedStatusCh:
			if st == "connecting" {
				continue
			}
			if st != "rejected" {
				t.Fatalf("expected rejected status for missing pairing code, got %q", st)
			}
			goto unpairedOK
		case <-unpairedDeadline:
			t.Fatalf("timed out waiting for rejection of host without pairing code")
		}
	}
unpairedOK:
	cancelUnpaired()

	// Generate a single-use pairing code from the broker for user.
	pairCodeRes, err := brk.CreateHostPairingCode(ctx, user.ID)
	if err != nil || pairCodeRes.Code == "" {
		t.Fatalf("create pairing code: %v", err)
	}

	client, err := NewClient(Config{
		BrokerURL:        srv.URL,
		PairingCode:      pairCodeRes.Code,
		HostName:         "alice-workstation",
		IdentityPath:     filepath.Join(hostHome, "identity.json"),
		HomeDir:          hostHome,
		WorkspaceRoots:   []string{filepath.Join(hostHome, "src")},
		DefaultWorkspace: wsDir,
		OnStatusChange: func(status, _ string) {
			select {
			case statusCh <- status:
			default:
			}
		},
		OnDesktopNotify: func(n protocol.DesktopNotifyPayload) {
			select {
			case notifyCh <- n:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("new host client: %v", err)
	}

	go client.Run(ctx)

	// 1. Wait until pending host appears in Broker store.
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
		t.Fatalf("timed out waiting for pending host registration")
	}

	// Reusing the already-consumed pairing code for a second new host must be rejected.
	reuseStatusCh := make(chan string, 4)
	reuseCtx, cancelReuse := context.WithCancel(ctx)
	reuseClient, err := NewClient(Config{
		BrokerURL:    srv.URL,
		PairingCode:  pairCodeRes.Code,
		HostName:     "second-host",
		IdentityPath: filepath.Join(hostHome, "second-identity.json"),
		HomeDir:      hostHome,
		OnStatusChange: func(status, _ string) {
			select {
			case reuseStatusCh <- status:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("new reuse client: %v", err)
	}
	go reuseClient.Run(reuseCtx)
	reuseDeadline := time.After(3 * time.Second)
	for {
		select {
		case st := <-reuseStatusCh:
			if st == "connecting" {
				continue
			}
			if st != "rejected" {
				t.Fatalf("expected rejected status for reused pairing code, got %q", st)
			}
			goto reuseOK
		case <-reuseDeadline:
			t.Fatalf("timed out waiting for rejection of reused pairing code")
		}
	}
reuseOK:
	cancelReuse()

	// 2. Approve host via Broker API/method; client should transition to online and sync config.
	if err := brk.ApproveHost(ctx, user.ID, hostID); err != nil {
		t.Fatalf("approve host: %v", err)
	}

	onlineDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(onlineDeadline) {
		if brk.Hosts().IsOnline(hostID) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !brk.Hosts().IsOnline(hostID) {
		t.Fatalf("expected host %s to be online after approval", hostID)
	}
	if gotVer := brk.Hosts().HostVersion(hostID); gotVer != version.Version {
		t.Fatalf("expected host version %q propagated in AuthResponse, got %q", version.Version, gotVer)
	}

	syncedRulePath := filepath.Join(brokerDataDir, "configs", user.ID, hostID, "gemini-rules", "style.md")
	syncDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(syncDeadline) {
		if raw, rErr := os.ReadFile(syncedRulePath); rErr == nil && string(raw) == "Use concise Go.\n" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if raw, rErr := os.ReadFile(syncedRulePath); rErr != nil || string(raw) != "Use concise Go.\n" {
		t.Fatalf("expected synced rule file at %s, got err=%v content=%q", syncedRulePath, rErr, string(raw))
	}

	// 3. Discovery lists host target + discovered workspace; init_workspace allocates a host session.
	initRes, err := brk.InitWorkspace(ctx, user, hostID, "", "Test task", "")
	if err != nil || initRes.Snapshot == nil || initRes.Snapshot.SessionID == "" {
		t.Fatalf("init_workspace on host failed: res=%+v err=%v", initRes, err)
	}
	sessID := initRes.Snapshot.SessionID

	// 4. Execute remote file/command tools over WS tunnel.
	if _, err := brk.CreateFile(ctx, user.ID, protocol.CreateFileParams{
		SessionID: sessID,
		Path:      "notes.txt",
		Content:   "hello from broker\n",
	}); err != nil {
		t.Fatalf("remote create_file failed: %v", err)
	}
	viewed, img, err := brk.ViewFile(ctx, user.ID, protocol.ViewFileParams{
		SessionID: sessID,
		Path:      "notes.txt",
	})
	if err != nil || img != nil || !strings.Contains(viewed, "hello from broker") {
		t.Fatalf("remote view_file failed: out=%q img=%v err=%v", viewed, img, err)
	}

	// 5. Enqueue event while idle -> Broker pushes desktop notification over WS tunnel to host client.
	if _, err := brk.AddUserNote(ctx, user.ID, sessID, "Check notes.txt on host"); err != nil {
		t.Fatalf("add note: %v", err)
	}
	select {
	case dn := <-notifyCh:
		if !strings.Contains(dn.Title, "waiting") {
			t.Fatalf("unexpected desktop notification title: %+v", dn)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for desktop notification on host")
	}
}
