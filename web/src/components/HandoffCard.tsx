import { Copy } from "lucide-react";
import type { HandoffCard as Handoff, SessionInfo } from "../api";
import { formatRelTime, sessionDisplayName } from "../utils/format";

export function HandoffCard({
  card,
  sourceSession,
  showSource = false,
  onSelectSession,
  onCopy,
}: {
  card: Handoff;
  sourceSession?: SessionInfo;
  showSource?: boolean;
  onSelectSession?: (id: string) => void;
  onCopy: (text: string, label?: string) => void;
}) {
  return (
    <div className="handoff">
      <div className="row between">
        <div className="row">
          <span className="ellipsis" style={{ fontWeight: 600 }}>
            {card.title}
          </span>
          {card.expect_response && <span className="tag">Subtask</span>}
        </div>
        <button
          className="btn small primary"
          onClick={() => onCopy(card.prompt, "Prompt copied — paste it into a new chat")}
        >
          <Copy size={12} /> Copy prompt for new chat
        </button>
      </div>
      {card.summary && <div className="muted">{card.summary}</div>}
      <div className="row small wrap">
        {showSource && onSelectSession && (
          <span className="faint">
            From{" "}
            <button className="link-btn" onClick={() => onSelectSession(card.session_id)}>
              {sourceSession ? sessionDisplayName(sourceSession) : "an earlier conversation"}
            </button>
            {card.created_at && ` · ${formatRelTime(card.created_at)}`}
          </span>
        )}
        <span className="faint">
          {card.expect_response
            ? "Runs as a subtask and reports back."
            : "Continues this work in a new chat; this conversation ends when it starts."}
        </span>
      </div>
      <details className="disclosure">
        <summary>Instructions</summary>
        <pre className="handoff-prompt" style={{ marginTop: 8 }}>
          {card.instructions}
        </pre>
      </details>
    </div>
  );
}
