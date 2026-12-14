package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// --- OAuth Clients ---

func (s *Store) CreateOAuthClient(ctx context.Context, c OAuthClient) error {
	uris, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	grants, err := json.Marshal(c.GrantTypes)
	if err != nil {
		return err
	}
	resps, err := json.Marshal(c.ResponseTypes)
	if err != nil {
		return err
	}
	created := c.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO oauth_clients (client_id, client_name, redirect_uris, grant_types, response_types, token_endpoint_auth_method, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
`, c.ClientID, c.ClientName, string(uris), string(grants), string(resps), c.TokenEndpointAuthMethod, created.Unix())
	return err
}

func (s *Store) GetOAuthClient(ctx context.Context, clientID string) (*OAuthClient, error) {
	var c OAuthClient
	var urisJSON, grantsJSON, respsJSON string
	var created int64
	err := s.db.QueryRowContext(ctx, `
SELECT client_id, client_name, redirect_uris, grant_types, response_types, token_endpoint_auth_method, created_at
FROM oauth_clients WHERE client_id = ?
`, clientID).Scan(&c.ClientID, &c.ClientName, &urisJSON, &grantsJSON, &respsJSON, &c.TokenEndpointAuthMethod, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(urisJSON), &c.RedirectURIs); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(grantsJSON), &c.GrantTypes); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(respsJSON), &c.ResponseTypes); err != nil {
		return nil, err
	}
	c.CreatedAt = time.Unix(created, 0).UTC()
	return &c, nil
}

// --- OAuth Auth Requests ---

func (s *Store) SaveAuthRequest(ctx context.Context, req OAuthAuthRequest) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO oauth_auth_requests (state, client_id, redirect_uri, scope, code_challenge, code_challenge_method, client_state, google_nonce, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`, req.State, req.ClientID, req.RedirectURI, req.Scope, req.CodeChallenge, req.CodeChallengeMethod, req.ClientState, req.GoogleNonce, req.CreatedAt.Unix(), req.ExpiresAt.Unix())
	return err
}

func (s *Store) ConsumeAuthRequest(ctx context.Context, state string) (*OAuthAuthRequest, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var req OAuthAuthRequest
	var created, expires int64
	err = tx.QueryRowContext(ctx, `
SELECT state, client_id, redirect_uri, scope, code_challenge, code_challenge_method, client_state, google_nonce, created_at, expires_at
FROM oauth_auth_requests WHERE state = ?
`, state).Scan(&req.State, &req.ClientID, &req.RedirectURI, &req.Scope, &req.CodeChallenge, &req.CodeChallengeMethod, &req.ClientState, &req.GoogleNonce, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM oauth_auth_requests WHERE state = ?`, state)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	req.CreatedAt = time.Unix(created, 0).UTC()
	req.ExpiresAt = time.Unix(expires, 0).UTC()
	return &req, nil
}

// --- OAuth Consents ---

func (s *Store) SaveOAuthConsent(ctx context.Context, c OAuthConsent) error {
	now := time.Now().UTC()
	created := c.CreatedAt
	if created.IsZero() {
		created = now
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM oauth_consents WHERE expires_at < ?`, now.Unix())
	_, err := s.db.ExecContext(ctx, `
INSERT INTO oauth_consents (token, csrf_token, client_id, client_name, user_id, redirect_uri, scope, code_challenge, code_challenge_method, client_state, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`, c.Token, c.CSRFToken, c.ClientID, c.ClientName, c.UserID, c.RedirectURI, c.Scope, c.CodeChallenge, c.CodeChallengeMethod, c.ClientState, created.Unix(), c.ExpiresAt.Unix())
	return err
}

func (s *Store) ConsumeOAuthConsent(ctx context.Context, token string) (*OAuthConsent, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var c OAuthConsent
	var created, expires int64
	err = tx.QueryRowContext(ctx, `
SELECT token, csrf_token, client_id, client_name, user_id, redirect_uri, scope, code_challenge, code_challenge_method, client_state, created_at, expires_at
FROM oauth_consents WHERE token = ?
`, token).Scan(&c.Token, &c.CSRFToken, &c.ClientID, &c.ClientName, &c.UserID, &c.RedirectURI, &c.Scope, &c.CodeChallenge, &c.CodeChallengeMethod, &c.ClientState, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM oauth_consents WHERE token = ?`, token)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	c.CreatedAt = time.Unix(created, 0).UTC()
	c.ExpiresAt = time.Unix(expires, 0).UTC()
	return &c, nil
}

// --- OAuth Codes ---

func (s *Store) SaveAuthCode(ctx context.Context, code OAuthCode) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO oauth_codes (code, client_id, user_id, redirect_uri, scope, code_challenge, code_challenge_method, expires_at, used)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)
`, code.Code, code.ClientID, code.UserID, code.RedirectURI, code.Scope, code.CodeChallenge, code.CodeChallengeMethod, code.ExpiresAt.Unix())
	return err
}

