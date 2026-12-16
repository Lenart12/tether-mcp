import { useState } from "react";
import {
  ChevronRight,
  Cloud,
  Download,
  Folder,
  FolderPlus,
  Laptop,
  MessageSquarePlus,
  Plus,
  Trash2,
  X,
} from "lucide-react";
import type { SessionInfo, TargetInfo, WorkspaceFileEntry, WorkspaceInfo } from "../api";
import { FileIcon } from "../components/FileIcon";
import { pickProjectFolder } from "../runtime";
import { formatBytes, formatRelTime, sessionDisplayName } from "../utils/format";

export function WorkspacesView({
  workspaces,
  targets,
  localHostId,
  desktopMode,
  standalone,
  selectedWs,
  wsPath,
  wsEntries,
  wsLoading,
  onNavigate,
  onCreate,
  onCreateHostProject,
  onRemoveHostProject,
  onDelete,
  onStartConversation,
  onDownloadFile,
  sessions,
  onSelectSession,
}: {
  workspaces: WorkspaceInfo[];
  targets: TargetInfo[];
  localHostId?: string;
  desktopMode: boolean;
  standalone?: boolean;
  selectedWs: string | null;
  wsPath: string;
  wsEntries: WorkspaceFileEntry[];
  wsLoading: boolean;
  onNavigate: (name: string | null, subPath?: string) => void;
  onCreate: (name: string) => Promise<WorkspaceInfo | null>;
  onCreateHostProject: (hostId: string, name: string, path?: string) => Promise<WorkspaceInfo | null>;
  onRemoveHostProject: (hostId: string, path: string, name: string) => void;
  onDelete: (name: string) => void;
  onStartConversation: (target: string, workspace?: string) => void;
  onDownloadFile: (workspace: string, relPath: string) => void;
  sessions: SessionInfo[];
  onSelectSession: (id: string) => void;
}) {
  const [creatingCloud, setCreatingCloud] = useState(false);
  const [newCloudName, setNewCloudName] = useState("");
  const [submittingCloud, setSubmittingCloud] = useState(false);

  const [creatingHostId, setCreatingHostId] = useState<string | null>(null);
  const [hostProjInput, setHostProjInput] = useState("");
  const [submittingHost, setSubmittingHost] = useState(false);

  const hostTargets = targets
    .filter((t) => t.kind === "host")
    .sort((a, b) => Number(b.id === localHostId) - Number(a.id === localHostId));

  const submitCloudCreate = async (e: React.FormEvent) => {
    e.preventDefault();
    const trimmed = newCloudName.trim();
    if (!trimmed || submittingCloud) return;
    setSubmittingCloud(true);
    try {
      const created = await onCreate(trimmed);
      if (created) {
        setNewCloudName("");
        setCreatingCloud(false);
      }
    } finally {
      setSubmittingCloud(false);
    }
  };

  const submitHostCreate = async (e: React.FormEvent, hostId: string) => {
    e.preventDefault();
    const trimmed = hostProjInput.trim();
    if (!trimmed || submittingHost) return;
    setSubmittingHost(true);
    try {
      const created = await onCreateHostProject(hostId, trimmed);
      if (created) {
        setHostProjInput("");
        setCreatingHostId(null);
      }
    } finally {
      setSubmittingHost(false);
    }
  };

  const newFromFolder = async (host: TargetInfo) => {
    if (submittingHost) return;
    const picked = await pickProjectFolder(host.default_workspace || "", host.os).catch(() => "");
    if (!picked) return;
    setSubmittingHost(true);
    try {
      const created = await onCreateHostProject(host.id, "", picked);
      if (created) onStartConversation(host.id, created.path);
    } finally {
      setSubmittingHost(false);
    }
  };

  if (!selectedWs) {
    return (
      <div className="page">
        <div className="page-inner">
          <div className="page-header">
            <div>
              <h1>Projects</h1>
              <p>
                {standalone
                  ? "Local project directories on this computer."
                  : "Cloud sandbox folders and local project directories on your paired computers."}
              </p>
            </div>
          </div>

          {!standalone && (
          <section className="section">
            <div className="row between">
              <div className="row">
                <Cloud size={15} className="faint" />
                <span className="section-title">Cloud sandbox</span>
              </div>
              {!creatingCloud && (
                <button className="btn small" onClick={() => setCreatingCloud(true)}>
                  <Plus size={12} /> New project
                </button>
              )}
            </div>
            {creatingCloud && (
              <form className="card stack" onSubmit={(e) => void submitCloudCreate(e)}>
                <div className="row between">
                  <span className="section-title">New cloud project</span>
                  <button
                    type="button"
                    className="btn small ghost"
                    disabled={submittingCloud}
                    onClick={() => {
                      setCreatingCloud(false);
                      setNewCloudName("");
                    }}
                  >
                    Cancel
                  </button>
                </div>
                <div className="row">
                  <input
                    autoFocus
                    className="text-input grow"
                    placeholder="my-project"
                    value={newCloudName}
                    disabled={submittingCloud}
                    onChange={(e) => setNewCloudName(e.target.value)}
                    onKeyDown={(e) => {
                      if (e.key === "Escape") {
                        setCreatingCloud(false);
                        setNewCloudName("");
                      }
                    }}
                  />
                  <button type="submit" className="btn primary" disabled={!newCloudName.trim() || submittingCloud}>
                    <FolderPlus size={14} /> Create
                  </button>
                </div>
                <div className="hint" style={{ marginTop: 0 }}>
                  Letters, numbers, hyphens, underscores, or dots.
                </div>
              </form>
            )}
            {workspaces.length === 0 ? (
              <div className="empty-state stack" style={{ alignItems: "center" }}>
                <span>No cloud projects yet.</span>
                <span className="small faint">Create a project here or start a conversation in the cloud sandbox.</span>
                <div className="row">
                  <button className="btn small primary" onClick={() => setCreatingCloud(true)}>
                    <FolderPlus size={12} /> New project
                  </button>
                  <button className="btn small" onClick={() => onStartConversation("sandbox")}>
                    <MessageSquarePlus size={12} /> New conversation
                  </button>
                </div>
              </div>
            ) : (
              <div className="list">
                {workspaces.map((w) => (
                  <button key={w.name} className="list-row" onClick={() => onNavigate(w.name, "")}>
                    <Folder size={16} className="faint" />
                    <span className="grow ellipsis">{w.name}</span>
                    <span className="small faint">
                      {w.file_count ?? 0} items · {formatRelTime(w.updated_at)}
                    </span>
                    <ChevronRight size={14} className="faint" />
                  </button>
                ))}
              </div>
            )}
          </section>
          )}

          {hostTargets.map((host) => {
            const hostWorkspaces = host.workspaces || [];
            const isLocal = desktopMode && host.id === localHostId;
            const isAdding = creatingHostId === host.id;
            return (
              <section key={host.id} className="section">
                <div className="row between">
                  <div className="row">
                    <Laptop size={15} className="faint" />
                    <span className="section-title">{host.name}</span>
                    {host.id === localHostId && <span className="tag">This computer</span>}
                    <span className="row small muted">
                      <span className={`dot ${host.online ? "green" : ""}`} />
                      {host.online ? "Online" : "Offline"}
                    </span>
                  </div>
                  {host.online && !isAdding && (
                    <button
                      className="btn small"
                      disabled={submittingHost}
                      onClick={() => {
                        if (isLocal) {
                          void newFromFolder(host);
                          return;
                        }
                        setCreatingHostId(host.id);
                        setHostProjInput("");
                      }}
                    >
                      <Plus size={12} /> {submittingHost && isLocal ? "Adding…" : "New project"}
                    </button>
                  )}
                </div>

                {isAdding && (
                  <form className="card stack" onSubmit={(e) => void submitHostCreate(e, host.id)}>
                    <div className="row between">
                      <span className="section-title">New project on {host.name}</span>
                      <button
                        type="button"
                        className="btn small ghost"
                        disabled={submittingHost}
                        onClick={() => {
                          setCreatingHostId(null);
                          setHostProjInput("");
                        }}
                      >
                        Cancel
                      </button>
                    </div>
                    <div className="row">
                      <input
                        autoFocus
                        className="text-input grow"
                        placeholder="Project name or folder path"
                        value={hostProjInput}
                        disabled={submittingHost}
                        onChange={(e) => setHostProjInput(e.target.value)}
                        onKeyDown={(e) => {
                          if (e.key === "Escape") {
                            setCreatingHostId(null);
                            setHostProjInput("");
                          }
                        }}
                      />
                      <button type="submit" className="btn primary" disabled={!hostProjInput.trim() || submittingHost}>
                        <FolderPlus size={14} /> Create
                      </button>
                    </div>
                    <div className="hint" style={{ marginTop: 0 }}>
                      A plain name creates a folder in {host.default_workspace}. A path (e.g. ~/src/my-project) uses
                      that folder, creating it if needed.
                    </div>
                  </form>
                )}

                {hostWorkspaces.length === 0 ? (
                  <div className="empty-state">
                    No projects on {host.name} yet. Create a project to get started.
                  </div>
                ) : (
                  <div className="list">
                    {hostWorkspaces.map((w) => (
                      <div key={w.path} className="list-row">
                        <Folder size={16} className="faint" />
                        <div className="grow" style={{ minWidth: 0 }}>
                          <div className="row" style={{ gap: 6 }}>
                            <span className="ellipsis">{w.name}</span>
                            {w.scanned && (
                              <span
                                className="tag"
                                title="Found in a shared folder because it looks like a project. Only projects you added can be removed from this list."
                              >
                                Detected
                              </span>
                            )}
                          </div>
                          <div className="small faint ellipsis" title={w.path}>
                            {w.path}
                          </div>
                        </div>
                        <button
                          className="icon-btn"
                          title="New conversation in this project"
                          onClick={() => onStartConversation(host.id, w.path)}
                        >
                          <MessageSquarePlus size={14} />
                        </button>
                        {host.online && !w.scanned && (
                          <button
                            className="icon-btn"
                            title="Remove from projects list"
                            onClick={() => onRemoveHostProject(host.id, w.path, w.name)}
                          >
                            <X size={14} />
                          </button>
                        )}
                      </div>
                    ))}
                  </div>
                )}
              </section>
            );
          })}
        </div>
      </div>
    );
  }

  const crumbs = wsPath.split("/").filter(Boolean);
  const usedIn = sessions.filter((x) => x.target_kind === "sandbox" && x.workspace_name === selectedWs);

  return (
    <div className="page">
      <div className="page-inner">
        <div className="page-header">
          <div className="row wrap" style={{ fontSize: 16 }}>
            <button className="link-btn" onClick={() => onNavigate(null)}>
              Projects
            </button>
            <ChevronRight size={14} className="faint" />
            {crumbs.length === 0 ? (
              <span style={{ fontWeight: 600 }}>{selectedWs}</span>
            ) : (
              <button className="link-btn" onClick={() => onNavigate(selectedWs, "")}>
                {selectedWs}
              </button>
            )}
            {crumbs.map((c, i) => (
              <span key={i} className="row">
                <ChevronRight size={14} className="faint" />
                {i === crumbs.length - 1 ? (
                  <span style={{ fontWeight: 600 }}>{c}</span>
                ) : (
                  <button className="link-btn" onClick={() => onNavigate(selectedWs, crumbs.slice(0, i + 1).join("/"))}>
                    {c}
                  </button>
                )}
              </span>
            ))}
          </div>
          <div className="row">
            <button className="btn small" title="Download everything as a zip" onClick={() => onDownloadFile(selectedWs, "")}>
              <Download size={12} /> Download
            </button>
            <button className="btn small" onClick={() => onStartConversation("sandbox", selectedWs)}>
              <MessageSquarePlus size={12} /> New conversation
            </button>
            <button className="btn small danger" onClick={() => onDelete(selectedWs)}>
              <Trash2 size={12} /> Delete
            </button>
          </div>
        </div>

        {usedIn.length > 0 && (
          <div className="row wrap small muted">
            Used in
            {usedIn.map((x) => (
              <button key={x.id} className="code-pill" onClick={() => onSelectSession(x.id)}>
                {sessionDisplayName(x)}
              </button>
            ))}
          </div>
        )}

        {wsLoading ? (
          <div className="faint">Loading…</div>
        ) : wsEntries.length === 0 ? (
          <div className="empty-state">This folder is empty.</div>
        ) : (
          <div className="list">
            {wsEntries.map((ent) =>
              ent.is_dir ? (
                <button key={ent.path} className="list-row" onClick={() => onNavigate(selectedWs, ent.path)}>
                  <Folder size={15} className="faint" />
                  <span className="grow ellipsis">{ent.name}</span>
                  <ChevronRight size={14} className="faint" />
                </button>
              ) : (
                <div key={ent.path} className="list-row">
                  <FileIcon path={ent.name} />
                  <span className="grow ellipsis">{ent.name}</span>
                  <span className="small faint">{formatBytes(ent.size)}</span>
                  <button className="icon-btn" title="Download" onClick={() => onDownloadFile(selectedWs, ent.path)}>
                    <Download size={14} />
                  </button>
                </div>
              )
            )}
          </div>
        )}
      </div>
    </div>
  );
}
