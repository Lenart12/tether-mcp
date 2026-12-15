import { baseName } from "../utils/format";

const FILE_ICONS: Record<string, string> = {
  dockerfile: "docker",
  "go.mod": "go-mod",
  "go.sum": "go-mod",
  ".gitignore": "git",
  ts: "typescript",
  tsx: "react_ts",
  js: "javascript",
  mjs: "javascript",
  cjs: "javascript",
  jsx: "react",
  go: "go",
  py: "python",
  rs: "rust",
  json: "json",
  md: "markdown",
  css: "css",
  scss: "sass",
  html: "html",
  yml: "yaml",
  yaml: "yaml",
  sh: "console",
  bash: "console",
  sql: "database",
  lock: "lock",
  txt: "document",
  png: "image",
  jpg: "image",
  jpeg: "image",
  gif: "image",
  webp: "image",
  svg: "svg",
  c: "c",
  h: "c",
  cpp: "cpp",
  hpp: "cpp",
  java: "java",
  toml: "settings",
  ini: "settings",
  conf: "settings",
  env: "settings",
  xml: "xml",
  lua: "lua",
  vue: "vue",
  nix: "nix",
};

export function FileIcon({ path }: { path: string }) {
  const name = baseName(path).toLowerCase();
  const icon = FILE_ICONS[name] || FILE_ICONS[name.split(".").pop()!] || "file";
  return <img className="file-icon" src={`/file-icons/${icon}.svg`} alt="" />;
}

export function FileLabel({ path }: { path: string }) {
  const dir = path.slice(0, Math.max(0, path.lastIndexOf("/")));
  return (
    <>
      <FileIcon path={path} />
      <span className="file-label-name ellipsis">{baseName(path)}</span>
      <span className="grow ellipsis faint">{dir}</span>
    </>
  );
}
