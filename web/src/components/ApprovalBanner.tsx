import { useEffect, useState } from "react";
import { ChevronDown, ChevronUp, ShieldAlert } from "lucide-react";
import type { PendingApproval } from "../api";

function formatRemaining(expiresAt: string, nowMs: number): string | null {
  const target = Date.parse(expiresAt);
  if (Number.isNaN(target)) return null;
  const secs = Math.max(0, Math.ceil((target - nowMs) / 1000));
  const mins = Math.floor(secs / 60);
  const rem = secs % 60;
  return `${mins}:${rem.toString().padStart(2, "0")}`;
}

export function ApprovalBanner({
  approvals,
  onApprove,
  onDeny,
}: {
  approvals: PendingApproval[];
  onApprove: (id: string) => Promise<void>;
  onDeny: (id: string) => Promise<void>;
}) {
  const [busyIds, setBusyIds] = useState<Record<string, boolean>>({});
  const [expandedIds, setExpandedIds] = useState<Record<string, boolean>>({});
  const [minimizedIds, setMinimizedIds] = useState<Record<string, boolean>>({});
  const [nowMs, setNowMs] = useState(() => Date.now());

  useEffect(() => {
    if (approvals.length === 0) return;
    setNowMs(Date.now());
    const id = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [approvals.length]);

  if (approvals.length === 0) return null;

  const runAction = async (id: string, fn: (id: string) => Promise<void>) => {
    setBusyIds((prev) => ({ ...prev, [id]: true }));
    try {
      await fn(id);
    } finally {
      setBusyIds((prev) => {
        const next = { ...prev };
        delete next[id];
        return next;
      });
    }
  };

  return (
    <div className="approval-stack">
      {approvals.map((item) => {
        const busy = Boolean(busyIds[item.id]);
        const minimized = Boolean(minimizedIds[item.id]);
        const expanded = Boolean(expandedIds[item.id]);
        const isLong = item.command.length > 220 || item.command.split("\n").length > 3;
        const remaining = formatRemaining(item.expires_at, nowMs);

        return (
          <div key={item.id} className="banner approval-banner" role="alert">
            <div className="approval-head">
              <div className="approval-meta">
                <ShieldAlert size={16} />
                <strong>Command approval required</strong>
                <span className="muted small approval-reason">{item.reason}</span>
                {remaining && (
                  <span className="approval-timer" title="Time remaining before this approval expires">
                    {remaining}
                  </span>
                )}
              </div>
              <div className="approval-actions">
                <button
                  type="button"
                  className="btn ghost small"
                  title={minimized ? "Show command" : "Hide command"}
                  onClick={() => setMinimizedIds((prev) => ({ ...prev, [item.id]: !prev[item.id] }))}
                >
                  {minimized ? <ChevronDown size={13} /> : <ChevronUp size={13} />}
                  {minimized ? "Show" : "Hide"}
                </button>
                <button
                  type="button"
                  className="btn primary small"
                  disabled={busy}
                  onClick={() => void runAction(item.id, onApprove)}
                >
                  Approve
                </button>
                <button
                  type="button"
                  className="btn danger small"
                  disabled={busy}
                  onClick={() => void runAction(item.id, onDeny)}
                >
                  Deny
                </button>
              </div>
            </div>
            {!minimized && (
              <div className="approval-body">
                <pre className={`approval-cmd${expanded ? " expanded" : ""}`}>
                  <code>{item.command}</code>
                </pre>
                {(item.cwd || isLong) && (
                  <div className="approval-foot">
                    {item.cwd ? <span className="faint small mono ellipsis">{item.cwd}</span> : <span />}
                    {isLong && (
                      <button
                        type="button"
                        className="link-btn small"
                        onClick={() => setExpandedIds((prev) => ({ ...prev, [item.id]: !prev[item.id] }))}
                      >
                        {expanded ? "Collapse command" : "Show full command"}
                      </button>
                    )}
                  </div>
                )}
              </div>
            )}
          </div>
        );
      })}
    </div>
  );
}
