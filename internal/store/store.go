package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

var ErrNotFound = errors.New("not found")

// LastSelection stores the user's synced machine and per-machine project selection.
type LastSelection struct {
	Target     string            `json:"target,omitempty"`
	Workspaces map[string]string `json:"workspaces,omitempty"`
}

// User represents an authenticated Tether user.
type User struct {
	ID                  string
	GoogleSub           string
	Email               string
	Name                string
	Picture             string
	DefaultConfigHostID string
	LastSelection       LastSelection
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// OAuthClient represents a dynamically registered OAuth 2.1 client (RFC 7591).
type OAuthClient struct {
	ClientID                string
	ClientName              string
	RedirectURIs            []string
	GrantTypes              []string
	ResponseTypes           []string
	TokenEndpointAuthMethod string
	CreatedAt               time.Time
}

// OAuthAuthRequest stores in-flight authorization parameters while redirecting through Google OIDC.
type OAuthAuthRequest struct {
	State               string
	ClientID            string
	RedirectURI         string
	Scope               string
	CodeChallenge       string
	CodeChallengeMethod string
	ClientState         string
	GoogleNonce         string
	CreatedAt           time.Time
	ExpiresAt           time.Time
}

// OAuthConsent stores a short-lived single-use consent challenge awaiting explicit user approval.
type OAuthConsent struct {
	Token               string
	CSRFToken           string
	ClientID            string
	ClientName          string
	UserID              string
	RedirectURI         string
	Scope               string
	CodeChallenge       string
	CodeChallengeMethod string
	ClientState         string
	CreatedAt           time.Time
	ExpiresAt           time.Time
}

// OAuthCode stores a short-lived single-use OAuth 2.1 authorization code.
type OAuthCode struct {
	Code                string
	ClientID            string
	UserID              string
	RedirectURI         string
	Scope               string
	CodeChallenge       string
	CodeChallengeMethod string
	ExpiresAt           time.Time
	Used                bool
}

// RefreshToken stores a hashed OAuth 2.1 refresh token.
type RefreshToken struct {
	TokenHash string
	ClientID  string
	UserID    string
	Scope     string
	ExpiresAt time.Time
	Revoked   bool
	CreatedAt time.Time
}

// Host represents a paired (or pending) desktop host machine owned by a user.
type Host struct {
	ID               string
	UserID           string
	Name             string
	PublicKey        string
	Status           string // pending | approved | revoked
	OS               string
	Arch             string
	DefaultWorkspace string
	Workspaces       []protocol.WorkspaceInfo
	Online           bool
	LastSeen         *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// Store wraps the SQLite database (WAL mode).
type Store struct {
	db *sql.DB
}

// Open initializes the SQLite database at dbPath, enables WAL mode, and initializes the schema.
func Open(dbPath string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			return nil, fmt.Errorf("mkdir db dir: %w", err)
		}
	}

	dsn := dbPath
	if dbPath != ":memory:" {
		dsn = fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)", dbPath)
	} else {
		dsn = "file::memory:?cache=shared&_pragma=foreign_keys(ON)"
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// SQLite performs best with a single writer connection in Go to avoid SQLITE_BUSY under load.
	db.SetMaxOpenConns(1)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if dbPath != ":memory:" {
		_ = os.Chmod(dbPath, 0o600)
	}

	s := &Store{db: db}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite schema: %w", err)
	}
	return s, nil
}

