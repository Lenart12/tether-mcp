import React, { useEffect, useRef, useState } from "react";
import { ArrowRightLeft, ArrowUpCircle, Check, Folder, FolderOpen, Laptop, MoreHorizontal, Plus, Settings, SlidersHorizontal, X } from "lucide-react";
import type { SessionInfo } from "../api";
import type { ViewMode } from "../types/ui";
import { Collapse } from "./Collapse";
import {
  formatRelTime,
  isOpenSession,
  machineName,
  recencyGroup,
  sessionDisplayName,
  sessionProject,
} from "../utils/format";

type GroupBy = "project" | "machine" | "status" | "date" | "none";
const GROUP_BY_LABELS: [GroupBy, string][] = [
  ["project", "Project"],
  ["machine", "Machine"],
  ["status", "Status"],
  ["date", "Date"],
  ["none", "None"],
];
const STATUS_ORDER = ["Needs you", "Working", "Idle", "Ended"];
const PAGE = 5;

function readGroupBy(): GroupBy {
  try {
    const v = localStorage.getItem("tether_group_by");
    return GROUP_BY_LABELS.some(([k]) => k === v) ? (v as GroupBy) : "project";
  } catch {
    return "project";
  }
}

export function Sidebar({
  viewMode,
  onSelectView,
  onNewConversation,
  pendingHostsCount,
  unclaimedHandoffsCount,
  sessions,
  hostNames,
  selectedSessionId,
  attention,
  unread,
  working,
  connected,
  onSelectSession,
  onDismissAttention,
  onRename,
  onCopy,
  onEnd,
  collapsed: hidden,
  standalone,
  updateVersion,
  onOpenUpdate,
  onDismissUpdate,
}: {
  viewMode: ViewMode;
  onSelectView: (mode: ViewMode) => void;
  onNewConversation: () => void;
  pendingHostsCount: number;
  unclaimedHandoffsCount: number;
  sessions: SessionInfo[];
  hostNames: Record<string, string>;
  selectedSessionId: string | null;
  attention: Record<string, string>;
  unread: Record<string, boolean>;
  working: Record<string, boolean>;
  connected: boolean;
  onSelectSession: (id: string) => void;
  onDismissAttention: (id: string) => void;
  onRename: (id: string, title: string) => void;
  onCopy: (text: string, label?: string) => void;
  onEnd: (id: string) => void;
  collapsed: boolean;
  standalone?: boolean;
  updateVersion?: string;
  onOpenUpdate?: () => void;
  onDismissUpdate?: () => void;
}) {
  const [filter, setFilter] = useState("");
  const [groupBy, setGroupBy] = useState<GroupBy>(readGroupBy);
  const [optionsOpen, setOptionsOpen] = useState(false);
  const [expanded, setExpanded] = useState<Record<string, boolean>>({});
  const [collapsed, setCollapsed] = useState<Record<string, boolean>>({});
  const [menu, setMenu] = useState<{ s: SessionInfo; x: number; y: number } | null>(null);
  const [renaming, setRenaming] = useState<string | null>(null);
  const [hover, setHover] = useState<{ s: SessionInfo; x: number; y: number } | null>(null);
  const hoverTimer = useRef<number | null>(null);

  useEffect(() => {
    try {
      localStorage.setItem("tether_group_by", groupBy);
    } catch {
      // Per-viewer convenience only.
    }
  }, [groupBy]);

  useEffect(() => {
    if (!menu && !optionsOpen) return;
    const close = (e: MouseEvent) => {
      if (!(e.target as HTMLElement).closest(".menu")) {
        setMenu(null);
        setOptionsOpen(false);
      }
    };
    document.addEventListener("mousedown", close);
    return () => document.removeEventListener("mousedown", close);
  }, [menu, optionsOpen]);

  const q = filter.trim().toLowerCase();
  const ids = new Set(sessions.map((s) => s.id));
  const children: Record<string, SessionInfo[]> = {};
  for (const s of sessions) {
    if (s.parent_session_id && ids.has(s.parent_session_id)) (children[s.parent_session_id] ||= []).unshift(s);
  }
  const roots = sessions.filter((s) => !s.parent_session_id || !ids.has(s.parent_session_id));
  const tree = (s: SessionInfo): SessionInfo[] => [s, ...(children[s.id] || []).flatMap(tree)];
  const matches = (s: SessionInfo) => !q || sessionDisplayName(s).toLowerCase().includes(q);
  const lastActive = (r: SessionInfo) =>
    tree(r).reduce((max, s) => (s.last_active_at > max ? s.last_active_at : max), r.last_active_at);
  const visible = roots.filter((r) => tree(r).some(matches)).sort((a, b) => (lastActive(a) < lastActive(b) ? 1 : -1));

  const status = (r: SessionInfo) => {
    const t = tree(r);
    if (t.some((s) => attention[s.id])) return "Needs you";
    if (t.some((s) => working[s.id])) return "Working";
    return t.some(isOpenSession) ? "Idle" : "Ended";
  };
  // Groups keyed by id; loose (no project) sessions go to a trailing "Conversations" section.
  const groups = new Map<string, { label: string; items: SessionInfo[] }>();
  const loose: SessionInfo[] = [];
  for (const r of visible) {
    let key = "";
    let label = "";
    if (groupBy === "project") {
      const p = sessionProject(r);
      if (!p) {
        loose.push(r);
        continue;
      }
      key = p.key;
      label = p.label;
    } else if (groupBy === "machine") label = key = machineName(r, hostNames);
    else if (groupBy === "status") label = key = status(r);
    else if (groupBy === "date") label = key = recencyGroup(lastActive(r));
    else {
      loose.push(r);
      continue;
    }
    if (!groups.has(key)) groups.set(key, { label, items: [] });
    groups.get(key)!.items.push(r);
  }
  const groupList = [...groups.entries()];
  if (groupBy === "status") groupList.sort((a, b) => STATUS_ORDER.indexOf(a[0]) - STATUS_ORDER.indexOf(b[0]));

  const showHover = (s: SessionInfo, el: HTMLElement) => {
    if (hoverTimer.current) window.clearTimeout(hoverTimer.current);
    hoverTimer.current = window.setTimeout(() => {
      const r = el.getBoundingClientRect();
      setHover({ s, x: r.right + 8, y: r.top });
    }, 600);
  };
  const hideHover = () => {
    if (hoverTimer.current) window.clearTimeout(hoverTimer.current);
    setHover(null);
  };

  const renderSession = (s: SessionInfo, depth = 0): React.ReactNode => (
    <div key={s.id}>
      {renaming === s.id ? (
        <input
          autoFocus
          className="text-input session-rename"
          style={{ marginLeft: 4 + Math.min(depth, 2) * 14 }}
          defaultValue={sessionDisplayName(s)}
          onFocus={(e) => e.target.select()}
          onBlur={() => setRenaming(null)}
          onKeyDown={(e) => {
            if (e.key === "Escape") setRenaming(null);
            if (e.key === "Enter") {
              const v = e.currentTarget.value.trim();
              if (v && v !== sessionDisplayName(s)) onRename(s.id, v);
              setRenaming(null);
            }
          }}
        />
      ) : (
        <div
          className={`session-item ${viewMode === "session" && selectedSessionId === s.id ? "active" : ""} ${menu?.s.id === s.id ? "menu-open" : ""}`}
          style={{ paddingLeft: 8 + Math.min(depth, 2) * 14 }}
          onClick={() => onSelectSession(s.id)}
          onMouseEnter={(e) => showHover(s, e.currentTarget)}
          onMouseLeave={hideHover}
        >
          <span className="grow ellipsis">{sessionDisplayName(s)}</span>
          {attention[s.id] ? (
            <span className="session-time session-status-dot amber" title={`Needs you · ${attention[s.id]}`} />
          ) : working[s.id] ? (
            <span className="session-time cube-spinner" title="Gemini is working">
              <i />
              <i />
              <i />
              <i />
            </span>
          ) : unread[s.id] ? (
            <span className="session-time session-status-dot" title="Unread updates" />
          ) : (
            <span className="session-time">{formatRelTime(s.last_active_at)}</span>
          )}
          <button
            className="icon-btn session-more"
            title="More"
            onClick={(e) => {
              e.stopPropagation();
              hideHover();
              const r = e.currentTarget.getBoundingClientRect();
              setMenu(menu?.s.id === s.id ? null : { s, x: r.left, y: r.bottom + 4 });
            }}
          >
            <MoreHorizontal size={14} />
          </button>
        </div>
      )}
      {(children[s.id] || []).map((c) => renderSession(c, depth + 1))}
    </div>
  );

  const renderItems = (key: string, items: SessionInfo[]) => {
    const open = expanded[key];
    const shown = open ? items : items.slice(0, PAGE);
    return (
      <>
        {shown.map((s) => renderSession(s))}
        {items.length > PAGE && (
          <button className="show-more" onClick={() => setExpanded((p) => ({ ...p, [key]: !open }))}>
            {open ? "Show less" : `Show ${items.length - PAGE} more`}
          </button>
        )}
      </>
    );
  };

  const optionsButton = (
    <div className="menu-anchor">
      <button className="icon-btn" title="Group conversations" onClick={() => setOptionsOpen((v) => !v)}>
        <SlidersHorizontal size={13} />
      </button>
      {optionsOpen && (
        <div className="menu right">
          <div className="menu-label">Group by</div>
          {GROUP_BY_LABELS.map(([k, label]) => (
            <button
              key={k}
              onClick={() => {
                setGroupBy(k);
                setOptionsOpen(false);
              }}
            >
              <span className="grow">{label}</span>
              {groupBy === k && <Check size={13} />}
            </button>
          ))}
        </div>
      )}
    </div>
  );

  const isProjects = groupBy === "project";
  const place = (s: SessionInfo) => {
    const p = sessionProject(s);
    const m = machineName(s, hostNames);
    return p ? `${p.label} · ${m}` : s.target_kind === "sandbox" ? "Temporary sandbox" : m;
  };

  return (
    <aside className={`sidebar ${hidden ? "collapsed" : ""}`} aria-hidden={hidden}>
      <div className="sidebar-nav">
        <button
          className={`new-btn ${viewMode === "session" && !selectedSessionId ? "active" : ""}`}
          onClick={onNewConversation}
        >
          <Plus size={15} /> New conversation
        </button>
        <button
          className={`nav-item ${viewMode === "handoffs" ? "active" : ""}`}
          onClick={() => onSelectView("handoffs")}
        >
          <ArrowRightLeft size={15} /> Handoffs
          {unclaimedHandoffsCount > 0 && (
            <span className="badge" title="Unclaimed handoffs">
              {unclaimedHandoffsCount}
            </span>
          )}
        </button>
        {!standalone && (
          <button
            className={`nav-item ${viewMode === "machines" ? "active" : ""}`}
            onClick={() => onSelectView("machines")}
          >
            <Laptop size={15} /> Machines
            {pendingHostsCount > 0 && (
              <span className="badge" title="Waiting for approval">
                {pendingHostsCount}
              </span>
            )}
          </button>
        )}
        <button
          className={`nav-item ${viewMode === "workspaces" ? "active" : ""}`}
          onClick={() => onSelectView("workspaces")}
        >
          <FolderOpen size={15} /> Projects
        </button>
      </div>

      <div className="sidebar-sessions" onScroll={hideHover}>
        <div className="section-head">
          <span>{isProjects ? "Projects" : "Conversations"}</span>
          {optionsButton}
        </div>
        {sessions.length > 8 && (
          <input
            className="text-input sidebar-search"
            placeholder="Search conversations"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
          />
        )}
        {groupList.map(([key, g]) =>
          isProjects ? (
            <div key={key}>
              <button className="project-head" onClick={() => setCollapsed((p) => ({ ...p, [key]: !p[key] }))}>
                {collapsed[key] ? <Folder size={14} /> : <FolderOpen size={14} />}
                <span className="grow ellipsis">{g.label}</span>
              </button>
              <Collapse open={!collapsed[key]}>
                <div className="project-items">{renderItems(key, g.items)}</div>
              </Collapse>
            </div>
          ) : (
            <div key={key}>
              <div className="group-label">{g.label}</div>
              {renderItems(key, g.items)}
            </div>
          ),
        )}
        {isProjects && loose.length > 0 && groupList.length > 0 && <div className="section-head">Conversations</div>}
        {renderItems("_loose", loose)}
        {sessions.length === 0 && <div className="group-label">No conversations yet</div>}
      </div>

      <div className="sidebar-footer">
        {!connected && (
          <div className="nav-item faint">
            <span className="dot amber" /> Reconnecting…
          </div>
        )}
        {updateVersion && (
          <div className="update-pill">
            <button
              type="button"
              className="update-pill-link"
              onClick={onOpenUpdate}
              title={`Download ${updateVersion}`}
            >
              <ArrowUpCircle size={14} />
              <span className="ellipsis">Update {updateVersion}</span>
            </button>
            <button
              type="button"
              className="update-pill-dismiss"
              onClick={onDismissUpdate}
              title="Dismiss"
              aria-label="Dismiss update notification"
            >
              <X size={13} />
            </button>
          </div>
        )}
        <button
          className={`nav-item ${viewMode === "settings" ? "active" : ""}`}
          onClick={() => onSelectView("settings")}
        >
          <Settings size={15} /> Settings
        </button>
      </div>

      {menu && (
        <div className="menu fixed" style={{ left: menu.x, top: menu.y }}>
          {(attention[menu.s.id] || unread[menu.s.id]) && (
            <button
              onClick={() => {
                const id = menu.s.id;
                setMenu(null);
                onDismissAttention(id);
              }}
            >
              Mark as seen
            </button>
          )}
          <button
            onClick={() => {
              setRenaming(menu.s.id);
              setMenu(null);
            }}
          >
            Rename
          </button>
          <button
            onClick={() => {
              onCopy(menu.s.id, "ID copied");
              setMenu(null);
            }}
          >
            Copy ID
          </button>
          {isOpenSession(menu.s) && (
            <button
              className="danger"
              onClick={() => {
                const id = menu.s.id;
                setMenu(null);
                onEnd(id);
              }}
            >
              End conversation
            </button>
          )}
        </div>
      )}

      {hover && (
        <div className="hover-card" style={{ left: hover.x, top: hover.y }}>
          <div className="hover-card-title">{sessionDisplayName(hover.s)}</div>
          {attention[hover.s.id] ? (
            <div className="row small">
              <span className="session-status-dot amber" style={{ margin: 0 }} />
              <span>Needs you · {attention[hover.s.id]}</span>
            </div>
          ) : working[hover.s.id] ? (
            <div className="row small">
              <span className="dot green pulse" />
              <span>Gemini is working</span>
            </div>
          ) : unread[hover.s.id] ? (
            <div className="row small">
              <span className="session-status-dot" style={{ margin: 0 }} />
              <span>Unread updates</span>
            </div>
          ) : null}
          <div className="row small muted">
            <Folder size={12} /> {place(hover.s)}
          </div>
          <div className="small faint">
            {hover.s.state === "closed" ? "Ended" : hover.s.state === "reaped" ? "Expired" : "Updated"}{" "}
            {new Date(hover.s.last_active_at).toLocaleString(undefined, {
              month: "short",
              day: "numeric",
              hour: "numeric",
              minute: "2-digit",
            })}
          </div>
        </div>
      )}
    </aside>
  );
}
