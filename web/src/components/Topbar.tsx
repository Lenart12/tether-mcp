import { useEffect, useRef, useState } from "react";
import { MoreHorizontal } from "lucide-react";
import type { SessionInfo } from "../api";
import type { ViewMode } from "../types/ui";
import { sessionDisplayName } from "../utils/format";

export function Topbar({
  viewMode,
  session,
  onCopy,
  onEndSession,
}: {
  viewMode: ViewMode;
  session: SessionInfo | null;
  onCopy: (text: string, label?: string) => void;
  onEndSession: (id: string) => void;
}) {
  const [menuOpen, setMenuOpen] = useState(false);
  const menuRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!menuOpen) return;
    const close = (e: MouseEvent) => {
      if (!menuRef.current?.contains(e.target as Node)) setMenuOpen(false);
    };
    document.addEventListener("mousedown", close);
    return () => document.removeEventListener("mousedown", close);
  }, [menuOpen]);

  if (viewMode !== "session" || !session) return null;

  return (
    <header className="topbar">
      <div className="row">
        <span className="topbar-title ellipsis">{sessionDisplayName(session)}</span>
        {session.state === "closed" && <span className="tag">Ended</span>}
        {session.state === "reaped" && <span className="tag">Expired</span>}
      </div>

      <div className="menu-anchor" ref={menuRef}>
        <button className="icon-btn" title="More" onClick={() => setMenuOpen((v) => !v)}>
          <MoreHorizontal size={16} />
        </button>
        {menuOpen && (
          <div className="menu">
            <button
              onClick={() => {
                setMenuOpen(false);
                onCopy(session.id, "ID copied");
              }}
            >
              Copy ID
            </button>
            {(session.state === "active" || session.state === "sleeping") && (
              <button
                className="danger"
                onClick={() => {
                  setMenuOpen(false);
                  onEndSession(session.id);
                }}
              >
                End conversation
              </button>
            )}
          </div>
        )}
      </div>
    </header>
  );
}
