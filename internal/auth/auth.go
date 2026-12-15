package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/store"
)

const (
	defaultGoogleAuthURL     = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultGoogleTokenURL    = "https://oauth2.googleapis.com/token"
	defaultGoogleUserInfoURL = "https://openidconnect.googleapis.com/v1/userinfo"

	jwtKeySecretName   = "oauth_hmac_sha512_key"
	jwtKeySizeBytes    = 64
	sessionCookieName  = "tether_session"
	uiLoginStateCookie = "tether_ui_login_state"
	uiClientSentinel   = "__tether_ui__"
	accessTokenTTL     = time.Hour
	uiSessionTTL       = 7 * 24 * time.Hour
	hostUITokenTTL     = 15 * time.Minute
	refreshTokenTTL    = 30 * 24 * time.Hour
	authRequestTTL     = 10 * time.Minute
	authCodeTTL        = 5 * time.Minute
)

type ctxKeyUser struct{}
type ctxKeyMCPToken struct{}

// UserFromContext extracts the authenticated user injected by Server.RequireAuth.
func UserFromContext(ctx context.Context) (*store.User, bool) {
	u, ok := ctx.Value(ctxKeyUser{}).(*store.User)
	return u, ok && u != nil
}

// ViaMCPToken reports whether the request was authenticated with an MCP-audience access token
// (i.e. by an agent rather than a human-facing UI session).
func ViaMCPToken(ctx context.Context) bool {
	v, _ := ctx.Value(ctxKeyMCPToken{}).(bool)
	return v
}

// Config configures the embedded OAuth 2.1 + Google OIDC server.
type Config struct {
	PublicURL            string
	GoogleClientID       string
	GoogleClientSecret   string
	AllowedEmails        []string
	AllowedRedirectHosts []string
	DevAuth              bool
	StandaloneMode       bool
	OnLocalCode          func(code string, expiresAt time.Time)
	OnUserLogin          func(user *store.User)

	// Optional overrides for testing Google OIDC against a mock server.
	GoogleAuthURL     string
	GoogleTokenURL    string
	GoogleUserInfoURL string
	HTTPClient        *http.Client
}

// Server provides OAuth 2.1 metadata, DCR, Google OIDC login, JWT issuance, and Bearer verification.
type Server struct {
	cfg                Config
	store              *store.Store
	hmacKey            []byte
	httpClient         *http.Client
	allowedSet         map[string]struct{}
	allowedRedirectSet map[string]struct{}
	dcrLimiter         *ipRateLimiter
	localAuthLimiter   *ipRateLimiter
	localCodeMu        sync.Mutex
	localCodes         []localApprovalCode
}

// NewServer initializes the OAuth 2.1 server, loading or generating a persistent 512-bit HS512 signing key.
func NewServer(ctx context.Context, st *store.Store, cfg Config) (*Server, error) {
	cfg.PublicURL = strings.TrimRight(cfg.PublicURL, "/")
	if cfg.PublicURL == "" {
		return nil, errors.New("auth: PublicURL is required")
	}
	if cfg.DevAuth && !isLoopbackURL(cfg.PublicURL) {
		return nil, fmt.Errorf("auth: DevAuth=true is only permitted when PublicURL targets loopback (got %q)", cfg.PublicURL)
	}
	if cfg.GoogleAuthURL == "" {
		cfg.GoogleAuthURL = defaultGoogleAuthURL
	}
	if cfg.GoogleTokenURL == "" {
		cfg.GoogleTokenURL = defaultGoogleTokenURL
	}
	if cfg.GoogleUserInfoURL == "" {
		cfg.GoogleUserInfoURL = defaultGoogleUserInfoURL
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = protocol.NewHTTPClient(15 * time.Second)
	}

	hmacKey, err := loadOrGenerateHMACKey(ctx, st)
	if err != nil {
		return nil, fmt.Errorf("auth: hmac signing key: %w", err)
	}

	allowed := make(map[string]struct{}, len(cfg.AllowedEmails))
	for _, e := range cfg.AllowedEmails {
		e = strings.ToLower(strings.TrimSpace(e))
		if e != "" {
			allowed[e] = struct{}{}
		}
	}

	if cfg.StandaloneMode && (cfg.GoogleClientID != "" || cfg.GoogleClientSecret != "") && len(allowed) == 0 {
		return nil, errors.New("auth: StandaloneMode with Google OIDC requires at least one AllowedEmails entry")
	}

	allowedRedirects := make(map[string]struct{}, len(cfg.AllowedRedirectHosts))
	for _, h := range cfg.AllowedRedirectHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			allowedRedirects[h] = struct{}{}
		}
	}

	srv := &Server{
		cfg:                cfg,
		store:              st,
		hmacKey:            hmacKey,
		httpClient:         hc,
		allowedSet:         allowed,
		allowedRedirectSet: allowedRedirects,
		dcrLimiter:         newIPRateLimiter(20, time.Hour),
		localAuthLimiter:   newIPRateLimiter(10, 10*time.Minute),
	}
	if srv.LocalAuthEnabled() {
		if _, err := srv.EnsureLocalUser(ctx); err != nil {
			return nil, fmt.Errorf("auth: ensure local owner user: %w", err)
		}
	}
	return srv, nil
}

