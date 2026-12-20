import { useEffect, useRef, useState } from "react";
import { RotateCcw } from "lucide-react";
import { ApiError, type FileBaselineMeta } from "../api";

type RevertState = "idle" | "confirm" | "conflict" | "busy";

export function RevertButton({
  path,
  baseline,
  canRevert,
  onRevert,
}: {
  path: string;
  baseline?: FileBaselineMeta;
  canRevert?: boolean;
  onRevert?: (path: string, force?: boolean) => Promise<void>;
}) {
  const [state, setState] = useState<RevertState>("idle");
  const [conflictReason, setConflictReason] = useState("");
  const timerRef = useRef<number | null>(null);

  useEffect(() => {
    if (timerRef.current !== null) {
      window.clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    if (state === "confirm" || state === "conflict") {
      const delay = state === "conflict" ? 10000 : 4000;
      timerRef.current = window.setTimeout(() => {
        setState("idle");
        setConflictReason("");
      }, delay);
    }
    return () => {
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
        timerRef.current = null;
      }
    };
  }, [state]);

  if (!canRevert || !baseline || !onRevert) return null;

  if (baseline.reverted_at) {
    return (
      <span
        className="tag"
        title={
          baseline.linked_path
            ? `Restored ${baseline.linked_path} and deleted ${baseline.path || path}`
            : baseline.existed
              ? "Restored to pre-session content"
              : "Deleted (did not exist before session)"
        }
        onClick={(e) => e.stopPropagation()}
      >
        Reverted
      </span>
    );
  }

  const targetPath = baseline.path || path;

  const handleClick = async (e: React.MouseEvent) => {
    e.stopPropagation();
    if (state === "busy") return;
    if (state === "idle") {
      setConflictReason("");
      setState("confirm");
      return;
    }
    const force = state === "conflict";
    setState("busy");
    try {
      await onRevert(targetPath, force);
      setConflictReason("");
      setState("idle");
    } catch (err) {
      if (!force && err instanceof ApiError && (err.status === 409 || err.conflict)) {
        setConflictReason(err.message || "");
        setState("conflict");
      } else {
        setConflictReason("");
        setState("idle");
      }
    }
  };

  const cls =
    state === "confirm"
      ? "revert-btn confirm"
      : state === "conflict"
        ? "revert-btn conflict"
        : "revert-btn";

  const label =
    state === "busy"
      ? "Reverting…"
      : state === "confirm"
        ? "Confirm?"
        : state === "conflict"
          ? "Changed since — overwrite?"
          : "Revert";

  const baseTitle = baseline.linked_path
    ? `Restore ${baseline.linked_path} and delete ${targetPath}`
    : baseline.existed
      ? `Restore ${targetPath} to its pre-session state`
      : `Delete ${targetPath} (created in this session)`;
  const title = state === "conflict" && conflictReason ? conflictReason : baseTitle;

  return (
    <button
      type="button"
      className={cls}
      title={title}
      disabled={state === "busy"}
      onClick={(e) => void handleClick(e)}
      onBlur={() => {
        if (state === "confirm" || state === "conflict") {
          setConflictReason("");
          setState("idle");
        }
      }}
      onKeyDown={(e) => {
        if (e.key === "Escape" && (state === "confirm" || state === "conflict")) {
          e.stopPropagation();
          setConflictReason("");
          setState("idle");
        }
      }}
    >
      {state === "idle" && <RotateCcw size={12} />}
      <span>{label}</span>
    </button>
  );
}
