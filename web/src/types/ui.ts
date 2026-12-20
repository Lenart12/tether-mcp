import type { PlanStep, ToolCallLog } from "../api";

export type { FileBaselineMeta, PlanStep, RevertFileResponse } from "../api";

export type ViewMode = "session" | "handoffs" | "machines" | "workspaces" | "settings";

export type Theme = "system" | "dark" | "light";

export interface DiffFile {
  path: string;
  added: number;
  removed: number;
  diffText: string;
}

export interface SplitTab {
  id: string;
  kind: "review" | "diff" | "file" | "tasks";
  title: string;
  path?: string;
  taskId?: string;
  reviewId?: string;
  diffText?: string;
  content?: string;
  note?: string;
  loading?: boolean;
  lines?: [number, number];
}

export type StreamBlock =
  | { kind: "work_group"; id: string; calls: ToolCallLog[]; totalMs: number; steps?: PlanStep[]; planAfterIndex?: number }
  | { kind: "plan"; id: string; steps: PlanStep[] }
  | { kind: "notify"; id: string; message: string; level: string; paths: string[]; blocked: boolean }
  | { kind: "handoff"; id: string; handoffId: string }
  | { kind: "changes"; id: string; files: DiffFile[] };
