import type { UIStreamEvent, WorkspaceInfo } from "./api";

import type { UpdateInfo } from "./api";

export type SleepMode = "off" | "while_active" | "always";
export type SecurityMode = "jailed" | "full";
export type DirectoryRuleMode = "ro" | "rw";

export interface DirectoryRule {
  path: string;
  mode: DirectoryRuleMode;
}

export interface HostNotificationRecord {
  id: string;
  session_id?: string;
  title: string;
  body: string;
  level: string;
  received_at: string;
}

export interface LocalAuthCode {
  code: string;
  expires_at: string;
}

export interface HostStatusSnapshot {
  host_id: string;
  host_name: string;
  public_key: string;
  identity_path: string;
  broker_url: string;
  broker_web_url?: string;
  standalone?: boolean;
  default_workspace: string;
  status: string;
  message: string;
  has_ui_token: boolean;
  sse_connected: boolean;
  sleep_mode: SleepMode;
  sleep_inhibited: boolean;
  sleep_backend?: string;
  keep_in_tray: boolean;
  start_minimized: boolean;
  running_tasks: number;
  active_sessions: number;
  workspaces?: WorkspaceInfo[];
  notifications?: HostNotificationRecord[];
  local_auth_code?: LocalAuthCode | null;
  updated_at: string;
}

export interface PersistedHostConfig {
  broker_url: string;
  host_name: string;
  default_workspace: string;
  workspace_roots: string[];
  home_dir?: string;
  allow_insecure_ws: boolean;
  keep_in_tray: boolean;
  start_minimized: boolean;
  sleep_mode: SleepMode;
  security_mode: SecurityMode;
  allow_shell: boolean;
  directory_rules?: DirectoryRule[];
  standalone?: boolean;
  standalone_listen?: string;
  standalone_public_url?: string;
}

export interface HostConfigView {
  config_path: string;
  stored: PersistedHostConfig;
  effective: PersistedHostConfig;
  overrides: string[];
}

export interface HostConfigPatch {
  broker_url?: string;
  host_name?: string;
  default_workspace?: string;
  workspace_roots?: string[];
  set_workspace_roots?: boolean;
  home_dir?: string;
  allow_insecure_ws?: boolean;
  keep_in_tray?: boolean;
  start_minimized?: boolean;
  sleep_mode?: SleepMode;
  security_mode?: SecurityMode;
  allow_shell?: boolean;
  directory_rules?: DirectoryRule[];
  set_directory_rules?: boolean;
  standalone?: boolean;
  standalone_listen?: string;
  standalone_public_url?: string;
  pairing_code?: string;
}

interface WailsHostBridge {
  GetHostStatus(): Promise<HostStatusSnapshot>;
  GetHostConfig(): Promise<HostConfigView>;
  SaveHostConfig(patch: HostConfigPatch): Promise<HostConfigView>;
  ReconnectHost(): Promise<void>;
  Disconnect(): Promise<void>;
  StartStandalone(listenAddr: string, publicURL: string): Promise<void>;
  DismissLocalAuthCode(): Promise<void>;
  SyncConfigsNow(): Promise<void>;
  TestNotification(): Promise<void>;
  ClearNotifications(): Promise<void>;
  PickDirectory(title: string, defaultDir: string): Promise<string>;
  DownloadWorkspaceFile(workspace: string, relPath: string): Promise<string>;
  OpenExternalURL(rawURL: string): Promise<void>;
  CheckForUpdates(force: boolean): Promise<UpdateInfo>;
  QuitApp(): Promise<void>;
}

interface WailsRuntime {
  EventsOn(eventName: string, callback: (...data: unknown[]) => void): () => void;
  WindowMinimise(): void;
  WindowToggleMaximise(): void;
  Quit(): void;
}

declare global {
  interface Window {
    go?: {
      main?: {
        HostBridge?: WailsHostBridge;
      };
    };
    runtime?: WailsRuntime;
  }
}

function getBridge(): WailsHostBridge | null {
  if (typeof window === "undefined") return null;
  return window.go?.main?.HostBridge ?? null;
}

export function isDesktopHostMode(): boolean {
  return getBridge() !== null;
}

// GTK's folder dialog returns the highlighted subfolder if you open the folder before clicking Select.
export const pickProjectFolder = (defaultDir: string, os?: string): Promise<string> =>
  desktopHost.pickDirectory(
    os === "linux" ? "New project: highlight the folder and click Select (don't open it)" : "New project: select a folder",
    defaultDir,
  );

