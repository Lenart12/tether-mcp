package broker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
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
