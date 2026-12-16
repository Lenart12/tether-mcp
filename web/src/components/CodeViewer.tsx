import { type ReactNode, useEffect, useMemo, useRef, useState } from "react";
import type { TokenStream } from "prismjs";

const LANGS: Record<string, string> = {
  ts: "typescript",
  tsx: "tsx",
  js: "javascript",
  mjs: "javascript",
  cjs: "javascript",
  jsx: "jsx",
  go: "go",
  py: "python",
  rs: "rust",
  json: "json",
  yml: "yaml",
  yaml: "yaml",
  sh: "bash",
  bash: "bash",
  md: "markdown",
  css: "css",
  html: "markup",
  xml: "markup",
  svg: "markup",
};

type PrismLib = typeof import("prismjs");
let prism: PrismLib | undefined;
let loading: Promise<PrismLib> | undefined;

// Tokenizes all lines as one text so multi-line comments and strings stay coloured, then splits back per line.
function useHighlight(lines: string[], path = ""): ReactNode[][] | undefined {
  const lang = LANGS[path.split(".").pop()!.toLowerCase()];
  const [lib, setLib] = useState(prism);
  useEffect(() => {
    if (!lang || lib) return;
    if (!loading) {
      // Stops Prism from auto-highlighting the page on load.
      (window as unknown as { Prism: object }).Prism = { manual: true };
      loading = import("../prism").then((m) => (prism = m.default));
    }
    loading.then(setLib);
  }, [lang, lib]);
  return useMemo(() => {
    if (!lib || !lang) return undefined;
    const out: ReactNode[][] = [[]];
    const walk = (t: TokenStream, cls: string): void => {
      if (Array.isArray(t)) return t.forEach((x) => walk(x, cls));
      if (typeof t !== "string") {
        return walk(t.content, [t.type, t.alias ?? []].flat().map((c) => `tok-${c}`).join(" "));
      }
      t.split("\n").forEach((part, i) => {
        if (i) out.push([]);
        const line = out[out.length - 1];
        if (part) line.push(cls ? <span key={line.length} className={cls}>{part}</span> : part);
      });
    };
    walk(lib.tokenize(lines.join("\n"), lib.languages[lang]), "");
    return out;
  }, [lib, lang, lines]);
}

type DiffRow = { kind: "add" | "del" | "ctx" | "gap" | "edit"; num?: number; text: string };

export function parseDiff(text: string): DiffRow[] {
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  const rows: DiffRow[] = [];
  let oldNum = 1;
  let newNum = 1;
  let nextNew = 1;
  let edits = 0;
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    // Edits to the same file are concatenated, each with its own header.
    if (line.startsWith("--- ") && lines[i + 1]?.startsWith("+++ ")) {
      i++;
      oldNum = newNum = nextNew = 1;
      rows.push({ kind: "edit", text: `Edit ${++edits}` });
      continue;
    }
    const hunk = line.match(/^@@ -(\d+)(?:,\d+)? \+(\d+)/);
    if (hunk) {
      oldNum = Number(hunk[1]);
      newNum = Number(hunk[2]);
      const hidden = newNum - nextNew;
      if (hidden > 0) rows.push({ kind: "gap", text: `${hidden} unchanged line${hidden === 1 ? "" : "s"}` });
      continue;
    }
    if (line.startsWith("+")) rows.push({ kind: "add", num: newNum++, text: line.slice(1) });
    else if (line.startsWith("-")) rows.push({ kind: "del", num: oldNum++, text: line.slice(1) });
    else if (line.startsWith(" ")) {
      rows.push({ kind: "ctx", num: newNum++, text: line.slice(1) });
      oldNum++;
    } else if (line.startsWith("... [TRUNCATED")) {
      // ponytail: line numbers after the cut continue from before it; the tail has no hunk header to resync from.
      rows.push({ kind: "gap", text: "Diff truncated" });
    }
    nextNew = newNum;
  }
  return edits > 1 ? rows : rows.filter((r) => r.kind !== "edit");
}

export function DiffCodeViewer({ text, path }: { text: string; path?: string }) {
  const rows = useMemo(() => parseDiff(text), [text]);
  const code = useMemo(() => rows.filter((r) => r.kind !== "gap" && r.kind !== "edit").map((r) => r.text), [rows]);
  const hl = useHighlight(code, path);
  let n = 0;
  return (
    <div className="code-view">
      {rows.map((row, i) =>
        row.kind === "gap" || row.kind === "edit" ? (
          <div key={i} className={`code-${row.kind}`}>
            {row.text}
          </div>
        ) : (
          <div key={i} className={`code-line ${row.kind}`}>
            <span className="line-num">{row.num}</span>
            <span className="line-content">{hl?.[n++] ?? (row.text || " ")}</span>
          </div>
        )
      )}
    </div>
  );
}

export function PlainCodeViewer({ text, path, lines: range }: { text: string; path?: string; lines?: [number, number] }) {
  const lines = useMemo(() => text.replace(/\r\n/g, "\n").split("\n"), [text]);
  const hl = useHighlight(lines, path);
  const first = useRef<HTMLDivElement>(null);
  // Scrolls only the viewer's container; scrollIntoView would also shift the surrounding layout.
  useEffect(() => {
    const el = first.current;
    const box = el?.parentElement?.parentElement;
    if (el && box) box.scrollTop += el.getBoundingClientRect().top - box.getBoundingClientRect().top;
  }, [range, text]);
  return (
    <div className="code-view">
      {lines.map((line, i) => (
        <div
          key={i}
          ref={range && i + 1 === range[0] ? first : undefined}
          className={`code-line ${range && i + 1 >= range[0] && i + 1 <= range[1] ? "hl" : ""}`}
        >
          <span className="line-num">{i + 1}</span>
          <span className="line-content">{hl?.[i] ?? (line || " ")}</span>
        </div>
      ))}
    </div>
  );
}
