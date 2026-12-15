import { useEffect, useRef, useState } from "react";
import {
  Check,
  ChevronDown,
  Cloud,
  Copy,
  ExternalLink,
  Folder,
  FolderOpen,
  FolderPlus,
  FolderX,
  Laptop,
} from "lucide-react";
import type { TargetInfo, UserProfile, WorkspaceInfo } from "../api";
import { ConnectGemini } from "../components/ConnectGemini";
import { desktopHost } from "../runtime";

export interface NewConversationPreset {
  target?: string;
  workspace?: string;
}

const TEMPORARY = "scratch";
const NO_HOST_PROJECT = "__default_host_ws";

export function NewConversationView({
  user,
  serverUrl,
  targets,
  preset,
  firstRun,
  localHostId,
  desktopMode,
  onCreateProject,
  onCreateHostProject,
  onRememberSelection,
  onCopy,
  onOpenGemini,
}: {
  user: UserProfile;
  serverUrl: string;
  targets: TargetInfo[];
  preset: NewConversationPreset;
  firstRun: boolean;
  localHostId?: string;
  desktopMode: boolean;
  onCreateProject: (name: string) => Promise<WorkspaceInfo | null>;
  onCreateHostProject: (hostId: string, name: string, path?: string) => Promise<WorkspaceInfo | null>;
  onRememberSelection: (target: string, workspace?: string) => void;
  onCopy: (text: string, label?: string) => void;
  onOpenGemini: () => void;
}) {
  const machines = [...targets].sort((a, b) => Number(b.id === localHostId) - Number(a.id === localHostId));
  const savedWorkspaces = user.last_selection?.workspaces || {};
  const initialTargetId = preset.target || user.last_selection?.target || localHostId || "sandbox";
  const [targetId, setTargetId] = useState(initialTargetId);
  const target = machines.find((t) => t.id === targetId) || machines[0];
  const isCloud = target?.kind !== "host";
  const isLocalHost = !isCloud && desktopMode && target?.id === localHostId;
  const folders = target?.workspaces || [];
  const [workspace, setWorkspace] = useState(preset.workspace || savedWorkspaces[initialTargetId] || "");
  const [task, setTask] = useState("");

  const [openMenu, setOpenMenu] = useState<"machine" | "project" | null>(null);
  const [creatingProject, setCreatingProject] = useState(false);
  const [newProjectName, setNewProjectName] = useState("");
  const [submittingProject, setSubmittingProject] = useState(false);
  const chipsRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (preset.target) {
      setTargetId(preset.target);
      setWorkspace(preset.workspace || user.last_selection?.workspaces?.[preset.target] || "");
    } else if (preset.workspace) {
      setWorkspace(preset.workspace);
    }
  }, [preset]);

  const closeMenu = () => {
    setOpenMenu(null);
    setCreatingProject(false);
    setNewProjectName("");
  };

  useEffect(() => {
    if (!openMenu) return;
    const onMouseDown = (e: MouseEvent) => {
      if (!chipsRef.current?.contains(e.target as Node)) closeMenu();
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") closeMenu();
    };
    document.addEventListener("mousedown", onMouseDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onMouseDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [openMenu]);

  const isValidWorkspace = (val: string) => {
    if (!val) return false;
    if (isCloud) return val === TEMPORARY || folders.some((w) => w.name === val);
    return val === NO_HOST_PROJECT || folders.some((w) => w.path === val);
  };
  const effectiveWorkspace = isValidWorkspace(workspace)
    ? workspace
    : target && isValidWorkspace(savedWorkspaces[target.id] || "")
      ? savedWorkspaces[target.id]
      : "";
  const ws = effectiveWorkspace || (isCloud ? folders[0]?.name || TEMPORARY : folders[0]?.path || NO_HOST_PROJECT);
  const isNoProject = isCloud ? ws === TEMPORARY : ws === NO_HOST_PROJECT;
  const resolvedWs = isCloud ? ws : ws === NO_HOST_PROJECT ? target?.default_workspace || "" : ws;

  const args = [`target="${isCloud ? "sandbox" : target?.name}"`];
  if (resolvedWs) args.push(`workspace="${resolvedWs}"`);
  const init = `init_workspace(${args.join(", ")})`;
  // Without a task, lead with the project and machine so Gemini doesn't title the chat "Workspace initialization".
  const projectName = isNoProject
    ? "No Project"
    : folders.find((w) => w.path === ws || w.name === ws)?.name || ws;
  const projectLabel = isNoProject ? (isCloud ? "a temporary sandbox" : target?.default_workspace || "the default folder") : projectName;
  const machineLabel = (t?: TargetInfo) =>
    !t ? "Cloud sandbox" : t.kind === "sandbox" ? "Cloud sandbox" : t.id === localHostId ? "This computer" : t.name;

  const prompt = task.trim()
    ? `${task.trim()}\n\nUse Tether MCP for this: first call ${init} with a short title.`
    : `Start ${projectLabel} on ${isCloud ? "Cloud sandbox" : target?.name}: call ${init} with a short title using Tether MCP, then ask me what to work on.`;

  const submitNewProject = async () => {
    const trimmed = newProjectName.trim();
    if (!trimmed || submittingProject) return;
    setSubmittingProject(true);
    try {
      const created = isCloud
        ? await onCreateProject(trimmed)
        : target
          ? await onCreateHostProject(target.id, trimmed)
          : null;
      if (created) {
        const val = isCloud ? created.name : created.path;
        setWorkspace(val);
        if (target) onRememberSelection(target.id, val);
        closeMenu();
      }
    } finally {
      setSubmittingProject(false);
    }
  };

  const canCreateProject = isCloud || Boolean(target?.online);
  const rawFirst = (user.name || "").trim().split(/\s+/)[0] || "";
  const firstName = user.email === "owner@localhost" && rawFirst.toLowerCase() === "local" ? "" : rawFirst;

  return (
    <div className="home">
      <div className="home-center">
        <h1 className="home-title">{firstName ? `Welcome back, ${firstName}` : "Welcome back"}</h1>
        {firstRun && (
          <details className="disclosure" open>
            <summary>First time? Add Tether to Gemini</summary>
            <div style={{ marginTop: 12 }}>
              <ConnectGemini user={user} serverUrl={serverUrl} onCopy={onCopy} />
            </div>
          </details>
        )}
      </div>
      <div className="composer-wrap">
        {target?.kind === "host" && !target.online && (
          <div className="small muted">
            {target.name} is offline. Open the Tether desktop app on it before you paste the prompt.
          </div>
        )}
        <form
          className="composer big"
          onSubmit={(e) => {
            e.preventDefault();
            onCopy(prompt, "Prompt copied — paste it into a Gemini chat");
          }}
        >
          <div className="composer-chips" ref={chipsRef}>
            <div className="menu-anchor">
              <button
                type="button"
                className={`chip ${openMenu === "machine" ? "active" : ""}`}
                onClick={() => {
                  setCreatingProject(false);
                  setOpenMenu((cur) => (cur === "machine" ? null : "machine"));
                }}
              >
                {isCloud ? <Cloud size={13} /> : <Laptop size={13} />}
                <span>{machineLabel(target)}</span>
                <ChevronDown size={12} />
              </button>
              {openMenu === "machine" && (
                <div className="menu up picker">
                  <div className="menu-section scroll">
                    {machines.map((t) => (
                      <button
                        type="button"
                        key={t.id}
                        onClick={() => {
                          setTargetId(t.id);
                          setWorkspace(savedWorkspaces[t.id] || "");
                          onRememberSelection(t.id);
                          closeMenu();
                        }}
                      >
                        {t.kind === "sandbox" ? <Cloud size={15} /> : <Laptop size={15} />}
                        <span className="grow ellipsis">
                          {machineLabel(t)}
                          {t.kind === "host" && !t.online && <span className="faint"> (offline)</span>}
                        </span>
                        {target?.id === t.id && <Check size={14} />}
                      </button>
                    ))}
                  </div>
                </div>
              )}
            </div>

            <div className="menu-anchor">
              <button
                type="button"
                className={`chip ${openMenu === "project" ? "active" : ""}`}
                onClick={() => {
                  setCreatingProject(false);
                  setOpenMenu((cur) => (cur === "project" ? null : "project"));
                }}
              >
                {isNoProject ? <FolderX size={13} /> : <Folder size={13} />}
                <span className="ellipsis">{projectName}</span>
                <ChevronDown size={12} />
              </button>
              {openMenu === "project" && (
                <div className="menu up picker">
                  {folders.length > 0 && (
                    <div className="menu-section scroll">
                      {folders.map((w) => {
                        const val = isCloud ? w.name : w.path;
                        return (
                          <button
                            type="button"
                            key={val}
                            title={isCloud ? w.name : w.path}
                            onClick={() => {
                              setWorkspace(val);
                              if (target) onRememberSelection(target.id, val);
                              closeMenu();
                            }}
                          >
                            <Folder size={15} />
                            <span className="grow ellipsis">{w.name}</span>
                            {ws === val && <Check size={14} />}
                          </button>
                        );
                      })}
                    </div>
                  )}
                  {canCreateProject && (
                    <div className="menu-section">
                      {creatingProject ? (
                        <div className="menu-form">
                          <div className="row" style={{ gap: 4 }}>
                            <input
                              autoFocus
                              className="text-input grow"
                              placeholder={isCloud ? "Project name" : "Name or ~/path"}
                              value={newProjectName}
                              disabled={submittingProject}
                              onChange={(e) => setNewProjectName(e.target.value)}
                              onKeyDown={(e) => {
                                if (e.key === "Enter") {
                                  e.preventDefault();
                                  void submitNewProject();
                                } else if (e.key === "Escape") {
                                  e.stopPropagation();
                                  setCreatingProject(false);
                                  setNewProjectName("");
                                }
                              }}
                            />
                            {isLocalHost && (
                              <button
                                type="button"
                                className="icon-btn"
                                title="Browse folder"
                                disabled={submittingProject}
                                onClick={() =>
                                  void desktopHost
                                    .pickDirectory("Select project folder", target?.default_workspace || "")
                                    .then((p) => p && setNewProjectName(p))
                                    .catch(() => {})
                                }
                              >
                                <FolderOpen size={14} />
                              </button>
                            )}
                          </div>
                          <div className="row between">
                            <button
                              type="button"
                              className="btn small ghost"
                              disabled={submittingProject}
                              onClick={() => {
                                setCreatingProject(false);
                                setNewProjectName("");
                              }}
                            >
                              Cancel
                            </button>
                            <button
                              type="button"
                              className="btn small primary"
                              disabled={!newProjectName.trim() || submittingProject}
                              onClick={() => void submitNewProject()}
                            >
                              Create
                            </button>
                          </div>
                        </div>
                      ) : (
                        <button type="button" onClick={() => setCreatingProject(true)}>
                          <FolderPlus size={15} />
                          <span className="grow">New Project</span>
                        </button>
                      )}
                    </div>
                  )}
                  <div className="menu-section">
                    <button
                      type="button"
                      onClick={() => {
                        const val = isCloud ? TEMPORARY : NO_HOST_PROJECT;
                        setWorkspace(val);
                        if (target) onRememberSelection(target.id, val);
                        closeMenu();
                      }}
                    >
                      <FolderX size={15} />
                      <span className="grow">No Project</span>
                      {isNoProject && <Check size={14} />}
                    </button>
                  </div>
                </div>
              )}
            </div>
          </div>
          <div className="composer-box">
            <textarea
              rows={3}
              placeholder="What should Gemini work on?"
              value={task}
              onChange={(e) => setTask(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) e.currentTarget.form?.requestSubmit();
              }}
            />
            <div className="composer-foot">
              <span className="small faint grow">Paste the prompt into a Gemini chat with Tether enabled.</span>
              <button type="button" className="btn small ghost" onClick={onOpenGemini}>
                <ExternalLink size={12} /> Open Gemini
              </button>
              <button type="submit" className="btn small primary">
                <Copy size={12} /> Copy prompt
              </button>
            </div>
          </div>
        </form>
      </div>
    </div>
  );
}
