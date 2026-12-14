import type { HandoffCard as Handoff, SessionInfo } from "../api";
import { HandoffCard } from "../components/HandoffCard";

export function HandoffsView({
  handoffs,
  sessionsById,
  onSelectSession,
  onCopy,
}: {
  handoffs: Handoff[];
  sessionsById: Record<string, SessionInfo>;
  onSelectSession: (id: string) => void;
  onCopy: (text: string, label?: string) => void;
}) {
  return (
    <div className="page">
      <div className="page-inner">
        <div className="page-header">
          <div>
            <h1>Handoffs</h1>
            <p>Unclaimed handoffs waiting to be pasted into a new Gemini chat.</p>
          </div>
        </div>
        {handoffs.length === 0 ? (
          <div className="empty-state stack" style={{ alignItems: "center" }}>
            <span>No unclaimed handoffs.</span>
            <span className="small faint">
              When Gemini hands off a conversation or delegates a subtask, it will appear here until claimed.
            </span>
          </div>
        ) : (
          <div className="stack lg">
            {handoffs.map((card) => (
              <HandoffCard
                key={card.id}
                card={card}
                sourceSession={sessionsById[card.session_id]}
                showSource
                onSelectSession={onSelectSession}
                onCopy={onCopy}
              />
            ))}
          </div>
        )}
      </div>
    </div>
  );
}
