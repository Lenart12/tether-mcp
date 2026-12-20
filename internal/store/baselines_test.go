package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

func seedBaselineFixture(t *testing.T, st *Store) (u1ID, u2ID, sess1ID, sess2ID string) {
	t.Helper()
	ctx := context.Background()

	u1, err := st.UpsertUserByGoogleSub(ctx, User{
		ID:        "u1",
		GoogleSub: "sub-1",
		Email:     "alice@example.com",
		Name:      "Alice",
	})
	if err != nil {
		t.Fatalf("upsert u1: %v", err)
	}
	u2, err := st.UpsertUserByGoogleSub(ctx, User{
		ID:        "u2",
		GoogleSub: "sub-2",
		Email:     "bob@example.com",
		Name:      "Bob",
	})
	if err != nil {
		t.Fatalf("upsert u2: %v", err)
	}

	now := time.Now().UTC()
	for _, s := range []protocol.SessionInfo{
		{
			ID:           "sess-1",
			UserID:       u1.ID,
			Target:       "sandbox",
			TargetKind:   protocol.TargetSandbox,
			Workspace:    "/workspace",
			State:        "active",
			CreatedAt:    now,
			LastActiveAt: now,
		},
		{
			ID:           "sess-2",
			UserID:       u1.ID,
			Target:       "sandbox",
			TargetKind:   protocol.TargetSandbox,
			Workspace:    "/workspace",
			State:        "active",
			CreatedAt:    now,
			LastActiveAt: now,
		},
	} {
		if err := st.CreateSession(ctx, s); err != nil {
			t.Fatalf("create session %s: %v", s.ID, err)
		}
	}
	return u1.ID, u2.ID, "sess-1", "sess-2"
}

func TestFileBaselineUpsertPreserveAndClearReverted(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u1, _, sess1, _ := seedBaselineFixture(t, st)

	t0 := time.Date(2026, 12, 20, 10, 0, 0, 123000000, time.UTC)
	origContent := []byte("original content\n")
	meta, skipped, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "main.go",
		UserID:          u1,
		Existed:         true,
		Content:         origContent,
		Mode:            0o644,
		LastAfterSHA256: "sha-after-1",
		CreatedAt:       t0,
	})
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if skipped || meta.Path != "main.go" || !meta.Existed || meta.RevertedAt != nil || !meta.CreatedAt.Equal(t0) {
		t.Fatalf("unexpected first upsert meta: %+v skipped=%v", meta, skipped)
	}

	got, err := st.GetFileBaseline(ctx, u1, sess1, "main.go")
	if err != nil {
		t.Fatalf("get after first upsert: %v", err)
	}
	if !got.Existed || !bytes.Equal(got.Content, origContent) || got.Mode != 0o644 ||
		got.LastAfterSHA256 != "sha-after-1" || got.RevertedAt != nil || !got.CreatedAt.Equal(t0) {
		t.Fatalf("unexpected first baseline: %+v", got)
	}

	// Mark reverted, then edit again in the same session:
	// original snapshot (existed, content, mode, created_at) must remain intact,
	// while last_after_sha256 updates and reverted_at clears to nil.
	revAt := t0.Add(2 * time.Minute)
	if err := st.MarkFileBaselineReverted(ctx, u1, sess1, "main.go", revAt); err != nil {
		t.Fatalf("mark reverted: %v", err)
	}
	got, err = st.GetFileBaseline(ctx, u1, sess1, "main.go")
	if err != nil {
		t.Fatalf("get after revert: %v", err)
	}
	if got.RevertedAt == nil || !got.RevertedAt.Equal(revAt) {
		t.Fatalf("expected reverted_at=%v, got %v", revAt, got.RevertedAt)
	}

	meta2, skipped2, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "main.go",
		UserID:          u1,
		Existed:         false,
		Content:         []byte("should not overwrite"),
		Mode:            0o755,
		LastAfterSHA256: "sha-after-2",
		CreatedAt:       t0.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if skipped2 || !meta2.Existed || meta2.RevertedAt != nil || !meta2.CreatedAt.Equal(t0) {
		t.Fatalf("unexpected second upsert meta: %+v skipped=%v", meta2, skipped2)
	}

	got, err = st.GetFileBaseline(ctx, u1, sess1, "main.go")
	if err != nil {
		t.Fatalf("get after second upsert: %v", err)
	}
	if !got.Existed {
		t.Fatalf("expected existed=true to be preserved")
	}
	if !bytes.Equal(got.Content, origContent) {
		t.Fatalf("expected original content %q, got %q", origContent, got.Content)
	}
	if got.Mode != 0o644 {
		t.Fatalf("expected original mode 0644, got %o", got.Mode)
	}
	if !got.CreatedAt.Equal(t0) {
		t.Fatalf("expected original created_at %v, got %v", t0, got.CreatedAt)
	}
	if got.LastAfterSHA256 != "sha-after-2" {
		t.Fatalf("expected last_after_sha256=sha-after-2, got %q", got.LastAfterSHA256)
	}
	if got.RevertedAt != nil {
		t.Fatalf("expected reverted_at to be cleared on re-edit, got %v", got.RevertedAt)
	}

	// Non-existent pre-session file with nil Content should succeed without NOT NULL violation.
	if _, _, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "created.txt",
		UserID:          u1,
		Existed:         false,
		Content:         nil,
		Mode:            0,
		LastAfterSHA256: "sha-new",
	}); err != nil {
		t.Fatalf("upsert nil content: %v", err)
	}
	created, err := st.GetFileBaseline(ctx, u1, sess1, "created.txt")
	if err != nil {
		t.Fatalf("get created.txt: %v", err)
	}
	if created.Existed || len(created.Content) != 0 {
		t.Fatalf("unexpected created.txt baseline: %+v", created)
	}
}

