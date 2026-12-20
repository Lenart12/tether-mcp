import type { FileBaselineMeta, PlanStep, SessionInfo, SessionTimeline, TaskInfo, ToolCallLog } from "../api";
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

export function buildStreamBlocks(calls: ToolCallLog[], fallbackPlan?: PlanStep[]): StreamBlock[] {
  const blocks: StreamBlock[] = [];
  let current: ToolCallLog[] = [];
  let currentSteps: PlanStep[] | undefined;
  let currentStepsId = "";
  let currentStepsAt = 0;
  // Calls since the last "done" notify; their file changes get one card.
  let segment: ToolCallLog[] = [];

  const flushChanges = () => {
    const files = extractChangedFiles(segment);
    if (files.length) blocks.push({ kind: "changes", id: `ch-${segment[0].id}`, files });
    segment = [];
  };

  const flushGroup = () => {
    if (current.length === 0) {
      if (currentSteps && currentSteps.length > 0) {
        blocks.push({ kind: "plan", id: `plan-${currentStepsId || blocks.length}`, steps: currentSteps });
        currentSteps = undefined;
        currentStepsId = "";
        currentStepsAt = 0;
      }
      return;
    }
    blocks.push({
      kind: "work_group",
      id: `wg-${current[0].id}`,
      calls: current,
      totalMs: workGroupDurationMs(current),
      steps: currentSteps,
      planAfterIndex: currentSteps ? currentStepsAt : undefined,
    });
    current = [];
    currentSteps = undefined;
    currentStepsId = "";
    currentStepsAt = 0;
  };

  for (const call of calls) {
    segment.push(call);
    if (call.tool_name === "notify_user") {
      const args = safeParseArgs(call.arguments);
      const msg = String(args.message || "").trim();
      const steps = !call.is_error && !call.running ? normalizePlanSteps(args.steps) : [];
      if (steps.length > 0) {
        currentSteps = steps;
        currentStepsId = call.id;
        currentStepsAt = current.length;
      }
      if (msg) {
        flushGroup();
        const paths = Array.isArray(args.paths_to_review)
          ? args.paths_to_review.map(String)
          : [];
        blocks.push({
          kind: "notify",
          id: call.id,
          message: msg,
          level: String(args.level || (args.blocked_on_user ? "attention" : "info")),
          paths,
          blocked: Boolean(args.blocked_on_user),
        });
      }
      if (args.level === "done") {
        flushGroup();
        flushChanges();
      }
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

  // If the server provided a live/inherited plan (e.g. continuation handoff or >300 tool calls),
  // keep the latest plan block in sync or attach it to the latest work group.
  if (fallbackPlan && fallbackPlan.length > 0) {
    let lastPlanIdx = -1;
    let lastWorkIdx = -1;
    for (let i = 0; i < blocks.length; i++) {
      const b = blocks[i];
      if (b.kind === "plan" || (b.kind === "work_group" && b.steps && b.steps.length > 0)) {
        lastPlanIdx = i;
      }
      if (b.kind === "work_group") lastWorkIdx = i;
    }
    const stepsEqual = (a: PlanStep[] | undefined, b: PlanStep[]) =>
      Boolean(a && a.length === b.length && a.every((s, idx) => s.title === b[idx].title && s.status === b[idx].status));

    if (lastPlanIdx >= 0) {
      const b = blocks[lastPlanIdx];
      if ((b.kind === "plan" || b.kind === "work_group") && !stepsEqual(b.steps, fallbackPlan)) {
        if (lastWorkIdx > lastPlanIdx) {
          const wb = blocks[lastWorkIdx];
          if (wb.kind === "work_group") {
            blocks[lastWorkIdx] = { ...wb, steps: fallbackPlan, planAfterIndex: wb.calls.length };
          }
        } else if (b.kind === "work_group") {
          blocks[lastPlanIdx] = { ...b, steps: fallbackPlan, planAfterIndex: b.calls.length };
        } else {
          blocks[lastPlanIdx] = { ...b, steps: fallbackPlan };
        }
      }
    } else if (lastWorkIdx >= 0) {
      const b = blocks[lastWorkIdx];
      if (b.kind === "work_group") {
        blocks[lastWorkIdx] = { ...b, steps: fallbackPlan, planAfterIndex: b.calls.length };
      }
    } else {
      blocks.push({ kind: "plan", id: "plan-live", steps: fallbackPlan });
    }
  }

  return blocks;
}

const VALID_STEP_STATUSES = new Set<PlanStep["status"]>(["pending", "in_progress", "done", "skipped"]);

export function normalizePlanSteps(raw: unknown): PlanStep[] {
  if (!Array.isArray(raw)) return [];
  const steps: PlanStep[] = [];
  for (const item of raw) {
    if (!item || typeof item !== "object") continue;
    const s = item as Record<string, unknown>;
    const title = String(s.title || "").trim();
    if (!title) continue;
    const rawStatus = String(s.status || "pending").trim().toLowerCase() as PlanStep["status"];
    steps.push({ title, status: VALID_STEP_STATUSES.has(rawStatus) ? rawStatus : "pending" });
  }
  return steps;
}

export function isAgentWaitingForEvents(timeline: SessionTimeline | null): boolean {
  if (!timeline) return false;
  return timeline.tool_calls.some((c) => Boolean(c.running) && c.tool_name === "check_events");
}

function normalizeSlashPath(p: string): string {
  const parts = p.trim().replace(/\\/g, "/").split("/");
  const clean: string[] = [];
  for (let i = 0; i < parts.length; i++) {
    const seg = parts[i];
    if (i === 0 && seg === "") {
      clean.push("");
      continue;
    }
    if (!seg || seg === ".") continue;
    clean.push(seg);
  }
  return clean.join("/");
}

function normalizeDrivePrefix(p: string): string {
  return p.replace(/^[A-Za-z]:/, (m) => m.toLowerCase());
}

export function normalizeBaselinePath(rawPath: string, workspace?: string): string {
  let p = normalizeSlashPath(rawPath);
  if (!p) return "";
  const ws = workspace ? normalizeSlashPath(workspace).replace(/\/+$/, "") : "";
  if (ws) {
    const pCmp = normalizeDrivePrefix(p);
    const wsCmp = normalizeDrivePrefix(ws);
    if (pCmp.startsWith(`${wsCmp}/`)) {
      p = p.slice(ws.length + 1);
    }
  }
  p = normalizeSlashPath(p);
  return normalizeDrivePrefix(p);
}

export function findBaseline(
  baselines: FileBaselineMeta[] | undefined,
  path: string,
  workspace?: string,
): FileBaselineMeta | undefined {
  if (!baselines || !path) return undefined;
  const exact = baselines.find((b) => b.path === path);
  if (exact) return exact;
  const norm = normalizeBaselinePath(path, workspace);
  if (!norm) return undefined;
  return baselines.find((b) => normalizeBaselinePath(b.path, workspace) === norm);
}

export function summarizeWorkGroup(calls: ToolCallLog[]): string {
  const hasSearch = calls.some((c) => c.tool_name === "search_files");
  const hasRead = calls.some((c) => c.tool_name === "view_file" || c.tool_name === "read_skill");
  const hasCmd = calls.some((c) => c.tool_name === "run_command" || c.tool_name === "manage_task");
  const hasEdit = calls.some((c) => c.tool_name === "edit_file" || c.tool_name === "create_file");
  const parts: string[] = [];
  if (hasSearch) parts.push("searched files");
  if (hasRead) parts.push("read files");
  if (hasCmd) parts.push("ran commands");
  if (hasEdit) parts.push("edited files");
  return parts.join(", ");
}

function matchEditHeader(line: string): { path: string; destPath?: string } | null {
  const upd = line.match(/^Updated (.+) \(\d+ replacement/) || line.match(/^Updated (.+?) \(/);
  if (upd) return { path: upd[1].trim() };
  const del = line.match(/^Deleted (.+)\.$/);
  if (del) return { path: del[1].trim() };
  const mov = line.match(/^Moved (.+?) -> (.+)\.$/);
  if (mov) return { path: mov[1].trim(), destPath: mov[2].trim() };
  return null;
}

// Splits combined multi-file edit_file output into per-file sections keyed by path.
export function splitMultiFileEditOutput(output: string): Map<string, string> {
  const map = new Map<string, string>();
  if (!output) return map;
  const lines = output.replace(/\r\n/g, "\n").split("\n");

  type Sec = { path: string; destPath?: string; lines: string[] };
  const sections: Sec[] = [];
  let cur: Sec | null = null;
  let sawHeader = false;

  for (const line of lines) {
    const hdr = matchEditHeader(line);
    if (hdr) {
      sawHeader = true;
      if (cur) sections.push(cur);
      cur = {
        path: hdr.path,
        destPath: hdr.destPath,
        lines: [line],
      };
    } else if (cur) {
      cur.lines.push(line);
    }
  }
  if (cur) sections.push(cur);

  if (!sawHeader) {
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i];
      if (line.startsWith("--- ") && lines[i + 1]?.startsWith("+++ ")) {
        if (cur) sections.push(cur);
        const fromPath = line.slice(4).trim().replace(/^a\//, "");
        const toPath = lines[i + 1].slice(4).trim().replace(/^b\//, "");
        cur = { path: toPath && toPath !== "/dev/null" ? toPath : fromPath, lines: [line] };
      } else if (cur) {
        cur.lines.push(line);
      }
    }
    if (cur) sections.push(cur);
  }

  for (const sec of sections) {
    if (!sec.path) continue;
    const text = sec.lines.join("\n").trimEnd();
    const prev = map.get(sec.path);
    map.set(sec.path, prev ? `${prev}\n${text}` : text);
    if (sec.destPath && sec.destPath !== sec.path) {
      const prevDest = map.get(sec.destPath);
      map.set(sec.destPath, prevDest ? `${prevDest}\n${text}` : text);
    }
  }
  return map;
}

export function findEditSection(
  sections: Map<string, string>,
  rawPath: string,
  fallbackOutput: string,
  isMulti: boolean,
): string {
  if (sections.has(rawPath)) return sections.get(rawPath)!;
  const norm = normalizeSlashPath(rawPath);
  if (!norm) return isMulti ? "" : fallbackOutput;
  for (const [key, val] of sections) {
    if (normalizeSlashPath(key) === norm) return val;
  }
  if (!norm.startsWith("/")) {
    const suffix = `/${norm}`;
    const hits: string[] = [];
    for (const [key, val] of sections) {
      if (normalizeSlashPath(key).endsWith(suffix)) hits.push(val);
    }
    if (hits.length === 1) return hits[0];
  }
  return isMulti ? "" : fallbackOutput;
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
      const isMulti = Array.isArray(args.files);
      const items = (isMulti ? args.files : [args]) as Record<string, unknown>[];
      const sections = splitMultiFileEditOutput(c.output || "");
      for (const item of items) {
        const p = String(item.path || "");
        if (!p) continue;
        if (item.delete) {
          const diffText = findEditSection(sections, p, c.output || "", isMulti);
          const stats = countDiffStats(diffText);
          const prev = map.get(p);
          map.set(p, {
            path: p,
            added: (prev?.added || 0) + stats.added,
            removed: (prev?.removed || 0) + stats.removed,
            diffText: prev?.diffText ? `${prev.diffText}\n${diffText}` : diffText,
          });
        } else if (item.move_to) {
          const dst = String(item.move_to);
          const diffText =
            findEditSection(sections, dst, "", true) ||
            findEditSection(sections, p, c.output || "", isMulti) ||
            `Moved ${p} -> ${dst}.`;
          const stats = countDiffStats(diffText);
          const prev = map.get(dst);
          map.set(dst, {
            path: dst,
            added: (prev?.added || 0) + stats.added,
            removed: (prev?.removed || 0) + stats.removed,
            diffText: prev?.diffText ? `${prev.diffText}\n${diffText}` : diffText,
          });
        } else {
          const diffText = findEditSection(sections, p, c.output || "", isMulti);
          const stats = countDiffStats(diffText);
          const prev = map.get(p);
          map.set(p, {
            path: p,
            added: (prev?.added || 0) + stats.added,
            removed: (prev?.removed || 0) + stats.removed,
            diffText: prev?.diffText ? `${prev.diffText}\n${diffText}` : diffText,
          });
        }
      }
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
