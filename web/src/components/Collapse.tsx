import React, { useEffect, useRef, useState } from "react";

export const MOTION_MS = 180;

// Keeps content mounted for the closing animation, then unmounts it.
export function usePresence(open: boolean): boolean {
  const [mounted, setMounted] = useState(open);
  useEffect(() => {
    if (open) {
      setMounted(true);
      return;
    }
    const t = window.setTimeout(() => setMounted(false), MOTION_MS);
    return () => window.clearTimeout(t);
  }, [open]);
  return open || mounted;
}

// Height-animated expander. Content that is open on first render appears without animating.
export function Collapse({ open, children }: { open: boolean; children: React.ReactNode }) {
  const mounted = usePresence(open);
  const firstRender = useRef(true);
  const animate = !firstRender.current;
  useEffect(() => {
    firstRender.current = false;
  }, []);
  if (!mounted) return null;
  return (
    <div className={`collapse ${animate ? "animate" : ""} ${open ? "" : "closing"}`}>
      <div>{children}</div>
    </div>
  );
}
