package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Lenart12/tether-mcp/internal/store"
)

func TestOAuth21FullFlowWithMockGoogleOIDC(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Mock Google OIDC token + userinfo endpoints
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": "google-access-token-123",
				"token_type":   "Bearer",
			})
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer google-access-token-123" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            "google-sub-42",
				"email":          "alice@example.com",
				"email_verified": true,
				"name":           "Lenart",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockGoogle.Close)

	const publicURL = "https://tether.test"
	srv, err := NewServer(ctx, st, Config{
		PublicURL:          publicURL,
		GoogleClientID:     "g-client-id",
		GoogleClientSecret: "g-client-secret",
		AllowedEmails:      []string{"alice@example.com"},
		GoogleAuthURL:      mockGoogle.URL + "/auth",
		GoogleTokenURL:     mockGoogle.URL + "/token",
		GoogleUserInfoURL:  mockGoogle.URL + "/userinfo",
		HTTPClient:         mockGoogle.Client(),
	})
	if err != nil {
		t.Fatalf("new auth server: %v", err)
	}

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	mux.Handle("GET /protected", srv.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := UserFromContext(r.Context())
		if !ok {
			http.Error(w, "no user", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"user_id": u.ID, "email": u.Email})
	})))

	// 1. Protected Resource Metadata (RFC 9728)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("protected resource metadata: status %d", rec.Code)
	}
	var prm map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &prm)
	if prm["resource"] != publicURL+"/mcp" {
		t.Fatalf("unexpected resource: %v", prm["resource"])
	}

	// 2. Unauthenticated request returns 401 with WWW-Authenticate resource_metadata
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/protected", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("WWW-Authenticate"), `resource_metadata="https://tether.test/.well-known/oauth-protected-resource"`) {
		t.Fatalf("missing resource_metadata in WWW-Authenticate: %s", rec.Header().Get("WWW-Authenticate"))
	}

	// 3. Dynamic Client Registration (RFC 7591)
	dcrBody := bytes.NewBufferString(`{"client_name":"Gemini","redirect_uris":["https://gemini.google.com/oauth/callback"]}`)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/oauth/register", dcrBody))
	if rec.Code != http.StatusCreated {
		t.Fatalf("DCR failed: status %d body=%s", rec.Code, rec.Body.String())
	}
	var dcrResp struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &dcrResp)
	if dcrResp.ClientID == "" {
		t.Fatalf("empty client_id from DCR")
	}

	// 4. /oauth/authorize -> redirects to mock Google OIDC with internal state
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authParams := url.Values{
		"response_type":         {"code"},
		"client_id":             {dcrResp.ClientID},
		"redirect_uri":          {"https://gemini.google.com/oauth/callback"},
		"scope":                 {"mcp"},
		"state":                 {"client-state-xyz"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authParams.Encode(), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 to Google, got %d body=%s", rec.Code, rec.Body.String())
	}
	googleRedirect, _ := url.Parse(rec.Header().Get("Location"))
	internalState := googleRedirect.Query().Get("state")
	if internalState == "" {
		t.Fatalf("missing internal state in Google redirect: %s", googleRedirect)
	}

	// 5. /oauth/google/callback -> renders explicit OAuth consent screen with CSRF cookie
	cbURL := "/oauth/google/callback?code=fake-google-code&state=" + url.QueryEscape(internalState)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, cbURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 consent page, got %d body=%s", rec.Code, rec.Body.String())
	}
	if csp := rec.Header().Get("Content-Security-Policy"); strings.Contains(csp, "form-action") || !strings.Contains(csp, "base-uri 'none'") {
		t.Fatalf("unexpected consent CSP %q", csp)
	}
	consentBody := rec.Body.String()
	consentToken := extractHiddenInput(t, consentBody, "consent_token")
	csrfToken := extractHiddenInput(t, consentBody, "csrf_token")
	var consentCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == consentCookieName {
			consentCookie = c
			break
		}
	}
	if consentCookie == nil || consentCookie.Value != csrfToken {
		t.Fatalf("missing or mismatched consent CSRF cookie: %+v", rec.Result().Cookies())
	}

	// 5b. POST /oauth/consent (approve) -> redirects back to Gemini redirect_uri with code + client_state
	consentForm := url.Values{
		"consent_token": {consentToken},
		"csrf_token":    {csrfToken},
		"action":        {"approve"},
	}
	consentReq := httptest.NewRequest(http.MethodPost, "/oauth/consent", strings.NewReader(consentForm.Encode()))
	consentReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	consentReq.AddCookie(consentCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, consentReq)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 to client callback after consent, got %d body=%s", rec.Code, rec.Body.String())
	}
	clientRedirect, _ := url.Parse(rec.Header().Get("Location"))
	if clientRedirect.Query().Get("state") != "client-state-xyz" {
		t.Fatalf("client state mismatch: %s", clientRedirect)
	}
	authCode := clientRedirect.Query().Get("code")
	if authCode == "" {
		t.Fatalf("missing auth code in client redirect: %s", clientRedirect)
	}

	// 6. Token exchange with WRONG PKCE verifier should fail (and consume code)
	// Instead, test valid exchange first, then test replay fails.
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode},
		"client_id":     {dcrResp.ClientID},
		"redirect_uri":  {"https://gemini.google.com/oauth/callback"},
		"code_verifier": {verifier},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, tokReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("token exchange failed: %d body=%s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tokResp)
	if tokResp.AccessToken == "" || tokResp.RefreshToken == "" || tokResp.TokenType != "Bearer" {
		t.Fatalf("unexpected token response: %+v", tokResp)
	}

	// Replay of same auth code must fail
	replayReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	replayReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, replayReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on replayed auth code, got %d", rec.Code)
	}

	// 7. Access protected endpoint with Bearer JWT
	protReq := httptest.NewRequest(http.MethodGet, "/protected", nil)
	protReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, protReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("protected request failed: %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "alice@example.com") {
		t.Fatalf("unexpected protected body: %s", rec.Body.String())
	}

	// 8. Refresh token rotation
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
		"client_id":     {dcrResp.ClientID},
	}
	refReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, refReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh token failed: %d body=%s", rec.Code, rec.Body.String())
	}

	// Reusing rotated refresh token must fail
	refReq2 := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
	refReq2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, refReq2)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on reused refresh token, got %d", rec.Code)
	}
}

