package auth

import (
	"html/template"
	"net/http"
)

func (s *Server) handlePrivacyPage(w http.ResponseWriter, _ *http.Request) {
	s.renderLegalPage(w, privacyPageTmpl)
}

func (s *Server) handleTermsPage(w http.ResponseWriter, _ *http.Request) {
	s.renderLegalPage(w, termsPageTmpl)
}

func (s *Server) renderLegalPage(w http.ResponseWriter, tmpl *template.Template) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusOK)
	_ = tmpl.Execute(w, struct {
		PublicURL string
	}{
		PublicURL: s.cfg.PublicURL,
	})
}

// pageThemeCSS mirrors the web app's palette (web/src/styles/tokens.css) for the server-rendered pages.
const pageThemeCSS = `
    :root { color-scheme: dark; --bg: #19191c; --card: #0d0d10; --card-border: transparent; --surface: #1c1c20; --hover: #242429; --border: #26262b; --border-strong: #34343a; --text: #e9eaf1; --muted: #a3a3a8;
      font-family: system-ui, -apple-system, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif; }
    @media (prefers-color-scheme: light) {
      :root { color-scheme: light; --bg: #f3f3f5; --card: #ffffff; --card-border: #e4e4e8; --surface: #f7f7f9; --hover: #e8e8ec; --border: #e4e4e8; --border-strong: #d2d2d8; --text: #18181b; --muted: #555555; }
    }
    *, *::before, *::after { box-sizing: border-box; }
    body { margin: 0; min-height: 100vh; background: var(--bg); color: var(--text); }
`

const legalBaseCSS = pageThemeCSS + `
    body { padding: 32px 16px; line-height: 1.6; }
    .wrap { max-width: 740px; margin: 0 auto; background: var(--card); border: 1px solid var(--card-border); border-radius: 12px; padding: 28px 32px; }
    .brand { display: flex; align-items: center; gap: 12px; margin-bottom: 18px; padding-bottom: 16px; border-bottom: 1px solid var(--border); }
    .brand img { width: 32px; height: 32px; object-fit: contain; display: block; }
    .brand h1 { margin: 0; font-size: 20px; font-weight: 600; line-height: 1.2; }
    .sub { font-size: 12.5px; color: var(--muted); margin-top: 2px; }
    h2 { margin: 22px 0 8px; font-size: 15px; font-weight: 600; }
    p, li { font-size: 13.5px; color: var(--muted); }
    strong { color: var(--text); }
    ul { margin: 6px 0 12px; padding-left: 20px; }
    li { margin-bottom: 5px; }
    code { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 12px; background: var(--surface); border-radius: 4px; padding: 1px 5px; color: var(--text); }
    a { color: var(--text); text-decoration: underline; text-underline-offset: 2px; }
    .footer { margin-top: 24px; padding-top: 14px; border-top: 1px solid var(--border); display: flex; justify-content: space-between; flex-wrap: wrap; gap: 10px; font-size: 12.5px; color: var(--muted); }
    @media (max-width: 600px) { .wrap { padding: 20px; } }
`

var privacyPageTmpl = template.Must(template.New("privacy").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <link rel="icon" type="image/png" href="/favicon.png" />
  <title>Privacy Policy — Tether</title>
  <style>` + legalBaseCSS + `</style>
</head>
<body>
  <main class="wrap">
    <div class="brand">
      <img src="/tether-logo.png" alt="Tether" />
      <div>
        <h1>Tether Privacy Policy</h1>
        <div class="sub">Self-hosted Tether server ({{.PublicURL}}) · Last updated December 2026</div>
      </div>
    </div>

    <p>Tether lets AI assistants such as Gemini work in cloud sandboxes and on computers you pair with it. This Privacy Policy describes what information this Tether instance collects when you sign in with Google and use connected apps.</p>

    <h2>1. Information We Collect</h2>
    <ul>
      <li><strong>Google Account Profile (OpenID Connect):</strong> When you sign in with Google using the <code>openid</code>, <code>email</code>, and <code>profile</code> scopes, this server receives your Google subject identifier (<code>sub</code>), email address, display name, and profile picture URL solely to identify your account and isolate your workspaces.</li>
      <li><strong>Workspace &amp; Operational Data:</strong> Paired computer identifiers and names, session records, tool call logs, handoff cards, synced skills &amp; rules, and persistent sandbox workspace files you create.</li>
      <li><strong>Session &amp; Access Tokens:</strong> Locally issued access tokens for connected apps and a browser session cookie (<code>tether_session</code>) used strictly for authentication. Google OAuth access tokens are used once during sign-in to read your profile and are not stored.</li>
    </ul>

    <h2>2. How We Use Your Information</h2>
    <ul>
      <li>Authenticate your browser UI sessions and connected apps (such as Gemini).</li>
      <li>Isolate your sandboxes, persistent workspaces, paired computers, and session timelines per user.</li>
      <li>Show live activity, file changes, and notifications in Tether.</li>
    </ul>

    <h2>3. Data Storage, Sharing &amp; Retention</h2>
    <ul>
      <li><strong>Storage:</strong> All account records and session metadata are stored locally on this server in an access-restricted SQLite database.</li>
      <li><strong>No third-party selling or advertising:</strong> Your Google user data is never sold, rented, or shared with third-party advertisers, data brokers, or external AI model training pipelines.</li>
      <li><strong>Retention &amp; deletion:</strong> Ephemeral scratch sandboxes are automatically removed after inactivity. You may sign out at any time (immediately revoking your UI session), remove paired computers, or delete persistent workspaces in Tether. To request full deletion of your local account record, contact the server administrator.</li>
    </ul>

    <h2>4. Security</h2>
    <p>Connections to this server are encrypted (HTTPS/TLS). Connected apps need your explicit approval, each user's data is kept separate, and paired computers prove their identity with a cryptographic key.</p>

    <div class="footer">
      <div><a href="/">← Back to Tether</a> · <a href="/terms">Terms of Service</a></div>
    </div>
  </main>
</body>
</html>
`))

var termsPageTmpl = template.Must(template.New("terms").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <link rel="icon" type="image/png" href="/favicon.png" />
  <title>Terms of Service — Tether</title>
  <style>` + legalBaseCSS + `</style>
</head>
<body>
  <main class="wrap">
    <div class="brand">
      <img src="/tether-logo.png" alt="Tether" />
      <div>
        <h1>Tether Terms of Service</h1>
        <div class="sub">Self-hosted Tether server ({{.PublicURL}}) · Last updated December 2026</div>
      </div>
    </div>

    <p>This Tether instance is privately operated and provided for authorized users.</p>

    <h2>1. Authorized Use</h2>
    <p>Access is restricted to permitted accounts configured by the instance operator. You are responsible for reviewing tool permissions, paired computer approvals, and commands run in your workspaces.</p>

    <h2>2. Availability &amp; Warranty</h2>
    <p>This service is provided "as is" without warranties of any kind. Ephemeral scratch sandboxes are automatically reaped after inactivity; keep backups of any important code or artifacts stored in persistent workspaces.</p>

    <h2>3. Privacy</h2>
    <p>Use of this service is also governed by our <a href="/privacy">Privacy Policy</a>.</p>

    <div class="footer">
      <div><a href="/">← Back to Tether</a> · <a href="/privacy">Privacy Policy</a></div>
    </div>
  </main>
</body>
</html>
`))
