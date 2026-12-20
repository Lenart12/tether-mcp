import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { ChevronRight, Copy, Download, FileDiff, PanelRightClose, Send, Square, SquareTerminal, X } from "lucide-react";
import type { FileBaselineMeta, TaskInfo } from "../api";
import type { DiffFile, SplitTab } from "../types/ui";
import { findBaseline, taskDotClass } from "../utils/format";
import { DiffCodeViewer, PlainCodeViewer } from "./CodeViewer";
import { Collapse } from "./Collapse";
import { FileIcon, FileLabel } from "./FileIcon";
import { RevertButton } from "./RevertButton";

export function SplitPane({
  tabs,
  activeTab,
  closing,
  changedFiles,
  tasks,
  workspaceName,
  workspacePath,
  onSelectTab,
  onCloseTab,
  onClosePane,
  onCopy,
  onDownloadFile,
  onSendTaskInput,
  onStopTask,
  baselines,
  canRevert,
  onRevertFile,
}: {
  tabs: SplitTab[];
  activeTab: SplitTab;
  closing: boolean;
  changedFiles: DiffFile[];
  tasks: TaskInfo[];
  workspaceName?: string;
  workspacePath?: string;
  onSelectTab: (id: string) => void;
  onCloseTab: (id: string) => void;
  onClosePane: () => void;
  onCopy: (text: string, label?: string) => void;
  onDownloadFile: (workspace: string, relPath: string) => void;
  onSendTaskInput: (taskId: string, input: string) => Promise<void>;
  onStopTask: (taskId: string) => void;
  baselines?: FileBaselineMeta[];
  canRevert?: boolean;
  onRevertFile?: (path: string, force?: boolean) => Promise<void>;
}) {
  useEffect(() => {
    if (activeTab.taskId) document.getElementById(`task-${activeTab.taskId}`)?.scrollIntoView({ block: "nearest" });
  }, [activeTab]);

  return (
    <aside className={`split-pane ${closing ? "closing" : ""}`}>
      <div className="split-tabs-bar">
        <div className="split-tabs">
          {tabs.map((tab) => (
            <div key={tab.id} className={`split-tab ${tab.id === activeTab.id ? "active" : ""}`}>
              <button onClick={() => onSelectTab(tab.id)} title={tab.path}>
                {tab.kind === "tasks" ? (
                  <SquareTerminal size={13} />
                ) : tab.kind === "review" ? (
                  <FileDiff size={13} />
                ) : (
                  <FileIcon path={tab.path!} />
                )}
                {tab.title}
              </button>
              <button onClick={() => onCloseTab(tab.id)} title="Close">
                <X size={12} />
              </button>
            </div>
          ))}
        </div>
        <button className="icon-btn" onClick={onClosePane} title="Close side pane">
          <PanelRightClose size={14} />
        </button>
      </div>

      {activeTab.kind === "tasks" ? (
        <div className="split-body">
          <div className="task-list">
            {tasks.length === 0 && <div className="faint">No background tasks yet.</div>}
            {tasks.map((task) => (
              <TaskTerminal key={task.id} task={task} onSendInput={onSendTaskInput} onStop={onStopTask} />
            ))}
          </div>
        </div>
      ) : activeTab.kind === "review" ? (
        <div className="split-body">
          {changedFiles.map((df) => (
            <ReviewFile
              key={df.path}
              file={df}
              baseline={findBaseline(baselines, df.path, workspacePath)}
              canRevert={canRevert}
              onRevertFile={onRevertFile}
            />
          ))}
        </div>
      ) : (
        <>
          <div className="split-sub">
            <span className="grow ellipsis muted" title={activeTab.path}>
              {activeTab.path}
            </span>
            {activeTab.note && <span className="faint">{activeTab.note}</span>}
            {activeTab.kind === "diff" && activeTab.path && (
              <RevertButton
                path={activeTab.path}
                baseline={findBaseline(baselines, activeTab.path, workspacePath)}
                canRevert={canRevert}
                onRevert={onRevertFile}
              />
            )}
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
              <DiffCodeViewer text={activeTab.diffText || ""} path={activeTab.path} />
            ) : (
              <PlainCodeViewer text={activeTab.content || ""} path={activeTab.path} lines={activeTab.lines} />
            )}
          </div>
        </>
      )}
    </aside>
  );
}

function ReviewFile({
  file,
  baseline,
  canRevert,
  onRevertFile,
}: {
  file: DiffFile;
  baseline?: FileBaselineMeta;
  canRevert?: boolean;
  onRevertFile?: (path: string, force?: boolean) => Promise<void>;
}) {
  const [open, setOpen] = useState(true);
  return (
    <div className="review-file">
      <div className="review-file-head" onClick={() => setOpen((v) => !v)}>
        <button type="button" className="review-file-toggle" title={file.path} aria-expanded={open}>
          <FileLabel path={file.path} />
          <span className="diff-add">+{file.added}</span>
          <span className="diff-del">-{file.removed}</span>
        </button>
        <RevertButton path={file.path} baseline={baseline} canRevert={canRevert} onRevert={onRevertFile} />
        <ChevronRight size={14} className={`chev muted ${open ? "open" : ""}`} />
      </div>
      <Collapse open={open}>
        <DiffCodeViewer text={file.diffText} path={file.path} />
      </Collapse>
    </div>
  );
}

function TaskTerminal({
  task,
  onSendInput,
  onStop,
}: {
  task: TaskInfo;
  onSendInput: (taskId: string, input: string) => Promise<void>;
  onStop: (taskId: string) => void;
}) {
  const [input, setInput] = useState("");
  const bodyRef = useRef<HTMLPreElement>(null);
  const stickToBottom = useRef(true);

  useLayoutEffect(() => {
    const el = bodyRef.current;
    if (el && stickToBottom.current) el.scrollTop = el.scrollHeight;
  }, [task.stdout, task.stderr]);

  const submit = async () => {
    if (!input) return;
    try {
      await onSendInput(task.id, input);
      setInput("");
    } catch {
      // Parent shows the error.
    }
  };

  return (
    <div id={`task-${task.id}`} className="term">
      <div className="term-head">
        <span
          className={taskDotClass(task)}
          title={
            task.state === "exited" || task.state === "failed" ? `Exited with code ${task.exit_code ?? 0}` : task.state
          }
        />
        <span className="grow" title={task.command}>
          {task.command}
        </span>
        {task.state === "running" ? (
          <button className="btn small ghost" onClick={() => onStop(task.id)}>
            <Square size={10} /> Stop
          </button>
        ) : task.state === "stopped" ? (
          <span className="term-muted">Stopped</span>
        ) : (
          !!task.exit_code && <span className="tool-error">Exit code {task.exit_code}</span>
        )}
      </div>
      {(task.stdout || task.stderr) && (
        <pre
          className="term-body"
          ref={bodyRef}
          onScroll={(e) => {
            const el = e.currentTarget;
            stickToBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
          }}
        >
          {task.stdout}
          {task.stderr ? `\n${task.stderr}` : ""}
        </pre>
      )}
      {task.state === "running" && (
        <form
          className="term-input"
          onSubmit={(e) => {
            e.preventDefault();
            void submit();
          }}
        >
          <input placeholder="Send input…" value={input} onChange={(e) => setInput(e.target.value)} />
          <button className="icon-btn" type="submit" title="Send">
            <Send size={13} />
          </button>
        </form>
      )}
    </div>
  );
}
