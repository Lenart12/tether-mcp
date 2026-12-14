import { Copy, Download, FileCode2, FileDiff, X } from "lucide-react";
import type { DiffFile, SplitTab } from "../types/ui";
import { baseName } from "../utils/format";
import { DiffCodeViewer, PlainCodeViewer } from "./CodeViewer";

export function SplitPane({
  tabs,
  activeTab,
  closing,
  changedFiles,
  workspaceName,
  onSelectTab,
  onCloseTab,
  onOpenDiff,
  onCopy,
  onDownloadFile,
}: {
  tabs: SplitTab[];
  activeTab: SplitTab;
  closing: boolean;
  changedFiles: DiffFile[];
  workspaceName?: string;
  onSelectTab: (id: string) => void;
  onCloseTab: (id: string) => void;
  onOpenDiff: (df: DiffFile) => void;
  onCopy: (text: string, label?: string) => void;
  onDownloadFile: (workspace: string, relPath: string) => void;
}) {
  return (
    <aside className={`split-pane ${closing ? "closing" : ""}`}>
      <div className="split-tabs">
        {tabs.map((tab) => (
          <div key={tab.id} className={`split-tab ${tab.id === activeTab.id ? "active" : ""}`}>
            <button onClick={() => onSelectTab(tab.id)} title={tab.path}>
              {tab.kind === "file" ? <FileCode2 size={13} /> : <FileDiff size={13} />}
              {tab.title}
            </button>
            <button onClick={() => onCloseTab(tab.id)} title="Close">
              <X size={12} />
            </button>
          </div>
        ))}
      </div>

      {activeTab.kind === "review" ? (
        <div className="split-body">
          {changedFiles.map((df) => (
            <button key={df.path} className="list-row" onClick={() => onOpenDiff(df)}>
              <span className="grow small ellipsis" title={df.path}>
                {baseName(df.path)}
              </span>
              <span className="diff-add">+{df.added}</span>
              <span className="diff-del">-{df.removed}</span>
            </button>
          ))}
        </div>
      ) : (
        <>
          <div className="split-sub">
            <span className="grow ellipsis muted" title={activeTab.path}>
              {activeTab.path}
            </span>
            <button className="icon-btn" title="Copy path" onClick={() => onCopy(activeTab.path!, "Path copied")}>
              <Copy size={13} />
            </button>
            {workspaceName && (
              <button
                className="icon-btn"
                title="Download"
                onClick={() => onDownloadFile(workspaceName, activeTab.path!)}
              >
                <Download size={13} />
              </button>
            )}
          </div>
          <div className="split-body">
            {activeTab.loading ? (
              <div className="faint" style={{ padding: 16 }}>
                Loading…
              </div>
            ) : activeTab.kind === "diff" ? (
              <DiffCodeViewer text={activeTab.diffText || ""} />
            ) : (
              <PlainCodeViewer text={activeTab.content || ""} />
            )}
          </div>
        </>
      )}
    </aside>
  );
}
