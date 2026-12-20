export interface UpdateInfo {
  current_version: string;
  latest_version?: string;
  release_url?: string;
  update_available: boolean;
  disabled?: boolean;
  checked_at?: string;
}

export interface LastSelection {
  target?: string;
  workspaces?: Record<string, string>;
}

export interface UserProfile {
  id: string;
  email: string;
  name: string;
  picture?: string;
  default_config_host_id: string;
  last_selection?: LastSelection;
  dev_auth: boolean;
  google_oidc: boolean;
  standalone?: boolean;
  public_url?: string;
  mcp_url?: string;
}

export interface AuthProbe {
  authenticated: boolean;
  user?: UserProfile;
  dev_auth_enabled: boolean;
  google_oidc: boolean;
  local_auth?: boolean;
}

export interface WorkspaceInfo {
  name: string;
  path: string;
  persistent: boolean;
  updated_at?: string;
  file_count?: number;
  scanned?: boolean;
}

export interface WorkspaceFileEntry {
  name: string;
  path: string;
  is_dir: boolean;
  size: number;
  mod_time: string;
}

export interface TargetInfo {
  id: string;
  name: string;
  kind: "sandbox" | "host";
  online: boolean;
  os?: string;
  arch?: string;
  default_workspace: string;
  workspaces?: WorkspaceInfo[];
  last_seen?: string;
}

export interface HostRecord {
  ID: string;
  UserID: string;
  Name: string;
  PublicKey: string;
  Status: "pending" | "approved" | "revoked";
  OS: string;
  Arch: string;
  DefaultWorkspace: string;
  Online: boolean;
  LastSeen?: string;
  CreatedAt: string;
  UpdatedAt: string;
}

export interface PairingCodeResponse {
  code: string;
  expires_at: string;
  ttl_seconds: number;
}

export interface SessionInfo {
  id: string;
  parent_session_id?: string;
  title?: string;
  user_id: string;
  target: string;
  target_kind: "sandbox" | "host";
  workspace: string;
  workspace_name?: string;
  persistent?: boolean;
  container_id?: string;
  image?: string;
  state: "active" | "sleeping" | "closed" | "reaped";
  created_at: string;
  last_active_at: string;
}

export interface ToolCallLog {
  id: string;
  session_id: string;
  user_id: string;
  tool_name: string;
  arguments: string;
  output: string;
  is_error: boolean;
  running?: boolean;
  duration_ms: number;
  created_at: string;
}

export interface TaskInfo {
  id: string;
  session_id: string;
  command: string;
  cwd: string;
  state: "running" | "exited" | "stopped" | "failed";
  exit_code?: number;
  started_at: string;
  ended_at?: string;
  stdout?: string;
  stderr?: string;
  stdout_bytes: number;
  stderr_bytes: number;
  stdout_trimmed?: boolean;
  stderr_trimmed?: boolean;
}

export interface HandoffCard {
  id: string;
  session_id: string;
  user_id: string;
  title: string;
  summary: string;
  instructions: string;
  expect_response?: boolean;
  prompt: string;
  claimed_session_id?: string;
  claimed_at?: string;
  response?: string;
  responded_at?: string;
  created_at: string;
}

export interface SessionEvent {
  id: string;
  session_id: string;
  user_id: string;
  kind: string;
  title: string;
  body?: string;
  meta?: Record<string, unknown>;
  created_at: string;
}

export interface IdleAlertPayload {
  session_id: string;
  pending_count: number;
  latest_event?: SessionEvent;
  prompt: string;
}

export interface PlanStep {
  title: string;
  status: "pending" | "in_progress" | "done" | "skipped";
}

export interface FileBaselineMeta {
  path: string;
  existed: boolean;
  linked_path?: string;
  reverted_at?: string;
  created_at: string;
}

export interface RevertFileResponse {
  ok: true;
  path: string;
  action: "restored" | "deleted";
  reverted_at: string;
}

export interface UserNotification {
  id: string;
  session_id: string;
  user_id: string;
  message?: string;
  level: "info" | "done" | "attention";
  paths_to_review?: string[];
  blocked_on_user?: boolean;
  steps?: PlanStep[];
  created_at: string;
}

