import type { SavedParamData, SavedQueryData } from "./api";

/** Which saved queries the list shows. */
export type SavedFacet =
  | { kind: "all" }
  | { kind: "favorites" }
  | { kind: "recent" }
  | { kind: "folder"; folder: string }
  | { kind: "tag"; tag: string };

export type SavedSort = "lastRun" | "name";

/** How long ago a run still counts as recent. */
const RECENT_MS = 7 * 24 * 3600 * 1000;

export function inFacet(q: SavedQueryData, f: SavedFacet, now: number): boolean {
  switch (f.kind) {
    case "all":
      return true;
    case "favorites":
      return q.favorite;
    case "recent":
      return !!q.lastRun && now - Date.parse(q.lastRun.at) < RECENT_MS;
    case "folder":
      return q.folder === f.folder || q.folder.startsWith(f.folder + "/");
    case "tag":
      return q.tags.includes(f.tag);
  }
}

export function sameFacet(a: SavedFacet, b: SavedFacet): boolean {
  if (a.kind !== b.kind) return false;
  if (a.kind === "folder" && b.kind === "folder") return a.folder === b.folder;
  if (a.kind === "tag" && b.kind === "tag") return a.tag === b.tag;
  return true;
}

export function facetLabel(f: SavedFacet): string {
  switch (f.kind) {
    case "all":
      return "All queries";
    case "favorites":
      return "Favorites";
    case "recent":
      return "Recently run";
    case "folder":
      return folderLabel(f.folder);
    case "tag":
      return f.tag;
  }
}

/** "health-checks" reads as "Health checks". */
export function folderLabel(folder: string): string {
  const last = folder.split("/").pop() ?? folder;
  const words = last.replace(/[-_]+/g, " ").trim();
  return words.charAt(0).toUpperCase() + words.slice(1);
}

/**
 * Whether q matches a search: every word must appear in its name,
 * description, tags, folder or SQL text, so a table name finds the queries
 * that read it.
 */
export function matchesSearch(q: SavedQueryData, search: string): boolean {
  const words = search.toLowerCase().split(/\s+/).filter(Boolean);
  if (words.length === 0) return true;
  const hay = [q.name, q.description, q.folder, ...q.tags, q.sql].join("\n").toLowerCase();
  return words.every((w) => hay.includes(w));
}

export function sortSaved(qs: SavedQueryData[], sort: SavedSort): SavedQueryData[] {
  const byName = (a: SavedQueryData, b: SavedQueryData) => a.name.localeCompare(b.name);
  if (sort === "name") return [...qs].sort(byName);
  // Never run sorts last, by name.
  const at = (q: SavedQueryData) => (q.lastRun ? Date.parse(q.lastRun.at) : -Infinity);
  return [...qs].sort((a, b) => at(b) - at(a) || byName(a, b));
}

/** "3 parameters · Support". */
export function describeSaved(q: SavedQueryData): string {
  const n = q.params.length;
  const parts = [n === 0 ? "No parameters" : n === 1 ? "1 parameter" : `${n} parameters`];
  if (q.folder) parts.push(folderLabel(q.folder));
  return parts.join(" · ");
}

/** When a query last ran, as the list shows it: "Today 13:22", "Yesterday", "3 days ago". */
export function fmtLastRun(iso: string | undefined, now: Date): string {
  if (!iso) return "Never run";
  const d = new Date(iso);
  const day = (x: Date) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
  const days = Math.round((day(now) - day(d)) / 86_400_000);
  const two = (n: number) => String(n).padStart(2, "0");
  if (days <= 0) return `Today ${two(d.getHours())}:${two(d.getMinutes())}`;
  if (days === 1) return "Yesterday";
  if (days < 7) return `${days} days ago`;
  if (days < 14) return "Last week";
  if (days < 60) return `${Math.floor(days / 7)} weeks ago`;
  return d.toLocaleDateString("en-GB", {
    day: "numeric",
    month: "short",
    year: "numeric",
  });
}

/** The value each parameter starts with: its default, or empty. */
export function initialValues(params: SavedParamData[]): Record<string, string> {
  return Object.fromEntries(params.map((p) => [p.name, p.default]));
}