func TestFileBaselineUserScopingAndMarkRevertedNotFound(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u1, u2, sess1, _ := seedBaselineFixture(t, st)

	if _, _, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "secret.txt",
		UserID:          u1,
		Existed:         true,
		Content:         []byte("top secret"),
		Mode:            0o600,
		LastAfterSHA256: "sha-1",
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	if _, err := st.GetFileBaseline(ctx, u2, sess1, "secret.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong user, got %v", err)
	}
	if _, err := st.GetFileBaseline(ctx, u1, sess1, "missing.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing path, got %v", err)
	}
	if err := st.MarkFileBaselineReverted(ctx, u2, sess1, "secret.txt", time.Now().UTC()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound when wrong user marks reverted, got %v", err)
	}
	if err := st.MarkFileBaselineReverted(ctx, u1, sess1, "missing.txt", time.Now().UTC()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing path on mark reverted, got %v", err)
	}

	metasU2, err := st.ListFileBaselineMeta(ctx, u2, sess1)
	if err != nil {
		t.Fatalf("list meta for u2: %v", err)
	}
	if len(metasU2) != 0 {
		t.Fatalf("expected 0 metas for wrong user, got %+v", metasU2)
	}
}

func TestListFileBaselineMetaOrdering(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u1, _, sess1, _ := seedBaselineFixture(t, st)

	t1 := time.Date(2026, 12, 20, 12, 0, 0, 100000000, time.UTC)
	t2 := t1.Add(500 * time.Millisecond)

	inputs := []FileBaseline{
		{SessionID: sess1, Path: "z.go", UserID: u1, Existed: true, Content: []byte("z"), Mode: 0o644, CreatedAt: t2},
		{SessionID: sess1, Path: "b.go", UserID: u1, Existed: false, Content: nil, Mode: 0, CreatedAt: t1},
		{SessionID: sess1, Path: "a.go", UserID: u1, Existed: true, Content: []byte("a"), Mode: 0o644, CreatedAt: t1},
	}
	for _, in := range inputs {
		if _, _, err := st.UpsertFileBaseline(ctx, in); err != nil {
			t.Fatalf("upsert %s: %v", in.Path, err)
		}
	}

	revAt := t2.Add(time.Second)
	if err := st.MarkFileBaselineReverted(ctx, u1, sess1, "b.go", revAt); err != nil {
		t.Fatalf("mark reverted b.go: %v", err)
	}

	metas, err := st.ListFileBaselineMeta(ctx, u1, sess1)
	if err != nil {
		t.Fatalf("list meta: %v", err)
	}
	if len(metas) != 3 {
		t.Fatalf("expected 3 metas, got %d: %+v", len(metas), metas)
	}

	// Expected order: created_at ASC, path ASC => a.go (t1), b.go (t1), z.go (t2)
	if metas[0].Path != "a.go" || !metas[0].Existed || metas[0].RevertedAt != nil || !metas[0].CreatedAt.Equal(t1) {
		t.Fatalf("unexpected metas[0]: %+v", metas[0])
	}
	if metas[1].Path != "b.go" || metas[1].Existed || metas[1].RevertedAt == nil || !metas[1].RevertedAt.Equal(revAt) || !metas[1].CreatedAt.Equal(t1) {
		t.Fatalf("unexpected metas[1]: %+v", metas[1])
	}
	if metas[2].Path != "z.go" || !metas[2].Existed || metas[2].RevertedAt != nil || !metas[2].CreatedAt.Equal(t2) {
		t.Fatalf("unexpected metas[2]: %+v", metas[2])
	}
}

