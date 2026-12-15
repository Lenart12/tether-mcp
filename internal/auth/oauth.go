package auth

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Lenart12/tether-mcp/internal/store"
)

// --- Metadata Endpoints ---

func (s *Server) handleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.resourceURL(),
		"authorization_servers":    []string{s.cfg.PublicURL},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{"mcp"},
	})
}

func (s *Server) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                s.cfg.PublicURL,
		"authorization_endpoint":                s.cfg.PublicURL + "/oauth/authorize",
		"token_endpoint":                        s.cfg.PublicURL + "/oauth/token",
		"registration_endpoint":                 s.cfg.PublicURL + "/oauth/register",
		"jwks_uri":                              s.cfg.PublicURL + "/.well-known/jwks.json",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{"mcp"},
	})
}

func (s *Server) handleJWKS(w http.ResponseWriter, r *http.Request) {
	// Tokens are verified locally by the broker using HS512; no asymmetric public keys are published.
	writeJSON(w, http.StatusOK, map[string]any{
		"keys": []map[string]any{},
	})
}

// --- Dynamic Client Registration (RFC 7591) ---

type dcrRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !s.dcrLimiter.Allow(r.RemoteAddr) {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "client registration rate limit exceeded")
		return
	}
	var req dcrRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON body")
		return
	}
	req.ClientName = strings.TrimSpace(req.ClientName)
	if len(req.ClientName) > 128 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "client_name must be <= 128 characters")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 10 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "between 1 and 10 redirect_uris are required")
		return
	}
	for _, rawURI := range req.RedirectURIs {
		u, err := url.Parse(rawURI)
		if err != nil || u.Scheme == "" || u.Host == "" || u.Fragment != "" || u.User != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "invalid redirect_uri: "+rawURI)
			return
		}
		host := strings.ToLower(u.Hostname())
		isLoopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
		validScheme := u.Scheme == "https" || (u.Scheme == "http" && isLoopback)
		if !validScheme {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uri must use https or loopback http")
			return
		}
		if len(s.allowedRedirectSet) > 0 && !isLoopback {
			if _, ok := s.allowedRedirectSet[host]; !ok {
				writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uri host is not allowlisted on this broker")
				return
			}
		}
	}
	if len(req.GrantTypes) == 0 {
		req.GrantTypes = []string{"authorization_code", "refresh_token"}
	}
	if len(req.ResponseTypes) == 0 {
		req.ResponseTypes = []string{"code"}
	}
	if req.TokenEndpointAuthMethod == "" {
		req.TokenEndpointAuthMethod = "none"
	}
	if req.TokenEndpointAuthMethod != "none" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "only token_endpoint_auth_method=none (public PKCE client) is supported")
		return
	}

	now := time.Now().UTC()
	clientID := "tether_client_" + randomHex(12)
	client := store.OAuthClient{
		ClientID:                clientID,
		ClientName:              req.ClientName,
		RedirectURIs:            req.RedirectURIs,
		GrantTypes:              req.GrantTypes,
		ResponseTypes:           req.ResponseTypes,
		TokenEndpointAuthMethod: req.TokenEndpointAuthMethod,
		CreatedAt:               now,
	}
	if err := s.store.CreateOAuthClient(r.Context(), client); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to register client")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  client.ClientID,
		"client_id_issued_at":        client.CreatedAt.Unix(),
		"client_name":                client.ClientName,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                client.GrantTypes,
		"response_types":             client.ResponseTypes,
		"token_endpoint_auth_method": client.TokenEndpointAuthMethod,
	})
}

// --- OAuth 2.1 Authorization -> Google OIDC Redirect ---

func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	localAuth := s.LocalAuthEnabled()
	if !localAuth && (s.cfg.GoogleClientID == "" || s.cfg.GoogleClientSecret == "") {
		http.Error(w, "Google OIDC credentials are not configured on this broker", http.StatusServiceUnavailable)
		return
	}

	q := r.URL.Query()
	responseType := q.Get("response_type")
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	scope := q.Get("scope")
	clientState := q.Get("state")
	codeChallenge := q.Get("code_challenge")
	codeChallengeMethod := q.Get("code_challenge_method")

	client, err := s.store.GetOAuthClient(r.Context(), clientID)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client", "unknown client_id")
		return
	}
	if !slices.Contains(client.RedirectURIs, redirectURI) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "redirect_uri not registered for client")
		return
	}
	if responseType != "code" {
		redirectOAuthError(w, r, redirectURI, clientState, "unsupported_response_type", "only response_type=code is supported")
		return
	}
	if codeChallenge == "" || codeChallengeMethod != "S256" {
		redirectOAuthError(w, r, redirectURI, clientState, "invalid_request", "PKCE with code_challenge_method=S256 is required")
		return
	}
	if scope == "" {
		scope = "mcp"
	}

	internalState := randomHex(24)
	nonce := randomHex(16)
	now := time.Now().UTC()
	authReq := store.OAuthAuthRequest{
		State:               internalState,
		ClientID:            clientID,
		RedirectURI:         redirectURI,
		Scope:               scope,
		CodeChallenge:       codeChallenge,
		CodeChallengeMethod: codeChallengeMethod,
		ClientState:         clientState,
		GoogleNonce:         nonce,
		CreatedAt:           now,
		ExpiresAt:           now.Add(authRequestTTL),
	}

	if localAuth {
		if user, ok := s.sessionUserFromRequest(r); ok {
			s.renderOAuthConsent(w, r, &authReq, user)
			return
		}
		if err := s.store.SaveAuthRequest(r.Context(), authReq); err != nil {
			redirectOAuthError(w, r, redirectURI, clientState, "server_error", "failed to create auth request")
			return
		}
		s.mintLocalApprovalCode()
		s.renderLocalAuthForm(w, http.StatusOK, internalState, "", "")
		return
	}

	if err := s.store.SaveAuthRequest(r.Context(), authReq); err != nil {
		redirectOAuthError(w, r, redirectURI, clientState, "server_error", "failed to create auth request")
		return
	}

	googleParams := url.Values{
		"client_id":     {s.cfg.GoogleClientID},
		"redirect_uri":  {s.cfg.PublicURL + "/oauth/google/callback"},
		"response_type": {"code"},
		"scope":         {"openid email profile"},
		"state":         {internalState},
		"nonce":         {nonce},
		"prompt":        {"select_account"},
	}
	http.Redirect(w, r, s.cfg.GoogleAuthURL+"?"+googleParams.Encode(), http.StatusFound)
}

