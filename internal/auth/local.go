package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"os/user"
	"strings"
	"time"

	"github.com/Lenart12/tether-mcp/internal/store"
)

const (
	localOwnerUserID     = "usr_local_owner"
	localOwnerSub        = "local:owner"
	localOwnerEmail      = "owner@localhost"
	localCodeTTL         = 5 * time.Minute
	localCSRFCookieName  = "tether_local_csrf"
	localCodeAlphabet    = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	maxPendingLocalCodes = 16
)

type localApprovalCode struct {
	code      string
	hash      string
	expiresAt time.Time
}

// LocalAuthEnabled reports whether standalone local approval-code auth is active (no Google OIDC).
func (s *Server) LocalAuthEnabled() bool {
	return s.cfg.StandaloneMode && s.cfg.GoogleClientID == "" && s.cfg.GoogleClientSecret == ""
}

func localOwnerDisplayName() string {
	u, err := user.Current()
	if err != nil || u == nil {
		return ""
	}
	name := strings.TrimSpace(strings.Split(u.Name, ",")[0])
	if name == "" || strings.EqualFold(name, "local") || strings.EqualFold(name, "local owner") {
		return ""
	}
	return name
}

// EnsureLocalUser creates or loads the single local owner user for standalone mode.
func (s *Server) EnsureLocalUser(ctx context.Context) (*store.User, error) {
	return s.store.UpsertUserByGoogleSub(ctx, store.User{
		ID:        localOwnerUserID,
		GoogleSub: localOwnerSub,
		Email:     localOwnerEmail,
		Name:      localOwnerDisplayName(),
	})
}

func normalizeLocalCode(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

func (s *Server) mintLocalApprovalCode() (string, time.Time) {
	// Reuse a fresh pending code so unauthenticated page loads can't spam notifications or evict it.
	now := time.Now().UTC()
	s.localCodeMu.Lock()
	for _, c := range s.localCodes {
		if c.expiresAt.Sub(now) > localCodeTTL/2 {
			s.localCodeMu.Unlock()
			return c.code, c.expiresAt
		}
	}
	s.localCodeMu.Unlock()

	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	var chars [8]byte
	for i, b := range raw {
		chars[i] = localCodeAlphabet[int(b)%len(localCodeAlphabet)]
	}
	code := string(chars[:4]) + "-" + string(chars[4:])
	exp := now.Add(localCodeTTL)
	entry := localApprovalCode{
		code:      code,
		hash:      sha512Hex(normalizeLocalCode(code)),
		expiresAt: exp,
	}

	s.localCodeMu.Lock()
	kept := s.localCodes[:0]
	for _, c := range s.localCodes {
		if now.Before(c.expiresAt) {
			kept = append(kept, c)
		}
	}
	if len(kept) >= maxPendingLocalCodes {
		kept = kept[len(kept)-maxPendingLocalCodes+1:]
	}
	s.localCodes = append(kept, entry)
	s.localCodeMu.Unlock()

	fmt.Fprintf(os.Stderr, "[tether-host] Local approval code: %s (expires in 5m)\n", code)
	if s.cfg.OnLocalCode != nil {
		s.cfg.OnLocalCode(code, exp)
	}
	return code, exp
}

func (s *Server) verifyAndConsumeLocalCode(submitted string) bool {
	norm := normalizeLocalCode(submitted)
	if len(norm) != 8 {
		return false
	}
	want := sha512Hex(norm)
	now := time.Now().UTC()

	s.localCodeMu.Lock()
	defer s.localCodeMu.Unlock()

	matched := false
	kept := s.localCodes[:0]
	for _, c := range s.localCodes {
		if !now.Before(c.expiresAt) {
			continue
		}
		if !matched && subtle.ConstantTimeCompare([]byte(c.hash), []byte(want)) == 1 {
			matched = true
			continue
		}
		kept = append(kept, c)
	}
	s.localCodes = kept
	return matched
}

func (s *Server) sessionUserFromRequest(r *http.Request) (*store.User, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return nil, false
	}
	user, _, err := s.ValidateUISessionToken(r.Context(), c.Value)
	if err != nil || user == nil {
		return nil, false
	}
	return user, true
}