func TestDeleteFileBaselinesBySessionAndCascade(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u1, _, sess1, sess2 := seedBaselineFixture(t, st)

	for _, pair := range [][2]string{
		{sess1, "f1.go"},
		{sess1, "f2.go"},
		{sess2, "f3.go"},
	} {
		if _, _, err := st.UpsertFileBaseline(ctx, FileBaseline{
			SessionID: pair[0],
			Path:      pair[1],
			UserID:    u1,
			Existed:   true,
			Content:   []byte("data"),
			Mode:      0o644,
		}); err != nil {
			t.Fatalf("upsert %v: %v", pair, err)
		}
	}

	if err := st.DeleteFileBaselinesBySession(ctx, sess1); err != nil {
		t.Fatalf("delete by session: %v", err)
	}
	m1, err := st.ListFileBaselineMeta(ctx, u1, sess1)
	if err != nil || len(m1) != 0 {
		t.Fatalf("expected 0 baselines in sess1 after delete, got %+v err=%v", m1, err)
	}
	m2, err := st.ListFileBaselineMeta(ctx, u1, sess2)
	if err != nil || len(m2) != 1 {
		t.Fatalf("expected 1 baseline remaining in sess2, got %+v err=%v", m2, err)
	}

	// Verify ON DELETE CASCADE when parent session row is deleted.
	if _, err := st.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, sess2); err != nil {
		t.Fatalf("delete session row: %v", err)
	}
	m2, err = st.ListFileBaselineMeta(ctx, u1, sess2)
	if err != nil || len(m2) != 0 {
		t.Fatalf("expected 0 baselines in sess2 after session cascade delete, got %+v err=%v", m2, err)
	}
}

func TestFileBaselineMaxBytesGuard(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u1, _, sess1, _ := seedBaselineFixture(t, st)

	// Exactly MaxBaselineBytes should succeed.
	atLimit := bytes.Repeat([]byte("a"), MaxBaselineBytes)
	if _, _, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID: sess1,
		Path:      "at-limit.bin",
		UserID:    u1,
		Existed:   true,
		Content:   atLimit,
		Mode:      0o644,
	}); err != nil {
		t.Fatalf("expected exactly MaxBaselineBytes to succeed, got %v", err)
	}
	got, err := st.GetFileBaseline(ctx, u1, sess1, "at-limit.bin")
	if err != nil {
		t.Fatalf("get at-limit.bin: %v", err)
	}
	if len(got.Content) != MaxBaselineBytes {
		t.Fatalf("expected %d bytes, got %d", MaxBaselineBytes, len(got.Content))
	}

	// MaxBaselineBytes + 1 must fail.
	overLimit := bytes.Repeat([]byte("b"), MaxBaselineBytes+1)
	if _, _, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID: sess1,
		Path:      "over-limit.bin",
		UserID:    u1,
		Existed:   true,
		Content:   overLimit,
		Mode:      0o644,
	}); err == nil {
		t.Fatalf("expected error for content exceeding MaxBaselineBytes")
	}
	if _, err := st.GetFileBaseline(ctx, u1, sess1, "over-limit.bin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected over-limit row not to be stored, got err=%v", err)
	}
}

