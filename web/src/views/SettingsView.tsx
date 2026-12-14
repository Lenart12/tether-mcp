import { useEffect, useRef, useState } from "react";
import { Check, ChevronDown, ExternalLink, FolderOpen, Laptop, LogOut, Plus, Power, RefreshCw, X } from "lucide-react";
import { fetchUpdateStatus, type HostRecord, type UpdateInfo, type UserProfile } from "../api";
import type { Theme } from "../types/ui";
import { ConnectGemini } from "../components/ConnectGemini";
import { desktopHost, HostConfigView, PersistedHostConfig, SleepMode } from "../runtime";

const SLEEP_MODES: [SleepMode, string][] = [
  ["off", "Off"],
  ["while_active", "While working"],
  ["always", "Always"],
];

function Segmented<T extends string>({
  value,
  options,
  onChange,
}: {
  value: T;
  options: [T, string][];
  onChange: (v: T) => void;
}) {
  return (
    <div className="segmented">
      {options.map(([v, label]) => (
        <button key={v} type="button" className={v === value ? "on" : ""} onClick={() => onChange(v)}>
          {label}
        </button>
      ))}
    </div>
  );
}

export function SettingsView({
  user,
  hosts,
  theme,
  onThemeChange,
  onSetDefaultConfigHost,
  onLogout,
  desktopMode,
  serverUrl,
  hostConfig,
  onHostConfigSaved,
  onShowToast,
  onCopy,
}: {
  user: UserProfile;
  hosts: HostRecord[];
  theme: Theme;
  onThemeChange: (t: Theme) => void;
  onSetDefaultConfigHost: (hostId: string) => void;
  onLogout: () => void;
  desktopMode: boolean;
  serverUrl: string;
  hostConfig: HostConfigView | null;
  onHostConfigSaved: (cfg: HostConfigView) => void;
  onShowToast: (msg: string) => void;
  onCopy: (text: string, label?: string) => void;
}) {
  const [notifPerm, setNotifPerm] = useState(() =>
    "Notification" in window ? Notification.permission : "unsupported"
  );
  const [updateInfo, setUpdateInfo] = useState<UpdateInfo | null>(null);
  const [checkingUpdate, setCheckingUpdate] = useState(false);

  const checkUpdates = async (force = false) => {
    setCheckingUpdate(true);
    try {
      const info = desktopMode ? await desktopHost.checkForUpdates(force) : await fetchUpdateStatus(force);
      setUpdateInfo(info);
    } catch {
      // Ignore transient network errors during passive update checks.
    } finally {
      setCheckingUpdate(false);
    }
  };

  useEffect(() => {
    void checkUpdates(false);
  }, [desktopMode]);

  const [hostMenuOpen, setHostMenuOpen] = useState(false);
  const hostMenuRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!hostMenuOpen) return;
    const onMouseDown = (e: MouseEvent) => {
      if (!hostMenuRef.current?.contains(e.target as Node)) setHostMenuOpen(false);
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setHostMenuOpen(false);
    };
    document.addEventListener("mousedown", onMouseDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onMouseDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [hostMenuOpen]);

  const selectedConfigHost = hosts.find((h) => h.ID === user.default_config_host_id);

  return (
    <div className="page">
      <div className="page-inner">
        <div className="page-header">
          <div>
            <h1>Settings</h1>
            <p>
              Signed in as {user.name ? `${user.name} (${user.email})` : user.email}
            </p>
          </div>
          {!desktopMode && (
            <button className="btn" onClick={onLogout}>
              <LogOut size={13} /> Sign out
            </button>
          )}
        </div>

        <section className="section">
          <span className="section-title">Appearance</span>
          <Segmented<Theme>
            value={theme}
            options={[
              ["system", "System"],
              ["dark", "Dark"],
              ["light", "Light"],
            ]}
            onChange={onThemeChange}
          />
        </section>

        <section className="section">
          <span className="section-title">Notifications</span>
          {desktopMode ? (
            <div className="row">
              <span className="grow muted">Get notified when Gemini needs you or finishes.</span>
              <button className="btn small" onClick={() => void desktopHost.testNotification()}>
                Send test notification
              </button>
            </div>
          ) : (
            <div className="row">
              <span className="grow muted">
                {notifPerm === "granted"
                  ? "Browser notifications are on."
                  : notifPerm === "denied"
                  ? "Notifications are blocked. Allow them in your browser's site settings."
                  : notifPerm === "unsupported"
                  ? "This browser doesn't support notifications."
                  : "Get notified when Gemini needs you or finishes."}
              </span>
              {notifPerm === "default" && (
                <button
                  className="btn small"
                  onClick={() => void Notification.requestPermission().then(setNotifPerm)}
                >
                  Turn on
                </button>
              )}
            </div>
          )}
        </section>

        <section className="section">
          <span className="section-title">Connect Gemini</span>
          <ConnectGemini user={user} serverUrl={serverUrl} onCopy={onCopy} />
        </section>

        <section className="section">
          <span className="section-title">Cloud sandboxes</span>
          <div>
            <label className="field-label">Load skills & rules from</label>
            <div className="menu-anchor" ref={hostMenuRef} style={{ maxWidth: 320 }}>
              <button
                type="button"
                className="text-input select-trigger"
                onClick={() => setHostMenuOpen((v) => !v)}
              >
                <span className="ellipsis">{selectedConfigHost ? selectedConfigHost.Name : "Nowhere"}</span>
                <ChevronDown size={14} className="faint" />
              </button>
              {hostMenuOpen && (
                <div className="menu left picker" style={{ width: "100%" }}>
                  <div className="menu-section scroll">
                    <button
                      type="button"
                      onClick={() => {
                        onSetDefaultConfigHost("");
                        setHostMenuOpen(false);
                      }}
                    >
                      <span className="grow">Nowhere</span>
                      {!user.default_config_host_id && <Check size={14} />}
                    </button>
                    {hosts.map((h) => (
                      <button
                        type="button"
                        key={h.ID}
                        onClick={() => {
                          onSetDefaultConfigHost(h.ID);
                          setHostMenuOpen(false);
                        }}
                      >
                        <Laptop size={15} />
                        <span className="grow ellipsis">{h.Name}</span>
                        {user.default_config_host_id === h.ID && <Check size={14} />}
                      </button>
                    ))}
                  </div>
                </div>
              )}
            </div>
            <div className="hint">Sandboxes get a read-only copy of that computer's agent skills and rules.</div>
          </div>
        </section>

        {desktopMode && hostConfig && (
          <ThisComputer hostConfig={hostConfig} onSaved={onHostConfigSaved} onShowToast={onShowToast} />
        )}

        <section className="section">
          <div className="row between">
            <div>
              <div className="section-title">Updates</div>
              <div className="hint" style={{ marginTop: 4 }}>
                {updateInfo ? (
                  <>
                    Current version: <code>{updateInfo.current_version || "dev"}</code>
                    {updateInfo.disabled
                      ? " · Update checks disabled"
                      : updateInfo.update_available && updateInfo.latest_version
                        ? ` · Update available: ${updateInfo.latest_version}`
                        : updateInfo.latest_version
                          ? " · Up to date"
                          : ""}
                  </>
                ) : (
                  "Checking GitHub Releases…"
                )}
              </div>
            </div>
            <div className="row">
              {updateInfo?.update_available && updateInfo.release_url && (
                <button
                  type="button"
                  className="btn primary small"
                  onClick={() => void desktopHost.openExternalURL(updateInfo.release_url!)}
                >
                  <ExternalLink size={12} /> Download {updateInfo.latest_version}
                </button>
              )}
              {!updateInfo?.disabled && (
                <button
                  type="button"
                  className="btn small"
                  disabled={checkingUpdate}
                  onClick={() => void checkUpdates(true)}
                >
                  <RefreshCw size={12} /> {checkingUpdate ? "Checking…" : "Check now"}
                </button>
              )}
            </div>
          </div>
        </section>

        {desktopMode && (
          <div>
            <button className="btn danger" onClick={() => void desktopHost.quitApp()}>
              <Power size={13} /> Quit Tether
            </button>
          </div>
        )}
      </div>
    </div>
  );
}

