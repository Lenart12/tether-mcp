import React, { useState } from "react";
import { api } from "../api";
import { TetherLogo } from "../components/TetherLogo";

export function LoginScreen({
  devAuthEnabled,
  googleOIDC,
  localAuth,
  onLoggedIn,
}: {
  devAuthEnabled: boolean;
  googleOIDC: boolean;
  localAuth?: boolean;
  onLoggedIn: () => Promise<void>;
}) {
  const [email, setEmail] = useState("dev@tether.local");
  const [name, setName] = useState("Developer");
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submitDev = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setErr(null);
    try {
      await api.devLogin(email, name);
      await onLoggedIn();
    } catch (ex) {
      setErr((ex as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="login-shell">
      <div className="login-card">
        <div className="login-head">
          <TetherLogo size={48} />
          <h1>Sign in to Tether</h1>
          <span className="muted">Give Gemini a computer — your own, or a cloud sandbox.</span>
        </div>

        {googleOIDC && (
          <a href="/auth/login?next=/" className="btn primary large">
            <GoogleMark /> Continue with Google
          </a>
        )}

        {localAuth && !googleOIDC && (
          <a href="/auth/login?next=/" className="btn primary large">
            Sign in with a code
          </a>
        )}

        {devAuthEnabled && (
          <form onSubmit={submitDev} className="stack lg">
            {googleOIDC && <div className="small faint">Or use a local development account</div>}
            <div>
              <label className="field-label" htmlFor="dev-email">
                Email
              </label>
              <input
                id="dev-email"
                className="text-input"
                type="email"
                required
                value={email}
                onChange={(e) => setEmail(e.target.value)}
              />
            </div>
            <div>
              <label className="field-label" htmlFor="dev-name">
                Name
              </label>
              <input id="dev-name" className="text-input" value={name} onChange={(e) => setName(e.target.value)} />
            </div>
            {err && <div className="small error">{err}</div>}
            <button type="submit" className="btn primary large" disabled={busy}>
              {busy ? "Signing in…" : "Sign in"}
            </button>
          </form>
        )}

        {!googleOIDC && !devAuthEnabled && !localAuth && (
          <div className="muted" style={{ textAlign: "center" }}>
            Sign-in isn't configured on this server.
          </div>
        )}
      </div>
      <div className="login-links">
        <a href="/privacy">Privacy</a>
        <a href="/terms">Terms</a>
      </div>
    </div>
  );
}

// Google's "G" mark, as its sign-in branding guidelines ask for on Google sign-in buttons.
function GoogleMark() {
  return (
    <svg width="16" height="16" viewBox="0 0 48 48" aria-hidden="true">
      <path
        fill="#FFC107"
        d="M43.6 20.5H42V20H24v8h11.3C33.7 32.7 29.2 36 24 36c-6.6 0-12-5.4-12-12s5.4-12 12-12c3.1 0 5.8 1.2 7.9 3.1l5.7-5.7C34 6.1 29.3 4 24 4 12.9 4 4 12.9 4 24s8.9 20 20 20 20-8.9 20-20c0-1.3-.1-2.4-.4-3.5z"
      />
      <path
        fill="#FF3D00"
        d="m6.3 14.7 6.6 4.8C14.7 15.1 19 12 24 12c3.1 0 5.8 1.2 7.9 3.1l5.7-5.7C34 6.1 29.3 4 24 4 16.3 4 9.7 8.3 6.3 14.7z"
      />
      <path
        fill="#4CAF50"
        d="M24 44c5.2 0 9.9-2 13.4-5.2l-6.2-5.2C29.2 35.1 26.7 36 24 36c-5.2 0-9.6-3.3-11.3-8l-6.5 5C9.5 39.6 16.2 44 24 44z"
      />
      <path
        fill="#1976D2"
        d="M43.6 20.5H42V20H24v8h11.3c-.8 2.2-2.2 4.2-4.1 5.6l6.2 5.2C37 39.2 44 34 44 24c0-1.3-.1-2.4-.4-3.5z"
      />
    </svg>
  );
}