func TestFileBaselineUpsertReturnsStoredMetaOnConflict(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u1, _, sess1, _ := seedBaselineFixture(t, st)

	t0 := time.Date(2026, 12, 20, 14, 0, 0, 250000000, time.UTC)
	meta1, skipped1, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "new.go",
		UserID:          u1,
		Existed:         false,
		Content:         nil,
		Mode:            0,
		LastAfterSHA256: "sha-1",
		CreatedAt:       t0,
	})
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if skipped1 || meta1.Existed || !meta1.CreatedAt.Equal(t0) {
		t.Fatalf("unexpected first meta: %+v skipped=%v", meta1, skipped1)
	}

	// Second write sees the file now existing on disk; UpsertFileBaseline must return
	// the true pre-session existed=false and original CreatedAt.
	meta2, skipped2, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "new.go",
		UserID:          u1,
		Existed:         true,
		Content:         []byte("after first write"),
		Mode:            0o644,
		LastAfterSHA256: "sha-2",
		CreatedAt:       t0.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if skipped2 {
		t.Fatalf("expected skipped=false")
	}
	if meta2.Existed {
		t.Fatalf("expected stored existed=false to be returned, got true")
	}
	if !meta2.CreatedAt.Equal(t0) {
		t.Fatalf("expected stored created_at=%v, got %v", t0, meta2.CreatedAt)
	}
}

func TestFileBaselineSkippedTombstoneStaysSkipped(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u1, _, sess1, _ := seedBaselineFixture(t, st)

	// Record a skipped tombstone (e.g. oversized/binary pre-session file); Content size check is ignored.
	t0 := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	_, skipped1, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "big.bin",
		UserID:          u1,
		Existed:         true,
		Content:         bytes.Repeat([]byte("x"), MaxBaselineBytes+10),
		Mode:            0o644,
		LastAfterSHA256: "sha-1",
		Skipped:         true,
		CreatedAt:       t0,
	})
	if err != nil {
		t.Fatalf("first skipped upsert: %v", err)
	}
	if !skipped1 {
		t.Fatalf("expected skipped=true on tombstone insert")
	}

	// Subsequent smaller text write must NOT turn the tombstone into a revertable baseline.
	_, skipped2, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "big.bin",
		UserID:          u1,
		Existed:         true,
		Content:         []byte("small text"),
		Mode:            0o644,
		LastAfterSHA256: "sha-2",
		Skipped:         false,
		CreatedAt:       t0.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("second upsert on skipped path: %v", err)
	}
	if !skipped2 {
		t.Fatalf("expected skipped=true to be preserved on subsequent write")
	}

	// Also add a normal baseline to ensure ListFileBaselineMeta returns only non-skipped rows.
	if _, _, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "normal.go",
		UserID:          u1,
		Existed:         true,
		Content:         []byte("ok"),
		Mode:            0o644,
		LastAfterSHA256: "sha-ok",
	}); err != nil {
		t.Fatalf("upsert normal.go: %v", err)
	}

	metas, err := st.ListFileBaselineMeta(ctx, u1, sess1)
	if err != nil {
		t.Fatalf("list meta: %v", err)
	}
	if len(metas) != 1 || metas[0].Path != "normal.go" {
		t.Fatalf("expected only normal.go in ListFileBaselineMeta, got %+v", metas)
	}

	if _, err := st.GetFileBaseline(ctx, u1, sess1, "big.bin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for skipped tombstone, got %v", err)
	}
	if err := st.MarkFileBaselineReverted(ctx, u1, sess1, "big.bin", time.Now().UTC()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound marking skipped tombstone reverted, got %v", err)
	}
}