export interface PendingApproval {
  id: string;
  user_id: string;
  session_id: string;
  target: string;
  cwd: string;
  command: string;
  rule_id: string;
  reason: string;
  status: "pending" | "approved" | "denied";
  created_at: string;
  expires_at: string;
}

export interface SessionTimeline {
  session: SessionInfo;
  tool_calls: ToolCallLog[];
  tasks: TaskInfo[];
  handoffs: HandoffCard[];
  pending_events: SessionEvent[];
  plan?: PlanStep[];
  baselines?: FileBaselineMeta[];
}

export interface UIStreamEvent<T = unknown> {
  type:
    | "connected"
    | "tool_call"
    | "session_event"
    | "handoff"
    | "idle_alert"
    | "user_notification"
    | "session_updated"
    | "task_updated"
    | "host_updated"
    | "approval_requested"
    | "approval_resolved"
    | "baseline_updated";
  session_id?: string;
  payload: T;
  timestamp: string;
}

export class ApiError extends Error {
  status: number;
  conflict?: boolean;
  constructor(message: string, status: number, conflict?: boolean) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.conflict = conflict;
  }
}

async function reqJSON<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, {
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", ...(init?.headers || {}) },
    ...init,
  });
  const text = await res.text();
  let data: unknown = {};
  try {
    data = text ? JSON.parse(text) : {};
  } catch {
    data = { error: text };
  }
  if (!res.ok) {
    const obj = data as { error?: string; conflict?: boolean };
    const errMsg = obj?.error || `HTTP ${res.status}`;
    throw new ApiError(errMsg, res.status, Boolean(obj?.conflict));
  }
  return data as T;
}

export async function probeAuth(): Promise<AuthProbe> {
  const res = await fetch("/api/me", { credentials: "same-origin" });
  const data = await res.json().catch(() => ({}));
  if (res.ok) {
    return {
      authenticated: true,
      user: data as UserProfile,
      dev_auth_enabled: Boolean(data.dev_auth),
      google_oidc: Boolean(data.google_oidc),
    };
  }
  return {
    authenticated: false,
    dev_auth_enabled: Boolean(data.dev_auth_enabled),
    google_oidc: Boolean(data.google_oidc),
    local_auth: Boolean(data.local_auth),
  };
}

