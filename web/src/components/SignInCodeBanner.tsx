import { useEffect, useState } from "react";
import { Copy } from "lucide-react";
import type { LocalAuthCode } from "../runtime";

function useSecondsLeft(authCode: LocalAuthCode | null | undefined): number {
  const [now, setNow] = useState(Date.now());

  useEffect(() => {
    if (!authCode) return;
    setNow(Date.now());
    const t = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(t);
  }, [authCode]);

  if (!authCode) return 0;
  return Math.max(0, Math.round((new Date(authCode.expires_at).getTime() - now) / 1000));
}

export function SignInCodeCard({
  authCode,
  onCopy,
  onDismiss,
  dismissLabel = "Done",
  autoFocusDismiss = false,
}: {
  authCode: LocalAuthCode | null | undefined;
  onCopy: (text: string, label?: string) => void;
  onDismiss?: () => void;
  dismissLabel?: string;
  autoFocusDismiss?: boolean;
}) {
  const secondsLeft = useSecondsLeft(authCode);
  if (!authCode || secondsLeft === 0) return null;

  return (
    <div className="card stack lg">
      <div className="row between">
        <span className="section-title">Sign-in code</span>
        {onDismiss && (
          <button type="button" className="btn small ghost" autoFocus={autoFocusDismiss} onClick={onDismiss}>
            {dismissLabel}
          </button>
        )}
      </div>
      <div className="small muted">Enter this code in your browser to finish signing in.</div>
      <div className="row">
        <span className="pair-code">{authCode.code}</span>
        <button
          type="button"
          className="icon-btn"
          title="Copy code"
          onClick={() => onCopy(authCode.code, "Code copied")}
        >
          <Copy size={14} />
        </button>
        <span className="grow" />
        <span className="small faint">
          Expires in {Math.floor(secondsLeft / 60)}:{String(secondsLeft % 60).padStart(2, "0")}
        </span>
      </div>
    </div>
  );
}

export function SignInCodeModal({
  authCode,
  onCopy,
}: {
  authCode: LocalAuthCode | null | undefined;
  onCopy: (text: string, label?: string) => void;
}) {
  const [closedCode, setClosedCode] = useState<string | null>(null);
  const secondsLeft = useSecondsLeft(authCode);
  const visible = Boolean(authCode && secondsLeft > 0 && authCode.code !== closedCode);

  useEffect(() => {
    if (!authCode) setClosedCode(null);
  }, [authCode]);

  useEffect(() => {
    if (!visible || !authCode) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setClosedCode(authCode.code);
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [visible, authCode]);

  if (!visible || !authCode) return null;

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-label="Sign-in code"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) setClosedCode(authCode.code);
      }}
      style={{
        position: "fixed",
        inset: 0,
        zIndex: 1000,
        display: "grid",
        placeItems: "center",
        padding: 16,
        background: "rgba(0, 0, 0, 0.55)",
        backdropFilter: "blur(2px)",
      }}
    >
      <div style={{ width: "100%", maxWidth: 440 }}>
        <SignInCodeCard
          authCode={authCode}
          onCopy={onCopy}
          onDismiss={() => setClosedCode(authCode.code)}
          dismissLabel="Close"
          autoFocusDismiss
        />
      </div>
    </div>
  );
}
