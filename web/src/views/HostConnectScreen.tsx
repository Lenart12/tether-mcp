import React, { useEffect, useState } from "react";
import { ExternalLink, FolderOpen } from "lucide-react";
import { TetherLogo } from "../components/TetherLogo";
import { desktopHost, HostConfigView, HostStatusSnapshot } from "../runtime";

const STATUS_TEXT: Record<string, [string, string]> = {
  starting: ["", "Starting…"],
  connecting: ["amber", "Connecting…"],
  reconnecting: ["amber", "Can't reach the server. Retrying…"],
  rejected: ["red", "The server rejected this computer."],
  revoked: ["red", "This computer was removed. Pair it again with a new code."],
  error: ["red", "Couldn't connect."],
};

export function HostConnectScreen({
  hostStatus,
  hostConfig,
  onSaved,
  onShowToast,
}: {
  hostStatus: HostStatusSnapshot;
  hostConfig: HostConfigView | null;
  onSaved: (cfg: HostConfigView) => void;
  onShowToast: (msg: string) => void;
}) {
  const eff = hostConfig?.effective;
  const [serverUrl, setServerUrl] = useState(eff?.broker_url ?? hostStatus.broker_url ?? "");
  const [pairingCode, setPairingCode] = useState("");
  const [hostName, setHostName] = useState(eff?.host_name ?? hostStatus.host_name ?? "");
  const [defaultWorkspace, setDefaultWorkspace] = useState(
    eff?.default_workspace ?? hostStatus.default_workspace ?? "",
  );
  const [allowInsecure, setAllowInsecure] = useState(Boolean(eff?.allow_insecure_ws));
  const [editing, setEditing] = useState(false);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  useEffect(() => {
    if (!eff) return;
    setServerUrl((prev) => prev || eff.broker_url);
    setHostName((prev) => prev || eff.host_name);
    setDefaultWorkspace((prev) => prev || eff.default_workspace);
    setAllowInsecure(Boolean(eff.allow_insecure_ws));
  }, [eff]);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setErr(null);
    if (!serverUrl.trim()) {
      setErr("Enter the server address.");
      return;
    }
    setBusy(true);
    try {
      const updated = await desktopHost.saveConfig({
        broker_url: serverUrl.trim(),
        host_name: hostName.trim() || undefined,
        default_workspace: defaultWorkspace.trim() || undefined,
        allow_insecure_ws: allowInsecure,
        pairing_code: pairingCode.trim() || undefined,
      });
      onSaved(updated);
      setPairingCode("");
      setEditing(false);
      await desktopHost.reconnect();
    } catch (ex) {
      setErr((ex as Error).message);
    } finally {
      setBusy(false);
    }
  };

  const webUrl = hostStatus.broker_web_url || "";
  const waiting = hostStatus.status === "pending" && !editing;
  const [tone, text] = STATUS_TEXT[hostStatus.status] || ["", ""];

  return (
    <div className="login-shell">
      <div className="login-card">
        <div className="login-head">
          <TetherLogo size={48} />
          <h1>{waiting ? "Waiting for approval" : "Connect this computer"}</h1>
          <span className="muted">
            {waiting
              ? `Approve “${hostStatus.host_name}” in Tether on the web under Machines. This window continues on its own once you do.`
              : "Let Gemini run commands and edit files on this computer."}
          </span>
        </div>

        {waiting ? (
          <div className="stack lg">
            {webUrl && (
              <button className="btn primary large" onClick={() => void desktopHost.openExternalURL(webUrl)}>
                <ExternalLink size={14} /> Open Tether on the web
              </button>
            )}
            <button className="link-btn small" style={{ alignSelf: "center" }} onClick={() => setEditing(true)}>
              Use a different server
            </button>
          </div>
        ) : (
          <form onSubmit={submit} className="stack lg">
            {text && (
              <div className="row small">
                <span className={`dot ${tone}`} />
                <span className="grow">
                  {text}
                  {tone === "red" && hostStatus.message ? <span className="faint"> {hostStatus.message}</span> : null}
                </span>
              </div>
            )}
            <div>
              <label className="field-label" htmlFor="hc-server">
                Server address
              </label>
              <input
                id="hc-server"
                className="text-input"
                placeholder="tether.example.com"
                value={serverUrl}
                onChange={(e) => setServerUrl(e.target.value)}
              />
            </div>
            <div>
              <label className="field-label" htmlFor="hc-code">
                Pairing code
              </label>
              <input
                id="hc-code"
                className="text-input mono"
                placeholder="XXXX-XXXX"
                value={pairingCode}
                onChange={(e) => setPairingCode(e.target.value.toUpperCase())}
              />
              <div className="hint">In Tether on the web, open Machines → Pair a computer.</div>
            </div>
            <details className="disclosure">
              <summary>Advanced</summary>
              <div className="stack lg" style={{ marginTop: 12 }}>
                <div>
                  <label className="field-label" htmlFor="hc-name">
                    Name
                  </label>
                  <input
                    id="hc-name"
                    className="text-input"
                    value={hostName}
                    onChange={(e) => setHostName(e.target.value)}
                  />
                </div>
                <div>
                  <label className="field-label" htmlFor="hc-ws">
                    Default folder
                  </label>
                  <div className="row">
                    <input
                      id="hc-ws"
                      className="text-input mono"
                      value={defaultWorkspace}
                      onChange={(e) => setDefaultWorkspace(e.target.value)}
                    />
                    <button
                      type="button"
                      className="btn"
                      title="Browse"
                      onClick={() =>
                        void desktopHost
                          .pickDirectory("Default folder", defaultWorkspace)
                          .then((p) => p && setDefaultWorkspace(p))
                          .catch((ex) => onShowToast(`Couldn't open folder picker: ${(ex as Error).message}`))
                      }
                    >
                      <FolderOpen size={14} />
                    </button>
                  </div>
                </div>
                <label className="check">
                  <input type="checkbox" checked={allowInsecure} onChange={(e) => setAllowInsecure(e.target.checked)} />
                  Allow unencrypted connection (for local testing only)
                </label>
              </div>
            </details>
            {err && <div className="small error">{err}</div>}
            <button type="submit" className="btn primary large" disabled={busy}>
              {busy ? "Connecting…" : "Connect"}
            </button>
          </form>
        )}
      </div>
    </div>
  );
}
