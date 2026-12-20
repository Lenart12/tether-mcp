import { useEffect, useRef, useState } from "react";
import { CheckCircle2, Circle, CircleSlash2 } from "lucide-react";
import type { PlanStep } from "../api";

export function isPlanFinished(steps: PlanStep[]): boolean {
  return steps.length > 0 && steps.every((s) => s.status === "done" || s.status === "skipped");
}

// Auto-opens while the latest plan is active, auto-hides the moment it finishes,
// and lets the user toggle it open/closed at any time via the steps button.
export function usePlanBoxOpen(steps: PlanStep[] | undefined, isLatestPlan: boolean): [boolean, () => void] {
  const finished = steps ? isPlanFinished(steps) : false;
  const [override, setOverride] = useState<boolean | null>(null);
  const prevFinished = useRef(finished);
  const prevLatest = useRef(isLatestPlan);

  useEffect(() => {
    if ((!prevFinished.current && finished) || (prevLatest.current && !isLatestPlan)) {
      setOverride(null);
    }
    prevFinished.current = finished;
    prevLatest.current = isLatestPlan;
  }, [finished, isLatestPlan]);

  const open = override !== null ? override : isLatestPlan && !finished;
  const toggle = () => setOverride(!open);
  return [open, toggle];
}

export function PlanProgressRing({ done, total }: { done: number; total: number }) {
  const ratio = total > 0 ? Math.min(1, Math.max(0, done / total)) : 0;
  const r = 5;
  const c = 2 * Math.PI * r;
  return (
    <svg className="plan-progress-ring" width="14" height="14" viewBox="0 0 14 14" aria-hidden="true">
      <circle cx="7" cy="7" r={r} fill="none" stroke="currentColor" strokeOpacity="0.24" strokeWidth="1.6" />
      {ratio > 0 && (
        <circle
          cx="7"
          cy="7"
          r={r}
          fill="none"
          stroke="currentColor"
          strokeWidth="1.6"
          strokeDasharray={c}
          strokeDashoffset={c * (1 - ratio)}
          strokeLinecap="round"
          transform="rotate(-90 7 7)"
        />
      )}
    </svg>
  );
}

export function PlanStepsToggle({
  steps,
  open,
  onToggle,
}: {
  steps: PlanStep[];
  open: boolean;
  onToggle: () => void;
}) {
  const doneCount = steps.filter((s) => s.status === "done").length;
  return (
    <button
      type="button"
      className="plan-steps-trigger"
      aria-expanded={open}
      title={open ? "Hide plan steps" : "Show plan steps"}
      onClick={onToggle}
    >
      <PlanProgressRing done={doneCount} total={steps.length} />
      <span>
        {doneCount}/{steps.length} steps
      </span>
    </button>
  );
}

export function PlanChecklist({ steps }: { steps: PlanStep[] }) {
  return (
    <div className="plan-list">
      {steps.map((step, i) => (
        <div
          key={i}
          className={`plan-step-row ${step.status === "in_progress" ? "in-progress" : step.status === "skipped" ? "skipped" : ""}`}
        >
          <span className="plan-step-icon">
            {step.status === "done" ? (
              <CheckCircle2 size={14} className="plan-icon-done" />
            ) : step.status === "in_progress" ? (
              <span className="cube-spinner plan-spinner" aria-hidden="true">
                <i />
                <i />
                <i />
                <i />
              </span>
            ) : step.status === "skipped" ? (
              <CircleSlash2 size={14} className="plan-icon-skipped" />
            ) : (
              <Circle size={14} className="plan-icon-pending" />
            )}
          </span>
          <span className="ellipsis" title={step.title}>
            {step.title}
          </span>
        </div>
      ))}
    </div>
  );
}
