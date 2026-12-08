// Filtering and counting for the query history, as in the design: a time
// range, then facets counted within it, then a search.
import type { HistoryEntry } from "./api";

export type When = "today" | "yesterday" | "week" | "all";
export const WHENS: { when: When; label: string }[] = [
  { when: "today", label: "Today" },
  { when: "yesterday", label: "Yesterday" },
  { when: "week", label: "Last 7 days" },
  { when: "all", label: "All time" },
];

export type Result = "done" | "failed" | "cancelled";
export const RESULT_LABELS: Record<Result, string> = { done: "Succeeded", failed: "Failed", cancelled: "Cancelled" };

export const RUN_BY_LABELS: Record<string, string> = { you: "You", ai: "Rida AI", agent: "Agents over MCP" };

export interface HistoryFilter {
  when: When;
  /** Empty sets mean any. */
  runBy: Set<string>;
  results: Set<string>;
  connections: Set<string>;
  writesOnly: boolean;
  search: string;
  /** Only runs of this statement, as sqlKey gives it. */
  same: string | null;
}

export const emptyFilter = (when: When = "today"): HistoryFilter => ({
  when,
  runBy: new Set(),
  results: new Set(),
  connections: new Set(),
  writesOnly: false,
  search: "",
  same: null,
});

const startOfDay = (d: Date) => new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();

/** Whether an entry's time falls in the range, in local days. */
export function inRange(e: HistoryEntry, when: When, now: Date): boolean {
  if (when === "all") return true;
  const t = Date.parse(e.at);
  const today = startOfDay(now);
  if (when === "today") return t >= today;
  // Days are counted by date, so a daylight saving change does not shift them.
  const yesterday = startOfDay(new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1));
  if (when === "yesterday") return t >= yesterday && t < today;
  const weekAgo = startOfDay(new Date(now.getFullYear(), now.getMonth(), now.getDate() - 6));
  return t >= weekAgo;
}

/** A statement with its spacing and trailing semicolons ignored, to find runs of the same one. */
export function sqlKey(sql: string): string {
  return sql.replace(/\s+/g, " ").trim().replace(/;+$/, "").trim();
}

export interface Facets {
  runBy: Map<string, number>;
  results: Map<string, number>;
  writes: number;
  /** Connection ID → name, as last recorded, and count. */
  connections: Map<string, { name: string; count: number }>;
}

/** Counts within the time range, as the design's sidebar shows them. */
export function facets(entries: HistoryEntry[]): Facets {
  const f: Facets = { runBy: new Map(), results: new Map(), writes: 0, connections: new Map() };
  for (const e of entries) {
    f.runBy.set(e.runBy, (f.runBy.get(e.runBy) ?? 0) + 1);
    f.results.set(e.state, (f.results.get(e.state) ?? 0) + 1);
    if (e.write) f.writes++;
    const c = f.connections.get(e.connectionId);
    // Entries come newest first, so the first name seen is the latest.
    if (c) c.count++;
    else f.connections.set(e.connectionId, { name: e.connection, count: 1 });
  }
  return f;
}

/** The entries the facets, search and "same statement" let through. */
export function applyFilter(entries: HistoryEntry[], f: HistoryFilter): HistoryEntry[] {
  const q = f.search.trim().toLowerCase();
  return entries.filter(
    (e) =>
      (f.runBy.size === 0 || f.runBy.has(e.runBy)) &&
      (f.results.size === 0 || f.results.has(e.state)) &&
      (f.connections.size === 0 || f.connections.has(e.connectionId)) &&
      (!f.writesOnly || e.write) &&
      (f.same === null || sqlKey(e.sql) === f.same) &&
      (q === "" ||
        e.sql.toLowerCase().includes(q) ||
        e.connection.toLowerCase().includes(q) ||
        e.error.toLowerCase().includes(q)),
  );
}

/** How many times the same statement ran on the same connection before this entry. */
export function runsBefore(all: HistoryEntry[], e: HistoryEntry): number {
  const key = sqlKey(e.sql);
  const at = Date.parse(e.at);
  let n = 0;
  for (const x of all) if (x.id !== e.id && x.connectionId === e.connectionId && Date.parse(x.at) < at && sqlKey(x.sql) === key) n++;
  return n;
}

const two = (n: number) => String(n).padStart(2, "0");
const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

/** "13:41:07" today, "Yesterday 13:41", else "Dec 1 13:41", or "Dec 1, 2025 13:41" in another year. */
export function fmtWhen(iso: string, now: Date, long = false): string {
  const d = new Date(iso);
  const time = `${two(d.getHours())}:${two(d.getMinutes())}`;
  const secs = `${time}:${two(d.getSeconds())}`;
  const day = startOfDay(d);
  const today = startOfDay(now);
  if (day === today) return long ? `Today, ${secs}` : secs;
  const yesterday = startOfDay(new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1));
  if (day === yesterday) return long ? `Yesterday, ${secs}` : `Yesterday ${time}`;
  const date = `${MONTHS[d.getMonth()]} ${d.getDate()}${d.getFullYear() === now.getFullYear() ? "" : `, ${d.getFullYear()}`}`;
  return long ? `${date}, ${secs}` : `${date} ${time}`;
}