func loadOrGenerateHMACKey(ctx context.Context, st *store.Store) ([]byte, error) {
	raw, err := st.GetSecret(ctx, jwtKeySecretName)
	if err == nil {
		if len(raw) < jwtKeySizeBytes {
			return nil, errors.New("invalid persisted HMAC key length")
		}
		return raw, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	key := make([]byte, jwtKeySizeBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := st.PutSecret(ctx, jwtKeySecretName, key); err != nil {
		return nil, err
	}
	return key, nil
}

// RegisterRoutes mounts all OAuth 2.1, OIDC, and web UI auth endpoints on mux.
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.handleAuthServerMetadata)
	mux.HandleFunc("GET /.well-known/jwks.json", s.handleJWKS)
	mux.HandleFunc("POST /oauth/register", s.handleRegister)
	mux.HandleFunc("GET /oauth/authorize", s.handleAuthorize)
	mux.HandleFunc("GET /oauth/google/callback", s.handleGoogleCallback)
	mux.HandleFunc("POST /oauth/consent", s.handleConsentSubmit)
	mux.HandleFunc("POST /oauth/token", s.handleToken)
	mux.HandleFunc("GET /auth/login", s.handleUILogin)
	mux.HandleFunc("POST /auth/logout", s.handleUILogout)
	if s.LocalAuthEnabled() {
		mux.HandleFunc("GET /login", s.handleUILogin)
		mux.HandleFunc("POST /auth/local", s.handleLocalAuthSubmit)
	}
	mux.HandleFunc("GET /privacy", s.handlePrivacyPage)
	mux.HandleFunc("GET /terms", s.handleTermsPage)
	if s.cfg.DevAuth {
		mux.HandleFunc("POST /oauth/dev-token", s.handleDevToken)
		mux.HandleFunc("POST /auth/dev-login", s.handleUIDevLogin)
	}
}

func (s *Server) DevAuthEnabled() bool {
	return s.cfg.DevAuth
}

func (s *Server) GoogleOIDCConfigured() bool {
	return s.cfg.GoogleClientID != "" && s.cfg.GoogleClientSecret != ""
}

func (s *Server) PublicURL() string {
	return s.cfg.PublicURL
}

func (s *Server) resourceURL() string {
	return s.cfg.PublicURL + "/mcp"
}

func (s *Server) uiAudience() string {
	return s.cfg.PublicURL + "/ui"
}

func (s *Server) protectedResourceMetadataURL() string {
	return s.cfg.PublicURL + "/.well-known/oauth-protected-resource"
}

func (s *Server) isEmailAllowed(email string) bool {
	if len(s.allowedSet) == 0 {
		return true
	}
	_, ok := s.allowedSet[strings.ToLower(strings.TrimSpace(email))]
	return ok
}

func (s *Server) verifySameOrigin(r *http.Request) bool {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		oURL, err1 := url.Parse(origin)
		pURL, err2 := url.Parse(s.cfg.PublicURL)
		if err1 != nil || err2 != nil || !strings.EqualFold(oURL.Scheme, pURL.Scheme) || !strings.EqualFold(oURL.Host, pURL.Host) {
			return false
		}
	}
	return true
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return isLoopbackHost(u.Hostname())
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

