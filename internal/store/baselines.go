package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// MaxBaselineBytes is the maximum file content size (512 KiB) stored as a pre-session baseline.
const MaxBaselineBytes = 512 * 1024

// FileBaseline stores the pre-session state of a workspace file for revert support.
type FileBaseline struct {
	SessionID       string
	Path            string
	UserID          string
	Existed         bool
	Content         []byte
	Mode            uint32
	LastAfterSHA256 string
	Skipped         bool
	LinkedPath      string
	RevertedAt      *time.Time
	CreatedAt       time.Time
}

// FileBaselineMeta is the content-free baseline summary exposed on session timelines.
type FileBaselineMeta struct {
	Path       string     `json:"path"`
	Existed    bool       `json:"existed"`
	LinkedPath string     `json:"linked_path,omitempty"`
	RevertedAt *time.Time `json:"reverted_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// UpsertFileBaseline records the pre-session baseline on the first write to (session_id, path).
// Subsequent writes to the same path preserve the original existed/content/mode/skipped/created_at
// snapshot while updating last_after_sha256, clearing reverted_at, and setting linked_path if empty.
// It returns the actually stored metadata and whether the stored row is a skipped tombstone.
func (s *Store) UpsertFileBaseline(ctx context.Context, b FileBaseline) (FileBaselineMeta, bool, error) {
	var content []byte
	if b.Skipped {
		content = []byte{}
	} else {
		if len(b.Content) > MaxBaselineBytes {
			return FileBaselineMeta{}, false, fmt.Errorf("baseline content exceeds max size (%d > %d bytes)", len(b.Content), MaxBaselineBytes)
		}
		content = b.Content
		if content == nil {
			content = []byte{}
		}
	}
	created := b.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	var revertedAt sql.NullInt64
	if b.RevertedAt != nil {
		revertedAt = sql.NullInt64{Int64: b.RevertedAt.UTC().UnixMilli(), Valid: true}
	}

	var meta FileBaselineMeta
	var existed int
	var skipped int
	var retRevertedAt sql.NullInt64
	var createdMs int64
	err := s.db.QueryRowContext(ctx, `
INSERT INTO file_baselines (session_id, path, user_id, existed, content, mode, last_after_sha256, skipped, linked_path, reverted_at, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(session_id, path) DO UPDATE SET
	last_after_sha256 = excluded.last_after_sha256,
	reverted_at = NULL,
	linked_path = CASE WHEN file_baselines.linked_path = '' THEN excluded.linked_path ELSE file_baselines.linked_path END
RETURNING path, existed, skipped, linked_path, reverted_at, created_at
`, b.SessionID, b.Path, b.UserID, boolInt(b.Existed), content, int64(b.Mode), b.LastAfterSHA256, boolInt(b.Skipped), b.LinkedPath, revertedAt, created.UTC().UnixMilli()).Scan(
		&meta.Path, &existed, &skipped, &meta.LinkedPath, &retRevertedAt, &createdMs,
	)
	if err != nil {
		return FileBaselineMeta{}, false, err
	}
	meta.Existed = existed != 0
	if retRevertedAt.Valid {
		t := time.UnixMilli(retRevertedAt.Int64).UTC()
		meta.RevertedAt = &t
	}
	meta.CreatedAt = time.UnixMilli(createdMs).UTC()
	return meta, skipped != 0, nil
}

// GetFileBaseline retrieves a single file baseline scoped to userID and sessionID.
// Skipped tombstones return ErrNotFound since they cannot be reverted.
func (s *Store) GetFileBaseline(ctx context.Context, userID, sessionID, path string) (*FileBaseline, error) {
	var b FileBaseline
	var existed int
	var skipped int
	var mode int64
	var revertedAt sql.NullInt64
	var createdMs int64
	err := s.db.QueryRowContext(ctx, `
SELECT session_id, path, user_id, existed, content, mode, last_after_sha256, skipped, linked_path, reverted_at, created_at
FROM file_baselines
WHERE user_id = ? AND session_id = ? AND path = ?
`, userID, sessionID, path).Scan(
		&b.SessionID, &b.Path, &b.UserID, &existed, &b.Content, &mode, &b.LastAfterSHA256, &skipped, &b.LinkedPath, &revertedAt, &createdMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if skipped != 0 {
		return nil, ErrNotFound
	}
	b.Existed = existed != 0
	if b.Content == nil {
		b.Content = []byte{}
	}
	b.Mode = uint32(mode)
	if revertedAt.Valid {
		t := time.UnixMilli(revertedAt.Int64).UTC()
		b.RevertedAt = &t
	}
	b.CreatedAt = time.UnixMilli(createdMs).UTC()
	return &b, nil
}

// ListFileBaselineMeta returns metadata for all non-skipped file baselines in a session without reading content blobs.
func (s *Store) ListFileBaselineMeta(ctx context.Context, userID, sessionID string) ([]FileBaselineMeta, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT path, existed, linked_path, reverted_at, created_at
FROM file_baselines
WHERE user_id = ? AND session_id = ? AND skipped = 0
ORDER BY created_at ASC, path ASC
`, userID, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FileBaselineMeta
	for rows.Next() {
		var m FileBaselineMeta
		var existed int
		var revertedAt sql.NullInt64
		var createdMs int64
		if err := rows.Scan(&m.Path, &existed, &m.LinkedPath, &revertedAt, &createdMs); err != nil {
			return nil, err
		}
		m.Existed = existed != 0
		if revertedAt.Valid {
			t := time.UnixMilli(revertedAt.Int64).UTC()
			m.RevertedAt = &t
		}
		m.CreatedAt = time.UnixMilli(createdMs).UTC()
		out = append(out, m)
	}
	return out, rows.Err()
}

// MarkFileBaselineReverted records the revert timestamp on a baseline row owned by userID.
func (s *Store) MarkFileBaselineReverted(ctx context.Context, userID, sessionID, path string, revertedAt time.Time) error {
	if revertedAt.IsZero() {
		revertedAt = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE file_baselines
SET reverted_at = ?
WHERE user_id = ? AND session_id = ? AND path = ? AND skipped = 0
`, revertedAt.UTC().UnixMilli(), userID, sessionID, path)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteFileBaselinesBySession deletes all baseline rows belonging to sessionID.
func (s *Store) DeleteFileBaselinesBySession(ctx context.Context, sessionID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM file_baselines WHERE session_id = ?`, sessionID)
	return err
}