export const desktopHost = {
  getStatus: (): Promise<HostStatusSnapshot> => {
    const b = getBridge();
    if (!b) return Promise.reject(new Error("Desktop host bridge unavailable"));
    return b.GetHostStatus();
  },
  getConfig: (): Promise<HostConfigView> => {
    const b = getBridge();
    if (!b) return Promise.reject(new Error("Desktop host bridge unavailable"));
    return b.GetHostConfig();
  },
  saveConfig: (patch: HostConfigPatch): Promise<HostConfigView> => {
    const b = getBridge();
    if (!b) return Promise.reject(new Error("Desktop host bridge unavailable"));
    return b.SaveHostConfig(patch);
  },
  reconnect: (): Promise<void> => {
    const b = getBridge();
    if (!b) return Promise.resolve();
    return b.ReconnectHost();
  },
  disconnect: (): Promise<void> => {
    const b = getBridge();
    if (!b) return Promise.resolve();
    return b.Disconnect();
  },
  startStandalone: (listenAddr: string, publicURL: string): Promise<void> => {
    const b = getBridge();
    if (!b) return Promise.reject(new Error("Desktop host bridge unavailable"));
    return b.StartStandalone(listenAddr, publicURL);
  },
  dismissLocalAuthCode: (): Promise<void> => {
    const b = getBridge();
    if (!b) return Promise.resolve();
    return b.DismissLocalAuthCode();
  },
  syncConfigsNow: (): Promise<void> => {
    const b = getBridge();
    if (!b) return Promise.resolve();
    return b.SyncConfigsNow();
  },
  testNotification: (): Promise<void> => {
    const b = getBridge();
    if (!b) return Promise.resolve();
    return b.TestNotification();
  },
  clearNotifications: (): Promise<void> => {
    const b = getBridge();
    if (!b) return Promise.resolve();
    return b.ClearNotifications();
  },
  pickDirectory: (title: string, defaultDir = ""): Promise<string> => {
    const b = getBridge();
    if (!b) return Promise.resolve("");
    return b.PickDirectory(title, defaultDir);
  },
  downloadWorkspaceFile: (workspace: string, relPath: string): Promise<string> => {
    const b = getBridge();
    if (!b) return Promise.reject(new Error("Desktop host bridge unavailable"));
    return b.DownloadWorkspaceFile(workspace, relPath);
  },
  openExternalURL: (rawURL: string): Promise<void> => {
    const b = getBridge();
    if (!b) {
      window.open(rawURL, "_blank", "noopener,noreferrer");
      return Promise.resolve();
    }
    return b.OpenExternalURL(rawURL);
  },
  checkForUpdates: (force = false): Promise<UpdateInfo> => {
    const b = getBridge();
    if (!b) return Promise.reject(new Error("Desktop host bridge unavailable"));
    return b.CheckForUpdates(force);
  },
  quitApp: (): Promise<void> => {
    const b = getBridge();
    if (!b) return Promise.resolve();
    return b.QuitApp();
  },
};

export function onHostStatus(cb: (snap: HostStatusSnapshot) => void): () => void {
  const rt = typeof window !== "undefined" ? window.runtime : undefined;
  if (!rt?.EventsOn) return () => {};
  return rt.EventsOn("tether:host-status", (payload) => {
    if (payload && typeof payload === "object") {
      cb(payload as HostStatusSnapshot);
    }
  });
}

export function onHostConfig(cb: (cfg: HostConfigView) => void): () => void {
  const rt = typeof window !== "undefined" ? window.runtime : undefined;
  if (!rt?.EventsOn) return () => {};
  return rt.EventsOn("tether:host-config", (payload) => {
    if (payload && typeof payload === "object") {
      cb(payload as HostConfigView);
    }
  });
}

export function onDesktopSSEState(cb: (connected: boolean) => void): () => void {
  const rt = typeof window !== "undefined" ? window.runtime : undefined;
  if (!rt?.EventsOn) return () => {};
  return rt.EventsOn("tether:sse-state", (payload) => {
    cb(Boolean(payload));
  });
}

export function onDesktopUIEvent(cb: (ev: UIStreamEvent) => void): () => void {
  const rt = typeof window !== "undefined" ? window.runtime : undefined;
  if (!rt?.EventsOn) return () => {};
  return rt.EventsOn("tether:ui-event", (payload) => {
    if (payload && typeof payload === "object") {
      cb(payload as UIStreamEvent);
    }
  });
}

// Frameless desktop window controls. Quit runs the app's close handler, which hides to the tray when that's enabled.
export const desktopWindow = {
  minimise: () => window.runtime?.WindowMinimise(),
  toggleMaximise: () => window.runtime?.WindowToggleMaximise(),
  close: () => window.runtime?.Quit(),
};