function ThisComputer({
  hostConfig,
  onSaved,
  onShowToast,
}: {
  hostConfig: HostConfigView;
  onSaved: (cfg: HostConfigView) => void;
  onShowToast: (msg: string) => void;
}) {
  const stored = hostConfig.stored;
  const eff = hostConfig.effective;
  const pinned = new Set(hostConfig.overrides || []);
  const [form, setForm] = useState<PersistedHostConfig>(stored);
  const [saving, setSaving] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  useEffect(() => setForm(stored), [stored]);

  const set = <K extends keyof PersistedHostConfig>(k: K, v: PersistedHostConfig[K]) =>
    setForm((f) => ({ ...f, [k]: v }));
  const dirty = JSON.stringify(form) !== JSON.stringify(stored);
  const pinnedTitle = (k: string) => (pinned.has(k) ? "Set by a command-line flag" : undefined);
  const roots = (pinned.has("workspace_roots") ? eff.workspace_roots : form.workspace_roots) || [];

  const pick = async (title: string) => {
    try {
      return await desktopHost.pickDirectory(title, form.default_workspace);
    } catch (ex) {
      onShowToast(`Couldn't open folder picker: ${(ex as Error).message}`);
      return "";
    }
  };

  const save = async () => {
    setErr(null);
    setSaving(true);
    try {
      const updated = await desktopHost.saveConfig({
        broker_url: form.broker_url.trim(),
        host_name: form.host_name.trim() || undefined,
        default_workspace: form.default_workspace.trim() || undefined,
        workspace_roots: roots,
        set_workspace_roots: true,
        allow_insecure_ws: form.allow_insecure_ws,
        keep_in_tray: form.keep_in_tray,
        start_minimized: form.start_minimized,
        sleep_mode: form.sleep_mode,
      });
      onSaved(updated);
      onShowToast("Saved");
    } catch (ex) {
      setErr((ex as Error).message);
    } finally {
      setSaving(false);
    }
  };

  return (
    <section className="section">
      <span className="section-title">This computer</span>
      <div className="card stack lg">
        <div>
          <label className="field-label" htmlFor="s-server">
            Server address
          </label>
          <input
            id="s-server"
            className="text-input"
            value={pinned.has("broker_url") ? eff.broker_url : form.broker_url}
            placeholder={eff.broker_url}
            disabled={pinned.has("broker_url")}
            title={pinnedTitle("broker_url")}
            onChange={(e) => set("broker_url", e.target.value)}
          />
        </div>
        <div>
          <label className="field-label" htmlFor="s-name">
            Name
          </label>
          <input
            id="s-name"
            className="text-input"
            value={pinned.has("host_name") ? eff.host_name : form.host_name}
            placeholder={eff.host_name}
            disabled={pinned.has("host_name")}
            title={pinnedTitle("host_name")}
            onChange={(e) => set("host_name", e.target.value)}
          />
        </div>
        <div>
          <label className="field-label" htmlFor="s-ws">
            Default folder
          </label>
          <div className="row">
            <input
              id="s-ws"
              className="text-input mono"
              value={pinned.has("default_workspace") ? eff.default_workspace : form.default_workspace}
              placeholder={eff.default_workspace}
              disabled={pinned.has("default_workspace")}
              title={pinnedTitle("default_workspace")}
              onChange={(e) => set("default_workspace", e.target.value)}
            />
            <button
              type="button"
              className="btn"
              title="Browse"
              disabled={pinned.has("default_workspace")}
              onClick={() => void pick("Default folder").then((p) => p && set("default_workspace", p))}
            >
              <FolderOpen size={14} />
            </button>
          </div>
          <div className="hint">Where conversations start when Gemini doesn't pick a folder.</div>
        </div>
        <div>
          <span className="field-label">Shared folders</span>
          {roots.length > 0 && (
            <div className="list" style={{ marginBottom: 8 }}>
              {roots.map((r) => (
                <div key={r} className="list-row" style={{ minHeight: 36 }}>
                  <span className="grow mono small ellipsis">{r}</span>
                  <button
                    className="icon-btn"
                    title="Remove"
                    disabled={pinned.has("workspace_roots")}
                    onClick={() => set("workspace_roots", roots.filter((x) => x !== r))}
                  >
                    <X size={13} />
                  </button>
                </div>
              ))}
            </div>
          )}
          <button
            type="button"
            className="btn small"
            disabled={pinned.has("workspace_roots")}
            title={pinnedTitle("workspace_roots")}
            onClick={() =>
              void pick("Share a folder").then((p) => p && !roots.includes(p) && set("workspace_roots", [...roots, p]))
            }
          >
            <Plus size={12} /> Add folder
          </button>
          <div className="hint">Folders Gemini sees when it lists this computer's projects.</div>
        </div>
        <div>
          <span className="field-label">Keep awake</span>
          <Segmented<SleepMode>
            value={form.sleep_mode}
            options={SLEEP_MODES}
            onChange={(v) => set("sleep_mode", v)}
          />
          <div className="hint">Stop this computer from sleeping while Gemini is working.</div>
        </div>
        <label className="check" title={pinnedTitle("keep_in_tray")}>
          <input
            type="checkbox"
            checked={form.keep_in_tray}
            disabled={pinned.has("keep_in_tray")}
            onChange={(e) => set("keep_in_tray", e.target.checked)}
          />
          Keep running in the background when the window is closed
        </label>
        <label className="check" title={pinnedTitle("start_minimized")}>
          <input
            type="checkbox"
            checked={form.start_minimized}
            disabled={pinned.has("start_minimized")}
            onChange={(e) => set("start_minimized", e.target.checked)}
          />
          Start hidden
        </label>
        <details className="disclosure">
          <summary>Advanced</summary>
          <div className="stack" style={{ marginTop: 12 }}>
            <label className="check" title={pinnedTitle("allow_insecure_ws")}>
              <input
                type="checkbox"
                checked={form.allow_insecure_ws}
                disabled={pinned.has("allow_insecure_ws")}
                onChange={(e) => set("allow_insecure_ws", e.target.checked)}
              />
              Allow unencrypted connection (for local testing only)
            </label>
            <div className="small faint mono">{hostConfig.config_path}</div>
          </div>
        </details>
        {err && <div className="small error">{err}</div>}
        <div className="row">
          <button className="btn primary" disabled={!dirty || saving} onClick={() => void save()}>
            {saving ? "Saving…" : "Save"}
          </button>
          {dirty && (
            <button className="btn ghost" onClick={() => setForm(stored)}>
              Discard
            </button>
          )}
        </div>
      </div>
    </section>
  );
}
