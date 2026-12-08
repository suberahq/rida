import { useState } from "react";

const KEYWORDS = new Set(
  `select from where and or not in is null as on join left right inner outer full cross group by order having limit offset
  with recursive union all intersect except distinct case when then else end insert into values update set delete returning
  create alter drop table index view materialized concurrently if exists unique primary key foreign references default
  begin commit rollback explain analyze asc desc nulls first last between like ilike any some true false interval
  over partition window filter lateral using natural grant revoke truncate cascade vacuum`
    .split(/\s+/)
    .filter(Boolean),
);

type Token = { kind: "kw" | "str" | "num" | "com" | "param" | "ident" | "text"; text: string };

const TOKEN =
  /(--[^\n]*|\/\*[\s\S]*?\*\/)|('(?:[^']|'')*'?)|("(?:[^"]|"")*"?)|(::)|(:[A-Za-z_][A-Za-z0-9_]*)|(\b\d+(?:\.\d+)?\b)|([A-Za-z_][A-Za-z0-9_$]*)|(\s+|.)/g;

/** Splits SQL into words to color; anything unknown stays plain text. */
function tokens(sql: string): Token[] {
  const out: Token[] = [];
  for (const m of sql.matchAll(TOKEN)) {
    const [t, com, str, quoted, cast, param, num, word] = m;
    if (com) out.push({ kind: "com", text: t });
    else if (str) out.push({ kind: "str", text: t });
    else if (quoted) out.push({ kind: "ident", text: t });
    else if (cast) out.push({ kind: "text", text: t });
    else if (param) out.push({ kind: "param", text: t });
    else if (num) out.push({ kind: "num", text: t });
    else if (word) out.push({ kind: KEYWORDS.has(word.toLowerCase()) ? "kw" : "text", text: t });
    else out.push({ kind: "text", text: t });
  }
  return out;
}

/**
 * SqlCode shows SQL with its keywords, strings, numbers, :parameters and
 * comments colored, and a Copy button. It builds elements, never HTML.
 */
export function SqlCode({ sql, onCopied }: { sql: string; onCopied?: (ok: boolean) => void }) {
  const [copied, setCopied] = useState(false);
  return (
    <div className="sql-code">
      <pre className="m">
        {tokens(sql).map((t, i) =>
          t.kind === "text" ? (
            t.text
          ) : (
            <span key={i} className={`sql-${t.kind}`}>
              {t.text}
            </span>
          ),
        )}
      </pre>
      <button
        className="sql-copy"
        aria-label="Copy SQL"
        title="Copy"
        onClick={() =>
          navigator.clipboard.writeText(sql).then(
            () => {
              setCopied(true);
              setTimeout(() => setCopied(false), 1500);
              onCopied?.(true);
            },
            () => onCopied?.(false),
          )
        }
      >
        {copied ? "Copied" : "Copy"}
      </button>
    </div>
  );
}
