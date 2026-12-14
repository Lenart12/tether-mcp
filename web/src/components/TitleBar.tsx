import { Minus, PanelLeft, Square, X } from "lucide-react";
import { desktopWindow } from "../runtime";
import { TetherLogo } from "./TetherLogo";

// Window top bar. In the desktop app the window is frameless, so this is also the drag area and holds the window controls.
export function TitleBar({ desktop, onToggleSidebar }: { desktop: boolean; onToggleSidebar?: () => void }) {
  return (
    <header
      className="titlebar"
      onDoubleClick={(e) => {
        if (desktop && !(e.target as HTMLElement).closest("button")) desktopWindow.toggleMaximise();
      }}
    >
      <TetherLogo size={16} />
      {onToggleSidebar && (
        <button className="icon-btn" title="Toggle sidebar" onClick={onToggleSidebar}>
          <PanelLeft size={14} />
        </button>
      )}
      <div className="grow" />
      {desktop && (
        <div className="window-controls">
          <button title="Minimize" onClick={desktopWindow.minimise}>
            <Minus size={14} strokeWidth={1.25} />
          </button>
          <button title="Maximize" onClick={desktopWindow.toggleMaximise}>
            <Square size={10} strokeWidth={1.25} />
          </button>
          <button className="close" title="Close" onClick={desktopWindow.close}>
            <X size={14} strokeWidth={1.25} />
          </button>
        </div>
      )}
    </header>
  );
}
