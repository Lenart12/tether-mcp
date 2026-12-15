import { useState } from "react";
import { ShieldAlert } from "lucide-react";
import type { PendingApproval } from "../api";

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
    <div
      className="stack"
      style={{
        padding: "8px 16px 0",
        flexShrink: 0,
      }}
    >
      {approvals.map((item) => {
        const busy = Boolean(busyIds[item.id]);
        return (
          <div key={item.id} className="banner" role="alert">
            <ShieldAlert size={16} />
            <div className="grow stack" style={{ gap: 2 }}>
              <div className="row wrap" style={{ gap: 6 }}>
                <strong>Command approval required</strong>
                <span className="muted small">{item.reason}</span>
              </div>
              <div className="row wrap" style={{ gap: 6 }}>
                <code
                  className="code-pill"
                  style={{
                    maxWidth: "100%",
                    overflowX: "auto",
                    whiteSpace: "pre-wrap",
                    wordBreak: "break-all",
                  }}
                >
                  {item.command}
                </code>
                {item.cwd && <span className="faint small mono">{item.cwd}</span>}
              </div>
            </div>
            <div className="row" style={{ flexShrink: 0, gap: 6 }}>
              <button
                className="btn primary small"
                disabled={busy}
                onClick={() => void runAction(item.id, onApprove)}
              >
                Approve
              </button>
              <button
                className="btn danger small"
                disabled={busy}
                onClick={() => void runAction(item.id, onDeny)}
              >
                Deny
              </button>
            </div>
          </div>
        );
      })}
    </div>
  );
}