// Close closes the underlying database handle.
func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) initSchema() error {
	const schema = `
CREATE TABLE IF NOT EXISTS kv_secrets (
	key   TEXT PRIMARY KEY,
	value BLOB NOT NULL
);

CREATE TABLE IF NOT EXISTS users (
	id                     TEXT PRIMARY KEY,
	google_sub             TEXT NOT NULL UNIQUE,
	email                  TEXT NOT NULL UNIQUE,
	name                   TEXT NOT NULL DEFAULT '',
	picture                TEXT NOT NULL DEFAULT '',
	default_config_host_id TEXT NOT NULL DEFAULT '',
	last_selection         TEXT NOT NULL DEFAULT '{}',
	created_at             INTEGER NOT NULL,
	updated_at             INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_clients (
	client_id                  TEXT PRIMARY KEY,
	client_name                TEXT NOT NULL DEFAULT '',
	redirect_uris              TEXT NOT NULL,
	grant_types                TEXT NOT NULL,
	response_types             TEXT NOT NULL,
	token_endpoint_auth_method TEXT NOT NULL DEFAULT 'none',
	created_at                 INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_auth_requests (
	state                 TEXT PRIMARY KEY,
	client_id             TEXT NOT NULL,
	redirect_uri          TEXT NOT NULL,
	scope                 TEXT NOT NULL DEFAULT '',
	code_challenge        TEXT NOT NULL,
	code_challenge_method TEXT NOT NULL,
	client_state          TEXT NOT NULL DEFAULT '',
	google_nonce          TEXT NOT NULL DEFAULT '',
	created_at            INTEGER NOT NULL,
	expires_at            INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_consents (
	token                 TEXT PRIMARY KEY,
	csrf_token            TEXT NOT NULL,
	client_id             TEXT NOT NULL,
	client_name           TEXT NOT NULL DEFAULT '',
	user_id               TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	redirect_uri          TEXT NOT NULL,
	scope                 TEXT NOT NULL DEFAULT '',
	code_challenge        TEXT NOT NULL,
	code_challenge_method TEXT NOT NULL,
	client_state          TEXT NOT NULL DEFAULT '',
	created_at            INTEGER NOT NULL,
	expires_at            INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS host_pairing_codes (
	code_hash  TEXT PRIMARY KEY,
	user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	used       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_host_pairing_codes_user ON host_pairing_codes(user_id, created_at);

CREATE TABLE IF NOT EXISTS oauth_codes (
	code                  TEXT PRIMARY KEY,
	client_id             TEXT NOT NULL,
	user_id               TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	redirect_uri          TEXT NOT NULL,
	scope                 TEXT NOT NULL DEFAULT '',
	code_challenge        TEXT NOT NULL,
	code_challenge_method TEXT NOT NULL,
	expires_at            INTEGER NOT NULL,
	used                  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS oauth_refresh_tokens (
	token_hash TEXT PRIMARY KEY,
	client_id  TEXT NOT NULL,
	user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	scope      TEXT NOT NULL DEFAULT '',
	expires_at INTEGER NOT NULL,
	revoked    INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS revoked_ui_tokens (
	jti        TEXT PRIMARY KEY,
	expires_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS hosts (
	id                TEXT PRIMARY KEY,
	user_id           TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name              TEXT NOT NULL,
	public_key        TEXT NOT NULL,
	status            TEXT NOT NULL DEFAULT 'pending',
	os                TEXT NOT NULL DEFAULT '',
	arch              TEXT NOT NULL DEFAULT '',
	default_workspace TEXT NOT NULL DEFAULT '',
	workspaces        TEXT NOT NULL DEFAULT '[]',
	online            INTEGER NOT NULL DEFAULT 0,
	last_seen         INTEGER,
	created_at        INTEGER NOT NULL,
	updated_at        INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_hosts_user_id ON hosts(user_id);

CREATE TABLE IF NOT EXISTS sessions (
	id                TEXT PRIMARY KEY,
	parent_session_id TEXT NOT NULL DEFAULT '',
	user_id           TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	target            TEXT NOT NULL,
	target_kind       TEXT NOT NULL,
	workspace         TEXT NOT NULL,
	workspace_name    TEXT NOT NULL DEFAULT '',
	title             TEXT NOT NULL DEFAULT '',
	persistent        INTEGER NOT NULL DEFAULT 0,
	container_id      TEXT NOT NULL DEFAULT '',
	image             TEXT NOT NULL DEFAULT '',
	state             TEXT NOT NULL DEFAULT 'active',
	created_at        INTEGER NOT NULL,
	last_active_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user_state ON sessions(user_id, state);
CREATE INDEX IF NOT EXISTS idx_sessions_state_active ON sessions(state, last_active_at);

CREATE TABLE IF NOT EXISTS tool_calls (
	id          TEXT PRIMARY KEY,
	session_id  TEXT NOT NULL,
	user_id     TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	tool_name   TEXT NOT NULL,
	arguments   TEXT NOT NULL DEFAULT '{}',
	output      TEXT NOT NULL DEFAULT '',
	is_error    INTEGER NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tool_calls_session ON tool_calls(session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_tool_calls_user ON tool_calls(user_id, created_at);

CREATE TABLE IF NOT EXISTS handoffs (
	id                 TEXT PRIMARY KEY,
	session_id         TEXT NOT NULL,
	link_token         TEXT NOT NULL DEFAULT '',
	expires_at         INTEGER NOT NULL DEFAULT 0,
	user_id            TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	title              TEXT NOT NULL,
	summary            TEXT NOT NULL,
	instructions       TEXT NOT NULL,
	expect_response    INTEGER NOT NULL DEFAULT 0,
	claimed_session_id TEXT NOT NULL DEFAULT '',
	claimed_at         INTEGER NOT NULL DEFAULT 0,
	response           TEXT NOT NULL DEFAULT '',
	responded_at       INTEGER NOT NULL DEFAULT 0,
	created_at         INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_handoffs_session ON handoffs(session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_handoffs_user ON handoffs(user_id, created_at);
CREATE INDEX IF NOT EXISTS idx_handoffs_link_token ON handoffs(link_token);

CREATE TABLE IF NOT EXISTS file_baselines (
	session_id        TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	path              TEXT NOT NULL,
	user_id           TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	existed           INTEGER NOT NULL,
	content           BLOB NOT NULL DEFAULT X'',
	mode              INTEGER NOT NULL DEFAULT 0,
	last_after_sha256 TEXT NOT NULL DEFAULT '',
	skipped           INTEGER NOT NULL DEFAULT 0,
	linked_path       TEXT NOT NULL DEFAULT '',
	reverted_at       INTEGER,
	created_at        INTEGER NOT NULL,
	PRIMARY KEY (session_id, path)
);
CREATE INDEX IF NOT EXISTS idx_file_baselines_session ON file_baselines(session_id);
`
	_, err := s.db.Exec(schema)
	return err
}

