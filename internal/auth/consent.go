package auth

import (
	"crypto/subtle"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Lenart12/tether-mcp/internal/store"
)

const (
	consentCookieName = "tether_oauth_consent"
	consentTTL        = 10 * time.Minute
)

// ipRateLimiter enforces a fixed-window per-IP request cap in memory.
type ipRateLimiter struct {
	mu      sync.Mutex
	maxReq  int
	window  time.Duration
	entries map[string]rateWindow
}

type rateWindow struct {
	count   int
	resetAt time.Time
}

func newIPRateLimiter(maxReq int, window time.Duration) *ipRateLimiter {
	return &ipRateLimiter{
		maxReq:  maxReq,
		window:  window,
		entries: make(map[string]rateWindow),
	}
}

func (l *ipRateLimiter) Allow(remoteAddr string) bool {
	if l == nil || l.maxReq <= 0 {
		return true
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	now := time.Now().UTC()

	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.entries) > 2048 {
		for k, v := range l.entries {
			if now.After(v.resetAt) {
				delete(l.entries, k)
			}
		}
	}

	w, ok := l.entries[host]
	if !ok || now.After(w.resetAt) {
		l.entries[host] = rateWindow{count: 1, resetAt: now.Add(l.window)}
		return true
	}
	if w.count >= l.maxReq {
		return false
	}
	w.count++
	l.entries[host] = w
	return true
}

func (s *Server) renderOAuthConsent(w http.ResponseWriter, r *http.Request, authReq *store.OAuthAuthRequest, user *store.User) {
	clientName := authReq.ClientID
	if c, err := s.store.GetOAuthClient(r.Context(), authReq.ClientID); err == nil && strings.TrimSpace(c.ClientName) != "" {
		clientName = strings.TrimSpace(c.ClientName)
	}

	redirectHost := authReq.RedirectURI
	if u, err := url.Parse(authReq.RedirectURI); err == nil && u.Host != "" {
		redirectHost = u.Scheme + "://" + u.Host
	}

	consentToken := randomHex(24)
	csrfToken := randomHex(24)
	now := time.Now().UTC()
	if err := s.store.SaveOAuthConsent(r.Context(), store.OAuthConsent{
		Token:               consentToken,
		CSRFToken:           csrfToken,
		ClientID:            authReq.ClientID,
		ClientName:          clientName,
		UserID:              user.ID,
		RedirectURI:         authReq.RedirectURI,
		Scope:               authReq.Scope,
		CodeChallenge:       authReq.CodeChallenge,
		CodeChallengeMethod: authReq.CodeChallengeMethod,
		ClientState:         authReq.ClientState,
		CreatedAt:           now,
		ExpiresAt:           now.Add(consentTTL),
	}); err != nil {
		redirectOAuthError(w, r, authReq.RedirectURI, authReq.ClientState, "server_error", "failed to prepare authorization consent")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     consentCookieName,
		Value:    csrfToken,
		Path:     "/oauth/consent",
		MaxAge:   int(consentTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.HasPrefix(s.cfg.PublicURL, "https://"),
	})

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusOK)

	_ = oauthConsentTmpl.Execute(w, struct {
		UserEmail    string
		UserName     string
		ClientName   string
		ClientID     string
		RedirectHost string
		RedirectURI  string
		Scope        string
		ConsentToken string
		CSRFToken    string
	}{
		UserEmail:    user.Email,
		UserName:     user.Name,
		ClientName:   clientName,
		ClientID:     authReq.ClientID,
		RedirectHost: redirectHost,
		RedirectURI:  authReq.RedirectURI,
		Scope:        authReq.Scope,
		ConsentToken: consentToken,
		CSRFToken:    csrfToken,
	})
}