export const api = {
  devLogin: (email: string, name: string) =>
    reqJSON<{ user_id: string; email: string; name: string }>("/auth/dev-login", {
      method: "POST",
      body: JSON.stringify({ email, name }),
    }),
  logout: () => reqJSON<{ ok: boolean }>("/auth/logout", { method: "POST" }),
  getTargets: () => reqJSON<{ targets: TargetInfo[] }>("/api/targets"),
  getHosts: () => reqJSON<{ hosts: HostRecord[] }>("/api/hosts"),
  createPairingCode: () =>
    reqJSON<PairingCodeResponse>("/api/hosts/pairing-code", { method: "POST" }),
  approveHost: (id: string) =>
    reqJSON<{ ok: boolean }>(`/api/hosts/${encodeURIComponent(id)}/approve`, { method: "POST" }),
  revokeHost: (id: string) =>
    reqJSON<{ ok: boolean }>(`/api/hosts/${encodeURIComponent(id)}/revoke`, { method: "POST" }),
  setDefaultConfigHost: (hostId: string) =>
    reqJSON<{ ok: boolean }>("/api/settings/default-config-host", {
      method: "PUT",
      body: JSON.stringify({ host_id: hostId }),
    }),
  setLastSelection: (target: string, workspace?: string) =>
    reqJSON<{ ok: boolean; last_selection: LastSelection }>("/api/settings/last-selection", {
      method: "PUT",
      body: JSON.stringify(workspace === undefined ? { target } : { target, workspace }),
    }),
  getSessions: () => reqJSON<{ sessions: SessionInfo[] }>("/api/sessions"),
  getSessionTimeline: (id: string) =>
    reqJSON<SessionTimeline>(`/api/sessions/${encodeURIComponent(id)}/timeline`),
  getSessionFile: (id: string, filePath: string) =>
    reqJSON<{ path: string; content: string }>(
      `/api/sessions/${encodeURIComponent(id)}/file?path=${encodeURIComponent(filePath)}`
    ),
  revertFile: (sessionId: string, path: string, force = false) =>
    reqJSON<RevertFileResponse>(`/api/sessions/${encodeURIComponent(sessionId)}/files/revert`, {
      method: "POST",
      body: JSON.stringify(force ? { path, force: true } : { path }),
    }),
  addNote: (id: string, note: string) =>
    reqJSON<SessionEvent>(`/api/sessions/${encodeURIComponent(id)}/notes`, {
      method: "POST",
      body: JSON.stringify({ note }),
    }),
  renameSession: (id: string, title: string) =>
    reqJSON<SessionInfo>(`/api/sessions/${encodeURIComponent(id)}/title`, {
      method: "POST",
      body: JSON.stringify({ title }),
    }),
  closeSession: (id: string) =>
    reqJSON<SessionInfo>(`/api/sessions/${encodeURIComponent(id)}/close`, { method: "POST" }),
  sendTaskInput: (sessionId: string, taskId: string, input: string) =>
    reqJSON<{ ok: boolean }>(
      `/api/sessions/${encodeURIComponent(sessionId)}/tasks/${encodeURIComponent(taskId)}/input`,
      { method: "POST", body: JSON.stringify({ input }) }
    ),
  stopTask: (sessionId: string, taskId: string) =>
    reqJSON<{ ok: boolean }>(
      `/api/sessions/${encodeURIComponent(sessionId)}/tasks/${encodeURIComponent(taskId)}/stop`,
      { method: "POST" }
    ),
  getWorkspaces: () => reqJSON<{ workspaces: WorkspaceInfo[] }>("/api/workspaces"),
  createWorkspace: (name: string) =>
    reqJSON<WorkspaceInfo>("/api/workspaces", {
      method: "POST",
      body: JSON.stringify({ name }),
    }),
  createHostWorkspace: (hostId: string, name: string, path = "") =>
    reqJSON<WorkspaceInfo>(`/api/hosts/${encodeURIComponent(hostId)}/workspaces`, {
      method: "POST",
      body: JSON.stringify({ name, path }),
    }),
  removeHostWorkspace: (hostId: string, path: string) =>
    reqJSON<{ ok: boolean }>(
      `/api/hosts/${encodeURIComponent(hostId)}/workspaces?path=${encodeURIComponent(path)}`,
      { method: "DELETE" },
    ),
  getHandoffs: () => reqJSON<{ handoffs: HandoffCard[] }>("/api/handoffs"),
  getApprovals: () => reqJSON<{ approvals: PendingApproval[] }>("/api/approvals"),
  approveCommand: (id: string) =>
    reqJSON<PendingApproval>(`/api/approvals/${encodeURIComponent(id)}/approve`, { method: "POST" }),
  denyCommand: (id: string) =>
    reqJSON<{ ok: boolean }>(`/api/approvals/${encodeURIComponent(id)}/deny`, { method: "POST" }),
  getWorkspaceFiles: (name: string, subPath = "") =>
    reqJSON<{ workspace: string; path: string; entries: WorkspaceFileEntry[] }>(
      `/api/workspaces/${encodeURIComponent(name)}/files?path=${encodeURIComponent(subPath)}`
    ),
  deleteWorkspace: (name: string) =>
    reqJSON<{ ok: boolean }>(`/api/workspaces/${encodeURIComponent(name)}`, { method: "DELETE" }),
  getUpdateStatus: (force = false) =>
    reqJSON<UpdateInfo>(force ? "/api/update?force=1" : "/api/update"),
};

export function fetchUpdateStatus(force = false): Promise<UpdateInfo> {
  return api.getUpdateStatus(force);
}

export function fetchApprovals(): Promise<PendingApproval[]> {
  return api.getApprovals().then((r) => r.approvals || []);
}

export function approveCommand(id: string): Promise<PendingApproval> {
  return api.approveCommand(id);
}

export function denyCommand(id: string): Promise<{ ok: boolean }> {
  return api.denyCommand(id);
}

export function triggerBrowserNotification(title: string, body: string) {
  if (typeof window === "undefined" || !("Notification" in window)) return;
  if (Notification.permission === "granted") {
    try {
      new Notification(title, { body });
    } catch {
      // ignore
    }
  }
}
