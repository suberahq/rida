/**
 * The statements of sql, without comments: split at semicolons outside
 * quotes, dollar quotes and comments.
 */
export function statements(sql: string): string[] {
  const out: string[] = [];
  let cur = "";
  for (let i = 0; i < sql.length;) {
    const ch = sql[i];
    if (ch === "-" && sql[i + 1] === "-") {
      while (i < sql.length && sql[i] !== "\n") i++;
      cur += " ";
      continue;
    }
    if (ch === "/" && sql[i + 1] === "*") {
      let depth = 0;
      while (i < sql.length) {
        if (sql.startsWith("/*", i)) {
          depth++;
          i += 2;
        } else if (sql.startsWith("*/", i)) {
          depth--;
          i += 2;
          if (depth === 0) break;
        } else i++;
      }
      cur += " ";
      continue;
    }
    if (ch === "'" || ch === '"') {
      let j = i + 1;
      while (j < sql.length) {
        if (sql[j] === ch) {
          if (sql[j + 1] === ch) {
            j += 2;
            continue;
          }
          break;
        }
        j++;
      }
      cur += sql.slice(i, j + 1);
      i = j + 1;
      continue;
    }
    if (ch === "$") {
      const tag = /^\$[A-Za-z_]*\$/.exec(sql.slice(i))?.[0];
      if (tag) {
        const end = sql.indexOf(tag, i + tag.length);
        const j = end < 0 ? sql.length : end + tag.length;
        cur += sql.slice(i, j);
        i = j;
        continue;
      }
    }
    if (ch === ";") {
      if (cur.trim()) out.push(cur.trim());
      cur = "";
      i++;
      continue;
    }
    cur += ch;
    i++;
  }
  if (cur.trim()) out.push(cur.trim());
  return out;
}

const VERBS = new Set(["create", "alter", "drop", "reindex", "comment", "grant", "revoke"]);

/** Whether sql is one statement that changes the schema, which Rida can review before it runs. */
export function isSchemaChange(sql: string): boolean {
  const list = statements(sql);
  if (list.length !== 1) return false;
  const word = /^\s*([A-Za-z]+)/.exec(list[0])?.[1]?.toLowerCase() ?? "";
  return VERBS.has(word);
}
