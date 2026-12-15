package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Lenart12/tether-mcp/internal/store"
)

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing state")
		return
	}

	authReq, err := s.store.ConsumeAuthRequest(r.Context(), state)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "unknown or expired state")
		return
	}
	if time.Now().UTC().After(authReq.ExpiresAt) {
		redirectOAuthError(w, r, authReq.RedirectURI, authReq.ClientState, "access_denied", "authorization session expired")
		return
	}
	if gErr := q.Get("error"); gErr != "" {
		redirectOAuthError(w, r, authReq.RedirectURI, authReq.ClientState, "access_denied", "Google sign-in error: "+gErr)
		return
	}
	googleCode := q.Get("code")
	if googleCode == "" {
		redirectOAuthError(w, r, authReq.RedirectURI, authReq.ClientState, "invalid_request", "missing authorization code from Google")
		return
	}

	gUser, err := s.exchangeGoogleCodeForUser(r.Context(), googleCode)
	if err != nil {
		slog.Warn("google oidc exchange failed", "err", err)
		redirectOAuthError(w, r, authReq.RedirectURI, authReq.ClientState, "server_error", "Google sign-in exchange failed")
		return
	}
	if !gUser.EmailVerified {
		redirectOAuthError(w, r, authReq.RedirectURI, authReq.ClientState, "access_denied", "Google account email is not verified")
		return
	}

	if !s.isEmailAllowed(gUser.Email) {
		redirectOAuthError(w, r, authReq.RedirectURI, authReq.ClientState, "access_denied", "email is not in allowed list")
		return
	}

	user, err := s.store.UpsertUserByGoogleSub(r.Context(), store.User{
		ID:        "usr_" + uuid.NewString(),
		GoogleSub: gUser.Sub,
		Email:     gUser.Email,
		Name:      gUser.Name,
		Picture:   gUser.Picture,
	})
	if err != nil {
		redirectOAuthError(w, r, authReq.RedirectURI, authReq.ClientState, "server_error", "failed to persist user")
		return
	}
	if s.cfg.OnUserLogin != nil {
		s.cfg.OnUserLogin(user)
	}

	// Browser UI login flow: verify browser-bound login state cookie (Login CSRF protection),
	// set HttpOnly UI-scoped session cookie, and return to UI.
	if authReq.ClientID == uiClientSentinel {
		stateCookie, cErr := r.Cookie(uiLoginStateCookie)
		http.SetCookie(w, &http.Cookie{
			Name:     uiLoginStateCookie,
			Value:    "",
			Path:     "/oauth/google/callback",
			MaxAge:   -1,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Secure:   strings.HasPrefix(s.cfg.PublicURL, "https://"),
		})
		if cErr != nil || stateCookie.Value == "" || subtle.ConstantTimeCompare([]byte(stateCookie.Value), []byte(state)) != 1 {
			http.Error(w, "invalid or missing login state cookie", http.StatusForbidden)
			return
		}
		tok, err := s.MintUISessionToken(user)
		if err != nil {
			http.Error(w, "failed to create browser session", http.StatusInternalServerError)
			return
		}
		s.setSessionCookie(w, tok)
		dest := authReq.RedirectURI
		if !isSafeRelativeRedirect(dest) {
			dest = "/"
		}
		http.Redirect(w, r, dest, http.StatusFound)
		return
	}

	// Third-party / DCR OAuth clients require explicit user consent before issuing an authorization code.
	s.renderOAuthConsent(w, r, authReq, user)
}

type googleUserInfo struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	Picture       string `json:"picture"`
}

func (s *Server) exchangeGoogleCodeForUser(ctx context.Context, code string) (*googleUserInfo, error) {
	form := url.Values{
		"code":          {code},
		"client_id":     {s.cfg.GoogleClientID},
		"client_secret": {s.cfg.GoogleClientSecret},
		"redirect_uri":  {s.cfg.PublicURL + "/oauth/google/callback"},
		"grant_type":    {"authorization_code"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.GoogleTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("google token status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return nil, err
	}
	if tokenResp.AccessToken == "" {
		return nil, errors.New("empty google access_token")
	}

	uiReq, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.GoogleUserInfoURL, nil)
	if err != nil {
		return nil, err
	}
	uiReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
	uiResp, err := s.httpClient.Do(uiReq)
	if err != nil {
		return nil, err
	}
	defer uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(uiResp.Body, 4096))
		return nil, fmt.Errorf("google userinfo status %d: %s", uiResp.StatusCode, strings.TrimSpace(string(body)))
	}
	var info googleUserInfo
	if err := json.NewDecoder(uiResp.Body).Decode(&info); err != nil {
		return nil, err
	}
	if info.Sub == "" || info.Email == "" {
		return nil, errors.New("google userinfo missing sub or email")
	}
	return &info, nil
}

// --- Browser UI Session Auth ---

func isSafeRelativeRedirect(dest string) bool {
	if dest == "" || !strings.HasPrefix(dest, "/") || strings.HasPrefix(dest, "//") || strings.Contains(dest, "\\") {
		return false
	}
	u, err := url.Parse(dest)
	return err == nil && u.Scheme == "" && u.Host == ""
}

func (s *Server) handleUILogin(w http.ResponseWriter, r *http.Request) {
	next := r.URL.Query().Get("next")
	if !isSafeRelativeRedirect(next) {
		next = "/"
	}
	if s.LocalAuthEnabled() {
		if _, ok := s.sessionUserFromRequest(r); ok {
			http.Redirect(w, r, next, http.StatusFound)
			return
		}
		s.mintLocalApprovalCode()
		s.renderLocalAuthForm(w, http.StatusOK, "", next, "")
		return
	}
	if !s.GoogleOIDCConfigured() {
		http.Error(w, "Google OIDC credentials are not configured on this broker", http.StatusServiceUnavailable)
		return
	}

	internalState := randomHex(24)
	nonce := randomHex(16)
	now := time.Now().UTC()
	if err := s.store.SaveAuthRequest(r.Context(), store.OAuthAuthRequest{
		State:               internalState,
		ClientID:            uiClientSentinel,
		RedirectURI:         next,
		Scope:               "ui",
		CodeChallenge:       "ui",
		CodeChallengeMethod: "S256",
		GoogleNonce:         nonce,
		CreatedAt:           now,
		ExpiresAt:           now.Add(authRequestTTL),
	}); err != nil {
		http.Error(w, "failed to create login state", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     uiLoginStateCookie,
		Value:    internalState,
		Path:     "/oauth/google/callback",
		MaxAge:   int(authRequestTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.HasPrefix(s.cfg.PublicURL, "https://"),
	})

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

func (s *Server) handleUILogout(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "cross-origin logout rejected"})
		return
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		if _, claims, vErr := s.ValidateUISessionToken(r.Context(), c.Value); vErr == nil && claims != nil && claims.ID != "" && claims.ExpiresAt != nil {
			_ = s.store.RevokeUIToken(r.Context(), claims.ID, claims.ExpiresAt.Time)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.HasPrefix(s.cfg.PublicURL, "https://"),
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleUIDevLogin(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRemoteAddr(r.RemoteAddr) {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "dev-login is only allowed from loopback")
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
	tok, err := s.MintUISessionToken(user)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	s.setSessionCookie(w, tok)
	writeJSON(w, http.StatusOK, map[string]any{
		"user_id": user.ID,
		"email":   user.Email,
		"name":    user.Name,
	})
}

func (s *Server) setSessionCookie(w http.ResponseWriter, tok string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    tok,
		Path:     "/",
		MaxAge:   int(uiSessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.HasPrefix(s.cfg.PublicURL, "https://"),
	})
}
