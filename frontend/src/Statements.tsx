import { useEffect, useRef, useState } from "react";
import { api, type Progress } from "./api";

/** One statement of a run, or a result kept with Pin. */
export interface StatementRun {
  /** Unique within the tab, for React keys. */
  key: string;
  sql: string;
  /** Its first keyword: SELECT, UPDATE. */
  command: string;
  /** True when it cannot change anything. */
  reads: boolean;
  state: "waiting" | "running" | "done" | "failed" | "cancelled" | "skipped" | "held";
  queryId: string | null;
  progress: Progress | null;
  /** Kept with Pin, across runs. */
  pinned?: boolean;
}

const fmt = new Intl.NumberFormat();

/** A result's label in the strip, as in the design: "SELECT · 37 rows". */
export function runLabel(r: StatementRun): string {
  switch (r.state) {
    case "waiting":
      return "Waiting";
    case "running":
      return "Running…";
    case "failed":
      return "Error";
    case "cancelled":
      return "Cancelled";
    case "skipped":
      return "Skipped";
    case "held":
      return "Held by policy";
  }
  const p = r.progress;
  if (p && p.columns && p.columns.length > 0) {
    return `${r.command || "Result"} · ${fmt.format(p.rows)} ${p.rows === 1 ? "row" : "rows"}${p.truncated ? "+" : ""}`;
  }
  return p?.tag || r.command || "Done";
}

/** Numbers as the design writes them: "4", "4 and 5", "4 to 7". */
function span(from: number, to: number): string {
  if (from === to) return `statement ${from}`;
  if (to === from + 1) return `statements ${from} and ${to}`;
  return `statements ${from} to ${to}`;
}

/** What stopped a run early, or "" when every statement ran. */
export function stopLine(runs: StatementRun[]): string {
  const batch = runs.filter((r) => !r.pinned);
  const at = batch.findIndex((r) => r.state === "failed" || r.state === "cancelled" || r.state === "held");
  if (at < 0) return "";
  const n = at + 1;
  const how =
    batch[at].state === "failed"
      ? "failed"
      : batch[at].state === "cancelled"
        ? "was cancelled"
        : "is held by the connection's policy";
  if (n === batch.length) return `Statement ${n} ${how}.`;
  return `Statement ${n} ${how}, so ${span(n + 1, batch.length)} did not run.`;
}

/**
 * StatementStrip shows a run of several statements, one tab each, and the
 * results kept with Pin before them.
 */
export function StatementStrip({
  runs,
  shown,
  locked,
  onShow,
  onUnpin,
}: {
  runs: StatementRun[];
  shown: string;
  /** Switching is off while row changes wait to be committed. */
  locked: boolean;
  onShow: (key: string) => void;
  onUnpin: (key: string) => void;
}) {
  let n = 0;
  return (
    <div className="statement-strip" role="tablist" aria-label="Results of each statement">
      {runs.map((r) => {
        if (!r.pinned) n++;
        const on = r.key === shown;
        return (
          <span key={r.key} className={`statement-tab ${r.state}${on ? " on" : ""}${r.pinned ? " pinned" : ""}`}>
            <button
              role="tab"
              aria-selected={on}
              disabled={locked && !on}
              title={locked && !on ? "Commit or discard the pending changes first" : r.sql}
              onClick={() => onShow(r.key)}
            >
              {r.pinned ? "Pinned" : n} · {runLabel(r)}
            </button>
            {r.pinned && (
              <button className="statement-unpin" aria-label="Unpin this result" onClick={() => onUnpin(r.key)}>
                ×
              </button>
            )}
          </span>
        );
      })}
    </div>
  );
}

/**
 * ExportButton saves the whole result to a CSV or JSON file the user
 * picks.
 */
export function ExportButton({
  queryId,
  name,
  onToast,
}: {
  queryId: string;
  name: string;
  onToast: (text: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => {
      if (!ref.current?.contains(e.target as Node)) setOpen(false);
    };
    window.addEventListener("mousedown", close);
    return () => window.removeEventListener("mousedown", close);
  }, [open]);

  async function save(format: "csv" | "json") {
    setOpen(false);
    setBusy(true);
    try {
      const r = await api.exportResult(queryId, name, format);
      if (r.path) onToast(`Saved ${fmt.format(r.rows)} ${r.rows === 1 ? "row" : "rows"} to ${r.path}`);
    } catch (err) {
      onToast(`Could not export: ${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="export-menu" ref={ref}>
      <button
        className="btn small"
        aria-haspopup="menu"
        aria-expanded={open}
        disabled={busy}
        onClick={() => setOpen((o) => !o)}
        onKeyDown={(e) => e.key === "Escape" && open && (e.stopPropagation(), setOpen(false))}
      >
        {busy ? "Exporting…" : "Export"}
      </button>
      {open && (
        <div className="export-pop" role="menu">
          <button role="menuitem" onClick={() => save("csv")}>
            CSV <span className="muted">for spreadsheets</span>
          </button>
          <button role="menuitem" onClick={() => save("json")}>
            JSON <span className="muted">an object per row</span>
          </button>
        </div>
      )}
    </div>
  );
}

/** The database's error without its "ERROR:" and SQLSTATE wrapping. */
export function errorText(error: string): string {
  return error.replace(/^ERROR:\s*/, "").replace(/\s*\(SQLSTATE \w+\)\s*$/, "");
}

/** "Line 1, position 12" for a 1-based character offset into sql. */
export function errorWhere(sql: string, position: number): string {
  if (!position) return "";
  const chars = Array.from(sql);
  if (position > chars.length + 1) return "";
  let line = 1;
  let col = 1;
  for (let i = 0; i < position - 1; i++) {
    if (chars[i] === "\n") {
      line++;
      col = 1;
    } else col++;
  }
  return `Line ${line}, position ${col}`;
}
