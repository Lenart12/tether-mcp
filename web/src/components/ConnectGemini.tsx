import { AlertTriangle, Copy } from "lucide-react";
import type { UserProfile } from "../api";

const ONBOARDING_PROMPT =
  "Run Tether onboarding and walk me through my setup and permissions.";

export function mcpUrl(user: UserProfile, serverUrl?: string): string {
  if (user.mcp_url) return user.mcp_url;
  const base = (user.public_url || serverUrl || window.location.origin).replace(/\/+$/, "");
  return `${base}/mcp`;
}

export function ConnectGemini({
  user,
  serverUrl,
  onCopy,
}: {
  user: UserProfile;
  serverUrl?: string;
  onCopy: (text: string, label?: string) => void;
}) {
  const url = mcpUrl(user, serverUrl);
  return (
    <div className="stack lg">
      <div>
        <span className="field-label">Server URL</span>
        <div className="copy-field">
          <code>{url}</code>
          <button className="btn small" onClick={() => onCopy(url, "URL copied")}>
            <Copy size={12} /> Copy
          </button>
        </div>
      </div>
      <div className="banner" role="note">
        <AlertTriangle size={16} />
        <span className="small">
          Google currently requires Gemini&apos;s interface and account language to be set to <strong>English</strong> to add custom MCP connectors.
        </span>
      </div>
      <ol className="steps">
        <li>In Gemini, open More → Customize → Connectors, choose + Custom and paste this URL.</li>
        <li>Sign in with the same Google account you use here.</li>
        <li>In a new chat with Tether enabled, paste the onboarding prompt.</li>
      </ol>
      <div>
        <button className="btn primary" onClick={() => onCopy(ONBOARDING_PROMPT, "Prompt copied — paste it into Gemini")}>
          <Copy size={13} /> Copy onboarding prompt
        </button>
      </div>
    </div>
  );
}
