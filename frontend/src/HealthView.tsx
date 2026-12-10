import { isSchemaChange } from "./change";
import { Fragment, useEffect, useRef, useState } from "react";
import {
  api,
  HealthAction,
  HealthStatus,
  type HealthCheckData,
  type HealthData,
  type LargeTable,
  type SessionInfo,
} from "./api";

interface Props {
  id: string;
  active: boolean;
  session: SessionInfo;
  /** The connection's name as shown. */
  connection: string;
  onOpenActivity: () => void;
  /** Opens SQL in a new query tab, to read and run there. */
  onOpenSQL: (sql: string) => void;
  /** Reviews a fix that is one schema change before it runs. */
  onReview: (sql: string) => void;
  onOpenTable: (schema: string, name: string) => void;
  /** Opens Ask Rida with a message to send. */
  onAsk: (text: string) => void;
}

const errText = (err: unknown) => (err instanceof Error ? err.message : String(err));

const RESULT: Record<string, string> = {
  [HealthStatus.HealthPass]: "Pass",
  [HealthStatus.HealthWarning]: "Warning",
  [HealthStatus.HealthFail]: "Fail",
  [HealthStatus.HealthSkipped]: "Skipped",
};

/** Checks whose items are tables, or indexes of a table, to open. */
const TABLE_ITEMS = new Set([
  "missing-indexes",
  "bloat",
  "vacuum",
  "unused-indexes",
  "invalid-indexes",
  "auto-increment",
  "identity",
]);

/**
 * HealthView is the design's health dashboard: figures for the database,
 * then fixed checks against its statistics, each with what it found and
 * what to do, and the largest tables beside them. The checks run on the
 * monitor's own connection, so they answer while a query here runs.
 */
