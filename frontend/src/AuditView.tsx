import { useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  onAgents,
  onHistoryAdded,
  type AuditData,
  type AuditEntry,
  type AuditFilter,
  type UndoReviewData,
} from "./api";
import { envLabel } from "./ConnectForm";
import { SqlCode } from "./SqlCode";
import { UndoDialog } from "./UndoDialog";

interface Props {
  id: string;
  active: boolean;
  /** The saved connection this window is connected to, which an undo runs on. */
  connectionId: string;
  /** The open session, which an undo runs on. */
  sessionId: string;
  /** Opens an agent's request that is waiting, in its review. */
  onReview: (requestId: string) => void;
  /** Opens a statement in a new query tab. */
  onOpenSql: (sql: string) => void;
  onToast: (text: string) => void;
}

type Show = "all" | "writes" | "blocked" | "agents" | "production";
type Period = "today" | "7d" | "30d" | "all";

const SHOWS: { key: Show; label: string }[] = [
  { key: "all", label: "All" },
  { key: "writes", label: "Writes" },
  { key: "blocked", label: "Blocked" },
  { key: "agents", label: "Agents only" },
  { key: "production", label: "Production only" },
];

const PERIODS: { key: Period; label: string }[] = [
  { key: "today", label: "Today" },
  { key: "7d", label: "Last 7 days" },
  { key: "30d", label: "Last 30 days" },
  { key: "all", label: "All time" },
];

const EMPTY: Record<Show, string> = {
  all: "Nothing was run in this period.",
  writes: "No writes or schema changes in this period.",
  blocked: "No policy blocked anything in this period.",
  agents: "No agent ran or asked for anything in this period.",
  production: "Nothing was run on a production connection in this period.",
};

const errText = (err: unknown) => (err instanceof Error ? err.message : String(err));
const plural = (n: number, one: string, many = one + "s") => `${n.toLocaleString()} ${n === 1 ? one : many}`;

function since(p: Period): string {
  if (p === "all") return "0001-01-01T00:00:00Z";
  const d = new Date();
  d.setHours(0, 0, 0, 0);
  if (p === "7d") d.setDate(d.getDate() - 6);
  if (p === "30d") d.setDate(d.getDate() - 29);
  return d.toISOString();
}

const sameDay = (a: Date, b: Date) => a.toDateString() === b.toDateString();
const hm = (d: Date, seconds = false) =>
  d.toLocaleTimeString([], {
    hour: "2-digit",
    minute: "2-digit",
    second: seconds ? "2-digit" : undefined,
    hourCycle: "h23",
  });

/** The time column: the time today, else the day too. */
function when(at: string): string {
  const d = new Date(at);
  if (sameDay(d, new Date())) return hm(d);
  return `${d.toLocaleDateString([], { day: "numeric", month: "short" })} ${hm(d)}`;
}

/** The selected entry's heading: Today, 14:02:11. */
function whenLong(at: string): string {
  const d = new Date(at);
  const y = new Date();
  y.setDate(y.getDate() - 1);
  const day = sameDay(d, new Date())
    ? "Today"
    : sameDay(d, y)
      ? "Yesterday"
      : d.toLocaleDateString([], { weekday: "short", day: "numeric", month: "short", year: "numeric" });
  return `${day}, ${hm(d, true)}`;
}

const who = (e: AuditEntry) => (e.via === "command line" ? "You (command line)" : e.who);

/**
 * AuditView is the design's audit log: everything run on every connection
 * and what agents asked for, newest first, from what Rida keeps on this
 * computer. A write Rida kept the rows of can be undone from its entry.
 */
