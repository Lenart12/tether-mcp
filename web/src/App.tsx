import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  ApiError,
  approveCommand,
  AuthProbe,
  denyCommand,
  fetchApprovals,
  fetchUpdateStatus,
  FileBaselineMeta,
  HandoffCard,
  HostRecord,
  IdleAlertPayload,
  PendingApproval,
  probeAuth,
  SessionEvent,
  SessionInfo,
  SessionTimeline,
  TargetInfo,
  TaskInfo,
  ToolCallLog,
  triggerBrowserNotification,
  UIStreamEvent,
  UpdateInfo,
  UserNotification,
  WorkspaceFileEntry,
  WorkspaceInfo,
} from "./api";
import type { DiffFile, SplitTab, Theme, ViewMode } from "./types/ui";
import {
  baseName,
  buildStreamBlocks,
  extractChangedFiles,
  isAgentWaitingForEvents,
  isOpenSession,
  normalizePlanSteps,
  parseViewFile,
  safeParseArgs,
} from "./utils/format";
import { Sidebar } from "./components/Sidebar";
import { Topbar } from "./components/Topbar";
import { TitleBar } from "./components/TitleBar";
import { ApprovalBanner } from "./components/ApprovalBanner";
import { SignInCodeModal } from "./components/SignInCodeBanner";
import { usePresence } from "./components/Collapse";
import { SessionStream } from "./components/SessionStream";
import { SplitPane } from "./components/SplitPane";
import { MachinesView } from "./views/MachinesView";
import { HandoffsView } from "./views/HandoffsView";
import { WorkspacesView } from "./views/WorkspacesView";
import { NewConversationPreset, NewConversationView } from "./views/NewConversationView";
import { SettingsView } from "./views/SettingsView";
import { LoginScreen } from "./views/LoginScreen";
import { HostConnectScreen } from "./views/HostConnectScreen";
import {
  desktopHost,
  HostConfigView,
  HostStatusSnapshot,
  isDesktopHostMode,
  onDesktopSSEState,
  onDesktopUIEvent,
  onHostConfig,
  onHostStatus,
} from "./runtime";

function readTheme(): Theme {
  try {
    const t = localStorage.getItem("tether_theme");
    return t === "light" || t === "dark" ? t : "system";
  } catch {
    return "system";
  }
}

function isWaitingToolCall(call: ToolCallLog): boolean {
  if (!call.running) return false;
  if (call.tool_name === "check_events") return true;
  if (call.tool_name === "manage_task") {
    return String(safeParseArgs(call.arguments).action || "") === "poll";
  }
  return false;
}

function isEmptyCheckEvents(call: ToolCallLog): boolean {
  if (call.running || call.is_error || call.tool_name !== "check_events") return false;
  const out = safeParseArgs(call.output || "");
  return out.count === 0 || Boolean(out.timed_out);
}

