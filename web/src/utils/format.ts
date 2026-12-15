import type { SessionInfo, SessionTimeline, TaskInfo, ToolCallLog } from "../api";
import type { DiffFile, StreamBlock } from "../types/ui";

export function formatRelTime(iso?: string): string {
  if (!iso) return "";
  const ms = Date.now() - new Date(iso).getTime();
  if (Number.isNaN(ms) || ms < 60000) return "now";
  const sec = Math.floor(ms / 1000);
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min}m`;
  const hr = Math.floor(min / 60);
  if (hr < 24) return `${hr}h`;
  return `${Math.floor(hr / 24)}d`;
}

export function formatDuration(ms: number): string {
  if (ms < 1000) return "<1s";
  const s = Math.round(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  const rem = s % 60;
  return rem ? `${m}m ${rem}s` : `${m}m`;
}

export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

export function safeParseArgs(raw: string): Record<string, unknown> {
  try {
    const parsed = JSON.parse(raw);
    return parsed && typeof parsed === "object" ? (parsed as Record<string, unknown>) : {};
  } catch {
    return {};
  }
}

// Latest known state per task. Live tasks win; otherwise the last manage_task snapshot, minus any
// "running" one, since a task missing from the live list isn't running anymore (or the host is gone).
export function knownTasks(timeline: SessionTimeline | null): TaskInfo[] {
  if (!timeline) return [];
  const byId = new Map<string, TaskInfo>();
  for (const c of timeline.tool_calls) {
    if (c.tool_name !== "manage_task") continue;
    const out = safeParseArgs(c.output || "");
    const id = String(out.id || out.task_id || "");
    if (id && out.state) byId.set(id, out as unknown as TaskInfo);
  }
  for (const [id, t] of byId) if (t.state === "running") byId.delete(id);
  for (const t of timeline.tasks) byId.set(t.id, t);
  return [...byId.values()];
}

export function taskDotClass(task: Pick<TaskInfo, "state" | "exit_code">): string {
  if (task.state === "running") return "dot green pulse";
  return task.exit_code && task.state !== "stopped" ? "dot red" : "dot";
}

export function countDiffStats(diffText: string): { added: number; removed: number; truncated: boolean } {
  let added = 0;
  let removed = 0;
  const truncIdx = diffText.indexOf("... [TRUNCATED:");
  const truncated = truncIdx !== -1;

  const countLines = (lines: string[]) => {
    for (const line of lines) {
      if (line.startsWith("+") && !line.startsWith("+++")) added++;
      else if (line.startsWith("-") && !line.startsWith("---")) removed++;
    }
  };

  if (!truncated) {
    countLines(diffText.split("\n"));
    return { added, removed, truncated: false };
  }

  const head = diffText.slice(0, truncIdx).replace(/\n+$/, "");
  const headLines = head ? head.split("\n") : [];
  if (headLines.length > 0) headLines.pop();
  countLines(headLines);

  const bannerEnd = diffText.indexOf("\n", truncIdx);
  if (bannerEnd !== -1) {
    const tail = diffText.slice(bannerEnd + 1).replace(/^\n+/, "");
    const tailLines = tail ? tail.split("\n") : [];
    if (tailLines.length > 0) tailLines.shift();
    countLines(tailLines);
  }

  return { added, removed, truncated: true };
}

export function baseName(p: string): string {
  const parts = p.split("/").filter(Boolean);
  return parts.length ? parts[parts.length - 1] : p;
}

export function isTemporarySession(s: SessionInfo): boolean {
  return s.target_kind === "sandbox" && !s.persistent;
}

function workspaceLabel(s: SessionInfo): string {
  if (s.workspace_name) return s.workspace_name;
  if (isTemporarySession(s)) return "Temporary sandbox";
  return baseName(s.workspace);
}

export function sessionDisplayName(s: SessionInfo): string {
  return s.title || workspaceLabel(s);
}

export function machineName(s: SessionInfo, hostNames: Record<string, string>): string {
  return s.target_kind === "sandbox" ? "Cloud sandbox" : hostNames[s.target] || s.target;
}

// The project a session belongs to: a saved cloud workspace or a folder on a computer. Temporary sandboxes have none.
export function sessionProject(s: SessionInfo): { key: string; label: string } | null {
  if (isTemporarySession(s)) return null;
  if (s.target_kind === "sandbox") return { key: `cloud:${s.workspace_name}`, label: s.workspace_name || "" };
  return { key: `${s.target}:${s.workspace}`, label: baseName(s.workspace) };
}

export function isOpenSession(s: SessionInfo): boolean {
  return s.state === "active" || s.state === "sleeping";
}

export function recencyGroup(iso: string): string {
  const d = new Date(iso);
  const today = new Date();
  today.setHours(0, 0, 0, 0);
  if (d >= today) return "Today";
  if (d.getTime() >= today.getTime() - 86400000) return "Yesterday";
  return "Earlier";
}

const HIDDEN_TOOLS = new Set(["init_workspace", "bootstrap_guide"]);
const WORK_GROUP_IDLE_GAP_MS = 2 * 60 * 1000;

function workGroupDurationMs(calls: ToolCallLog[]): number {
  let minStart = Infinity;
  let maxEnd = -Infinity;
  let sumMs = 0;
  for (const c of calls) {
    const dur = c.duration_ms || 0;
    sumMs += dur;
    const start = new Date(c.created_at).getTime();
    if (!Number.isNaN(start)) {
      if (start < minStart) minStart = start;
      const end = start + dur;
      if (end > maxEnd) maxEnd = end;
    }
  }
  if (minStart !== Infinity && maxEnd >= minStart) {
    return maxEnd - minStart;
  }
  return sumMs;
}

export function buildStreamBlocks(calls: ToolCallLog[]): StreamBlock[] {
  const blocks: StreamBlock[] = [];
  let current: ToolCallLog[] = [];
  // Calls since the last "done" notify; their file changes get one card.
  let segment: ToolCallLog[] = [];

  const flushChanges = () => {
    const files = extractChangedFiles(segment);
    if (files.length) blocks.push({ kind: "changes", id: `ch-${segment[0].id}`, files });
    segment = [];
  };

  const flushGroup = () => {
    if (current.length === 0) return;
    blocks.push({
      kind: "work_group",
      id: `wg-${current[0].id}`,
      calls: current,
      totalMs: workGroupDurationMs(current),
    });
    current = [];
  };

  for (const call of calls) {
    segment.push(call);
    if (call.tool_name === "notify_user") {
      flushGroup();
      const args = safeParseArgs(call.arguments);
      const paths = Array.isArray(args.paths_to_review)
        ? args.paths_to_review.map(String)
        : [];
      blocks.push({
        kind: "notify",
        id: call.id,
        message: String(args.message || call.output || ""),
        level: String(args.level || (args.blocked_on_user ? "attention" : "info")),
        paths,
        blocked: Boolean(args.blocked_on_user),
      });
      if (args.level === "done") flushChanges();
    } else if (HIDDEN_TOOLS.has(call.tool_name)) {
      continue;
    } else if (call.tool_name === "create_handoff") {
      flushGroup();
      const out = safeParseArgs(call.output || "");
      if (!out.id) continue;
      blocks.push({ kind: "handoff", id: call.id, handoffId: String(out.id) });
    } else {
      if (current.length > 0) {
        const prev = current[current.length - 1];
        const prevStart = new Date(prev.created_at).getTime();
        const callStart = new Date(call.created_at).getTime();
        if (!Number.isNaN(prevStart) && !Number.isNaN(callStart)) {
          const prevEnd = prevStart + (prev.duration_ms || 0);
          if (callStart - prevEnd > WORK_GROUP_IDLE_GAP_MS) {
            flushGroup();
          }
        }
      }
      current.push(call);
    }
  }
  flushGroup();
  flushChanges();
  return blocks;
}

export function summarizeWorkGroup(calls: ToolCallLog[]): string {
  const hasRead = calls.some((c) => c.tool_name === "view_file" || c.tool_name === "read_skill");
  const hasCmd = calls.some((c) => c.tool_name === "run_command" || c.tool_name === "manage_task");
  const hasEdit = calls.some((c) => c.tool_name === "edit_file" || c.tool_name === "create_file");
  const parts: string[] = [];
  if (hasRead) parts.push("read files");
  if (hasCmd) parts.push("ran commands");
  if (hasEdit) parts.push("edited files");
  return parts.join(", ");
}

// Undoes view_file's "File: … (lines a-b of n)" header and "   N | " prefixes; other output passes through.
export function parseViewFile(out: string): { content: string; note?: string } {
  const [header, ...lines] = out.split("\n");
  const m = header.match(/^File: .* \(lines (\d+)-(\d+) of (\d+)\)/);
  if (!m) return { content: out };
  return {
    content: lines.map((l) => l.replace(/^ *\d+ \| /, "")).join("\n"),
    note: Number(m[2]) < Number(m[3]) ? `lines ${m[1]}-${m[2]} of ${m[3]}` : undefined,
  };
}

export function extractChangedFiles(calls: ToolCallLog[]): DiffFile[] {
  const map = new Map<string, DiffFile>();
  for (const c of calls) {
    if (c.is_error) continue;
    const args = safeParseArgs(c.arguments);
    if (c.tool_name === "edit_file") {
      const p = String(args.path || "");
      if (!p) continue;
      const stats = countDiffStats(c.output || "");
      const prev = map.get(p);
      map.set(p, {
        path: p,
        added: (prev?.added || 0) + stats.added,
        removed: (prev?.removed || 0) + stats.removed,
        diffText: prev?.diffText ? `${prev.diffText}\n${c.output || ""}` : c.output || "",
      });
    } else if (c.tool_name === "create_file") {
      const p = String(args.path || "");
      if (!p) continue;
      const content = String(args.content || "");
      const lines = content ? content.split("\n") : [];
      const diffText =
        `--- /dev/null\n+++ b/${baseName(p)}\n@@ -0,0 +1,${lines.length} @@\n` +
        lines.map((l) => "+" + l).join("\n");
      map.set(p, {
        path: p,
        added: lines.length,
        removed: 0,
        diffText,
      });
    }
  }
  return Array.from(map.values());
}
