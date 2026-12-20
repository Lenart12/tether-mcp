import { Fragment, useMemo, useState } from "react";
import { ChevronRight } from "lucide-react";
import type { PlanStep, TaskInfo, ToolCallLog } from "../api";
import type { DiffFile } from "../types/ui";
import {
  baseName,
  countDiffStats,
  findEditSection,
  formatDuration,
  safeParseArgs,
  splitMultiFileEditOutput,
  summarizeWorkGroup,
  taskDotClass,
} from "../utils/format";
import { Collapse } from "./Collapse";
import { FileIcon } from "./FileIcon";
import { PlanChecklist, PlanStepsToggle, usePlanBoxOpen } from "./PlanChecklist";

export function WorkGroupView({
  calls,
  totalMs,
  defaultOpen,
  steps,
  planAfterIndex,
  isLatestPlan = false,
  onOpenDiff,
  onOpenFile,
  tasks,
  onOpenTask,
}: {
  calls: ToolCallLog[];
  totalMs: number;
  defaultOpen: boolean;
  steps?: PlanStep[];
  planAfterIndex?: number;
  isLatestPlan?: boolean;
  onOpenDiff: (df: DiffFile) => void;
  onOpenFile: (path: string, lines?: [number, number]) => void;
  tasks: TaskInfo[];
  onOpenTask: (taskId?: string) => void;
}) {
  const [open, setOpen] = useState(defaultOpen);
  const [planOpen, togglePlan] = usePlanBoxOpen(steps, isLatestPlan);
  const summary = summarizeWorkGroup(calls);
  const hasSteps = Boolean(steps && steps.length > 0);
  const insertAt = hasSteps
    ? Math.max(0, Math.min(calls.length, planAfterIndex ?? calls.length))
    : -1;
  const planNode = hasSteps ? (
    <Collapse open={planOpen}>
      <div className={open ? "work-plan-slot" : undefined}>
        <PlanChecklist steps={steps!} />
      </div>
    </Collapse>
  ) : null;

  return (
    <div className="work-group">
      <div className="work-toggle-row">
        <button type="button" className="work-toggle" onClick={() => setOpen((v) => !v)}>
          <span className="ellipsis">
            {calls.some((c) => c.running) ? "Working" : `Worked for ${formatDuration(totalMs)}`}
            {summary && ` · ${summary}`}
          </span>
          <ChevronRight size={14} className={`chev ${open ? "open" : ""}`} />
        </button>
        {hasSteps && <PlanStepsToggle steps={steps!} open={planOpen} onToggle={togglePlan} />}
      </div>
      {!open && planNode}
      <Collapse open={open}>
        <div className="work-steps">
          {open && insertAt === 0 && planNode}
          {calls.map((call, idx) => (
            <Fragment key={call.id}>
              <ToolCallRow
                call={call}
                onOpenDiff={onOpenDiff}
                onOpenFile={onOpenFile}
                tasks={tasks}
                onOpenTask={onOpenTask}
              />
              {open && insertAt === idx + 1 && planNode}
            </Fragment>
          ))}
        </div>
      </Collapse>
    </div>
  );
}

