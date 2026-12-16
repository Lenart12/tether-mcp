import React, { useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  AlertTriangle,
  ArrowUp,
  Check,
  ChevronRight,
  Cloud,
  Copy,
  FileDiff,
  Folder,
  Laptop,
  SquareTerminal,
} from "lucide-react";
import type { HandoffCard as Handoff, IdleAlertPayload, SessionInfo, SessionTimeline } from "../api";
import type { DiffFile, StreamBlock } from "../types/ui";
import { FileIcon, FileLabel } from "./FileIcon";
import { baseName, isOpenSession, knownTasks, machineName, sessionDisplayName, sessionProject } from "../utils/format";
import { Collapse } from "./Collapse";
import { HandoffCard } from "./HandoffCard";
import { MarkdownBlock } from "./MarkdownBlock";
import { WorkGroupView } from "./WorkGroup";

export function SessionStream({
  session,
  sessionsById,
  hostNames,
  onOpenProject,
  timeline,
  streamBlocks,
  changedFiles,
  idleAlert,
  needsAttention,
  onDismissAttention,
  onOpenReview,
  onOpenDiff,
  onOpenFile,
  onSendNote,
  onOpenTask,
  onSelectSession,
  onCopy,
}: {
  session: SessionInfo;
  sessionsById: Record<string, SessionInfo>;
  hostNames: Record<string, string>;
  onOpenProject: (workspace: string) => void;
  timeline: SessionTimeline | null;
  streamBlocks: StreamBlock[];
  changedFiles: DiffFile[];
  idleAlert?: IdleAlertPayload;
  needsAttention?: boolean;
  onDismissAttention?: () => void;
  onOpenReview: (reviewId: string) => void;
  onOpenDiff: (df: DiffFile) => void;
  onOpenFile: (path: string, lines?: [number, number]) => void;
  onSendNote: (note: string) => Promise<void>;
  onOpenTask: (taskId?: string) => void;
  onSelectSession: (sessionId: string) => void;
  onCopy: (text: string, label?: string) => void;
}) {
  const [noteDraft, setNoteDraft] = useState("");
  const [sendingNote, setSendingNote] = useState(false);
  const scrollRef = useRef<HTMLDivElement>(null);
  const stickToBottom = useRef(true);

  useLayoutEffect(() => {
    stickToBottom.current = true;
  }, [session.id]);

  useLayoutEffect(() => {
    const el = scrollRef.current;
    if (el && stickToBottom.current) el.scrollTop = el.scrollHeight;
  }, [session.id, streamBlocks]);

  const active = isOpenSession(session);
  const project = sessionProject(session);
  const pending = timeline?.pending_events || [];
  const waitingCount = idleAlert?.pending_count || pending.length;
  const waitingTitle = idleAlert?.latest_event?.title || pending[pending.length - 1]?.title;
  const runningCount = (timeline?.tasks || []).filter((t) => t.state === "running").length;
  const tasks = useMemo(() => knownTasks(timeline), [timeline]);

  const submitNote = async (e?: React.FormEvent) => {
    e?.preventDefault();
    if (!noteDraft.trim() || sendingNote) return;
    setSendingNote(true);
    try {
      await onSendNote(noteDraft.trim());
      setNoteDraft("");
    } catch {
      // Parent shows the error; keep the draft so the user can retry.
    } finally {
      setSendingNote(false);
    }
  };

  return (
    <div className="stream-column">
      <div
        className="stream-scroll"
        ref={scrollRef}
        onScroll={(e) => {
          const el = e.currentTarget;
          stickToBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80;
        }}
      >
        <div className="stream-inner">
          {session.parent_session_id && (
            <div className="small faint">
              Handoff from{" "}
              <button className="link-btn" onClick={() => onSelectSession(session.parent_session_id!)}>
                {sessionsById[session.parent_session_id]
                  ? sessionDisplayName(sessionsById[session.parent_session_id])
                  : "an earlier conversation"}
              </button>
            </div>
          )}

          {!timeline ? (
            <div className="faint">Loading…</div>
          ) : streamBlocks.length === 0 ? (
            <div className="faint">Waiting for the agent's first action…</div>
          ) : (
            streamBlocks.map((block, idx) => {
              if (block.kind === "work_group") {
                return (
                  <WorkGroupView
                    key={block.id}
                    calls={block.calls}
                    totalMs={block.totalMs}
                    defaultOpen={idx === streamBlocks.length - 1}
                    onOpenDiff={onOpenDiff}
                    onOpenFile={onOpenFile}
                    tasks={tasks}
                    onOpenTask={onOpenTask}
                  />
                );
              }
              if (block.kind === "notify") {
                return (
                  <div key={block.id} className="stack">
                    <MarkdownBlock text={block.message} />
                    {block.paths.length > 0 && (
                      <div className="row wrap">
                        {block.paths.map((p) => (
                          <button
                            key={p}
                            className="code-pill"
                            title={p}
                            onClick={() => {
                              const df = changedFiles.find((f) => f.path === p);
                              if (df) onOpenDiff(df);
                              else onOpenFile(p);
                            }}
                          >
                            <FileIcon path={p} />
                            {baseName(p)}
                          </button>
                        ))}
                      </div>
                    )}
                  </div>
                );
              }
              if (block.kind === "changes") {
                return (
                  <ChangesCard
                    key={block.id}
                    files={block.files}
                    onOpenReview={() => onOpenReview(block.id)}
                    onOpenDiff={onOpenDiff}
                  />
                );
              }
              const card = timeline.handoffs.find((h) => h.id === block.handoffId);
              if (!card) return null;
              return card.claimed_session_id ? (
                <ClaimedHandoffRow
                  key={block.id}
                  card={card}
                  claimer={sessionsById[card.claimed_session_id]}
                  onSelectSession={onSelectSession}
                />
              ) : (
                <HandoffCard key={block.id} card={card} onCopy={onCopy} />
              );
            })
          )}
        </div>
      </div>

      <div className="composer-wrap">
        {active && waitingCount > 0 && (
          <div className="banner">
            <AlertTriangle size={16} />
            <div className="grow">
              <div>
                Gemini hasn't seen {waitingCount} update{waitingCount === 1 ? "" : "s"}
              </div>
              {waitingTitle && <div className="small muted ellipsis">{waitingTitle}</div>}
            </div>
            {onDismissAttention && (
              <button type="button" className="btn small ghost" onClick={onDismissAttention}>
                <Check size={12} /> Seen
              </button>
            )}
            <button
              className="btn small"
              title="Paste this into the Gemini chat to continue"
              onClick={() =>
                onCopy(
                  idleAlert?.prompt ||
                    `Call check_events(session_id="${session.id}") using Tether MCP to see ${waitingCount} new update(s).`,
                  "Prompt copied — paste it into Gemini",
                )
              }
            >
              <Copy size={12} /> Copy prompt
            </button>
          </div>
        )}

        {needsAttention && !(active && waitingCount > 0) && (
          <div className="banner">
            <AlertTriangle size={16} />
            <div className="grow">Needs your input</div>
            {onDismissAttention && (
              <button type="button" className="btn small ghost" onClick={onDismissAttention}>
                <Check size={12} /> Seen
              </button>
            )}
          </div>
        )}

        {runningCount > 0 && (
          <button className="changes-bar" onClick={() => onOpenTask()}>
            <span className="changes-bar-meta">
              <span className="dot green pulse" />
              <span>
                {runningCount} task{runningCount === 1 ? "" : "s"} running
              </span>
              <ChevronRight size={13} className="muted" />
            </span>
            <span className="changes-bar-btn">
              <SquareTerminal size={13} /> Show
            </span>
          </button>
        )}

        <form className="composer" onSubmit={submitNote}>
          <div className="composer-chips">
            <span className="chip">
              {session.target_kind === "sandbox" ? <Cloud size={13} /> : <Laptop size={13} />}
              {machineName(session, hostNames)}
            </span>
            {project && session.target_kind === "sandbox" ? (
              <button
                type="button"
                className="chip"
                title="Open project files"
                onClick={() => onOpenProject(project.label)}
              >
                <Folder size={13} /> {project.label}
              </button>
            ) : (
              <span className="chip" title={session.workspace}>
                <Folder size={13} /> {project ? project.label : "Temporary"}
              </span>
            )}
          </div>
          {active ? (
            <div className="row composer-box">
              <textarea
                rows={1}
                placeholder="Message Gemini — it gets this with its next step"
                value={noteDraft}
                ref={(el) => {
                  if (!el) return;
                  el.style.height = "auto";
                  el.style.height = `${el.scrollHeight}px`;
                }}
                onChange={(e) => setNoteDraft(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && !e.shiftKey) {
                    e.preventDefault();
                    void submitNote();
                  }
                }}
              />
              <button type="submit" className="send-btn" disabled={!noteDraft.trim() || sendingNote} title="Send">
                <ArrowUp size={15} />
              </button>
            </div>
          ) : (
            <div className="session-ended small">
              {session.state === "reaped"
                ? "This temporary sandbox expired and its files were deleted."
                : "This conversation has ended."}
            </div>
          )}
        </form>
      </div>
    </div>
  );
}

