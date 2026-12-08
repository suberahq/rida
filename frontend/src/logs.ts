// Helpers for the log viewer: level groups, search with pid:, times.

export type LevelGroup = "error" | "warning" | "log";
export const LEVEL_GROUPS: { group: LevelGroup; label: string }[] = [
  { group: "error", label: "Error" },
  { group: "warning", label: "Warning" },
  { group: "log", label: "Log" },
];

/** ERROR, FATAL and PANIC are errors; WARNING (or slog's WARN) a warning; the rest log. */
export function levelGroup(level: string): LevelGroup {
  const l = level.toUpperCase();
  if (l === "ERROR" || l === "FATAL" || l === "PANIC") return "error";
  if (l === "WARNING" || l === "WARN") return "warning";
  return "log";
}

export interface Search {
  pid: number | null;
  text: string;
}

/** Splits "pid:8812 deadlock" into a PID and the words to look for. */
export function parseSearch(q: string): Search {
  let pid: number | null = null;
  const text = q
    .replace(/\bpid:(\d+)\b/i, (_, n: string) => {
      pid = Number(n);
      return "";
    })
    .trim()
    .toLowerCase();
  return { pid, text };
}

/** Whether a line has the PID, if one is asked for, and the text in any of its fields. */
export function matches(fields: string[], pid: number, s: Search): boolean {
  if (s.pid !== null && pid !== s.pid) return false;
  return s.text === "" || fields.some((f) => f.toLowerCase().includes(s.text));
}

/** Other processes a message names, such as the one a deadlock was blocked by. */
export function pidsIn(text: string, except: number): number[] {
  const out = new Set<number>();
  for (const m of text.matchAll(/\bprocess (\d+)\b/gi)) {
    const n = Number(m[1]);
    if (n !== except) out.add(n);
  }
  return [...out];
}

const two = (n: number, w = 2) => String(n).padStart(w, "0");

/**
 * fmtLogTime shows a server log time ("2026-12-08 14:01:52.118 UTC") as a
 * local clock time, 16:01:52.118. Times in a zone other than UTC are shown
 * as written, since a zone abbreviation cannot be converted reliably.
 */
export function fmtLogTime(ts: string): string {
  const m = /^(\d{4})-(\d\d)-(\d\d)[ T](\d\d):(\d\d):(\d\d)(?:\.(\d+))?(?:\s*(\S+))?$/.exec(ts.trim());
  if (!m) return ts;
  const [, y, mo, d, h, mi, s, frac = "", zone = ""] = m;
  const ms = frac ? `.${frac.slice(0, 3).padEnd(3, "0")}` : "";
  if (zone === "UTC" || zone === "GMT" || zone === "Z" || zone === "+00") {
    const t = new Date(Date.UTC(+y, +mo - 1, +d, +h, +mi, +s));
    return `${two(t.getHours())}:${two(t.getMinutes())}:${two(t.getSeconds())}${ms}`;
  }
  return `${h}:${mi}:${s}${ms}`;
}