export function HealthView({
  id,
  active,
  session,
  connection,
  onOpenActivity,
  onOpenSQL,
  onReview,
  onOpenTable,
  onAsk,
}: Props) {
  const supported = session.capabilities.Health;
  const [report, setReport] = useState<HealthData | null>(null);
  const [error, setError] = useState("");
  const [running, setRunning] = useState(false);
  const [problemsOnly, setProblemsOnly] = useState(false);
  const [open, setOpen] = useState<string | null>(null);
  const [now, setNow] = useState(() => Date.now());
  const ran = useRef("");

  async function run() {
    setRunning(true);
    try {
      setReport(await api.health.check(session.id));
      setError("");
    } catch (err) {
      setError(errText(err));
    } finally {
      setRunning(false);
      setNow(Date.now());
    }
  }

  // The checks run when the page is first shown on a connection, and again
  // only when asked: some read every table's statistics.
  useEffect(() => {
    if (!active || !supported || ran.current === session.id) return;
    ran.current = session.id;
    setReport(null);
    run();
  }, [active, supported, session.id]);

  useEffect(() => {
    if (!active) return;
    const t = setInterval(() => setNow(Date.now()), 30_000);
    return () => clearInterval(t);
  }, [active]);

  const head = (
    <header className="page-head">
      <h1>Health</h1>
      <div className="spacer" />
      {report && <span className="muted">Checked {ago(report.checkedAt, now)}</span>}
      <button className="btn" onClick={onOpenActivity} title="The server's sessions, what they hold and wait for">
        Activity monitor
      </button>
      {supported && (
        <>
          <button className="btn" onClick={run} disabled={running}>
            {running ? "Checking…" : "Run checks"}
          </button>
          <button
            className="btn primary"
            disabled={!report || report.checks.length === 0}
            onClick={() => report && onAsk(askText(report, connection))}
            title="Opens Ask Rida with the results, to read before sending"
          >
            Ask Rida to summarize
          </button>
        </>
      )}
    </header>
  );

  const page = (body: React.ReactNode) => (
    <div
      className={`tab-view health-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Health"
      inert={!active}
    >
      {head}
      {body}
    </div>
  );

  if (!supported) return page(<p className="muted health-empty">This database has no health checks.</p>);
  if (error && !report) return page(<div className="message failed health-empty">{error}</div>);
  if (!report) return page(<p className="muted health-empty">Running the checks…</p>);
  if (report.problem) return page(<p className="muted health-empty">{report.problem}</p>);

  const counts = { pass: 0, warning: 0, fail: 0, skipped: 0 };
  for (const c of report.checks) counts[c.status as keyof typeof counts]++;
  const shown = problemsOnly
    ? report.checks.filter((c) => c.status === HealthStatus.HealthWarning || c.status === HealthStatus.HealthFail)
    : report.checks;
  const unused = report.checks.find((c) => c.id === "unused-indexes" && c.status === HealthStatus.HealthWarning);
  // An engine may measure its tables in a count, such as objects, not bytes.
  const unit = report.largestUnit;
  const measure = (t: LargeTable) => (unit ? t.count : t.bytes);
  const biggest = Math.max(1, ...report.largest.map(measure));

  function act(c: HealthCheckData) {
    switch (c.action) {
      case HealthAction.HealthActionActivity:
        onOpenActivity();
        break;
      case HealthAction.HealthActionSQL:
        if (isSchemaChange(c.sql)) onReview(c.sql);
        else onOpenSQL(c.sql);
        break;
      case HealthAction.HealthActionTables:
        if (c.items.length === 1) onOpenTable(c.items[0].schema, c.items[0].name);
        else setOpen(c.id);
        break;
    }
  }

  return page(
    <div className="health-body">
      <main className="health-main">
        {error && <div className="message failed">{error}</div>}
        <div className="stat-cards">
          {report.figures.length > 0 ? (
            report.figures.map((f) => (
              <Tile key={f.label} label={f.label} value={f.value}>
                {f.note}
              </Tile>
            ))
          ) : (
            <>
              <Tile
                label={report.sizeLabel || "Database size"}
                value={report.databaseBytes >= 0 ? bytes(report.databaseBytes) : "—"}
              >
                {sizeNote(report, now)}
              </Tile>
              <Tile
                label="Connections"
                value={
                  report.maxConnections > 0
                    ? `${report.connections} of ${report.maxConnections}`
                    : String(report.connections)
                }
              >
                {report.maxConnections > 0
                  ? `${Math.round((report.connections / report.maxConnections) * 100)}% in use`
                  : ""}
              </Tile>
              <Tile
                label={report.hitLabel || "Cache hit rate"}
                value={report.cacheHit >= 0 ? pct(report.cacheHit) : "—"}
              >
                {report.cacheHit < 0
                  ? "Nothing read yet"
                  : report.cacheHit >= 0.99
                    ? "Target above 99%"
                    : "Below the 99% target"}
              </Tile>
              <Tile label="Oldest transaction" value={report.oldestXactMs >= 0 ? dur(report.oldestXactMs) : "None"}>
                {report.longXacts > 0
                  ? `${report.longXacts} over 5 min to look at`
                  : report.oldestXactMs >= 0
                    ? "None over 5 min"
                    : "No transaction open"}
              </Tile>
            </>
          )}
        </div>
        <div className="health-checks-head">
          <h2>Checks</h2>
          <span className="muted">
            {report.checks.length} run · {counts.pass} passed
            {counts.warning > 0 && ` · ${counts.warning} ${counts.warning === 1 ? "warning" : "warnings"}`}
            {counts.fail > 0 && ` · ${counts.fail} failed`}
            {counts.skipped > 0 && ` · ${counts.skipped} skipped`}
          </span>
          <div className="spacer" />
          <button className="btn" aria-pressed={problemsOnly} onClick={() => setProblemsOnly(!problemsOnly)}>
            {problemsOnly ? "Show every check" : "Show only problems"}
          </button>
        </div>
        <div className="health-table" role="table" aria-label="Health checks">
          <div className="health-row health-head" role="row">
            <span role="columnheader">Check</span>
            <span role="columnheader">Result</span>
            <span role="columnheader">Detail</span>
            <span role="columnheader">Action</span>
          </div>
          {shown.length === 0 && <div className="health-none muted">No problems found.</div>}
          {shown.map((c) => (
            <Fragment key={c.id}>
              <div
                className={`health-row${open === c.id ? " open" : ""}`}
                role="row"
                aria-expanded={open === c.id}
                onClick={() => setOpen(open === c.id ? null : c.id)}
              >
                <span role="cell" className="health-name">
                  <span className="health-caret" aria-hidden="true">
                    {open === c.id ? "▾" : "▸"}
                  </span>
                  {c.name}
                </span>
                <span role="cell">
                  <span className={`health-badge ${c.status}`}>{RESULT[c.status] ?? c.status}</span>
                </span>
                <span role="cell" className="muted">
                  {c.detail}
                </span>
                <span role="cell">
                  {c.action && (
                    <button
                      className="link-btn"
                      onClick={(e) => {
                        e.stopPropagation();
                        act(c);
                      }}
                    >
                      {c.actionLabel}
                    </button>
                  )}
                </span>
              </div>
              {open === c.id && (
                <div className="health-more" role="row">
                  <p className="muted">{c.about}</p>
                  {c.items.length > 0 && (
                    <ul className="health-items">
                      {c.items.map((it, i) => {
                        const table = TABLE_ITEMS.has(c.id) && it.schema ? (it.table ? it.table : it.name) : "";
                        return (
                          <li key={i}>
                            {table ? (
                              <button className="link-btn m" onClick={() => onOpenTable(it.schema, table)}>
                                {it.pid ? `${it.pid} ` : ""}
                                {it.name}
                              </button>
                            ) : (
                              <span className="m">
                                {it.pid ? `${it.pid} · ` : ""}
                                {it.name}
                              </span>
                            )}
                            <span className="muted">{it.detail}</span>
                          </li>
                        );
                      })}
                    </ul>
                  )}
                  {c.sql && (
                    <div className="health-sql">
                      <pre className="m">{c.sql}</pre>
                      <div className="health-sql-actions">
                        {isSchemaChange(c.sql) && (
                          <button className="btn primary" onClick={() => onReview(c.sql)}>
                            Review and run
                          </button>
                        )}
                        <button className="btn" onClick={() => onOpenSQL(c.sql)}>
                          Open in a query tab
                        </button>
                      </div>
                    </div>
                  )}
                </div>
              )}
            </Fragment>
          ))}
        </div>
      </main>
      <aside className="health-side" aria-label="Storage">
        <div className="activity-title">
          <span>{report.largestLabel || "Largest tables"}</span>
          <span className="muted">
            {unit ? `${unit[0].toUpperCase()}${unit.slice(1)} in each` : "Total size, with indexes"}
          </span>
        </div>
        {report.largest.length === 0 ? (
          <p className="muted">No tables yet.</p>
        ) : (
          <div className="health-bars">
            {report.largest.map((t) => (
              <Fragment key={`${t.schema}.${t.name}`}>
                <button
                  className="link-btn m health-bar-name"
                  title={`${t.schema}.${t.name}`}
                  onClick={() => onOpenTable(t.schema, t.name)}
                >
                  {t.name}
                </button>
                <span className="health-bar" aria-hidden="true">
                  <span style={{ width: `${Math.max(2, (measure(t) / biggest) * 100)}%` }} />
                </span>
                <span className="m health-bar-size">{unit ? t.count.toLocaleString("en-US") : bytes(t.bytes)}</span>
              </Fragment>
            ))}
          </div>
        )}
        {unused && (
          <div className="card health-warn">
            <b>{unused.detail.replace(/, no scans.*/, "")}</b>
            <span>
              No scans{" "}
              {report.statsSinceMs >= 0
                ? `in the ${dur(report.statsSinceMs)} the statistics cover`
                : "since the statistics began"}
              . Dropping them frees space and speeds up writes.
            </span>
            <button className="btn" onClick={() => onOpenSQL(unused.sql)}>
              Review the DROP statements
            </button>
          </div>
        )}
        <div className="card health-how">
          <b>How these checks work</b>
          <span className="muted">
            Each check is a fixed query against {report.engine || "the database"}'s statistics, run read-only on a
            connection of its own. Rida decides what passes; Ask Rida only explains the results. Nothing is changed
            unless you run the SQL a check offers.
          </span>
        </div>
      </aside>
    </div>,
  );
}

function Tile({ label, value, children }: { label: string; value: string; children: React.ReactNode }) {
  return (
    <div className="stat-card">
      <span className="g">{label}</span>
      <span className="stat-value">{value}</span>
      <span className="muted">{children}</span>
    </div>
  );
}

function sizeNote(r: HealthData, now: number): string {
  if (!r.sizeSince) return "Change shown from the next check";
  const days = (now - Date.parse(r.sizeSince)) / 86_400_000;
  const when = days >= 6.5 ? "this week" : `since ${ago(r.sizeSince, now)}`;
  if (r.sizeChange === 0) return `No change ${when}`;
  return `${r.sizeChange > 0 ? "+" : "−"}${bytes(Math.abs(r.sizeChange))} ${when}`;
}

/** What Ask Rida is asked: the figures and what each check found, never rows. */
function askText(r: HealthData, connection: string): string {
  const lines = [
    `Summarize the health of ${connection.split(" · ")[0]} and say what to fix first. Rida's checks found:`,
  ];
  if (r.databaseBytes >= 0) lines.push(`- ${r.sizeLabel || "Database size"}: ${bytes(r.databaseBytes)}`);
  if (r.maxConnections > 0) lines.push(`- Connections: ${r.connections} of ${r.maxConnections}`);
  if (r.cacheHit >= 0) lines.push(`- ${r.hitLabel || "Cache hit rate"}: ${pct(r.cacheHit)}`);
  for (const f of r.figures) lines.push(`- ${f.label}: ${f.value}${f.note ? ` (${f.note})` : ""}`);
  for (const c of r.checks) lines.push(`- ${c.name}: ${RESULT[c.status] ?? c.status}. ${c.detail}`);
  return lines.join("\n");
}

export function ago(at: string, now: number): string {
  const s = Math.max(0, Math.round((now - Date.parse(at)) / 1000));
  if (s < 45) return "just now";
  if (s < 3600) return `${Math.round(s / 60)} min ago`;
  if (s < 48 * 3600) return `${Math.round(s / 3600)} h ago`;
  return `${Math.round(s / 86400)} days ago`;
}

function dur(ms: number): string {
  if (ms < 1000) return `${ms} ms`;
  if (ms < 60_000) return `${Math.round(ms / 1000)} s`;
  if (ms < 3_600_000) return `${Math.floor(ms / 60_000)} min`;
  if (ms < 48 * 3_600_000) return `${Math.floor(ms / 3_600_000)} h`;
  return `${Math.floor(ms / 86_400_000)} days`;
}

function pct(f: number): string {
  const p = f * 100;
  return `${p >= 99.95 ? "100" : p.toFixed(1)}%`;
}

function bytes(n: number): string {
  const units = ["B", "kB", "MB", "GB", "TB"];
  let i = 0;
  let f = n;
  while (f >= 1024 && i < units.length - 1) {
    f /= 1024;
    i++;
  }
  return `${i === 0 ? f : f < 10 ? f.toFixed(1) : Math.round(f)} ${units[i]}`;
}