// --- KV Secrets ---

func (s *Store) GetSecret(ctx context.Context, key string) ([]byte, error) {
	var val []byte
	err := s.db.QueryRowContext(ctx, `SELECT value FROM kv_secrets WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return val, err
}

func (s *Store) PutSecret(ctx context.Context, key string, val []byte) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO kv_secrets (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, val)
	return err
}

// --- Users ---

func (s *Store) UpsertUserByGoogleSub(ctx context.Context, u User) (*User, error) {
	now := time.Now().UTC().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO users (id, google_sub, email, name, picture, default_config_host_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(google_sub) DO UPDATE SET
	email = excluded.email,
	name = excluded.name,
	picture = excluded.picture,
	updated_at = excluded.updated_at
`, u.ID, u.GoogleSub, u.Email, u.Name, u.Picture, u.DefaultConfigHostID, now, now)
	if err != nil {
		return nil, err
	}
	return s.GetUserByGoogleSub(ctx, u.GoogleSub)
}

func (s *Store) GetUserByGoogleSub(ctx context.Context, sub string) (*User, error) {
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT id, google_sub, email, name, picture, default_config_host_id, last_selection, created_at, updated_at FROM users WHERE google_sub = ?`, sub))
}

func (s *Store) GetUserByID(ctx context.Context, id string) (*User, error) {
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT id, google_sub, email, name, picture, default_config_host_id, last_selection, created_at, updated_at FROM users WHERE id = ?`, id))
}

func (s *Store) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT id, google_sub, email, name, picture, default_config_host_id, last_selection, created_at, updated_at FROM users WHERE lower(email) = lower(?)`, email))
}

func (s *Store) SetUserDefaultConfigHost(ctx context.Context, userID, hostID string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET default_config_host_id = ?, updated_at = ? WHERE id = ?`,
		hostID, time.Now().UTC().Unix(), userID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetUserLastSelection(ctx context.Context, userID string, sel LastSelection) error {
	raw, err := json.Marshal(sel)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET last_selection = ?, updated_at = ? WHERE id = ?`,
		string(raw), time.Now().UTC().Unix(), userID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) scanUser(row *sql.Row) (*User, error) {
	var u User
	var lastSelRaw string
	var created, updated int64
	err := row.Scan(&u.ID, &u.GoogleSub, &u.Email, &u.Name, &u.Picture, &u.DefaultConfigHostID, &lastSelRaw, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if lastSelRaw != "" {
		_ = json.Unmarshal([]byte(lastSelRaw), &u.LastSelection)
	}
	u.CreatedAt = time.Unix(created, 0).UTC()
	u.UpdatedAt = time.Unix(updated, 0).UTC()
	return &u, nil
}
