import { useEffect, useState } from "react";
import { Cloud, Copy, Laptop, MessageSquarePlus, Plus } from "lucide-react";
import type { HostRecord, PairingCodeResponse, TargetInfo } from "../api";

export function MachinesView({
  targets,
  hosts,
  localHostId,
  standalone,
  serverUrl,
  onCreatePairingCode,
  onApprove,
  onRevoke,
  onCopy,
  onStartConversation,
}: {
  targets: TargetInfo[];
  hosts: HostRecord[];
  localHostId?: string;
  standalone?: boolean;
  serverUrl: string;
  onCreatePairingCode: () => Promise<PairingCodeResponse>;
  onApprove: (id: string) => void;
  onRevoke: (id: string) => void;
  onCopy: (text: string, label?: string) => void;
  onStartConversation: (targetId: string) => void;
}) {
  const [code, setCode] = useState<PairingCodeResponse | null>(null);
  const [now, setNow] = useState(Date.now());
  const pending = hosts.filter((h) => h.Status === "pending");
  const revoked = hosts.filter((h) => h.Status === "revoked");

  // A new pairing request means the code was used; the panel has done its job.
  useEffect(() => {
    if (pending.length > 0) setCode(null);
  }, [pending.length]);

  useEffect(() => {
    if (!code) return;
    const t = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(t);
  }, [code]);

  const secondsLeft = code ? Math.max(0, Math.round((new Date(code.expires_at).getTime() - now) / 1000)) : 0;
  const expired = code !== null && secondsLeft === 0;
  const cliCmd = code ? `tether-host --broker ${serverUrl} --pair-code ${code.code}` : "";

  const pair = async () => {
    try {
      setCode(await onCreatePairingCode());
      setNow(Date.now());
    } catch {
      // Parent shows the error.
    }
  };

  const revoke = (id: string, name: string) => {
    if (window.confirm(`Remove ${name}? It will need to be paired again.`)) onRevoke(id);
  };

  return (
    <div className="page">
      <div className="page-inner">
        <div className="page-header">
          <div>
            <h1>Machines</h1>
            <p>Where Gemini can run commands and edit files.</p>
          </div>
          {!standalone && !code && (
            <button className="btn primary" onClick={() => void pair()}>
              <Plus size={14} /> Pair a computer
            </button>
          )}
        </div>

        {code && (
          <div className="card stack lg">
            <div className="row between">
              <span className="section-title">Pair a computer</span>
              <button className="btn small ghost" onClick={() => setCode(null)}>
                Done
              </button>
            </div>
            <ol className="steps">
              <li>Install and open the Tether desktop app on the computer.</li>
              <li>
                Enter the server address <code className="code-pill">{serverUrl}</code> and this code:
              </li>
            </ol>
            <div className="row">
              <span className={`pair-code ${expired ? "faint" : ""}`}>{code.code}</span>
              <button className="icon-btn" title="Copy code" onClick={() => onCopy(code.code, "Code copied")}>
                <Copy size={14} />
              </button>
              <span className="grow" />
              {expired ? (
                <button className="btn small" onClick={() => void pair()}>
                  New code
                </button>
              ) : (
                <span className="small faint">
                  Expires in {Math.floor(secondsLeft / 60)}:{String(secondsLeft % 60).padStart(2, "0")}
                </span>
              )}
            </div>
            <details className="disclosure">
              <summary>Use the command line instead</summary>
              <div className="copy-field" style={{ marginTop: 8 }}>
                <code>{cliCmd}</code>
                <button className="btn small" onClick={() => onCopy(cliCmd, "Command copied")}>
                  <Copy size={12} /> Copy
                </button>
              </div>
              <p className="small muted" style={{ marginTop: 6 }}>
                Or run <code className="code-pill">tether-host --setup</code> for guided headless setup.
              </p>
            </details>
          </div>
        )}

        {pending.length > 0 && (
          <div className="section">
            <span className="section-title">Waiting for approval</span>
            <div className="list">
              {pending.map((h) => (
                <div key={h.ID} className="list-row">
                  <Laptop size={16} className="faint" />
                  <div className="grow">
                    <div>{h.Name}</div>
                    <div className="small faint">{h.OS}</div>
                  </div>
                  <button className="btn small ghost" onClick={() => onRevoke(h.ID)}>
                    Deny
                  </button>
                  <button className="btn small primary" onClick={() => onApprove(h.ID)}>
                    Approve
                  </button>
                </div>
              ))}
            </div>
          </div>
        )}

        <div className="list">
          {targets.map((t) => (
            <div key={t.id} className="list-row">
              {t.kind === "sandbox" ? <Cloud size={16} className="faint" /> : <Laptop size={16} className="faint" />}
              <div className="grow">
                <div className="row">
                  <span className="ellipsis">{t.kind === "sandbox" ? "Cloud sandbox" : t.name}</span>
                  {t.id === localHostId && <span className="tag">This computer</span>}
                </div>
                <div className="small faint ellipsis">
                  {t.kind === "sandbox" ? "Linux containers in the cloud" : `${t.os || ""} · ${t.default_workspace}`}
                </div>
              </div>
              <span className="row small muted">
                <span className={`dot ${t.online ? "green" : ""}`} />
                {t.online ? "Online" : "Offline"}
              </span>
              <button className="icon-btn" title="New conversation here" onClick={() => onStartConversation(t.id)}>
                <MessageSquarePlus size={14} />
              </button>
              {t.kind === "host" && (
                <button className="btn small ghost" onClick={() => revoke(t.id, t.name)}>
                  Remove
                </button>
              )}
            </div>
          ))}
        </div>

        {revoked.length > 0 && (
          <details className="disclosure">
            <summary>Removed ({revoked.length})</summary>
            <div className="list" style={{ marginTop: 8 }}>
              {revoked.map((h) => (
                <div key={h.ID} className="list-row">
                  <Laptop size={16} className="faint" />
                  <span className="grow muted">{h.Name}</span>
                  <button className="btn small" onClick={() => onApprove(h.ID)}>
                    Restore
                  </button>
                </div>
              ))}
            </div>
          </details>
        )}
      </div>
    </div>
  );
}