export default function App() {
  const desktopMode = useMemo(() => isDesktopHostMode(), []);
  const [hostStatus, setHostStatus] = useState<HostStatusSnapshot | null>(null);
  const [hostConfig, setHostConfig] = useState<HostConfigView | null>(null);

  const [auth, setAuth] = useState<AuthProbe | null>(null);
  const [authError, setAuthError] = useState<string | null>(null);
  const [theme, setTheme] = useState<Theme>(readTheme);

  const [sidebarOpen, setSidebarOpen] = useState(true);
  const [viewMode, setViewMode] = useState<ViewMode>("session");

  const [targets, setTargets] = useState<TargetInfo[]>([]);
  const [hosts, setHosts] = useState<HostRecord[]>([]);
  const [sessions, setSessions] = useState<SessionInfo[]>([]);
  const [workspaces, setWorkspaces] = useState<WorkspaceInfo[]>([]);
  const [handoffs, setHandoffs] = useState<HandoffCard[]>([]);
  const [approvals, setApprovals] = useState<PendingApproval[]>([]);

  useEffect(() => {
    if (approvals.length === 0) return;
    const now = Date.now();
    let earliest = Infinity;
    for (const a of approvals) {
      const exp = Date.parse(a.expires_at);
      if (!Number.isNaN(exp) && exp < earliest) earliest = exp;
    }
    if (!Number.isFinite(earliest)) return;
    const delay = Math.max(0, earliest - now) + 250;
    const timer = window.setTimeout(() => {
      const cutoff = Date.now();
      setApprovals((prev) =>
        prev.filter((a) => {
          const exp = Date.parse(a.expires_at);
          return Number.isNaN(exp) || exp > cutoff;
        }),
      );
    }, delay);
    return () => window.clearTimeout(timer);
  }, [approvals]);

  const [selectedSessionId, setSelectedSessionId] = useState<string | null>(null);
  const [newPreset, setNewPreset] = useState<NewConversationPreset>({});
  const [timeline, setTimeline] = useState<SessionTimeline | null>(null);

  const [sseConnected, setSseConnected] = useState(false);
  const [idleAlerts, setIdleAlerts] = useState<Record<string, IdleAlertPayload>>({});
  const [attentionSessions, setAttentionSessions] = useState<Record<string, boolean>>({});
  const [unreadSessions, setUnreadSessions] = useState<Record<string, boolean>>({});
  const [dismissedAttention, setDismissedAttention] = useState<Record<string, string>>(() => {
    try {
      const raw = localStorage.getItem("tether_dismissed_attention");
      return raw ? (JSON.parse(raw) as Record<string, string>) : {};
    } catch {
      return {};
    }
  });
  // "Working" = a tool call in the last 20s or a background task still running.
  const [busyUntil, setBusyUntil] = useState<Record<string, number>>({});
  const [runningTasks, setRunningTasks] = useState<Record<string, Record<string, boolean>>>({});
  const [now, setNow] = useState(Date.now());

  const [splitTabs, setSplitTabs] = useState<SplitTab[]>([]);
  const [activeSplitTabId, setActiveSplitTabId] = useState<string | null>(null);

  const [selectedWs, setSelectedWs] = useState<string | null>(null);
  const [wsPath, setWsPath] = useState("");
  const [wsEntries, setWsEntries] = useState<WorkspaceFileEntry[]>([]);
  const [wsLoading, setWsLoading] = useState(false);

  const [toast, setToast] = useState<string | null>(null);
  const [updateInfo, setUpdateInfo] = useState<UpdateInfo | null>(null);
  const [dismissedUpdate, setDismissedUpdate] = useState<string>(() => {
    try {
      return localStorage.getItem("tether_dismissed_update_version") || "";
    } catch {
      return "";
    }
  });
  const toastTimer = useRef<number | null>(null);
  const selectedSessionIdRef = useRef<string | null>(null);
  const viewModeRef = useRef<ViewMode>(viewMode);
  const timelineRef = useRef<SessionTimeline | null>(null);
  const dismissedAttentionRef = useRef<Record<string, string>>(dismissedAttention);
  const timelineReqSeq = useRef(0);
  const selectionReqSeq = useRef(0);
  const hasConnectedSSERef = useRef(false);

  useEffect(() => {
    selectedSessionIdRef.current = selectedSessionId;
  }, [selectedSessionId]);

  useEffect(() => {
    viewModeRef.current = viewMode;
  }, [viewMode]);

  useEffect(() => {
    timelineRef.current = timeline;
  }, [timeline]);

  useEffect(() => {
    dismissedAttentionRef.current = dismissedAttention;
    try {
      localStorage.setItem("tether_dismissed_attention", JSON.stringify(dismissedAttention));
    } catch {
      // ignore
    }
  }, [dismissedAttention]);

  useEffect(() => {
    if (viewMode === "session" && selectedSessionId) {
      setUnreadSessions((prev) => {
        if (!prev[selectedSessionId]) return prev;
        const next = { ...prev };
        delete next[selectedSessionId];
        return next;
      });
    }
  }, [viewMode, selectedSessionId]);

  const markUnread = useCallback((sessionId: string) => {
    if (viewModeRef.current === "session" && selectedSessionIdRef.current === sessionId) return;
    setUnreadSessions((prev) => (prev[sessionId] ? prev : { ...prev, [sessionId]: true }));
  }, []);

  const dismissAttention = useCallback((sessionId: string) => {
    const tl = timelineRef.current;
    let ackId = "ack";
    if (tl && tl.session.id === sessionId) {
      for (let i = tl.tool_calls.length - 1; i >= 0; i--) {
        if (tl.tool_calls[i].tool_name === "notify_user") {
          const args = safeParseArgs(tl.tool_calls[i].arguments);
          if (!String(args.message || "").trim()) continue;
          ackId = tl.tool_calls[i].id;
          break;
        }
      }
    }
    setDismissedAttention((prev) => ({ ...prev, [sessionId]: ackId }));
    setAttentionSessions((prev) => {
      if (!prev[sessionId]) return prev;
      const next = { ...prev };
      delete next[sessionId];
      return next;
    });
    setIdleAlerts((prev) => {
      if (!prev[sessionId]) return prev;
      const next = { ...prev };
      delete next[sessionId];
      return next;
    });
    setUnreadSessions((prev) => {
      if (!prev[sessionId]) return prev;
      const next = { ...prev };
      delete next[sessionId];
      return next;
    });
  }, []);

  useEffect(() => {
    const t = window.setInterval(() => setNow(Date.now()), 5000);
    return () => window.clearInterval(t);
  }, []);

  useEffect(() => {
    const uid = auth?.user?.id;
    if (!uid) return;
    let cancelled = false;
    const req = desktopMode ? desktopHost.checkForUpdates(false) : fetchUpdateStatus(false);
    void req
      .then((info) => {
        if (!cancelled) setUpdateInfo(info);
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [auth?.user?.id, desktopMode]);

  const showToast = useCallback((msg: string) => {
    setToast(msg);
    if (toastTimer.current) window.clearTimeout(toastTimer.current);
    toastTimer.current = window.setTimeout(() => setToast(null), 2600);
  }, []);

  const copyText = useCallback(
    async (text: string, label = "Copied") => {
      try {
        if (navigator.clipboard && window.isSecureContext) {
          await navigator.clipboard.writeText(text);
          showToast(label);
          return;
        }
      } catch {
        // Fall through to legacy textarea copy fallback for non-HTTPS LAN origins.
      }
      try {
        const ta = document.createElement("textarea");
        ta.value = text;
        ta.setAttribute("readonly", "");
        ta.style.position = "fixed";
        ta.style.opacity = "0";
        ta.style.left = "-9999px";
        document.body.appendChild(ta);
        ta.select();
        const ok = document.execCommand("copy");
        document.body.removeChild(ta);
        showToast(ok ? label : "Couldn't copy to the clipboard");
      } catch {
        showToast("Couldn't copy to the clipboard");
      }
    },
    [showToast],
  );

  useEffect(() => {
    try {
      if (theme === "system") localStorage.removeItem("tether_theme");
      else localStorage.setItem("tether_theme", theme);
    } catch {
      // Storage can be unavailable; the theme still applies for this visit.
    }
    const mq = window.matchMedia("(prefers-color-scheme: light)");
    const apply = () =>
      document.documentElement.setAttribute("data-theme", theme === "system" ? (mq.matches ? "light" : "dark") : theme);
    apply();
    mq.addEventListener("change", apply);
    return () => mq.removeEventListener("change", apply);
  }, [theme]);

  const loadAll = useCallback(async () => {
    try {
      const [tRes, hRes, sRes, wRes, hofRes, appList] = await Promise.all([
        api.getTargets(),
        api.getHosts(),
        api.getSessions(),
        api.getWorkspaces(),
        api.getHandoffs(),
        fetchApprovals().catch(() => [] as PendingApproval[]),
      ]);
      setTargets(tRes.targets || []);
      setHosts(hRes.hosts || []);
      const sessList = sRes.sessions || [];
      setSessions((prev) => {
        const curId = selectedSessionIdRef.current;
        if (curId && !sessList.some((s) => s.id === curId)) {
          const existing = prev.find((s) => s.id === curId);
          if (existing) return [...sessList, existing];
        }
        return sessList;
      });
      setWorkspaces(wRes.workspaces || []);
      setHandoffs(hofRes.handoffs || []);
      setApprovals(appList);
    } catch (err) {
      showToast(`Couldn't load data: ${(err as Error).message}`);
    }
  }, [showToast]);

  const checkAuth = useCallback(async () => {
    setAuthError(null);
    try {
      const res = await probeAuth();
      setAuth(res);
      if (res.authenticated) await loadAll();
    } catch (err) {
      setAuthError((err as Error).message);
    }
  }, [loadAll]);

  useEffect(() => {
    if (!desktopMode) {
      void checkAuth();
      return;
    }
    let cancelled = false;
    void Promise.all([desktopHost.getStatus(), desktopHost.getConfig()])
      .then(([st, cfg]) => {
        if (cancelled) return;
        setHostStatus(st);
        setHostConfig(cfg);
        setSseConnected(Boolean(st.sse_connected));
      })
      .catch((err) => {
        if (!cancelled) {
          setAuthError((err as Error).message);
        }
      });

    const offStatus = onHostStatus((st) => {
      setHostStatus(st);
      setSseConnected(Boolean(st.sse_connected));
    });
    const offCfg = onHostConfig((cfg) => {
      setHostConfig(cfg);
    });
    return () => {
      cancelled = true;
      offStatus();
      offCfg();
    };
  }, [desktopMode, checkAuth]);

  const hasHostToken = Boolean(hostStatus?.has_ui_token);
  useEffect(() => {
    if (!desktopMode) return;
    if (hasHostToken) {
      void checkAuth();
    } else {
      setAuth(null);
      setSseConnected(false);
    }
  }, [desktopMode, hasHostToken, checkAuth]);

  const loadTimeline = useCallback(
    async (sessionId: string) => {
      const seq = ++timelineReqSeq.current;
      try {
        const tl = await api.getSessionTimeline(sessionId);
        if (timelineReqSeq.current !== seq || selectedSessionIdRef.current !== sessionId) {
          return;
        }
        const normalizedPlan = normalizePlanSteps(tl.plan);
        setTimeline({ ...tl, plan: normalizedPlan });
        setSessions((prev) => (prev.some((s) => s.id === tl.session.id) ? prev : [...prev, tl.session]));
        if (isOpenSession(tl.session) && tl.tool_calls.length > 0) {
          let lastCall: ToolCallLog | undefined;
          for (let i = tl.tool_calls.length - 1; i >= 0; i--) {
            const c = tl.tool_calls[i];
            if (isWaitingToolCall(c) || isEmptyCheckEvents(c)) continue;
            if (c.tool_name === "notify_user") {
              const args = safeParseArgs(c.arguments);
              if (!String(args.message || "").trim()) continue;
            }
            lastCall = c;
            break;
          }
          let needsAttention = false;
          if (lastCall && lastCall.tool_name === "notify_user") {
            const args = safeParseArgs(lastCall.arguments);
            const dismissed = dismissedAttentionRef.current[tl.session.id];
            needsAttention =
              (String(args.level || "") === "attention" || Boolean(args.blocked_on_user)) &&
              dismissed !== lastCall.id &&
              dismissed !== "ack";
          }
          setAttentionSessions((prev) => {
            if (needsAttention) {
              return prev[tl.session.id] ? prev : { ...prev, [tl.session.id]: true };
            }
            if (!prev[tl.session.id]) return prev;
            const next = { ...prev };
            delete next[tl.session.id];
            return next;
          });
        }
      } catch (err) {
        if (timelineReqSeq.current === seq) {
          showToast(`Couldn't load session: ${(err as Error).message}`);
        }
      }
    },
    [showToast],
  );

  useEffect(() => {
    if (auth?.authenticated && selectedSessionId) {
      setTimeline((prev) => (prev && prev.session.id === selectedSessionId ? prev : null));
      void loadTimeline(selectedSessionId);
      setSplitTabs([]);
      setActiveSplitTabId(null);
    } else if (!selectedSessionId) {
      setTimeline(null);
    }
  }, [auth?.authenticated, selectedSessionId, loadTimeline]);

  const handleStreamEvent = useCallback(
    (ev: UIStreamEvent) => {
      switch (ev.type) {
        case "connected":
          setSseConnected(true);
          if (hasConnectedSSERef.current) {
            void loadAll();
            if (selectedSessionIdRef.current) {
              void loadTimeline(selectedSessionIdRef.current);
            }
          } else {
            hasConnectedSSERef.current = true;
          }
          break;

        case "tool_call": {
          const call = ev.payload as ToolCallLog;
          const notifyArgs = call.tool_name === "notify_user" ? safeParseArgs(call.arguments) : null;
          const planSteps =
            notifyArgs && !call.is_error && !call.running ? normalizePlanSteps(notifyArgs.steps) : [];
          if (notifyArgs) {
            const hasMessage = Boolean(String(notifyArgs.message || "").trim());
            if (hasMessage) {
              markUnread(call.session_id);
              setBusyUntil((prev) => {
                if (!prev[call.session_id]) return prev;
                const next = { ...prev };
                delete next[call.session_id];
                return next;
              });
            } else {
              setBusyUntil((prev) => ({ ...prev, [call.session_id]: Date.now() + 20000 }));
            }
          } else if (isWaitingToolCall(call) || isEmptyCheckEvents(call)) {
            // Waiting for user input or an empty poll does not clear attention or mark unread/busy.
          } else {
            markUnread(call.session_id);
            setBusyUntil((prev) => ({ ...prev, [call.session_id]: Date.now() + (call.running ? 50000 : 20000) }));
            setAttentionSessions((prev) => {
              if (!prev[call.session_id]) return prev;
              const next = { ...prev };
              delete next[call.session_id];
              return next;
            });
          }
          setNow(Date.now());
          // The broker bumps last_active_at on every tool call but doesn't push session_updated for it.
          setSessions((prev) =>
            prev.map((s) => (s.id === call.session_id ? { ...s, last_active_at: call.created_at } : s)),
          );
          // manage_task start/poll/stop return a TaskInfo snapshot with a larger tail than task events carry.
          const snap =
            call.tool_name === "manage_task" && !call.is_error
              ? (safeParseArgs(call.output) as unknown as TaskInfo)
              : undefined;
          setTimeline((prev) => {
            if (!prev || prev.session.id !== call.session_id) return prev;
            const idx = prev.tool_calls.findIndex((c) => c.id === call.id);
            const nextCalls =
              idx >= 0 ? prev.tool_calls.map((c, i) => (i === idx ? call : c)) : [...prev.tool_calls, call];
            const nextPending =
              !call.running && (call.tool_name === "check_events" || call.tool_name !== "init_workspace")
                ? []
                : prev.pending_events;
            let tasks = prev.tasks;
            if (snap?.id && snap.state) {
              const ti = tasks.findIndex((t) => t.id === snap.id);
              const cur = tasks[ti];
              // The snapshot was taken before this event was sent, so never let it undo a newer exit or output.
              const fresher =
                !cur ||
                ((cur.state === "running" || snap.state !== "running") &&
                  snap.stdout_bytes + snap.stderr_bytes >= cur.stdout_bytes + cur.stderr_bytes);
              if (fresher) tasks = ti >= 0 ? tasks.map((t, i) => (i === ti ? snap : t)) : [...tasks, snap];
            }
            const plan = planSteps.length > 0 ? planSteps : prev.plan;
            return { ...prev, tool_calls: nextCalls, pending_events: nextPending, tasks, plan };
          });
          if (call.tool_name !== "init_workspace") {
            setIdleAlerts((prev) => {
              if (!prev[call.session_id]) return prev;
              const next = { ...prev };
              delete next[call.session_id];
              return next;
            });
          }
          break;
        }

        case "session_updated": {
          const sess = ev.payload as SessionInfo;
          setSessions((prev) => {
            const idx = prev.findIndex((s) => s.id === sess.id);
            return idx >= 0 ? prev.map((s, i) => (i === idx ? sess : s)) : [sess, ...prev];
          });
          setSelectedSessionId((prev) => prev || sess.id);
          if (!isOpenSession(sess)) {
            setIdleAlerts((prev) => {
              if (!prev[sess.id]) return prev;
              const next = { ...prev };
              delete next[sess.id];
              return next;
            });
            setAttentionSessions((prev) => {
              if (!prev[sess.id]) return prev;
              const next = { ...prev };
              delete next[sess.id];
              return next;
            });
          }
          setTimeline((prev) =>
            prev && prev.session.id === sess.id
              ? {
                  ...prev,
                  session: sess,
                  pending_events: isOpenSession(sess) ? prev.pending_events : [],
                }
              : prev,
          );
          break;
        }

        case "task_updated": {
          const task = ev.payload as TaskInfo;
          if (task.state !== "running") markUnread(task.session_id);
          setRunningTasks((prev) => {
            const m = { ...prev[task.session_id] };
            if (task.state === "running") m[task.id] = true;
            else delete m[task.id];
            return { ...prev, [task.session_id]: m };
          });
          setTimeline((prev) => {
            if (!prev || prev.session.id !== task.session_id) return prev;
            const idx = prev.tasks.findIndex((t) => t.id === task.id);
            const tasks = idx >= 0 ? prev.tasks.map((t, i) => (i === idx ? task : t)) : [...prev.tasks, task];
            return { ...prev, tasks };
          });
          break;
        }

        case "session_event": {
          const se = ev.payload as SessionEvent;
          markUnread(se.session_id);
          setTimeline((prev) => {
            if (!prev || prev.session.id !== se.session_id) return prev;
            if (prev.pending_events.some((p) => p.id === se.id)) return prev;
            return { ...prev, pending_events: [...prev.pending_events, se] };
          });
          break;
        }

        case "idle_alert": {
          const alert = ev.payload as IdleAlertPayload;
          setIdleAlerts((prev) => ({ ...prev, [alert.session_id]: alert }));
          if (!desktopMode) {
            const n = alert.pending_count;
            triggerBrowserNotification(
              `Gemini has ${n} update${n === 1 ? "" : "s"} waiting`,
              alert.latest_event?.title || "",
            );
          }
          break;
        }

        case "user_notification": {
          const n = ev.payload as UserNotification;
          const msg = (n.message || "").trim();
          const steps = normalizePlanSteps(n.steps);
          if (steps.length > 0) {
            setTimeline((prev) => (prev && prev.session.id === n.session_id ? { ...prev, plan: steps } : prev));
          }
          if (!msg) break;
          markUnread(n.session_id);
          if (n.level === "attention" || n.blocked_on_user) {
            setDismissedAttention((prev) => {
              if (!prev[n.session_id]) return prev;
              const next = { ...prev };
              delete next[n.session_id];
              return next;
            });
            setAttentionSessions((prev) => ({ ...prev, [n.session_id]: true }));
            if (!desktopMode) {
              triggerBrowserNotification("Gemini needs your input", msg.slice(0, 140));
            }
          } else {
            setAttentionSessions((prev) => {
              if (!prev[n.session_id]) return prev;
              const next = { ...prev };
              delete next[n.session_id];
              return next;
            });
            if (n.level === "done" && !desktopMode) {
              triggerBrowserNotification("Gemini finished", msg.slice(0, 140));
            }
          }
          break;
        }

        case "baseline_updated": {
          const meta = ev.payload as FileBaselineMeta;
          const sid = ev.session_id;
          if (!meta?.path || !sid) break;
          setTimeline((prev) => {
            if (!prev || prev.session.id !== sid) return prev;
            const list = prev.baselines || [];
            const idx = list.findIndex((b) => b.path === meta.path);
            const baselines = idx >= 0 ? list.map((b, i) => (i === idx ? meta : b)) : [...list, meta];
            return { ...prev, baselines };
          });
          break;
        }

        case "handoff": {
          const card = ev.payload as HandoffCard;
          markUnread(card.session_id);
          setHandoffs((prev) => [card, ...prev.filter((h) => h.id !== card.id)]);
          setTimeline((prev) =>
            prev && prev.session.id === card.session_id
              ? { ...prev, handoffs: [card, ...prev.handoffs.filter((h) => h.id !== card.id)] }
              : prev,
          );
          break;
        }

        case "host_updated": {
          const payload = ev.payload as { default_config_host_id?: string } | undefined;
          if (payload?.default_config_host_id !== undefined) {
            const nextHostId = payload.default_config_host_id;
            setAuth((prev) =>
              prev?.user ? { ...prev, user: { ...prev.user, default_config_host_id: nextHostId } } : prev,
            );
          }
          void api
            .getHosts()
            .then((r) => setHosts(r.hosts || []))
            .catch(() => {});
          void api
            .getTargets()
            .then((r) => setTargets(r.targets || []))
            .catch(() => {});
          break;
        }

        case "approval_requested": {
          const rec = ev.payload as PendingApproval;
          setApprovals((prev) => [...prev.filter((a) => a.id !== rec.id), rec]);
          if (!desktopMode) {
            triggerBrowserNotification("Command approval required", `${rec.reason}: ${rec.command.slice(0, 120)}`);
          }
          break;
        }

        case "approval_resolved": {
          const rec = ev.payload as PendingApproval;
          setApprovals((prev) => prev.filter((a) => a.id !== rec.id));
          break;
        }
      }
    },
    [desktopMode, loadAll, loadTimeline, markUnread],
  );

  useEffect(() => {
    if (!auth?.authenticated) return;
    hasConnectedSSERef.current = false;

    if (desktopMode) {
      const offState = onDesktopSSEState((connected) => {
        setSseConnected(connected);
        if (connected && hasConnectedSSERef.current) {
          void loadAll();
          if (selectedSessionIdRef.current) {
            void loadTimeline(selectedSessionIdRef.current);
          }
        }
      });
      const offEvent = onDesktopUIEvent(handleStreamEvent);
      return () => {
        offState();
        offEvent();
      };
    }

    const es = new EventSource("/api/events/stream", { withCredentials: true });
    es.onerror = () => setSseConnected(false);

    const parseAndDispatch = (e: Event) => {
      try {
        // The "connected" frame carries no type field, so take it from the SSE event name.
        handleStreamEvent({ ...JSON.parse((e as MessageEvent).data), type: e.type } as UIStreamEvent);
      } catch {
        // ignore malformed SSE frame
      }
    };

    const eventTypes = [
      "connected",
      "tool_call",
      "session_updated",
      "task_updated",
      "session_event",
      "idle_alert",
      "user_notification",
      "handoff",
      "host_updated",
      "approval_requested",
      "approval_resolved",
      "baseline_updated",
    ];
    for (const t of eventTypes) {
      es.addEventListener(t, parseAndDispatch);
    }

    return () => {
      es.close();
      setSseConnected(false);
    };
  }, [auth?.authenticated, desktopMode, handleStreamEvent, loadAll, loadTimeline]);

  const openWorkspaceDir = useCallback(
    async (name: string | null, subPath = "") => {
      setSelectedWs(name);
      setWsPath(subPath);
      if (!name) return;
      setWsLoading(true);
      try {
        const res = await api.getWorkspaceFiles(name, subPath);
        setWsEntries(res.entries || []);
      } catch (err) {
        showToast(`Couldn't open folder: ${(err as Error).message}`);
      } finally {
        setWsLoading(false);
      }
    },
    [showToast],
  );

  const openReviewTab = useCallback((reviewId: string) => {
    const tab: SplitTab = { id: "review", kind: "review", title: "Changes", reviewId };
    setSplitTabs((prev) =>
      prev.some((t) => t.id === "review") ? prev.map((t) => (t.id === "review" ? tab : t)) : [tab, ...prev],
    );
    setActiveSplitTabId("review");
  }, []);

  const openTasksTab = useCallback((taskId?: string) => {
    const tab: SplitTab = { id: "tasks", kind: "tasks", title: "Tasks", taskId };
    setSplitTabs((prev) =>
      prev.some((t) => t.id === "tasks") ? prev.map((t) => (t.id === "tasks" ? tab : t)) : [...prev, tab],
    );
    setActiveSplitTabId("tasks");
  }, []);

  const openDiffTab = useCallback((df: DiffFile) => {
    const id = `diff:${df.path}`;
    const tab: SplitTab = { id, kind: "diff", title: baseName(df.path), path: df.path, diffText: df.diffText };
    setSplitTabs((prev) => (prev.some((t) => t.id === id) ? prev.map((t) => (t.id === id ? tab : t)) : [...prev, tab]));
    setActiveSplitTabId(id);
  }, []);

  const openFileTab = useCallback(async (sessionId: string, filePath: string, lines?: [number, number]) => {
    const id = `file:${filePath}`;
    const tab: SplitTab = { id, kind: "file", title: baseName(filePath), path: filePath, loading: true, lines };
    setSplitTabs((prev) => (prev.some((t) => t.id === id) ? prev.map((t) => (t.id === id ? tab : t)) : [...prev, tab]));
    setActiveSplitTabId(id);
    let file: { content: string; note?: string };
    try {
      file = parseViewFile((await api.getSessionFile(sessionId, filePath)).content);
    } catch (err) {
      file = { content: `Couldn't load this file: ${(err as Error).message}` };
    }
    if (selectedSessionIdRef.current !== sessionId) return;
    setSplitTabs((prev) => prev.map((t) => (t.id === id ? { ...t, loading: false, ...file } : t)));
  }, []);

  const closeSplitTab = useCallback((id: string) => {
    setSplitTabs((prev) => {
      const next = prev.filter((t) => t.id !== id);
      setActiveSplitTabId((cur) => (cur === id ? (next[next.length - 1]?.id ?? null) : cur));
      return next;
    });
  }, []);

  const closeSplitPane = useCallback(() => {
    setSplitTabs([]);
    setActiveSplitTabId(null);
  }, []);

  const revertFile = useCallback(
    async (sessionId: string, filePath: string, force = false) => {
      try {
        const res = await api.revertFile(sessionId, filePath, force);
        setTimeline((prev) => {
          if (!prev || prev.session.id !== sessionId) return prev;
          const list = prev.baselines || [];
          const idx = list.findIndex((b) => b.path === res.path || b.path === filePath);
          const baselines =
            idx >= 0 ? list.map((b, i) => (i === idx ? { ...b, reverted_at: res.reverted_at } : b)) : list;
          return { ...prev, baselines };
        });
        showToast(`Reverted ${baseName(res.path || filePath)}`);
      } catch (err) {
        if (!force && err instanceof ApiError && (err.status === 409 || err.conflict)) {
          throw err;
        }
        showToast(`Couldn't revert: ${(err as Error).message}`);
        throw err;
      }
    },
    [showToast],
  );

  const downloadFile = useCallback(
    async (ws: string, relPath: string) => {
      if (!desktopMode) {
        const a = document.createElement("a");
        a.href = `/api/workspaces/${encodeURIComponent(ws)}/download?path=${encodeURIComponent(relPath)}`;
        a.click();
        return;
      }
      try {
        const saved = await desktopHost.downloadWorkspaceFile(ws, relPath);
        if (saved) showToast(`Saved to ${saved}`);
      } catch (err) {
        showToast(`Download failed: ${(err as Error).message}`);
      }
    },
    [desktopMode, showToast],
  );

  const hostAction = useCallback(
    async (fn: () => Promise<unknown>, done: string) => {
      try {
        await fn();
        showToast(done);
        void loadAll();
      } catch (err) {
        showToast((err as Error).message);
      }
    },
    [showToast, loadAll],
  );

  const createProject = useCallback(
    async (name: string): Promise<WorkspaceInfo | null> => {
      try {
        const ws = await api.createWorkspace(name);
        showToast(`Created project "${ws.name}"`);
        await loadAll();
        return ws;
      } catch (err) {
        showToast(`Couldn't create project: ${(err as Error).message}`);
        return null;
      }
    },
    [showToast, loadAll],
  );

  const createHostProject = useCallback(
    async (hostId: string, name: string, path = ""): Promise<WorkspaceInfo | null> => {
      try {
        const ws = await api.createHostWorkspace(hostId, name, path);
        showToast(`Added project "${ws.name}" (${ws.path})`);
        await loadAll();
        return ws;
      } catch (err) {
        showToast(`Couldn't add project: ${(err as Error).message}`);
        return null;
      }
    },
    [showToast, loadAll],
  );

  const removeHostProject = useCallback(
    async (hostId: string, path: string, name: string) => {
      if (!window.confirm(`Remove "${name}" from your projects list? Your local files won't be deleted.`)) return;
      try {
        await api.removeHostWorkspace(hostId, path);
        showToast(`Removed "${name}" from projects`);
        await loadAll();
      } catch (err) {
        showToast(`Couldn't remove project: ${(err as Error).message}`);
      }
    },
    [showToast, loadAll],
  );

  const pendingHostsCount = useMemo(() => hosts.filter((h) => h.Status === "pending").length, [hosts]);
  const unclaimedHandoffs = useMemo(
    () => handoffs.filter((h) => !h.claimed_session_id && !h.response),
    [handoffs],
  );
  const unclaimedBySession = useMemo(() => {
    const counts: Record<string, number> = {};
    for (const h of unclaimedHandoffs) counts[h.session_id] = (counts[h.session_id] || 0) + 1;
    return counts;
  }, [unclaimedHandoffs]);
  const changedFiles = useMemo(() => (timeline ? extractChangedFiles(timeline.tool_calls) : []), [timeline]);
  const streamBlocks = useMemo(
    () => (timeline ? buildStreamBlocks(timeline.tool_calls, timeline.plan) : []),
    [timeline],
  );
  const reviewId = splitTabs.find((t) => t.id === "review")?.reviewId;
  const reviewFiles = useMemo(() => {
    const block = streamBlocks.find((b) => b.id === reviewId);
    return block?.kind === "changes" ? block.files : [];
  }, [streamBlocks, reviewId]);
  const activeSplitTab = splitTabs.find((t) => t.id === activeSplitTabId) || null;
  const rememberSelection = useCallback((target: string, workspace?: string) => {
    if (!target) return;
    const seq = ++selectionReqSeq.current;
    setAuth((prev) => {
      if (!prev?.user) return prev;
      const cur = prev.user.last_selection || {};
      const nextWorkspaces = { ...(cur.workspaces || {}) };
      if (workspace !== undefined) {
        if (workspace) nextWorkspaces[target] = workspace;
        else delete nextWorkspaces[target];
      }
      return {
        ...prev,
        user: {
          ...prev.user,
          last_selection: { target, workspaces: nextWorkspaces },
        },
      };
    });
    void api
      .setLastSelection(target, workspace)
      .then((res) => {
        if (seq !== selectionReqSeq.current || !res.last_selection) return;
        setAuth((prev) =>
          prev?.user ? { ...prev, user: { ...prev.user, last_selection: res.last_selection } } : prev,
        );
      })
      .catch(() => {
        // Non-blocking preference sync; local UI state is already updated.
      });
  }, []);

  // Keep showing the last tab while the pane animates closed.
  const lastSplitTab = useRef<SplitTab | null>(null);
  if (activeSplitTab) lastSplitTab.current = activeSplitTab;
  const shownSplitTab = activeSplitTab || lastSplitTab.current;
  const paneMounted = usePresence(Boolean(activeSplitTab));

  const frame = (body: React.ReactNode, inApp = false) => (
    <div className="app-frame">
      {(desktopMode || inApp) && (
        <TitleBar desktop={desktopMode} onToggleSidebar={inApp ? () => setSidebarOpen((v) => !v) : undefined} />
      )}
      {body}
      {desktopMode && <SignInCodeModal authCode={hostStatus?.local_auth_code} onCopy={copyText} />}
      {toast && <div className="toast">{toast}</div>}
    </div>
  );

  if (desktopMode && !hostStatus && !authError) {
    return frame(<div className="login-shell faint">Starting…</div>);
  }
  if (desktopMode && hostStatus && (!hostStatus.has_ui_token || (auth && !auth.authenticated))) {
    return frame(
      <HostConnectScreen
        hostStatus={hostStatus}
        hostConfig={hostConfig}
        onSaved={setHostConfig}
        onShowToast={showToast}
      />,
    );
  }

  if (auth === null) {
    return frame(
      <div className="login-shell">
        {authError ? (
          <div className="login-card">
            <div className="login-head">
              <h1>Can't reach the Tether server</h1>
              <span className="muted">{authError}</span>
            </div>
            <button className="btn primary large" onClick={() => void checkAuth()}>
              Try again
            </button>
          </div>
        ) : (
          <span className="faint">Connecting…</span>
        )}
      </div>,
    );
  }
  if (!auth.authenticated || !auth.user) {
    return frame(
      <LoginScreen
        devAuthEnabled={auth.dev_auth_enabled}
        googleOIDC={auth.google_oidc}
        localAuth={auth.local_auth}
        onLoggedIn={checkAuth}
      />,
    );
  }

  const user = auth.user;
  const standalone = Boolean(user.standalone);
  const serverUrl = (desktopMode ? hostStatus?.broker_web_url : "") || window.location.origin;
  const currentSession = timeline?.session || sessions.find((s) => s.id === selectedSessionId) || null;
  const sessionsById = Object.fromEntries(sessions.map((s) => [s.id, s]));
  const hostNames = Object.fromEntries(targets.map((t) => [t.id, t.name]));
  const sessionWorkspace =
    currentSession?.target_kind === "sandbox" && currentSession.persistent ? currentSession.workspace_name : undefined;

  const startConversation = (preset: NewConversationPreset) => {
    if (preset.target) rememberSelection(preset.target, preset.workspace);
    setNewPreset(preset);
    setSelectedSessionId(null);
    setViewMode("session");
  };
  const endSession = async (id: string) => {
    if (!window.confirm("End this conversation? Gemini can't use it anymore and running tasks stop.")) return;
    try {
      const updated = await api.closeSession(id);
      setSessions((prev) => prev.map((s) => (s.id === id ? updated : s)));
      setTimeline((prev) => (prev && prev.session.id === id ? { ...prev, session: updated } : prev));
      showToast("Conversation ended");
    } catch (err) {
      showToast(`Couldn't end it: ${(err as Error).message}`);
    }
  };

  let main: React.ReactNode;
  if (viewMode === "handoffs") {
    main = (
      <HandoffsView
        handoffs={unclaimedHandoffs}
        sessionsById={sessionsById}
        onSelectSession={(id) => {
          setSelectedSessionId(id);
          setViewMode("session");
        }}
        onCopy={copyText}
      />
    );
  } else if (viewMode === "machines" && !standalone) {
    main = (
      <MachinesView
        targets={targets}
        hosts={hosts}
        localHostId={desktopMode ? hostStatus?.host_id : undefined}
        standalone={standalone}
        serverUrl={serverUrl}
        onCreatePairingCode={async () => {
          try {
            return await api.createPairingCode();
          } catch (err) {
            showToast(`Couldn't create a pairing code: ${(err as Error).message}`);
            throw err;
          }
        }}
        onStartConversation={(target) => startConversation({ target })}
        onApprove={(id) => void hostAction(() => api.approveHost(id), "Approved")}
        onRevoke={(id) => void hostAction(() => api.revokeHost(id), "Removed")}
        onCopy={copyText}
      />
    );
  } else if (viewMode === "workspaces") {
    main = (
      <WorkspacesView
        workspaces={workspaces}
        targets={targets}
        localHostId={desktopMode ? hostStatus?.host_id : undefined}
        desktopMode={desktopMode}
        standalone={standalone}
        selectedWs={selectedWs}
        wsPath={wsPath}
        wsEntries={wsEntries}
        wsLoading={wsLoading}
        onNavigate={(name, p) => void openWorkspaceDir(name, p)}
        onCreate={createProject}
        onCreateHostProject={createHostProject}
        onRemoveHostProject={(hostId, p, name) => void removeHostProject(hostId, p, name)}
        onDelete={async (name) => {
          if (!window.confirm(`Delete the project "${name}" and all its files? This can't be undone.`)) return;
          try {
            await api.deleteWorkspace(name);
            showToast("Project deleted");
            setSelectedWs(null);
            void loadAll();
          } catch (err) {
            showToast(`Couldn't delete: ${(err as Error).message}`);
          }
        }}
        onStartConversation={(target, workspace) => startConversation({ target, workspace })}
        onDownloadFile={(ws, p) => void downloadFile(ws, p)}
        sessions={sessions}
        onSelectSession={(id) => {
          setSelectedSessionId(id);
          setViewMode("session");
        }}
      />
    );
  } else if (viewMode === "settings") {
    main = (
      <SettingsView
        user={user}
        hosts={hosts.filter((h) => h.Status === "approved")}
        theme={theme}
        onThemeChange={setTheme}
        onSetDefaultConfigHost={async (hostId) => {
          try {
            await api.setDefaultConfigHost(hostId);
            setAuth((prev) =>
              prev && prev.user ? { ...prev, user: { ...prev.user, default_config_host_id: hostId } } : prev,
            );
            showToast("Saved");
          } catch (err) {
            showToast(`Couldn't save: ${(err as Error).message}`);
          }
        }}
        onLogout={async () => {
          try {
            if (desktopMode) {
              if (!window.confirm("Disconnect this computer? You'll need a new pairing code to reconnect.")) return;
              await desktopHost.disconnect();
              setAuth(null);
              return;
            }
            await api.logout();
            await checkAuth();
          } catch (err) {
            showToast(`Couldn't sign out: ${(err as Error).message}`);
          }
        }}
        desktopMode={desktopMode}
        serverUrl={serverUrl}
        hostConfig={hostConfig}
        localAuthCode={desktopMode ? hostStatus?.local_auth_code : null}
        onHostConfigSaved={setHostConfig}
        onShowToast={showToast}
        onCopy={copyText}
      />
    );
  } else if (currentSession) {
    main = (
      <div className="workspace-body">
        <SessionStream
          session={currentSession}
          sessionsById={sessionsById}
          hostNames={hostNames}
          onOpenProject={(ws) => {
            setViewMode("workspaces");
            void openWorkspaceDir(ws, "");
          }}
          timeline={timeline}
          streamBlocks={streamBlocks}
          changedFiles={changedFiles}
          idleAlert={idleAlerts[currentSession.id]}
          needsAttention={Boolean(attentionSessions[currentSession.id])}
          onDismissAttention={() => dismissAttention(currentSession.id)}
          onOpenReview={openReviewTab}
          onOpenDiff={openDiffTab}
          onOpenFile={(p, lines) => void openFileTab(currentSession.id, p, lines)}
          onSendNote={async (note) => {
            try {
              const waiting = isAgentWaitingForEvents(timelineRef.current);
              await api.addNote(currentSession.id, note);
              dismissAttention(currentSession.id);
              showToast(waiting ? "Sent — delivered to Gemini" : "Sent — Gemini gets it with its next step");
            } catch (err) {
              showToast(`Couldn't send: ${(err as Error).message}`);
              throw err;
            }
          }}
          onOpenTask={openTasksTab}
          onSelectSession={setSelectedSessionId}
          onCopy={copyText}
          baselines={timeline?.baselines}
          canRevert={isOpenSession(currentSession)}
          onRevertFile={(p, force) => revertFile(currentSession.id, p, force)}
        />
        {paneMounted && shownSplitTab && (
          <SplitPane
            tabs={splitTabs}
            activeTab={shownSplitTab}
            closing={!activeSplitTab}
            changedFiles={reviewFiles}
            tasks={timeline?.tasks || []}
            workspaceName={sessionWorkspace}
            workspacePath={currentSession.workspace}
            onSelectTab={setActiveSplitTabId}
            onCloseTab={closeSplitTab}
            onClosePane={closeSplitPane}
            onCopy={copyText}
            onDownloadFile={(ws, p) => void downloadFile(ws, p)}
            onSendTaskInput={async (tid, input) => {
              try {
                await api.sendTaskInput(currentSession.id, tid, input.endsWith("\n") ? input : input + "\n");
              } catch (err) {
                showToast(`Couldn't send input: ${(err as Error).message}`);
                throw err;
              }
            }}
            onStopTask={(tid) =>
              void api
                .stopTask(currentSession.id, tid)
                .catch((err) => showToast(`Couldn't stop: ${(err as Error).message}`))
            }
            baselines={timeline?.baselines}
            canRevert={isOpenSession(currentSession)}
            onRevertFile={(p, force) => revertFile(currentSession.id, p, force)}
          />
        )}
      </div>
    );
  } else {
    main = (
      <NewConversationView
        user={user}
        serverUrl={serverUrl}
        targets={targets}
        preset={newPreset}
        firstRun={sessions.length === 0}
        localHostId={desktopMode ? hostStatus?.host_id : undefined}
        desktopMode={desktopMode}
        onCreateProject={createProject}
        onCreateHostProject={createHostProject}
        onRememberSelection={rememberSelection}
        onCopy={copyText}
        onOpenGemini={() => {
          const url = "https://gemini.google.com/app";
          if (desktopMode) void desktopHost.openExternalURL(url);
          else window.open(url, "_blank", "noopener");
        }}
      />
    );
  }

  return frame(
    <div className="app-shell">
      <Sidebar
        collapsed={!sidebarOpen}
        standalone={standalone}
        updateVersion={
          updateInfo?.update_available &&
          updateInfo.latest_version &&
          updateInfo.latest_version !== dismissedUpdate
            ? updateInfo.latest_version
            : undefined
        }
        onOpenUpdate={() => {
          if (updateInfo?.release_url) void desktopHost.openExternalURL(updateInfo.release_url);
          else setViewMode("settings");
        }}
        onDismissUpdate={() => {
          const v = updateInfo?.latest_version || "";
          setDismissedUpdate(v);
          try {
            localStorage.setItem("tether_dismissed_update_version", v);
          } catch {
            // ignore
          }
        }}
        viewMode={viewMode}
        onSelectView={(mode) => {
          setViewMode(mode);
          if (mode === "workspaces" || mode === "handoffs") void loadAll();
        }}
        onNewConversation={() => startConversation({})}
        onRename={(id, title) =>
          void api
            .renameSession(id, title)
            .then((updated) => setSessions((prev) => prev.map((s) => (s.id === id ? updated : s))))
            .catch((err) => showToast(`Couldn't rename: ${(err as Error).message}`))
        }
        onCopy={copyText}
        onEnd={(id) => void endSession(id)}
        pendingHostsCount={pendingHostsCount}
        unclaimedHandoffsCount={unclaimedHandoffs.length}
        sessions={sessions}
        hostNames={hostNames}
        selectedSessionId={selectedSessionId}
        working={Object.fromEntries(
          sessions.map((s) => [
            s.id,
            (busyUntil[s.id] || 0) > now ||
              Object.keys(runningTasks[s.id] || {}).length > 0 ||
              (timeline?.session.id === s.id &&
                (timeline.tasks.some((t) => t.state === "running") ||
                  timeline.tool_calls.some((c) => c.running && !isWaitingToolCall(c)))),
          ]),
        )}
        attention={Object.fromEntries(
          sessions.map((s) => {
            const reasons: string[] = [];
            const hCount = unclaimedBySession[s.id] || 0;
            if (hCount > 0) reasons.push(hCount === 1 ? "Unclaimed handoff" : `${hCount} unclaimed handoffs`);
            const alert = idleAlerts[s.id];
            if (alert) reasons.push(`${alert.pending_count} update${alert.pending_count === 1 ? "" : "s"} waiting`);
            if (attentionSessions[s.id]) reasons.push("Gemini needs your input");
            return [s.id, reasons.join(" · ")];
          }),
        )}
        unread={unreadSessions}
        connected={sseConnected}
        onSelectSession={(id) => {
          setSelectedSessionId(id);
          setViewMode("session");
        }}
        onDismissAttention={dismissAttention}
      />
      <div className="main-area">
        <Topbar
          viewMode={viewMode}
          session={currentSession}
          onCopy={copyText}
          onEndSession={(id) => void endSession(id)}
        />
        <ApprovalBanner
          approvals={approvals}
          onApprove={async (id) => {
            try {
              await approveCommand(id);
              setApprovals((prev) => prev.filter((a) => a.id !== id));
              showToast("Command approved");
            } catch (err) {
              showToast(`Couldn't approve: ${(err as Error).message}`);
              // Usually expired or already decided; resync so the stale item disappears.
              setApprovals(await fetchApprovals().catch(() => [] as PendingApproval[]));
            }
          }}
          onDeny={async (id) => {
            try {
              await denyCommand(id);
              setApprovals((prev) => prev.filter((a) => a.id !== id));
              showToast("Command denied");
            } catch (err) {
              showToast(`Couldn't deny: ${(err as Error).message}`);
              setApprovals(await fetchApprovals().catch(() => [] as PendingApproval[]));
            }
          }}
        />
        {main}
      </div>
    </div>,
    true,
  );
}