func (s *Server) handleConsentSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	consentToken := strings.TrimSpace(r.PostForm.Get("consent_token"))
	csrfToken := strings.TrimSpace(r.PostForm.Get("csrf_token"))
	action := strings.TrimSpace(r.PostForm.Get("action"))

	cookie, err := r.Cookie(consentCookieName)
	http.SetCookie(w, &http.Cookie{
		Name:     consentCookieName,
		Value:    "",
		Path:     "/oauth/consent",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.HasPrefix(s.cfg.PublicURL, "https://"),
	})
	if err != nil || cookie.Value == "" || csrfToken == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(csrfToken)) != 1 {
		writeOAuthError(w, http.StatusForbidden, "invalid_request", "invalid or missing consent CSRF token")
		return
	}
	if consentToken == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing consent_token")
		return
	}

	consent, err := s.store.ConsumeOAuthConsent(r.Context(), consentToken)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "unknown or expired consent request")
		return
	}
	if subtle.ConstantTimeCompare([]byte(consent.CSRFToken), []byte(csrfToken)) != 1 {
		writeOAuthError(w, http.StatusForbidden, "invalid_request", "consent CSRF mismatch")
		return
	}
	if time.Now().UTC().After(consent.ExpiresAt) {
		redirectOAuthError(w, r, consent.RedirectURI, consent.ClientState, "access_denied", "authorization consent expired")
		return
	}

	if action != "approve" {
		redirectOAuthError(w, r, consent.RedirectURI, consent.ClientState, "access_denied", "user denied authorization")
		return
	}

	codeStr := randomHex(24)
	if err := s.store.SaveAuthCode(r.Context(), store.OAuthCode{
		Code:                codeStr,
		ClientID:            consent.ClientID,
		UserID:              consent.UserID,
		RedirectURI:         consent.RedirectURI,
		Scope:               consent.Scope,
		CodeChallenge:       consent.CodeChallenge,
		CodeChallengeMethod: consent.CodeChallengeMethod,
		ExpiresAt:           time.Now().UTC().Add(authCodeTTL),
	}); err != nil {
		redirectOAuthError(w, r, consent.RedirectURI, consent.ClientState, "server_error", "failed to issue authorization code")
		return
	}

	redir, err := url.Parse(consent.RedirectURI)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "invalid redirect_uri")
		return
	}
	rq := redir.Query()
	rq.Set("code", codeStr)
	if consent.ClientState != "" {
		rq.Set("state", consent.ClientState)
	}
	redir.RawQuery = rq.Encode()
	http.Redirect(w, r, redir.String(), http.StatusFound)
}

var oauthConsentTmpl = template.Must(template.New("oauth_consent").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <link rel="icon" type="image/png" href="/favicon.png" />
  <title>Allow access — Tether</title>
  <style>` + pageThemeCSS + `
    body { display: grid; place-items: center; padding: 16px; }
    .card { width: 100%; max-width: 460px; background: var(--card); border: 1px solid var(--card-border); border-radius: 12px; padding: 24px; }
    .brand { display: flex; align-items: center; gap: 10px; margin-bottom: 12px; }
    .brand img { width: 32px; height: 32px; object-fit: contain; display: block; }
    h1 { margin: 0; font-size: 18px; font-weight: 600; }
    p { margin: 0 0 8px; font-size: 13.5px; color: var(--muted); line-height: 1.5; }
    ul { margin: 0 0 16px; padding-left: 20px; font-size: 13.5px; line-height: 1.6; }
    .kv { background: var(--surface); border: 1px solid var(--border); border-radius: 8px; padding: 10px 12px; margin-bottom: 10px; }
    .label { font-size: 11px; text-transform: uppercase; letter-spacing: 0.05em; color: var(--muted); }
    .val { margin-top: 4px; font-size: 13px; word-break: break-all; }
    .mono { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 12px; color: var(--muted); }
    .warn { font-size: 12px; color: var(--muted); margin: 12px 0 16px; line-height: 1.45; }
    .actions { display: flex; gap: 10px; margin-top: 18px; }
    button { flex: 1; padding: 10px 14px; border-radius: 8px; font-size: 13.5px; font-weight: 600; cursor: pointer; border: 1px solid var(--border-strong); background: var(--surface); color: var(--text); font-family: inherit; }
    button:hover { background: var(--hover); }
    button.primary { background: var(--text); border-color: var(--text); color: var(--card); }
    button.primary:hover { opacity: 0.9; }
    .links { margin-top: 16px; text-align: center; font-size: 12px; color: var(--muted); }
    .links a { color: var(--muted); text-decoration: none; }
    .links a:hover { color: var(--text); }
  </style>
</head>
<body>
  <div class="card">
    <div class="brand">
      <img src="/tether-logo.png" alt="Tether" />
      <h1>Allow {{.ClientName}} to use Tether?</h1>
    </div>
    <p>It will be able to:</p>
    <ul>
      <li>Run commands and edit files in your cloud sandboxes</li>
      <li>Run commands and edit files on computers you've paired</li>
    </ul>

    <div class="kv">
      <div class="label">Signed in as</div>
      <div class="val">{{.UserEmail}}{{if .UserName}} ({{.UserName}}){{end}}</div>
    </div>
    <div class="kv">
      <div class="label">Returns you to</div>
      <div class="val"><strong>{{.RedirectHost}}</strong></div>
      <div class="val mono">{{.RedirectURI}}</div>
      <div class="val mono">client_id: {{.ClientID}}</div>
    </div>
    <div class="kv">
      <div class="label">Requested scope</div>
      <div class="val mono">{{.Scope}}</div>
    </div>

    <div class="warn">Only allow this if you started connecting from the app shown above.</div>

    <form method="POST" action="/oauth/consent">
      <input type="hidden" name="consent_token" value="{{.ConsentToken}}" />
      <input type="hidden" name="csrf_token" value="{{.CSRFToken}}" />
      <div class="actions">
        <button type="submit" name="action" value="deny">Deny</button>
        <button type="submit" name="action" value="approve" class="primary">Allow</button>
      </div>
    </form>
    <div class="links">
      <a href="/privacy">Privacy Policy</a> ·
      <a href="/terms">Terms of Service</a>
    </div>
  </div>
</body>
</html>
`))