func (s *Store) ConsumeAuthCode(ctx context.Context, codeStr string) (*OAuthCode, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var c OAuthCode
	var expires int64
	var used int
	err = tx.QueryRowContext(ctx, `
SELECT code, client_id, user_id, redirect_uri, scope, code_challenge, code_challenge_method, expires_at, used
FROM oauth_codes WHERE code = ?
`, codeStr).Scan(&c.Code, &c.ClientID, &c.UserID, &c.RedirectURI, &c.Scope, &c.CodeChallenge, &c.CodeChallengeMethod, &expires, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c.ExpiresAt = time.Unix(expires, 0).UTC()
	c.Used = used != 0
	if !c.Used {
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_codes SET used = 1 WHERE code = ?`, codeStr); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &c, nil
}

// --- Refresh Tokens ---

func (s *Store) SaveRefreshToken(ctx context.Context, rt RefreshToken) error {
	created := rt.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO oauth_refresh_tokens (token_hash, client_id, user_id, scope, expires_at, revoked, created_at)
VALUES (?, ?, ?, ?, ?, 0, ?)
`, rt.TokenHash, rt.ClientID, rt.UserID, rt.Scope, rt.ExpiresAt.Unix(), created.Unix())
	return err
}

func (s *Store) GetRefreshToken(ctx context.Context, tokenHash string) (*RefreshToken, error) {
	var rt RefreshToken
	var expires, created int64
	var revoked int
	err := s.db.QueryRowContext(ctx, `
SELECT token_hash, client_id, user_id, scope, expires_at, revoked, created_at
FROM oauth_refresh_tokens WHERE token_hash = ?
`, tokenHash).Scan(&rt.TokenHash, &rt.ClientID, &rt.UserID, &rt.Scope, &expires, &revoked, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rt.ExpiresAt = time.Unix(expires, 0).UTC()
	rt.CreatedAt = time.Unix(created, 0).UTC()
	rt.Revoked = revoked != 0
	return &rt, nil
}

func (s *Store) RevokeRefreshToken(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET revoked = 1 WHERE token_hash = ?`, tokenHash)
	return err
}

// ConsumeRefreshToken atomically verifies and revokes a refresh token inside a single transaction
// to prevent concurrent rotation replay.
func (s *Store) ConsumeRefreshToken(ctx context.Context, tokenHash, expectedClientID string) (*RefreshToken, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var rt RefreshToken
	var expires, created int64
	var revoked int
	err = tx.QueryRowContext(ctx, `
SELECT token_hash, client_id, user_id, scope, expires_at, revoked, created_at
FROM oauth_refresh_tokens WHERE token_hash = ?
`, tokenHash).Scan(&rt.TokenHash, &rt.ClientID, &rt.UserID, &rt.Scope, &expires, &revoked, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rt.ExpiresAt = time.Unix(expires, 0).UTC()
	rt.CreatedAt = time.Unix(created, 0).UTC()
	rt.Revoked = revoked != 0

	if rt.Revoked || time.Now().UTC().After(rt.ExpiresAt) {
		return nil, ErrNotFound
	}
	if expectedClientID != "" && rt.ClientID != expectedClientID {
		return nil, ErrNotFound
	}
	res, err := tx.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET revoked = 1 WHERE token_hash = ? AND revoked = 0`, tokenHash)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	rt.Revoked = true
	return &rt, nil
}

// --- Revoked UI Session Tokens ---

func (s *Store) RevokeUIToken(ctx context.Context, jti string, expiresAt time.Time) error {
	if jti == "" {
		return nil
	}
	now := time.Now().UTC()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM revoked_ui_tokens WHERE expires_at < ?`, now.Unix())
	_, err := s.db.ExecContext(ctx, `
INSERT INTO revoked_ui_tokens (jti, expires_at) VALUES (?, ?)
ON CONFLICT(jti) DO UPDATE SET expires_at = excluded.expires_at
`, jti, expiresAt.UTC().Unix())
	return err
}

func (s *Store) IsUITokenRevoked(ctx context.Context, jti string) (bool, error) {
	if jti == "" {
		return false, nil
	}
	var exp int64
	err := s.db.QueryRowContext(ctx, `SELECT expires_at FROM revoked_ui_tokens WHERE jti = ?`, jti).Scan(&exp)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// PruneExpiredOAuth deletes expired ephemeral OAuth/pairing rows from SQLite.
func (s *Store) PruneExpiredOAuth(ctx context.Context) error {
	now := time.Now().UTC().Unix()
	queries := []string{
		`DELETE FROM oauth_auth_requests WHERE expires_at < ?`,
		`DELETE FROM oauth_consents WHERE expires_at < ?`,
		`DELETE FROM oauth_codes WHERE used = 1 OR expires_at < ?`,
		`DELETE FROM oauth_refresh_tokens WHERE revoked = 1 OR expires_at < ?`,
		`DELETE FROM host_pairing_codes WHERE used = 1 OR expires_at < ?`,
		`DELETE FROM revoked_ui_tokens WHERE expires_at < ?`,
	}
	for _, q := range queries {
		if _, err := s.db.ExecContext(ctx, q, now); err != nil {
			return err
		}
	}
	return nil
}