// --- OAuth 2.1 Token Endpoint ---

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	params, err := parseTokenParams(r)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	switch params.Get("grant_type") {
	case "authorization_code":
		s.handleAuthCodeGrant(w, r, params)
	case "refresh_token":
		s.handleRefreshTokenGrant(w, r, params)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "supported: authorization_code, refresh_token")
	}
}

func (s *Server) handleAuthCodeGrant(w http.ResponseWriter, r *http.Request, params url.Values) {
	codeStr := params.Get("code")
	clientID := params.Get("client_id")
	redirectURI := params.Get("redirect_uri")
	codeVerifier := params.Get("code_verifier")

	if codeStr == "" || clientID == "" || codeVerifier == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code, client_id, and code_verifier are required")
		return
	}

	code, err := s.store.ConsumeAuthCode(r.Context(), codeStr)
	if err != nil || code.Used || time.Now().UTC().After(code.ExpiresAt) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid, used, or expired authorization code")
		return
	}
	if code.ClientID != clientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}
	if redirectURI == "" || code.RedirectURI != redirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
		return
	}
	if !verifyPKCES256(codeVerifier, code.CodeChallenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
		return
	}

	user, err := s.store.GetUserByID(r.Context(), code.UserID)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "user not found")
		return
	}
	if !s.isEmailAllowed(user.Email) {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "user is not allowed")
		return
	}
	s.issueTokenResponse(w, r, user, code.ClientID, code.Scope)
}

func (s *Server) handleRefreshTokenGrant(w http.ResponseWriter, r *http.Request, params url.Values) {
	rawRefresh := params.Get("refresh_token")
	clientID := params.Get("client_id")
	if rawRefresh == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
		return
	}
	hash := sha512Hex(rawRefresh)
	rt, err := s.store.ConsumeRefreshToken(r.Context(), hash, clientID)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid, revoked, or expired refresh_token")
		return
	}
	user, err := s.store.GetUserByID(r.Context(), rt.UserID)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "user not found")
		return
	}
	if !s.isEmailAllowed(user.Email) {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "user is not allowed")
		return
	}
	s.issueTokenResponse(w, r, user, rt.ClientID, rt.Scope)
}

func (s *Server) issueTokenResponse(w http.ResponseWriter, r *http.Request, user *store.User, clientID, scope string) {
	accessToken, err := s.MintAccessToken(user, scope)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to sign access token")
		return
	}
	rawRefresh := "tether_rt_" + randomHex(32)
	if err := s.store.SaveRefreshToken(r.Context(), store.RefreshToken{
		TokenHash: sha512Hex(rawRefresh),
		ClientID:  clientID,
		UserID:    user.ID,
		Scope:     scope,
		ExpiresAt: time.Now().UTC().Add(refreshTokenTTL),
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to save refresh token")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessToken,
		"token_type":    "Bearer",
		"expires_in":    int(accessTokenTTL.Seconds()),
		"refresh_token": rawRefresh,
		"scope":         scope,
	})
}

// --- Dev-Only Token Minting (when TETHER_DEV_AUTH=1) ---

func (s *Server) handleDevToken(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRemoteAddr(r.RemoteAddr) {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "dev-token is only allowed from loopback")
		return
	}
	var body struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body)
	if body.Email == "" {
		body.Email = "dev@localhost"
	}
	if !s.isEmailAllowed(body.Email) {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "email is not in allowed list")
		return
	}
	if body.Name == "" {
		body.Name = "Local Dev"
	}
	user, err := s.store.UpsertUserByGoogleSub(r.Context(), store.User{
		ID:        "usr_dev_" + sha512Hex(body.Email)[:12],
		GoogleSub: "dev:" + strings.ToLower(body.Email),
		Email:     strings.ToLower(body.Email),
		Name:      body.Name,
	})
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	tok, err := s.MintAccessToken(user, "mcp")
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": tok,
		"token_type":   "Bearer",
		"expires_in":   int(accessTokenTTL.Seconds()),
		"user_id":      user.ID,
		"email":        user.Email,
	})
}