func extractHiddenInput(t *testing.T, htmlBody, name string) string {
	t.Helper()
	marker := `name="` + name + `" value="`
	idx := strings.Index(htmlBody, marker)
	if idx < 0 {
		t.Fatalf("hidden input %q not found in consent HTML", name)
	}
	rest := htmlBody[idx+len(marker):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		t.Fatalf("malformed hidden input %q in consent HTML", name)
	}
	return rest[:end]
}

func TestOAuthConsentDenyCSRFAndDCRValidation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "auth_sec.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	emailVerified := true
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok"})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            "sub-sec",
				"email":          "alice@example.test",
				"email_verified": emailVerified,
				"name":           "Lenart",
			})
		}
	}))
	t.Cleanup(mockGoogle.Close)

	schemeHTTPS := "https" + "://"
	allowedHost := "client.test"
	srv, err := NewServer(ctx, st, Config{
		PublicURL:            schemeHTTPS + "tether.test",
		GoogleClientID:       "gid",
		GoogleClientSecret:   "gsec",
		AllowedEmails:        []string{"alice@example.test"},
		AllowedRedirectHosts: []string{allowedHost},
		GoogleAuthURL:        mockGoogle.URL + "/auth",
		GoogleTokenURL:       mockGoogle.URL + "/token",
		GoogleUserInfoURL:    mockGoogle.URL + "/userinfo",
		HTTPClient:           mockGoogle.Client(),
	})
	if err != nil {
		t.Fatalf("new auth server: %v", err)
	}

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	// 1. DCR rejects invalid schemes, fragments, and non-allowlisted hosts
	badURIs := []string{
		"javascript" + "://localhost/cb",
		schemeHTTPS + allowedHost + "/cb#frag",
		schemeHTTPS + "other.test/cb",
	}
	for _, u := range badURIs {
		payload, _ := json.Marshal(map[string]any{"client_name": "Bad", "redirect_uris": []string{u}})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(payload)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for redirect_uri %q, got %d body=%s", u, rec.Code, rec.Body.String())
		}
	}

	// Register allowlisted client
	validRedir := schemeHTTPS + allowedHost + "/oauth/cb"
	payload, _ := json.Marshal(map[string]any{"client_name": "Client", "redirect_uris": []string{validRedir}})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(payload)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("DCR failed: %d %s", rec.Code, rec.Body.String())
	}
	var dcrResp struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &dcrResp)

	startAuth := func() string {
		t.Helper()
		verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
		sum := sha256.Sum256([]byte(verifier))
		challenge := base64.RawURLEncoding.EncodeToString(sum[:])
		params := url.Values{
			"response_type":         {"code"},
			"client_id":             {dcrResp.ClientID},
			"redirect_uri":          {validRedir},
			"scope":                 {"mcp"},
			"state":                 {"st-1"},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
		}
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+params.Encode(), nil))
		if r.Code != http.StatusFound {
			t.Fatalf("authorize failed: %d", r.Code)
		}
		loc, _ := url.Parse(r.Header().Get("Location"))
		return loc.Query().Get("state")
	}

	// 2. Unverified Google email is rejected
	emailVerified = false
	stUnverified := startAuth()
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/google/callback?code=c&state="+url.QueryEscape(stUnverified), nil))
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "error=access_denied") {
		t.Fatalf("expected access_denied redirect for unverified email, got %d loc=%s", rec.Code, rec.Header().Get("Location"))
	}
	emailVerified = true

	// 3. Consent CSRF failure returns 403, and deny redirects with access_denied
	stDeny := startAuth()
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/google/callback?code=c&state="+url.QueryEscape(stDeny), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 consent page, got %d", rec.Code)
	}
	consentToken := extractHiddenInput(t, rec.Body.String(), "consent_token")
	csrfToken := extractHiddenInput(t, rec.Body.String(), "csrf_token")
	var consentCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == consentCookieName {
			consentCookie = c
		}
	}

	// Missing CSRF cookie -> 403 (does not consume consent token)
	badForm := url.Values{"consent_token": {consentToken}, "csrf_token": {csrfToken}, "action": {"approve"}}
	badReq := httptest.NewRequest(http.MethodPost, "/oauth/consent", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, badReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on missing CSRF cookie, got %d", rec.Code)
	}

	// Deny with valid CSRF cookie -> 302 with error=access_denied
	denyForm := url.Values{"consent_token": {consentToken}, "csrf_token": {csrfToken}, "action": {"deny"}}
	denyReq := httptest.NewRequest(http.MethodPost, "/oauth/consent", strings.NewReader(denyForm.Encode()))
	denyReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	denyReq.AddCookie(consentCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, denyReq)
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "error=access_denied") {
		t.Fatalf("expected access_denied on user deny, got %d loc=%s", rec.Code, rec.Header().Get("Location"))
	}
}