func isLoopbackRemoteAddr(remoteAddr string) bool {
	if strings.TrimSpace(remoteAddr) == "" {
		return false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	return isLoopbackHost(host)
}

// RequireAuth is HTTP middleware validating Bearer JWT tokens and injecting the User into context.
func (s *Server) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if !strings.HasPrefix(authHeader, "Bearer ") {
			s.writeUnauthorized(w, "missing_token", "Bearer token required")
			return
		}
		tokenStr := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		user, err := s.ValidateAccessToken(r.Context(), tokenStr)
		if err != nil {
			s.writeUnauthorized(w, "invalid_token", err.Error())
			return
		}
		ctx := context.WithValue(r.Context(), ctxKeyUser{}, user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequireAuthOrCookie accepts either a Bearer JWT header (/mcp or /ui audience, including
// host-bound desktop UI tokens) or a signed tether_session HttpOnly cookie (for the web UI).
func (s *Server) RequireAuthOrCookie(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
			tokenStr := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
			ctx := r.Context()
			user, err := s.ValidateAccessToken(ctx, tokenStr)
			if err == nil {
				ctx = context.WithValue(ctx, ctxKeyMCPToken{}, true)
			} else {
				user, _, err = s.ValidateUISessionToken(ctx, tokenStr)
			}
			if err != nil {
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"error":            "invalid_token",
					"dev_auth_enabled": s.cfg.DevAuth,
					"google_oidc":      s.GoogleOIDCConfigured(),
					"local_auth":       s.LocalAuthEnabled(),
				})
				return
			}
			ctx = context.WithValue(ctx, ctxKeyUser{}, user)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		c, err := r.Cookie(sessionCookieName)
		if err != nil || c.Value == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":            "unauthorized",
				"dev_auth_enabled": s.cfg.DevAuth,
				"google_oidc":      s.GoogleOIDCConfigured(),
				"local_auth":       s.LocalAuthEnabled(),
			})
			return
		}
		// Guard cookie-authenticated mutating API requests against cross-site / sibling-subdomain CSRF.
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if !s.verifySameOrigin(r) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "cross-origin cookie request rejected"})
				return
			}
		}
		user, _, err := s.ValidateUISessionToken(r.Context(), c.Value)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":            "invalid_token",
				"dev_auth_enabled": s.cfg.DevAuth,
				"google_oidc":      s.GoogleOIDCConfigured(),
				"local_auth":       s.LocalAuthEnabled(),
			})
			return
		}
		ctx := context.WithValue(r.Context(), ctxKeyUser{}, user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) writeUnauthorized(w http.ResponseWriter, errCode, desc string) {
	w.Header().Set("WWW-Authenticate",
		fmt.Sprintf(`Bearer realm="tether-mcp", resource_metadata="%s", error="%s"`, s.protectedResourceMetadataURL(), errCode))
	writeJSON(w, http.StatusUnauthorized, map[string]string{
		"error":             errCode,
		"error_description": desc,
	})
}

// ValidateAccessToken verifies an HS512 MCP access JWT and loads the corresponding User.
func (s *Server) ValidateAccessToken(ctx context.Context, tokenStr string) (*store.User, error) {
	user, _, err := s.validateTokenWithAudience(ctx, tokenStr, s.resourceURL(), false)
	return user, err
}

// ValidateUISessionToken verifies an HS512 browser UI session cookie JWT (distinct audience + logout revocation).
func (s *Server) ValidateUISessionToken(ctx context.Context, tokenStr string) (*store.User, *accessTokenClaims, error) {
	return s.validateTokenWithAudience(ctx, tokenStr, s.uiAudience(), true)
}