function ClaimedHandoffRow({
  card,
  claimer,
  onSelectSession,
}: {
  card: Handoff;
  claimer?: SessionInfo;
  onSelectSession: (id: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  const working = claimer !== undefined && isOpenSession(claimer);
  const status = card.response ? (
    <span className="tag green">Done</span>
  ) : working ? (
    <span className={`tag ${card.expect_response ? "amber" : ""}`}>
      {card.expect_response ? "In progress" : "Continued"}
    </span>
  ) : (
    <span className="tag">Stopped</span>
  );

  return (
    <div className="tool-row">
      <div className="tool-head">
        <span className="tool-verb">{card.expect_response ? "Subtask" : "Handed off"}</span>
        <button
          className="tool-target"
          title={`Open ${card.expect_response ? "subtask" : "new chat"}: ${card.title}`}
          onClick={() => onSelectSession(card.claimed_session_id!)}
        >
          {card.title}
        </button>
        {status}
        <button className="icon-btn" title="Show details" onClick={() => setExpanded((v) => !v)}>
          <ChevronRight size={13} className={`chev ${expanded ? "open" : ""}`} />
        </button>
      </div>
      <Collapse open={expanded}>
        <div className="handoff-details stack">
          {card.summary && <div className="muted">{card.summary}</div>}
          {card.response && <MarkdownBlock text={card.response} />}
          <pre className="handoff-prompt">{card.instructions}</pre>
        </div>
      </Collapse>
    </div>
  );
}

function ChangesCard({
  files,
  onOpenReview,
  onOpenDiff,
}: {
  files: DiffFile[];
  onOpenReview: () => void;
  onOpenDiff: (df: DiffFile) => void;
}) {
  const [open, setOpen] = useState(false);
  const added = files.reduce((a, f) => a + f.added, 0);
  const removed = files.reduce((a, f) => a + f.removed, 0);
  return (
    <div className="changes-bar changes-bar-group">
      <div className="changes-bar-head" onClick={() => setOpen((v) => !v)}>
        <button type="button" className="changes-bar-toggle" aria-expanded={open}>
          <span>
            {files.length} file{files.length === 1 ? "" : "s"} changed
          </span>
          <span className="changes-bar-diff">
            <span className="diff-add">+{added}</span>
            <span className="diff-del">-{removed}</span>
          </span>
          <ChevronRight size={13} className={`chev muted ${open ? "open" : ""}`} />
        </button>
        <button
          type="button"
          className="changes-bar-btn"
          onClick={(e) => {
            e.stopPropagation();
            onOpenReview();
          }}
        >
          <FileDiff size={13} /> Review
        </button>
      </div>
      <Collapse open={open}>
        <div className="changes-files">
          {files.map((df) => (
            <button
              key={df.path}
              type="button"
              className="changes-file-row"
              title={df.path}
              onClick={() => onOpenDiff(df)}
            >
              <FileLabel path={df.path} />
              <span className="changes-bar-diff">
                <span className="diff-add">+{df.added}</span>
                <span className="diff-del">-{df.removed}</span>
              </span>
            </button>
          ))}
        </div>
      </Collapse>
    </div>
  );
}