func TestFileBaselineLinkedPath(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u1, _, sess1, _ := seedBaselineFixture(t, st)

	meta, skipped, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "dst.go",
		UserID:          u1,
		Existed:         false,
		LinkedPath:      "src.go",
		LastAfterSHA256: "sha-dst-1",
	})
	if err != nil {
		t.Fatalf("upsert dst.go: %v", err)
	}
	if skipped || meta.LinkedPath != "src.go" {
		t.Fatalf("expected linked_path=src.go, got %+v skipped=%v", meta, skipped)
	}

	// Conflict with a different linked_path preserves the already-set linked_path.
	meta2, _, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "dst.go",
		UserID:          u1,
		Existed:         true,
		Content:         []byte("edited"),
		LinkedPath:      "other.go",
		LastAfterSHA256: "sha-dst-2",
	})
	if err != nil {
		t.Fatalf("second upsert dst.go: %v", err)
	}
	if meta2.LinkedPath != "src.go" {
		t.Fatalf("expected original linked_path=src.go preserved, got %q", meta2.LinkedPath)
	}

	got, err := st.GetFileBaseline(ctx, u1, sess1, "dst.go")
	if err != nil {
		t.Fatalf("get dst.go: %v", err)
	}
	if got.LinkedPath != "src.go" {
		t.Fatalf("expected GetFileBaseline linked_path=src.go, got %q", got.LinkedPath)
	}

	// Empty linked_path on initial insert gets populated when a subsequent upsert provides one.
	if _, _, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "later.go",
		UserID:          u1,
		Existed:         true,
		Content:         []byte("orig"),
		Mode:            0o644,
		LastAfterSHA256: "sha-1",
	}); err != nil {
		t.Fatalf("first upsert later.go: %v", err)
	}
	metaLater, _, err := st.UpsertFileBaseline(ctx, FileBaseline{
		SessionID:       sess1,
		Path:            "later.go",
		UserID:          u1,
		Existed:         true,
		Content:         []byte("ignored"),
		LinkedPath:      "origin.go",
		LastAfterSHA256: "sha-2",
	})
	if err != nil {
		t.Fatalf("second upsert later.go: %v", err)
	}
	if metaLater.LinkedPath != "origin.go" {
		t.Fatalf("expected empty linked_path to be updated to origin.go, got %q", metaLater.LinkedPath)
	}

	metas, err := st.ListFileBaselineMeta(ctx, u1, sess1)
	if err != nil {
		t.Fatalf("list meta: %v", err)
	}
	byPath := make(map[string]FileBaselineMeta, len(metas))
	for _, m := range metas {
		byPath[m.Path] = m
	}
	if byPath["dst.go"].LinkedPath != "src.go" || byPath["later.go"].LinkedPath != "origin.go" {
		t.Fatalf("unexpected linked_path values in ListFileBaselineMeta: %+v", metas)
	}
}

func TestListRecentToolCallsByName(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u1, u2, sess1, sess2 := seedBaselineFixture(t, st)

	base := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)

	// Record > 300 tool calls in sess1, with notify_user calls early and late plus an error call.
	for i := 0; i < 320; i++ {
		toolName := "read_file"
		isErr := false
		switch i {
		case 5, 150, 315, 318:
			toolName = "notify_user"
		case 319:
			toolName = "notify_user"
			isErr = true
		}
		if err := st.RecordToolCall(ctx, protocol.ToolCallLog{
			ID:        fmt.Sprintf("tc-%03d", i),
			SessionID: sess1,
			UserID:    u1,
			ToolName:  toolName,
			Arguments: fmt.Sprintf(`{"step":%d}`, i),
			Output:    "ok",
			IsError:   isErr,
			CreatedAt: base.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatalf("record tc-%03d: %v", i, err)
		}
	}

	// Noise in another session and another user.
	for _, tc := range []protocol.ToolCallLog{
		{ID: "tc-other-sess", SessionID: sess2, UserID: u1, ToolName: "notify_user", CreatedAt: base.Add(time.Second)},
		{ID: "tc-other-user", SessionID: sess1, UserID: u2, ToolName: "notify_user", CreatedAt: base.Add(2 * time.Second)},
	} {
		if err := st.RecordToolCall(ctx, tc); err != nil {
			t.Fatalf("record %s: %v", tc.ID, err)
		}
	}

	got, err := st.ListRecentToolCallsByName(ctx, u1, sess1, "notify_user", 2)
	if err != nil {
		t.Fatalf("list recent notify_user limit 2: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 results, got %d: %+v", len(got), got)
	}
	if got[0].ID != "tc-318" || got[1].ID != "tc-315" {
		t.Fatalf("expected newest non-error notify_user calls [tc-318, tc-315], got [%s, %s]", got[0].ID, got[1].ID)
	}

	// Default limit (<= 0) returns up to 20 newest non-error calls in DESC order.
	allRecent, err := st.ListRecentToolCallsByName(ctx, u1, sess1, "notify_user", 0)
	if err != nil {
		t.Fatalf("list recent notify_user default limit: %v", err)
	}
	wantIDs := []string{"tc-318", "tc-315", "tc-150", "tc-005"}
	if len(allRecent) != len(wantIDs) {
		t.Fatalf("expected %d results, got %d", len(wantIDs), len(allRecent))
	}
	for i, id := range wantIDs {
		if allRecent[i].ID != id {
			t.Fatalf("index %d: expected %s, got %s", i, id, allRecent[i].ID)
		}
	}
}