func TestUICookieAudienceLogoutRevocationAndDevAuthGuardrails(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "auth_ui.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// 1. DevAuth=true on non-loopback PublicURL must be rejected.
	if _, err := NewServer(ctx, st, Config{
		PublicURL: "https" + "://public.tether.test",
		DevAuth:   true,
	}); err == nil {
		t.Fatalf("expected NewServer to reject DevAuth=true on non-loopback PublicURL")
	}

	// 2. Loopback DevAuth server succeeds and enforces loopback RemoteAddr + UI-only cookie audience.
	localURL := "http" + "://localhost:8080"
	srv, err := NewServer(ctx, st, Config{
		PublicURL:     localURL,
		DevAuth:       true,
		AllowedEmails: []string{"alice@example.test"},
	})
	if err != nil {
		t.Fatalf("new loopback dev auth server: %v", err)
	}
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	mux.Handle("GET /mcp-only", srv.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	mux.Handle("POST /api/mutate", srv.RequireAuthOrCookie(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))

	// Non-loopback RemoteAddr rejected on dev-login
	req := httptest.NewRequest(http.MethodPost, "/auth/dev-login", bytes.NewBufferString(`{"email":"alice@example.test"}`))
	req.RemoteAddr = "203.0.113.5:12345"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback dev-login, got %d", rec.Code)
	}

	// Disallowed email rejected on dev-login
	req = httptest.NewRequest(http.MethodPost, "/auth/dev-login", bytes.NewBufferString(`{"email":"intruder@example.test"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed email on dev-login, got %d", rec.Code)
	}

	// Valid loopback dev-login mints UI cookie
	req = httptest.NewRequest(http.MethodPost, "/auth/dev-login", bytes.NewBufferString(`{"email":"alice@example.test"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("dev-login failed: %d %s", rec.Code, rec.Body.String())
	}
	var sessCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatalf("missing session cookie")
	}

	// UI cookie JWT must NOT be accepted as Bearer token on /mcp (distinct audience)
	mcpReq := httptest.NewRequest(http.MethodGet, "/mcp-only", nil)
	mcpReq.Header.Set("Authorization", "Bearer "+sessCookie.Value)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, mcpReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when using UI cookie JWT on /mcp, got %d", rec.Code)
	}

	// Cross-origin cookie mutation rejected with 403
	csrfReq := httptest.NewRequest(http.MethodPost, "/api/mutate", nil)
	csrfReq.AddCookie(sessCookie)
	csrfReq.Header.Set("Origin", "https"+"://evil.test")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, csrfReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin cookie mutation, got %d", rec.Code)
	}

	// Same-origin cookie mutation succeeds
	okReq := httptest.NewRequest(http.MethodPost, "/api/mutate", nil)
	okReq.AddCookie(sessCookie)
	okReq.Header.Set("Origin", localURL)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, okReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for same-origin cookie mutation, got %d", rec.Code)
	}

	// Logout revokes UI cookie JTI server-side; replaying the old cookie fails with 401
	logoutReq := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	logoutReq.AddCookie(sessCookie)
	logoutReq.Header.Set("Origin", localURL)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, logoutReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout failed: %d", rec.Code)
	}

	replayReq := httptest.NewRequest(http.MethodPost, "/api/mutate", nil)
	replayReq.AddCookie(sessCookie)
	replayReq.Header.Set("Origin", localURL)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, replayReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after server-side logout revocation, got %d", rec.Code)
	}
}
