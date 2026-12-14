import React, { useLayoutEffect, useRef, useState } from "react";
import { AlertTriangle, ArrowUp, Check, ChevronRight, Cloud, Copy, Folder, Laptop, Send, Square } from "lucide-react";
import type { HandoffCard as Handoff, IdleAlertPayload, SessionInfo, SessionTimeline } from "../api";
import type { DiffFile, StreamBlock } from "../types/ui";
import { baseName, isOpenSession, machineName, sessionDisplayName, sessionProject } from "../utils/format";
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
  onOpenReview,
  onOpenDiff,
  onOpenFile,
  onSendNote,
  onSendTaskInput,
  onStopTask,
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
  onOpenReview: () => void;
  onOpenDiff: (df: DiffFile) => void;
  onOpenFile: (path: string) => void;
  onSendNote: (note: string) => Promise<void>;
  onSendTaskInput: (taskId: string, input: string) => Promise<void>;
  onStopTask: (taskId: string) => void;
  onSelectSession: (sessionId: string) => void;
  onCopy: (text: string, label?: string) => void;
}) {
  const [noteDraft, setNoteDraft] = useState("");
  const [sendingNote, setSendingNote] = useState(false);
  const [taskInputs, setTaskInputs] = useState<Record<string, string>>({});
  const scrollRef = useRef<HTMLDivElement>(null);
  const stickToBottom = useRef(true);

  useLayoutEffect(() => {
    stickToBottom.current = true;
  }, [session.id]);

  useLayoutEffect(() => {
    const el = scrollRef.current;
    if (el && stickToBottom.current) el.scrollTop = el.scrollHeight;
  }, [session.id, streamBlocks, timeline?.tasks]);

  const active = isOpenSession(session);
  const project = sessionProject(session);
  const pending = timeline?.pending_events || [];
  const waitingCount = idleAlert?.pending_count || pending.length;
  const waitingTitle = idleAlert?.latest_event?.title || pending[pending.length - 1]?.title;
  const added = changedFiles.reduce((a, f) => a + f.added, 0);
  const removed = changedFiles.reduce((a, f) => a + f.removed, 0);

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

  const submitTaskInput = async (taskId: string) => {
    const val = taskInputs[taskId];
    if (!val) return;
    try {
      await onSendTaskInput(taskId, val);
      setTaskInputs((prev) => ({ ...prev, [taskId]: "" }));
    } catch {
      // Parent shows the error.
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
                  />
                );
              }
              if (block.kind === "notify") {
                return (
                  <div key={block.id} className="stack">
                    {(block.level === "attention" || block.blocked) && (
                      <span className="tag amber fit">
                        <AlertTriangle size={12} /> Needs your input
                      </span>
                    )}
                    {block.level === "done" && (
                      <span className="tag green fit">
                        <Check size={12} /> Done
                      </span>
                    )}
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
                            {baseName(p)}
                          </button>
                        ))}
                      </div>
                    )}
                  </div>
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

          {timeline?.tasks.map((task) => (
            <div key={task.id} className="term">
              <div className="term-head">
                <span
                  className={`dot ${task.state === "running" ? "green" : task.exit_code ? "red" : ""}`}
                  title={task.state === "running" ? "Running" : `Exited with code ${task.exit_code ?? 0}`}
                />
                <span className="grow" title={task.command}>
                  {task.command}
                </span>
                {task.state === "running" ? (
                  <button className="btn small ghost" onClick={() => onStopTask(task.id)}>
                    <Square size={10} /> Stop
                  </button>
                ) : (
                  task.exit_code !== 0 && <span className="tool-error">Exit code {task.exit_code}</span>
                )}
              </div>
              {(task.stdout || task.stderr) && (
                <pre className="term-body">
                  {task.stdout}
                  {task.stderr ? `\n${task.stderr}` : ""}
                </pre>
              )}
              {task.state === "running" && (
                <form
                  className="term-input"
                  onSubmit={(e) => {
                    e.preventDefault();
                    void submitTaskInput(task.id);
                  }}
                >
                  <input
                    placeholder="Send input…"
                    value={taskInputs[task.id] || ""}
                    onChange={(e) => setTaskInputs((prev) => ({ ...prev, [task.id]: e.target.value }))}
                  />
                  <button className="icon-btn" type="submit" title="Send">
                    <Send size={13} />
                  </button>
                </form>
              )}
            </div>
          ))}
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

        {changedFiles.length > 0 && (
          <button className="changes-bar" onClick={onOpenReview}>
            <span className="grow">
              {changedFiles.length} file{changedFiles.length === 1 ? "" : "s"} changed
            </span>
            <span className="diff-add">+{added}</span>
            <span className="diff-del">-{removed}</span>
            <span className="row muted">
              Review <ChevronRight size={14} />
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