function ToolCallRow({
  call,
  onOpenDiff,
  onOpenFile,
  tasks,
  onOpenTask,
}: {
  call: ToolCallLog;
  onOpenDiff: (df: DiffFile) => void;
  onOpenFile: (path: string, lines?: [number, number]) => void;
  tasks: TaskInfo[];
  onOpenTask: (taskId?: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  const args = useMemo(() => safeParseArgs(call.arguments), [call.arguments]);
  const approvalOutcome = call.is_error ? classifyApprovalError(call.output || "") : null;
  const chevron = <ChevronRight size={13} className={`chev ${expanded ? "open" : ""}`} />;
  const error =
    call.is_error &&
    (approvalOutcome === "unapproved" ? (
      <span className="tag amber">Unapproved</span>
    ) : approvalOutcome === "denied" ? (
      <span className="tag red">Denied</span>
    ) : (
      <span className="tool-error">Failed</span>
    ));
  const errorToggle = call.is_error && (
    <button className="tool-diff" title="Show error" aria-expanded={expanded} onClick={() => setExpanded((v) => !v)}>
      {error}
      {chevron}
    </button>
  );
  const errorDetail = call.is_error && (
    <Collapse open={expanded}>
      <div className="term">
        <pre className="term-body">{call.output || "No output"}</pre>
      </div>
    </Collapse>
  );

  if (call.tool_name === "view_file") {
    const files = (Array.isArray(args.files) ? args.files : [args]) as Record<string, unknown>[];
    return (
      <div className="tool-row">
        {files.map((f, i) => {
          const p = String(f.path || "");
          const lines: [number, number] | undefined = f.end_line
            ? [Number(f.start_line) || 1, Number(f.end_line)]
            : undefined;
          return (
            <div key={i} className="tool-head">
              <span className="tool-verb">Read</span>
              <button className="tool-target" title={p} onClick={() => onOpenFile(p, lines)}>
                <FileIcon path={p} />
                {baseName(p)}
                {lines && ` #L${lines[0]}-${lines[1]}`}
              </button>
              {i === 0 && errorToggle}
            </div>
          );
        })}
        {errorDetail}
      </div>
    );
  }

  if (call.tool_name === "create_file") {
    const p = String(args.path || "");
    const content = String(args.content || "");
    const lines = content ? content.split("\n") : [];
    const stats = { added: lines.length, removed: 0 };
    const diffText =
      `--- /dev/null\n+++ b/${baseName(p)}\n` +
      lines.map((l) => "+" + l).join("\n");
    return (
      <div className="tool-row">
        <div className="tool-head">
          <span className="tool-verb">Created</span>
          <button className="tool-target" title={p} onClick={() => onOpenFile(p)}>
            <FileIcon path={p} />
            {baseName(p)}
          </button>
          {call.is_error ? (
            errorToggle
          ) : (
            <button
              className="tool-diff"
              title="Open diff"
              onClick={() => onOpenDiff({ path: p, ...stats, diffText })}
            >
              <span className="diff-add">+{stats.added}</span>
              <span className="diff-del">-{stats.removed}</span>
            </button>
          )}
        </div>
        {errorDetail}
      </div>
    );
  }

  if (call.tool_name === "edit_file") {
    const isMulti = Array.isArray(args.files);
    const items = (isMulti ? args.files : [args]) as Record<string, unknown>[];
    const sections = splitMultiFileEditOutput(call.output || "");
    return (
      <div className="tool-row">
        {items.map((item, i) => {
          const p = String(item.path || "");
          if (item.delete) {
            const diffText = findEditSection(sections, p, call.output || "", isMulti);
            const stats = countDiffStats(diffText);
            return (
              <div key={i} className="tool-head">
                <span className="tool-verb">{call.is_error ? "Failed to delete" : "Deleted"}</span>
                <span className="tool-target" title={p}>
                  <FileIcon path={p} />
                  {baseName(p)}
                </span>
                {call.is_error ? (
                  i === 0 && errorToggle
                ) : stats.removed > 0 ? (
                  <button
                    className="tool-diff"
                    title="Open diff"
                    onClick={() => onOpenDiff({ path: p, ...stats, diffText })}
                  >
                    <span className="diff-del">-{stats.removed}</span>
                  </button>
                ) : null}
              </div>
            );
          }
          if (item.move_to) {
            const dst = String(item.move_to);
            return (
              <div key={i} className="tool-head">
                <span className="tool-verb">{call.is_error ? "Failed to move" : "Moved"}</span>
                {call.is_error ? (
                  <span className="tool-target" title={`${p} → ${dst}`}>
                    <FileIcon path={p} />
                    {baseName(p)} → {baseName(dst)}
                  </span>
                ) : (
                  <button className="tool-target" title={`${p} → ${dst}`} onClick={() => onOpenFile(dst)}>
                    <FileIcon path={dst} />
                    {baseName(p)} → {baseName(dst)}
                  </button>
                )}
                {i === 0 && errorToggle}
              </div>
            );
          }
          const diffText = findEditSection(sections, p, call.output || "", isMulti);
          const stats = countDiffStats(diffText);
          return (
            <div key={i} className="tool-head">
              <span className="tool-verb">{call.is_error ? "Failed to edit" : "Edited"}</span>
              <button className="tool-target" title={p} onClick={() => onOpenFile(p)}>
                <FileIcon path={p} />
                {baseName(p)}
              </button>
              {call.is_error ? (
                i === 0 && errorToggle
              ) : (
                <button
                  className="tool-diff"
                  title="Open diff"
                  onClick={() => onOpenDiff({ path: p, ...stats, diffText })}
                >
                  <span className="diff-add">+{stats.added}</span>
                  <span className="diff-del">-{stats.removed}</span>
                </button>
              )}
            </div>
          );
        })}
        {errorDetail}
      </div>
    );
  }

  const backgroundedId =
    call.tool_name === "run_command" ? (call.output || "").match(/^status=backgrounded task_id=(\S+)/)?.[1] : undefined;
  if (call.tool_name === "manage_task" || backgroundedId) {
    const out = safeParseArgs(call.output || "");
    const action = backgroundedId ? "run" : String(args.action || "");
    const taskId = backgroundedId || String(args.task_id || out.id || out.task_id || "");
    const snap = tasks.find((t) => t.id === taskId);
    const command = String(args.command || snap?.command || "");
    const verb = call.running
      ? action === "poll"
        ? "Waiting on"
        : "Running"
      : {
          run: "Ran",
          start: "Started",
          poll: "Checked",
          stop: "Stopped",
          send_input: "Sent input to",
          list: "Listed tasks",
        }[action] || "Checked";
    if (action === "list") {
      const body = call.is_error
        ? call.output || "No output"
        : ((out.tasks as TaskInfo[]) || []).map((t) => `${t.state}  ${t.command}`).join("\n") || "No tasks";
      return (
        <div className="tool-row">
          <button className="tool-head" aria-expanded={expanded} onClick={() => setExpanded((v) => !v)}>
            <span className="tool-verb">{verb}</span>
            {error}
            {chevron}
          </button>
          <Collapse open={expanded}>
            <div className="term">
              <pre className="term-body">{body}</pre>
            </div>
          </Collapse>
        </div>
      );
    }
    return (
      <div className="tool-row">
        <div className="tool-head">
          <span className="tool-verb">{approvalOutcome ? "Blocked" : verb}</span>
          <button className="tool-target" title={command || taskId} onClick={() => onOpenTask(taskId || undefined)}>
            {command || "background task"}
          </button>
          {snap ? (
            <span className={taskDotClass(snap)} title={snap.state} />
          ) : call.running ? (
            <span className="dot green pulse" title="running" />
          ) : null}
          {snap?.state === "stopped" ? (
            <span className="muted">Stopped</span>
          ) : snap && snap.state !== "running" && snap.exit_code ? (
            <span className="tool-error">Exit code {snap.exit_code}</span>
          ) : call.is_error ? (
            errorToggle
          ) : null}
        </div>
        {errorDetail}
      </div>
    );
  }

  let verb = call.tool_name.replace(/_/g, " ");
  let target = "";
  let exitCode = 0;
  let cmdCwd = "";
  let body = call.output || (call.running ? "Running…" : "No output");
  if (call.tool_name === "run_command") {
    verb = call.running ? "Running" : approvalOutcome ? "Blocked" : "Ran";
    target = String(args.command || "");
    const parsed = parseCommandOutput(call.output || "");
    cmdCwd = parsed.cwd || String(args.cwd || "");
    exitCode = approvalOutcome ? 0 : (parsed.exitCode ?? (call.is_error ? 1 : 0));
    body = parsed.body || (call.running ? "Running…" : "No output");
  } else if (call.tool_name === "read_skill") {
    verb = "Read skill";
    target = String(args.name || "");
  } else if (call.tool_name === "search_files") {
    verb = "Searched";
    target = formatSearchTarget(args);
  } else if (call.tool_name === "check_events") {
    const waited = Number(args.wait_ms) > 0;
    verb = call.running ? "Waiting for updates" : waited ? "Waited for updates" : "Checked updates";
    if (call.running && !call.output) body = "Waiting…";
  }

  return (
    <div className="tool-row">
      <button className="tool-head" aria-expanded={expanded} onClick={() => setExpanded((v) => !v)}>
        <span className="tool-verb">{verb}</span>
        {target && (
          <span className="tool-target" title={target}>
            {target}
          </span>
        )}
        {call.running ? (
          <span className="dot green pulse" title="running" />
        ) : approvalOutcome ? (
          error
        ) : exitCode !== 0 ? (
          <span className="tool-error">Exit code {exitCode}</span>
        ) : (
          error
        )}
        {chevron}
      </button>
      <Collapse open={expanded}>
        <div className="term">
          {call.tool_name === "run_command" && target && <CommandHeader cwd={cmdCwd} command={target} />}
          <pre className="term-body">{body}</pre>
        </div>
      </Collapse>
    </div>
  );
}

function formatSearchTarget(args: Record<string, unknown>): string {
  const pattern = String(args.pattern || "").trim();
  const glob = String(args.glob || "").trim();
  const path = String(args.path || "").trim();
  const scope = path && glob ? `${path} (${glob})` : path || glob;
  if (pattern && scope) return `${pattern} in ${scope}`;
  return pattern || scope;
}

function classifyApprovalError(raw: string): "denied" | "unapproved" | null {
  if (/command denied by user in Tether/i.test(raw)) return "denied";
  if (/command requires approval in Tether|command approval expired|command approval was already consumed or expired/i.test(raw)) {
    return "unapproved";
  }
  return null;
}

function shortHome(cwd: string): string {
  return cwd.replace(/^\/(?:home|Users)\/[^/]+(?=\/|$)/, "~");
}

function parseCommandOutput(raw: string): { cwd: string; exitCode: number | null; body: string } {
  const m = raw.match(/^cwd=([^\n]+?)(?: |\n)exit=(-?\d+)(?:\n|$)/);
  if (!m) {
    const exitMatch = raw.match(/exit=(-?\d+)/);
    return { cwd: "", exitCode: exitMatch ? Number(exitMatch[1]) : null, body: raw };
  }
  const cwd = m[1];
  const exitCode = Number(m[2]);
  let rest = raw.slice(m[0].length);
  rest = rest.replace(/^--- stdout[^\n]*---\n/, "");
  rest = rest.replace(/\n?--- stderr[^\n]*---\n?$/, "");
  rest = rest.replace(/^\n?--- stderr[^\n]*---\n/, "");
  return { cwd, exitCode, body: rest };
}

function CommandHeader({ cwd, command }: { cwd: string; command: string }) {
  return (
    <div className="term-cmd">
      <span className="term-prompt">{cwd ? `${shortHome(cwd)} $` : "$"}</span>
      <span className="term-cmd-text">{highlightCommand(command)}</span>
    </div>
  );
}

function highlightCommand(cmd: string) {
  const re = /("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|&&|\|\||[|;\n]|\s+|[^\s"'|;&]+|.)/g;
  const parts: Array<{ text: string; cls?: string }> = [];
  let expectCmd = true;
  for (const m of cmd.matchAll(re)) {
    const text = m[0];
    if (/^\s+$/.test(text)) {
      parts.push({ text });
      if (text.includes("\n")) expectCmd = true;
    } else if (text === "&&" || text === "||" || text === "|" || text === ";") {
      parts.push({ text });
      expectCmd = true;
    } else if (text.startsWith('"') || text.startsWith("'")) {
      parts.push({ text, cls: "term-tok-str" });
      expectCmd = false;
    } else if (expectCmd && !/^[A-Za-z_]\w*=/.test(text)) {
      parts.push({ text, cls: "term-tok-cmd" });
      expectCmd = false;
    } else if (/^\d+$/.test(text)) {
      parts.push({ text, cls: "term-tok-num" });
    } else {
      parts.push({ text });
    }
  }
  return parts.map((p, i) =>
    p.cls ? (
      <span key={i} className={p.cls}>
        {p.text}
      </span>
    ) : (
      <Fragment key={i}>{p.text}</Fragment>
    ),
  );
}