func (s *Server) validateTokenWithAudience(ctx context.Context, tokenStr, expectedAud string, checkRevoked bool) (*store.User, *accessTokenClaims, error) {
	claims := &accessTokenClaims{}
	parsed, err := jwt.ParseWithClaims(tokenStr, claims, func(tok *jwt.Token) (any, error) {
		if tok.Method.Alg() != jwt.SigningMethodHS512.Alg() {
			return nil, fmt.Errorf("unexpected signing method %q", tok.Method.Alg())
		}
		return s.hmacKey, nil
	}, jwt.WithIssuer(s.cfg.PublicURL), jwt.WithAudience(expectedAud), jwt.WithValidMethods([]string{jwt.SigningMethodHS512.Alg()}))
	if err != nil || !parsed.Valid {
		return nil, nil, errors.New("invalid or expired access token")
	}
	if claims.Subject == "" {
		return nil, nil, errors.New("token missing subject")
	}
	if checkRevoked && claims.ID != "" {
		if revoked, rErr := s.store.IsUITokenRevoked(ctx, claims.ID); rErr != nil || revoked {
			return nil, nil, errors.New("session has been logged out")
		}
	}
	user, err := s.store.GetUserByID(ctx, claims.Subject)
	if err != nil {
		return nil, nil, errors.New("token subject user not found")
	}
	if !s.isEmailAllowed(user.Email) {
		return nil, nil, errors.New("user is no longer allowed")
	}
	if claims.HostID != "" {
		host, hErr := s.store.GetHostByID(ctx, claims.HostID)
		if hErr != nil || host.UserID != user.ID || host.Status != "approved" {
			return nil, nil, errors.New("host is revoked or not approved")
		}
	}
	return user, claims, nil
}

type accessTokenClaims struct {
	Email  string `json:"email,omitempty"`
	Name   string `json:"name,omitempty"`
	Scope  string `json:"scope,omitempty"`
	HostID string `json:"host_id,omitempty"`
	jwt.RegisteredClaims
}

// MintAccessToken signs a fresh HS512 JWT for /mcp.
func (s *Server) MintAccessToken(user *store.User, scope string) (string, error) {
	return s.MintAccessTokenWithTTL(user, scope, accessTokenTTL)
}

// MintAccessTokenWithTTL signs a fresh HS512 MCP access JWT with a custom expiry duration.
func (s *Server) MintAccessTokenWithTTL(user *store.User, scope string, ttl time.Duration) (string, error) {
	return s.mintToken(user, scope, s.resourceURL(), "", ttl)
}

// MintUISessionToken signs a fresh HS512 browser UI session JWT with a UI-only audience (rejected on /mcp).
func (s *Server) MintUISessionToken(user *store.User) (string, error) {
	return s.mintToken(user, "ui", s.uiAudience(), "", uiSessionTTL)
}

// MintHostUIToken signs a short-lived HS512 UI-audience JWT bound to an approved desktop host.
// It is rejected on /mcp and immediately invalidated if the host is revoked.
func (s *Server) MintHostUIToken(user *store.User, hostID string, ttl time.Duration) (string, time.Time, error) {
	if ttl <= 0 {
		ttl = hostUITokenTTL
	}
	exp := time.Now().UTC().Add(ttl)
	tok, err := s.mintToken(user, "host_ui", s.uiAudience(), hostID, ttl)
	if err != nil {
		return "", time.Time{}, err
	}
	return tok, exp, nil
}

func (s *Server) mintToken(user *store.User, scope, audience, hostID string, ttl time.Duration) (string, error) {
	now := time.Now().UTC()
	claims := accessTokenClaims{
		Email:  user.Email,
		Name:   user.Name,
		Scope:  scope,
		HostID: hostID,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.cfg.PublicURL,
			Subject:   user.ID,
			Audience:  jwt.ClaimStrings{audience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			ID:        uuid.NewString(),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS512, claims)
	return tok.SignedString(s.hmacKey)
}

// --- Helpers ---

func parseTokenParams(r *http.Request) (url.Values, error) {
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		var m map[string]string
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&m); err != nil {
			return nil, errors.New("invalid JSON body")
		}
		v := url.Values{}
		for k, val := range m {
			v.Set(k, val)
		}
		return v, nil
	}
	if err := r.ParseForm(); err != nil {
		return nil, errors.New("invalid form body")
	}
	return r.PostForm, nil
}

func verifyPKCES256(verifier, expectedChallenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(expectedChallenge)) == 1
}

func sha512Hex(s string) string {
	sum := sha512.Sum512([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func redirectOAuthError(w http.ResponseWriter, r *http.Request, redirectURI, state, code, desc string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, code, desc)
		return
	}
	q := u.Query()
	q.Set("error", code)
	q.Set("error_description", desc)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}