/** The types to read parameters as, for those that have one. */
export function paramTypes(params: SavedParamData[]): Record<string, string> {
  return Object.fromEntries(params.filter((p) => p.type).map((p) => [p.name, p.type]));
}

/**
 * The :name parameters in sql, in order, each once: outside strings, quoted
 * names, comments and dollar-quoted bodies, and not "::" casts. It mirrors
 * the Go side's scan, so the editor can show what will be asked for.
 */
export function paramNames(sql: string): string[] {
  const out: string[] = [];
  const n = sql.length;
  const ident = (c: string) => /[A-Za-z0-9_$\u0080-￿]/.test(c);
  for (let i = 0; i < n;) {
    const c = sql[i];
    if (c === "-" && sql[i + 1] === "-") {
      while (i < n && sql[i] !== "\n") i++;
    } else if (c === "/" && sql[i + 1] === "*") {
      let depth = 0;
      while (i < n) {
        if (sql[i] === "/" && sql[i + 1] === "*") {
          depth++;
          i += 2;
        } else if (sql[i] === "*" && sql[i + 1] === "/") {
          depth--;
          i += 2;
          if (depth === 0) break;
        } else i++;
      }
    } else if (c === "'") {
      const escapes = i > 0 && /[Ee]/.test(sql[i - 1]) && (i < 2 || !ident(sql[i - 2]));
      i++;
      while (i < n) {
        if (escapes && sql[i] === "\\") {
          i += 2;
          continue;
        }
        if (sql[i] === "'") {
          if (sql[i + 1] === "'") {
            i += 2;
            continue;
          }
          break;
        }
        i++;
      }
      i++;
    } else if (c === '"') {
      i++;
      while (i < n && sql[i] !== '"') i++;
      i++;
    } else if (c === "$" && (i === 0 || !ident(sql[i - 1]))) {
      const m = /^\$([A-Za-z_\u0080-￿][A-Za-z0-9_\u0080-￿]*)?\$/.exec(sql.slice(i));
      if (!m) {
        i++;
        continue;
      }
      const end = sql.indexOf(m[0], i + m[0].length);
      if (end < 0) break;
      i = end + m[0].length;
    } else if (c === ":") {
      if (sql[i + 1] === ":" || sql[i + 1] === "=") {
        i += 2;
        continue;
      }
      const m = /^[A-Za-z_\u0080-￿][A-Za-z0-9_$\u0080-￿]*/.exec(sql.slice(i + 1));
      // After a name, "]" or ")" it is an array slice, as in a[lo:hi].
      const slice = i > 0 && (ident(sql[i - 1]) || sql[i - 1] === "]" || sql[i - 1] === ")");
      if (m && !slice) {
        if (!out.includes(m[0])) out.push(m[0]);
        i += 1 + m[0].length;
      } else i++;
    } else i++;
  }
  return out;
}

/** The SQL highlighted for display: keywords, :params, strings, functions. */
export type SqlPiece = { text: string; kind: "" | "k" | "p" | "s" | "c" };

const KEYWORDS = new Set(
  (
    "select from where and or not join left right inner outer full cross on as order by group having limit offset " +
    "insert into values update set delete returning with union all distinct case when then else end in is null " +
    "between like ilike exists asc desc interval true false create table view index alter drop explain analyze"
  ).split(" "),
);

export function highlightSql(sql: string): SqlPiece[] {
  const out: SqlPiece[] = [];
  const re = /(--[^\n]*)|('(?:[^']|'')*'?)|(::?[A-Za-z_][A-Za-z0-9_]*)|([A-Za-z_][A-Za-z0-9_]*)|([^A-Za-z_':-]+|.)/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(sql))) {
    if (m[1]) out.push({ text: m[1], kind: "c" });
    else if (m[2]) out.push({ text: m[2], kind: "s" });
    else if (m[3]) out.push({ text: m[3], kind: m[3].startsWith("::") ? "" : "p" });
    else if (m[4])
      out.push({
        text: m[4],
        kind: KEYWORDS.has(m[4].toLowerCase()) ? "k" : "",
      });
    else out.push({ text: m[0], kind: "" });
  }
  return out;
}
