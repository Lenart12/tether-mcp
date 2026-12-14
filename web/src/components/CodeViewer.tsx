export function DiffCodeViewer({ text }: { text: string }) {
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  return (
    <div className="code-view">
      {lines.map((line, i) => {
        let cls = "code-line";
        if (line.startsWith("+") && !line.startsWith("+++")) cls += " add";
        else if (line.startsWith("-") && !line.startsWith("---")) cls += " del";
        else if (line.startsWith("@@")) cls += " hunk";
        return (
          <div key={i} className={cls}>
            <span className="line-num">{i + 1}</span>
            <span className="line-content">{line || " "}</span>
          </div>
        );
      })}
    </div>
  );
}

export function PlainCodeViewer({ text }: { text: string }) {
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  return (
    <div className="code-view">
      {lines.map((line, i) => (
        <div key={i} className="code-line">
          <span className="line-num">{i + 1}</span>
          <span className="line-content">{line || " "}</span>
        </div>
      ))}
    </div>
  );
}
