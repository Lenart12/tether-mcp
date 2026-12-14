package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestStoreUserHostSessionLifecycle(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// User upsert & update
	u, err := st.UpsertUserByGoogleSub(ctx, User{
		ID:        "u1",
		GoogleSub: "google-sub-1",
		Email:     "alice@example.com",
		Name:      "Alice",
	})
	if err != nil {
		t.Fatalf("upsert user: %v", err)
	}
	if u.ID != "u1" || u.Email != "alice@example.com" {
		t.Fatalf("unexpected user: %+v", u)
	}

	// Second user for isolation check
	u2, err := st.UpsertUserByGoogleSub(ctx, User{
		ID:        "u2",
		GoogleSub: "google-sub-2",
		Email:     "bob@example.com",
		Name:      "Bob",
	})
	if err != nil {
		t.Fatalf("upsert user2: %v", err)
	}

	// Host registration + default config host
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertHost(ctx, Host{
		ID:               "host-1",
		UserID:           u.ID,
		Name:             "workstation",
		PublicKey:        "ml-dsa-87:abc",
		Status:           "approved",
		OS:               "linux",
		Arch:             "amd64",
		DefaultWorkspace: "/home/alice/src",
		Online:           true,
		LastSeen:         &now,
	}); err != nil {
		t.Fatalf("upsert host: %v", err)
	}
	if err := st.SetUserDefaultConfigHost(ctx, u.ID, "host-1"); err != nil {
		t.Fatalf("set default config host: %v", err)
	}
	uReloaded, err := st.GetUserByID(ctx, u.ID)
	if err != nil || uReloaded.DefaultConfigHostID != "host-1" {
		t.Fatalf("expected default_config_host_id=host-1, got %+v err=%v", uReloaded, err)
	}

	if err := st.SetUserLastSelection(ctx, u.ID, LastSelection{
		Target: "host-1",
		Workspaces: map[string]string{
			"host-1":  "/home/alice/src/app",
			"sandbox": "demo",
		},
	}); err != nil {
		t.Fatalf("set last selection: %v", err)
	}
	uReloaded, err = st.GetUserByID(ctx, u.ID)
	if err != nil || uReloaded.LastSelection.Target != "host-1" ||
		uReloaded.LastSelection.Workspaces["host-1"] != "/home/alice/src/app" ||
		uReloaded.LastSelection.Workspaces["sandbox"] != "demo" {
		t.Fatalf("unexpected last_selection after reload: %+v err=%v", uReloaded, err)
	}

	hostsU1, err := st.ListApprovedHostsByUser(ctx, u.ID)
	if err != nil || len(hostsU1) != 1 || !hostsU1[0].Online {
		t.Fatalf("unexpected hosts for u1: %+v err=%v", hostsU1, err)
	}
	hostsU2, err := st.ListApprovedHostsByUser(ctx, u2.ID)
	if err != nil || len(hostsU2) != 0 {
		t.Fatalf("expected 0 hosts for u2, got %+v err=%v", hostsU2, err)
	}

	// Session creation + per-user isolation + idle query
	oldTime := time.Now().UTC().Add(-45 * time.Minute)
	if err := st.CreateSession(ctx, protocol.SessionInfo{
		ID:           "sess-1",
		UserID:       u.ID,
		Target:       "sandbox",
		TargetKind:   protocol.TargetSandbox,
		Workspace:    "/workspace",
		ContainerID:  "cid-1",
		Image:        "tether-sandbox:latest",
		State:        "active",
		CreatedAt:    oldTime,
		LastActiveAt: oldTime,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// User 2 cannot fetch User 1's session
	if _, err := st.GetSessionForUser(ctx, "sess-1", u2.ID); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for cross-user session access, got %v", err)
	}

	// Idle sandbox session query
	idle, err := st.ListIdleSandboxSessions(ctx, time.Now().UTC().Add(-30*time.Minute))
	if err != nil || len(idle) != 1 || idle[0].ID != "sess-1" {
		t.Fatalf("expected 1 idle session, got %+v err=%v", idle, err)
	}

	// Touch updates last_active_at so it's no longer idle
	if err := st.TouchSession(ctx, "sess-1", time.Now().UTC()); err != nil {
		t.Fatalf("touch session: %v", err)
	}
	idle, err = st.ListIdleSandboxSessions(ctx, time.Now().UTC().Add(-30*time.Minute))
	if err != nil || len(idle) != 0 {
		t.Fatalf("expected 0 idle sessions after touch, got %+v err=%v", idle, err)
	}
}

func TestStoreOAuthPrimitives(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	_, err := st.UpsertUserByGoogleSub(ctx, User{ID: "u1", GoogleSub: "sub1", Email: "a@b.com"})
	if err != nil {
		t.Fatalf("upsert user: %v", err)
	}

	if err := st.CreateOAuthClient(ctx, OAuthClient{
		ClientID:                "client-1",
		ClientName:              "Gemini",
		RedirectURIs:            []string{"https://gemini.google.com/callback"},
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: "none",
	}); err != nil {
		t.Fatalf("create client: %v", err)
	}
	c, err := st.GetOAuthClient(ctx, "client-1")
	if err != nil || len(c.RedirectURIs) != 1 {
		t.Fatalf("get client: %+v err=%v", c, err)
	}

	if err := st.SaveAuthCode(ctx, OAuthCode{
		Code:                "code-1",
		ClientID:            "client-1",
		UserID:              "u1",
		RedirectURI:         "https://gemini.google.com/callback",
		CodeChallenge:       "chal",
		CodeChallengeMethod: "S256",
		ExpiresAt:           time.Now().UTC().Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("save auth code: %v", err)
	}

	first, err := st.ConsumeAuthCode(ctx, "code-1")
	if err != nil || first.Used {
		t.Fatalf("first consume should return unused code: %+v err=%v", first, err)
	}
	second, err := st.ConsumeAuthCode(ctx, "code-1")
	if err != nil || !second.Used {
		t.Fatalf("second consume should show used=true: %+v err=%v", second, err)
	}
}
