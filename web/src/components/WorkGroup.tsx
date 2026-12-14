import { useMemo, useState } from "react";
import { ChevronRight } from "lucide-react";
import type { TaskInfo, ToolCallLog } from "../api";
import type { DiffFile } from "../types/ui";
import {
  baseName,
  countDiffStats,
  formatDuration,
  safeParseArgs,
  summarizeWorkGroup,
  taskDotClass,
} from "../utils/format";
import { DiffCodeViewer } from "./CodeViewer";
import { Collapse } from "./Collapse";

export function WorkGroupView({
  calls,
  totalMs,
  defaultOpen,
  onOpenDiff,
  onOpenFile,
  tasks,
  onOpenTask,
}: {
  calls: ToolCallLog[];
  totalMs: number;
  defaultOpen: boolean;
  onOpenDiff: (df: DiffFile) => void;
  onOpenFile: (path: string) => void;
  tasks: TaskInfo[];
  onOpenTask: (taskId?: string) => void;
}) {
  const [open, setOpen] = useState(defaultOpen);
  const summary = summarizeWorkGroup(calls);

  return (
    <div className="work-group">
      <button className="work-toggle" onClick={() => setOpen((v) => !v)}>
        <span className="ellipsis">
          {calls.some((c) => c.running) ? "Working" : `Worked for ${formatDuration(totalMs)}`}
          {summary && ` · ${summary}`}
        </span>
        <ChevronRight size={14} className={`chev ${open ? "open" : ""}`} />
      </button>
      <Collapse open={open}>
        <div className="work-steps">
          {calls.map((call) => (
            <ToolCallRow
              key={call.id}
              call={call}
              onOpenDiff={onOpenDiff}
              onOpenFile={onOpenFile}
              tasks={tasks}
              onOpenTask={onOpenTask}
            />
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
  onOpenFile: (path: string) => void;
  tasks: TaskInfo[];
  onOpenTask: (taskId?: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  const args = useMemo(() => safeParseArgs(call.arguments), [call.arguments]);
  const chevron = <ChevronRight size={13} className={`chev ${expanded ? "open" : ""}`} />;
  const error = call.is_error && <span className="tool-error">Failed</span>;

  if (call.tool_name === "view_file") {
    const p = String(args.path || "");
    const range = args.end_line ? ` #L${args.start_line || 1}-${args.end_line}` : "";
    return (
      <div className="tool-row">
        <div className="tool-head">
          <span className="tool-verb">Read</span>
          <button className="tool-target" title={p} onClick={() => onOpenFile(p)}>
            {baseName(p)}
            {range}
          </button>
          {error}
          <button className="icon-btn" title="Show output" onClick={() => setExpanded((v) => !v)}>
            {chevron}
          </button>
        </div>
        <Collapse open={expanded}>
          <div className="term">
            <pre className="term-body">{call.output}</pre>
          </div>
        </Collapse>
      </div>
    );
  }

  if (call.tool_name === "create_file" || call.tool_name === "edit_file") {
    const p = String(args.path || "");
    const isCreate = call.tool_name === "create_file";
    const content = String(args.content || "");
    const stats = isCreate ? { added: content.split("\n").length, removed: 0 } : countDiffStats(call.output || "");
    const diffText = isCreate
      ? `--- /dev/null\n+++ b/${baseName(p)}\n` +
        content
          .split("\n")
          .map((l) => "+" + l)
          .join("\n")
      : call.output || "";
    return (
      <div className="tool-row">
        <div className="tool-head">
          <span className="tool-verb">{isCreate ? "Created" : "Edited"}</span>
          <button className="tool-target" title={p} onClick={() => onOpenDiff({ path: p, ...stats, diffText })}>
            {baseName(p)}
          </button>
          {call.is_error ? (
            error
          ) : (
            <>
              <span className="diff-add">+{stats.added}</span>
              <span className="diff-del">-{stats.removed}</span>
            </>
          )}
          <button className="icon-btn" title="Show diff" onClick={() => setExpanded((v) => !v)}>
            {chevron}
          </button>
        </div>
        <Collapse open={expanded}>
          <div className="term">
            <DiffCodeViewer text={diffText} />
          </div>
        </Collapse>
      </div>
    );
  }

  const backgroundedId =
    call.tool_name === "run_command" ? (call.output || "").match(/^status=backgrounded task_id=(\S+)/)?.[1] : undefined;
  if (call.tool_name === "manage_task" || backgroundedId) {
    // start/poll/stop return a TaskInfo snapshot as JSON; send_input and list return their own shapes.
    const out = safeParseArgs(call.output || "");
    const action = backgroundedId ? "run" : String(args.action || "");
    const taskId = backgroundedId || String(args.task_id || out.id || out.task_id || "");
    const snap = tasks.find((t) => t.id === taskId) || (out.state ? (out as unknown as TaskInfo) : undefined);
    const command = String(args.command || snap?.command || "");
    const verb =
      {
        run: "Ran",
        start: "Started",
        poll: "Checked",
        stop: "Stopped",
        send_input: "Sent input to",
        list: "Listed tasks",
      }[action] || "Checked";
    let body = call.output || "No output";
    if (!call.is_error && !backgroundedId) {
      if (action === "send_input") body = String(args.input || "");
      else if (action === "list")
        body = ((out.tasks as TaskInfo[]) || []).map((t) => `${t.state}  ${t.command}`).join("\n") || "No tasks";
      else if (out.state) body = [out.stdout, out.stderr].filter(Boolean).join("\n") || "No output yet";
    }
    return (
      <div className="tool-row">
        <div className="tool-head">
          <span className="tool-verb">{verb}</span>
          {action !== "list" && (
            <button className="tool-target" title={command || taskId} onClick={() => onOpenTask(taskId || undefined)}>
              {command || "background task"}
            </button>
          )}
          {snap && <span className={taskDotClass(snap)} title={snap.state} />}
          {snap?.state === "stopped" ? (
            <span className="muted">Stopped</span>
          ) : snap && snap.state !== "running" && snap.exit_code ? (
            <span className="tool-error">Exit code {snap.exit_code}</span>
          ) : (
            error
          )}
          <button className="icon-btn" title="Show output" onClick={() => setExpanded((v) => !v)}>
            {chevron}
          </button>
        </div>
        <Collapse open={expanded}>
          <div className="term">
            <pre className="term-body">{body}</pre>
          </div>
        </Collapse>
      </div>
    );
  }

  let verb = call.tool_name.replace(/_/g, " ");
  let target = "";
  let exitCode = 0;
  if (call.tool_name === "run_command") {
    verb = call.running ? "Running" : "Ran";
    target = String(args.command || "");
    const m = (call.output || "").match(/exit=(-?\d+)/);
    exitCode = m ? Number(m[1]) : call.is_error ? 1 : 0;
  } else if (call.tool_name === "read_skill") {
    verb = "Read skill";
    target = String(args.name || "");
  } else if (call.tool_name === "check_events") {
    verb = "Checked updates";
  }

  return (
    <div className="tool-row">
      <button className="tool-head" onClick={() => setExpanded((v) => !v)}>
        <span className="tool-verb">{verb}</span>
        {target && (
          <span className="tool-target" title={target}>
            {target}
          </span>
        )}
        {call.running ? (
          <span className="dot green pulse" title="running" />
        ) : exitCode !== 0 ? (
          <span className="tool-error">Exit code {exitCode}</span>
        ) : (
          error
        )}
        {chevron}
      </button>
      <Collapse open={expanded}>
        <div className="term">
          <pre className="term-body">{call.output || (call.running ? "Running…" : "No output")}</pre>
        </div>
      </Collapse>
    </div>
  );
}