export function AuditView({ id, active, connectionId, sessionId, onReview, onOpenSql, onToast }: Props) {
  const [show, setShow] = useState<Show>("all");
  const [period, setPeriod] = useState<Period>("today");
  const [search, setSearch] = useState("");
  const [query, setQuery] = useState("");
  const [data, setData] = useState<AuditData | null>(null);
  const [error, setError] = useState("");
  const [selected, setSelected] = useState<string | null>(null);
  const [exporting, setExporting] = useState(false);
  const filter = useMemo<AuditFilter>(
    () => ({ since: since(period), show, search: query, connection: "" }),
    [period, show, query],
  );
  const seq = useRef(0);

  useEffect(() => {
    const t = window.setTimeout(() => setQuery(search), 200);
    return () => window.clearTimeout(t);
  }, [search]);

  function load() {
    const n = ++seq.current;
    api.audit.list(filter).then(
      (d) => {
        if (n !== seq.current) return;
        setData(d);
        setError("");
      },
      (err) => n === seq.current && setError(errText(err)),
    );
  }

  useEffect(() => {
    if (active) load();
  }, [active, filter]);

  // New entries arrive as statements end and requests come and go.
  const activeRef = useRef(active);
  activeRef.current = active;
  const loadRef = useRef(load);
  loadRef.current = load;
  useEffect(() => {
    let t = 0;
    const soon = () => {
      if (!activeRef.current) return;
      window.clearTimeout(t);
      t = window.setTimeout(() => loadRef.current(), 300);
    };
    const offs = [onHistoryAdded(soon), onAgents(soon)];
    return () => {
      window.clearTimeout(t);
      offs.forEach((off) => off());
    };
  }, []);

  const entries = data?.entries ?? [];
  const picked = entries.find((e) => e.id === selected) ?? entries[0] ?? null;

  async function exportLog() {
    setExporting(true);
    try {
      const path = await api.audit.export(filter);
      if (path) onToast(`Saved the audit log as ${path}`);
    } catch (err) {
      setError(errText(err));
    } finally {
      setExporting(false);
    }
  }

  const periodLabel = PERIODS.find((p) => p.key === period)!.label;
  const count = data
    ? data.total > entries.length
      ? `${plural(data.total, "entry", "entries")}, the newest ${entries.length.toLocaleString()} shown`
      : plural(data.total, "entry", "entries")
    : "…";

  return (
    <div
      className={`tab-view approvals-page audit-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Audit log"
      inert={!active}
    >
      <header className="page-head">
        <h1>Audit log</h1>
        <div className="spacer" />
        <select
          className="input audit-period"
          aria-label="Period"
          value={period}
          onChange={(e) => setPeriod(e.target.value as Period)}
        >
          {PERIODS.map((p) => (
            <option key={p.key} value={p.key}>
              {p.label}
            </option>
          ))}
        </select>
        <label className="audit-search">
          <span className="muted">Search</span>
          <input
            className="input"
            type="search"
            placeholder="SQL text, table or agent"
            aria-label="Search audit log"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
        </label>
        <button
          className="btn"
          disabled={exporting || !data || data.total === 0}
          onClick={exportLog}
          title="Save these entries as CSV, or JSON for a .json file"
        >
          Export
        </button>
      </header>
      <div className="approvals-filters" role="tablist" aria-label="Show">
        {SHOWS.map((f) => (
          <button
            key={f.key}
            role="tab"
            aria-selected={show === f.key}
            className={`btn${show === f.key ? " on" : ""}`}
            onClick={() => setShow(f.key)}
          >
            {f.label}
          </button>
        ))}
        <div className="spacer" />
        <span className="muted">
          {periodLabel} · {count} · kept on this computer, never edited
        </span>
      </div>
      {error && <div className="message failed">{error}</div>}
      <div className="approvals-body">
        <main className="approvals-main">
          {data && entries.length === 0 ? (
            <div className="approvals-empty muted">{query ? `Nothing matches “${query}”.` : EMPTY[show]}</div>
          ) : (
            <div className="approvals-table audit-table" role="listbox" aria-label="Audit entries">
              <div className="approvals-row audit-row approvals-head" aria-hidden="true">
                <span>Time</span>
                <span>Who</span>
                <span>Connection</span>
                <span>Action</span>
                <span>Outcome</span>
              </div>
              {entries.map((e) => (
                <button
                  key={e.id}
                  role="option"
                  aria-selected={e.id === picked?.id}
                  className={`approvals-row audit-row${e.id === picked?.id ? " on" : ""}`}
                  onClick={() => setSelected(e.id)}
                  onDoubleClick={() => e.state === "waiting" && onReview(e.request)}
                >
                  <span className="m muted">{when(e.at)}</span>
                  <span className="approvals-from" title={e.runBy}>
                    {who(e)}
                  </span>
                  <span title={envLabel(e.environment)}>{e.connection || "No saved connection"}</span>
                  <span className="m audit-action" title={e.sql}>
                    {e.action}
                  </span>
                  <span>
                    <span className={`audit-outcome ${e.tone}`}>{e.outcome}</span>
                  </span>
                </button>
              ))}
            </div>
          )}
        </main>
        <aside className="approvals-side" aria-label="Selected entry">
          {picked ? (
            <Details
              key={picked.id}
              e={picked}
              connectionId={connectionId}
              sessionId={sessionId}
              onReview={onReview}
              onOpenSql={onOpenSql}
              onToast={onToast}
              onUndone={load}
            />
          ) : (
            <div className="muted">{data ? "Pick an entry to see it in full." : "Loading…"}</div>
          )}
        </aside>
      </div>
    </div>
  );
}

function Details({
  e,
  connectionId,
  sessionId,
  onReview,
  onOpenSql,
  onToast,
  onUndone,
}: {
  e: AuditEntry;
  connectionId: string;
  sessionId: string;
  onReview: (requestId: string) => void;
  onOpenSql: (sql: string) => void;
  onToast: (text: string) => void;
  onUndone: () => void;
}) {
  const rowsLabel = e.write ? "Rows changed" : "Rows read";
  const rowsShown = e.state === "done" || e.state === "approved" || e.state === "waiting";
  return (
    <>
      <div className="approvals-side-head">
        <span className="approvals-side-title">{whenLong(e.at)}</span>
        <span className={`audit-outcome-text ${e.tone}`}>{e.outcome}</span>
      </div>
      <SqlCode sql={e.sql} />
      <div>
        {e.proposedBy ? (
          <div className="kv-row">
            <span className="muted">Proposed by</span>
            <span>{e.proposedBy}</span>
          </div>
        ) : (
          <div className="kv-row">
            <span className="muted">Run by</span>
            <span>
              {who(e)}
              {e.via && e.via !== "command line" ? ` · ${e.via}` : ""}
            </span>
          </div>
        )}
        {e.approvedBy && (
          <div className="kv-row">
            <span className="muted">Approved by</span>
            <span>{e.approvedBy}</span>
          </div>
        )}
        {e.reason && (
          <div className="kv-row">
            <span className="muted">Reason given</span>
            <span>{e.reason}</span>
          </div>
        )}
        <div className="kv-row">
          <span className="muted">Connection</span>
          <span>
            {e.connection || "No saved connection"}
            {e.environment && (
              <span className={e.environment === "production" ? "approvals-prod" : "muted"}>
                {" "}
                · {envLabel(e.environment)}
              </span>
            )}
          </span>
        </div>
        {rowsShown && (
          <div className="kv-row">
            <span className="muted">{e.state === "waiting" ? "Rows its dry run changed" : rowsLabel}</span>
            <span>{plural(e.rows, "row")}</span>
          </div>
        )}
        {e.policy && (
          <div className="kv-row">
            <span className="muted">Policy</span>
            <span>{e.policy}</span>
          </div>
        )}
      </div>
      {e.error && (
        <div className="approvals-outcome bad">
          <b>
            {e.state === "blocked" ? "Why it was blocked" : e.state === "rejected" ? "Why you rejected it" : "Error"}
          </b>
          <span>{e.error}</span>
          {e.state === "blocked" && <span className="muted">It never reached the database.</span>}
        </div>
      )}
      {(e.question || e.answer) && (
        <div className="approvals-qa">
          {e.question && (
            <span>
              <b>You asked:</b> {e.question}
            </span>
          )}
          {e.answer && (
            <span>
              <b>The agent answered:</b> {e.answer}
            </span>
          )}
        </div>
      )}
      {e.commit && (
        <UndoCard e={e} connectionId={connectionId} sessionId={sessionId} onToast={onToast} onUndone={onUndone} />
      )}
      {!e.commit && e.undoFile && (
        <div className="audit-undo">
          <b>Undo script kept</b>
          <span>
            Too many rows to undo from here; run the script to put them back: <span className="m">{e.undoFile}</span>
          </span>
          <div className="approvals-actions">
            <button className="btn" onClick={() => api.backup.reveal(e.undoFile).catch((err) => onToast(errText(err)))}>
              Show in Finder
            </button>
          </div>
        </div>
      )}
      <div className="approvals-actions">
        {e.state === "waiting" && (
          <button className="btn primary" onClick={() => onReview(e.request)}>
            Open review
          </button>
        )}
        <button className="btn" onClick={() => onOpenSql(e.sql)}>
          Open in a query tab
        </button>
      </div>
    </>
  );
}

/** Says what undoing a kept commit would do, and opens its review. */
function UndoCard({
  e,
  connectionId,
  sessionId,
  onToast,
  onUndone,
}: {
  e: AuditEntry;
  connectionId: string;
  sessionId: string;
  onToast: (text: string) => void;
  onUndone: () => void;
}) {
  const here = !!sessionId && e.connectionId === connectionId;
  const [review, setReview] = useState<UndoReviewData | null>(null);
  const [error, setError] = useState("");
  const [script, setScript] = useState(false);
  const [undoing, setUndoing] = useState(false);
  const [n, setN] = useState(0);

  useEffect(() => {
    if (!here) return;
    setReview(null);
    api.edits.undoReview(sessionId, e.commit).then(setReview, (err) => setError(errText(err)));
  }, [here, sessionId, e.commit, n]);

  if (!here) {
    return (
      <div className="audit-undo">
        <b>Undo is kept</b>
        <span>Connect to {e.connection} to see what undoing it would put back, and to undo it.</span>
      </div>
    );
  }
  if (error) {
    return (
      <div className="audit-undo plain">
        <b>Undo is not available</b>
        <span>{error}</span>
      </div>
    );
  }
  const total = review ? review.restore + review.skipped : 0;
  return (
    <>
      <div className="audit-undo">
        <b>{review && review.restore === 0 ? "Nothing left to undo" : "Undo is available"}</b>
        <span>
          {!review
            ? "Reading the rows as they are now…"
            : review.restore === 0
              ? `Every one of the ${plural(total, "row")} was changed again since, so undo would put nothing back.`
              : review.skipped === 0
                ? `The undo puts back the old values of ${review.table}. All ${plural(total, "row")} are unchanged since.`
                : `The undo puts back the old values of ${review.table}. ${review.restore.toLocaleString()} of the ${plural(total, "row")} are unchanged since; ${review.skipped.toLocaleString()} were edited later and would be skipped.`}
        </span>
        <div className="approvals-actions">
          <button className="btn primary" disabled={!review || review.restore === 0} onClick={() => setUndoing(true)}>
            Review undo
          </button>
          <button className="btn" disabled={!review} onClick={() => setScript((s) => !s)} aria-expanded={script}>
            {script ? "Hide undo script" : "View undo script"}
          </button>
        </div>
        {script && review && <SqlCode sql={review.statements.join("\n")} />}
      </div>
      <div className="muted">Undo goes through the same review as any other write.</div>
      {undoing && (
        <UndoDialog
          sessionId={sessionId}
          commitId={e.commit}
          onClose={() => setUndoing(false)}
          onDone={(msg) => {
            setUndoing(false);
            setN((x) => x + 1);
            onToast(msg);
            onUndone();
          }}
        />
      )}
    </>
  );
}