func (s *Server) renderLocalAuthForm(w http.ResponseWriter, status int, state, next, errMsg string) {
	csrfToken := randomHex(24)
	http.SetCookie(w, &http.Cookie{
		Name:     localCSRFCookieName,
		Value:    csrfToken,
		Path:     "/auth/local",
		MaxAge:   int(authRequestTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.HasPrefix(s.cfg.PublicURL, "https://"),
	})

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	w.WriteHeader(status)

	_ = localAuthFormTmpl.Execute(w, struct {
		State     string
		Next      string
		CSRFToken string
		Error     string
	}{
		State:     state,
		Next:      next,
		CSRFToken: csrfToken,
		Error:     errMsg,
	})
}

func (s *Server) handleLocalAuthSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.LocalAuthEnabled() {
		http.Error(w, "local approval-code auth is not enabled", http.StatusNotFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	code := strings.TrimSpace(r.PostForm.Get("code"))
	csrfToken := strings.TrimSpace(r.PostForm.Get("csrf_token"))
	state := strings.TrimSpace(r.PostForm.Get("state"))
	next := strings.TrimSpace(r.PostForm.Get("next"))

	cookie, err := r.Cookie(localCSRFCookieName)
	if err != nil || cookie.Value == "" || csrfToken == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(csrfToken)) != 1 {
		writeOAuthError(w, http.StatusForbidden, "invalid_request", "invalid or missing CSRF token")
		return
	}
	// Rate-limit only after CSRF so cross-site POSTs can't lock the owner out.
	if !s.localAuthLimiter.Allow(r.RemoteAddr) {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many approval code attempts; try again later")
		return
	}

	if !s.verifyAndConsumeLocalCode(code) {
		s.renderLocalAuthForm(w, http.StatusUnauthorized, state, next, "That code didn’t work or has expired. Check the Tether app and try again.")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     localCSRFCookieName,
		Value:    "",
		Path:     "/auth/local",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.HasPrefix(s.cfg.PublicURL, "https://"),
	})

	user, err := s.EnsureLocalUser(r.Context())
	if err != nil {
		http.Error(w, "failed to load local owner user", http.StatusInternalServerError)
		return
	}
	if s.cfg.OnUserLogin != nil {
		s.cfg.OnUserLogin(user)
	}
	tok, err := s.MintUISessionToken(user)
	if err != nil {
		http.Error(w, "failed to create browser session", http.StatusInternalServerError)
		return
	}
	s.setSessionCookie(w, tok)

	if state != "" {
		authReq, err := s.store.ConsumeAuthRequest(r.Context(), state)
		if err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "unknown or expired authorization request")
			return
		}
		if time.Now().UTC().After(authReq.ExpiresAt) {
			redirectOAuthError(w, r, authReq.RedirectURI, authReq.ClientState, "access_denied", "authorization session expired")
			return
		}
		s.renderOAuthConsent(w, r, authReq, user)
		return
	}

	if !isSafeRelativeRedirect(next) {
		next = "/"
	}
	http.Redirect(w, r, next, http.StatusFound)
}

var localAuthFormTmpl = template.Must(template.New("local_auth").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <link rel="icon" type="image/png" href="/favicon.png" />
  <title>Sign in — Tether</title>
  <style>` + pageThemeCSS + `
    body { display: grid; place-items: center; padding: 16px; }
    .card { width: 100%; max-width: 420px; background: var(--card); border: 1px solid var(--card-border); border-radius: 12px; padding: 24px; }
    .brand { display: flex; align-items: center; gap: 10px; margin-bottom: 12px; }
    .brand img { width: 32px; height: 32px; object-fit: contain; display: block; }
    h1 { margin: 0; font-size: 18px; font-weight: 600; }
    p { margin: 0 0 16px; font-size: 13.5px; color: var(--muted); line-height: 1.5; }
    label { display: block; font-size: 12px; font-weight: 500; color: var(--muted); margin-bottom: 6px; }
    input[type="text"] { width: 100%; padding: 10px 12px; border-radius: 8px; border: 1px solid var(--border-strong); background: var(--surface); color: var(--text); font-size: 18px; font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; letter-spacing: 0.12em; text-align: center; text-transform: uppercase; }
    input[type="text"]:focus { outline: 2px solid var(--border-strong); outline-offset: 1px; }
    .err { margin-top: 10px; font-size: 12.5px; color: #f87171; }
    button { width: 100%; margin-top: 16px; padding: 10px 14px; border-radius: 8px; font-size: 13.5px; font-weight: 600; cursor: pointer; border: 1px solid var(--text); background: var(--text); color: var(--card); font-family: inherit; }
    button:hover { opacity: 0.9; }
  </style>
</head>
<body>
  <div class="card">
    <div class="brand">
      <img src="/tether-logo.png" alt="Tether" />
      <h1>Enter sign-in code</h1>
    </div>
    <p>Open the Tether app on this computer to see your sign-in code (or check the terminal if running without a window).</p>
    <form method="POST" action="/auth/local">
      <input type="hidden" name="csrf_token" value="{{.CSRFToken}}" />
      <input type="hidden" name="state" value="{{.State}}" />
      <input type="hidden" name="next" value="{{.Next}}" />
      <label for="code">Sign-in code</label>
      <input id="code" name="code" type="text" autocomplete="one-time-code" placeholder="XXXX-XXXX" required autofocus />
      {{if .Error}}<div class="err">{{.Error}}</div>{{end}}
      <button type="submit">Continue</button>
    </form>
  </div>
</body>
</html>
`))
