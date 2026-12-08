import { Clipboard } from "@wailsio/runtime";
import { useEffect, useMemo, useRef, useState } from "react";
import { api, onHistoryAdded, type HistoryEntry } from "./api";
import { envLabel } from "./ConnectForm";
import {
  applyFilter,
  emptyFilter,
  facets,
  fmtWhen,
  inRange,
  RESULT_LABELS,
  RUN_BY_LABELS,
  runsBefore,
  sqlKey,
  WHENS,
  type HistoryFilter,
  type Result,
} from "./history";
import { fmtMs } from "./TabView";
import { UndoDialog } from "./UndoDialog";

interface Props {
  id: string;
  active: boolean;
  /** The saved connection this window is connected to. */
  connectionId: string;
  /** A query is running; Run again waits for it. */
  busy: boolean;
  /** Opens the SQL in a new query tab; run starts it. */
  onOpen: (sql: string, run: boolean) => void;
  /** The open session, which an undo runs on. */
  sessionId: string;
  onToast: (msg: string) => void;
}

/** Rows the list draws at first, and how many more each "Show more" adds. */
const PAGE = 300;

/**
 * HistoryView is the design's query history: every statement run on any
 * connection, filtered by time, who ran it, result and connection, with
 * the picked statement's details beside it.
 */
export function HistoryView({ id, active, connectionId, busy, onOpen, sessionId, onToast }: Props) {
  const [all, setAll] = useState<HistoryEntry[] | null>(null);
  const [error, setError] = useState("");
  const [filter, setFilter] = useState<HistoryFilter>(() => emptyFilter());
  const [pickedId, setPickedId] = useState<string | null>(null);
  const [limit, setLimit] = useState(PAGE);
  const [confirmClear, setConfirmClear] = useState(false);
  const [copied, setCopied] = useState(false);
  const [undoing, setUndoing] = useState<string | null>(null);
  const [now, setNow] = useState(() => new Date());
  const chose = useRef(false);

  useEffect(() => {
    // Listen first, so nothing recorded while the list loads is missed.
    const seen = new Set<string>();
    const early: HistoryEntry[] = [];
    let loaded = false;
    const off = onHistoryAdded((e) => {
      if (!loaded) {
        early.push(e);
        return;
      }
      setAll((a) => (a ? [e, ...a] : [e]));
      setNow(new Date());
    });
    api.history
      .list()
      .then((list) => {
        list.forEach((e) => seen.add(e.id));
        const added = early.filter((e) => !seen.has(e.id)).reverse();
        loaded = true;
        setAll([...added, ...list]);
        // Today is the design's default; with nothing today, show it all.
        if (!chose.current) {
          const today = new Date();
          if (!list.some((e) => inRange(e, "today", today)) && list.length > 0)
            setFilter((f) => ({ ...f, when: "all" }));
        }
      })
      .catch((e) => setError(e instanceof Error ? e.message : String(e)));
    return off;
  }, []);

  // Keep "today" right past midnight, and the times relative.
  useEffect(() => {
    const t = setInterval(() => setNow(new Date()), 60_000);
    return () => clearInterval(t);
  }, []);

  const ranged = useMemo(() => (all ?? []).filter((e) => inRange(e, filter.when, now)), [all, filter.when, now]);
  const counts = useMemo(() => facets(ranged), [ranged]);
  const rangeCounts = useMemo(() => {
    const c = new Map<string, number>();
    for (const w of WHENS) c.set(w.when, (all ?? []).filter((e) => inRange(e, w.when, now)).length);
    return c;
  }, [all, now]);
  const shown = useMemo(() => applyFilter(ranged, filter), [ranged, filter]);
  const picked = shown.find((e) => e.id === pickedId) ?? shown[0];
  const today = useMemo(() => (all ?? []).filter((e) => inRange(e, "today", now)), [all, now]);
  const todayFailed = today.filter((e) => e.state === "failed").length;

  const update = (f: Partial<HistoryFilter>) => {
    chose.current = true;
    setFilter((x) => ({ ...x, ...f }));
    setLimit(PAGE);
  };
  const toggle = (key: "runBy" | "results" | "connections", value: string) => {
    const s = new Set(filter[key]);
    if (s.has(value)) s.delete(value);
    else s.add(value);
    update({ [key]: s });
  };

  // Who ran what is a column once there is more than one kind of runner.
  const byColumn = counts.runBy.size > 1;
  const results = (["done", "failed", "cancelled"] as Result[]).filter(
    (r) => r !== "cancelled" || counts.results.has(r),
  );

  return (
    <div
      className={`tab-view${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Query history"
      inert={!active}
    >
      <nav className="history-filters" aria-label="History filters">
        <FacetGroup title="When">
          {WHENS.map((w) => (
            <Facet
              key={w.when}
              label={w.label}
              count={rangeCounts.get(w.when) ?? 0}
              on={filter.when === w.when}
              onClick={() => update({ when: w.when })}
            />
          ))}
        </FacetGroup>
        <FacetGroup title="Run by">
          {[...counts.runBy].map(([by, n]) => (
            <Facet
              key={by}
              label={RUN_BY_LABELS[by] ?? by}
              count={n}
              on={filter.runBy.has(by)}
              onClick={() => toggle("runBy", by)}
            />
          ))}
        </FacetGroup>
        <FacetGroup title="Result">
          {results.map((r) => (
            <Facet
              key={r}
              label={RESULT_LABELS[r]}
              count={counts.results.get(r) ?? 0}
              on={filter.results.has(r)}
              onClick={() => toggle("results", r)}
            />
          ))}
          <Facet
            label="Writes only"
            count={counts.writes}
            on={filter.writesOnly}
            onClick={() => update({ writesOnly: !filter.writesOnly })}
          />
        </FacetGroup>
        <FacetGroup title="Connection">
          {[...counts.connections].map(([cid, c]) => (
            <Facet
              key={cid}
              label={c.name}
              count={c.count}
              on={filter.connections.has(cid)}
              onClick={() => toggle("connections", cid)}
            />
          ))}
        </FacetGroup>
      </nav>
      <div className="tab-main">
        <div className="schema-bar">
          <input
            className="history-search"
            type="search"
            aria-label="Search history"
            placeholder="Search SQL text, table names or errors"
            value={filter.search}
            onChange={(e) => update({ search: e.target.value })}
          />
          {filter.same !== null && (
            <span className="chip">
              <span className="chip-text">Runs of one statement</span>
              <button className="chip-remove" aria-label="Show every statement" onClick={() => update({ same: null })}>
                ×
              </button>
            </span>
          )}
          <div className="spacer" />
          {confirmClear ? (
            <span className="alert confirm" role="alert">
              Delete all {(all ?? []).length.toLocaleString("en-US")} statements from the history?
              <button className="btn small" onClick={() => setConfirmClear(false)}>
                Keep
              </button>
              <button
                className="btn small danger"
                onClick={() =>
                  api.history
                    .clear()
                    .then(() => {
                      setAll([]);
                      setConfirmClear(false);
                    })
                    .catch((e) => setError(String(e)))
                }
              >
                Clear
              </button>
            </span>
          ) : (
            <button className="btn small" onClick={() => setConfirmClear(true)} disabled={!all || all.length === 0}>
              Clear history
            </button>
          )}
        </div>
        <div className="results">
          {error ? (
            <div className="message failed">{error}</div>
          ) : !all ? (
            <div className="empty">Reading the history…</div>
          ) : all.length === 0 ? (
            <div className="empty">Statements you run are listed here.</div>
          ) : shown.length === 0 ? (
            <div className="empty">No statements match.</div>
          ) : (
            <div className="schema-list">
              <table className={`data-table history-table${byColumn ? " with-by" : ""}`}>
                <thead>
                  <tr>
                    <th className="col-time">Time</th>
                    {byColumn && <th className="col-by">Run by</th>}
                    <th>Query</th>
                    <th className="col-conn">Connection</th>
                    <th className="num col-rows">Rows</th>
                    <th className="num col-ms">Duration</th>
                  </tr>
                </thead>
                <tbody>
                  {shown.slice(0, limit).map((e) => (
                    <tr
                      key={e.id}
                      className={`${e.id === picked?.id ? "selected" : ""} ${e.state}`}
                      aria-selected={e.id === picked?.id}
                      onClick={() => setPickedId(e.id)}
                    >
                      <td className="muted">{fmtWhen(e.at, now)}</td>
                      {byColumn && <td>{RUN_BY_LABELS[e.runBy] ?? e.runBy}</td>}
                      <td className="m history-sql-cell" title={e.sql}>
                        {e.state !== "done" && (
                          <span className={`state-dot ${e.state}`} aria-label={RESULT_LABELS[e.state as Result]} />
                        )}
                        {oneLine(e.sql)}
                      </td>
                      <td>{e.connection}</td>
                      <td className="num rows">
                        {e.state === "done"
                          ? e.rows.toLocaleString("en-US")
                          : RESULT_LABELS[e.state as Result]?.toLowerCase()}
                      </td>
                      <td className="num muted">{fmtMs(e.elapsedMs)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
              {shown.length > limit && (
                <div className="history-more">
                  <button className="btn small" onClick={() => setLimit((l) => l + PAGE)}>
                    Show more · {(shown.length - limit).toLocaleString("en-US")} left
                  </button>
                </div>
              )}
            </div>
          )}
        </div>
        <div className="schema-foot muted">
          <span>
            History is stored on this computer. Parameters are never recorded, and passwords in SQL are masked.
          </span>
          <div className="spacer" />
          <span>
            {today.length.toLocaleString("en-US")} {today.length === 1 ? "query" : "queries"} today
            {todayFailed > 0 && ` · ${todayFailed} failed`}
          </span>
        </div>
      </div>
      {picked && (
        <aside className="row-details" aria-label="Selected query">
          <div className="row-details-head">
            <div style={{ minWidth: 0 }}>
              <h2 className="row-details-title">{fmtWhen(picked.at, now, true)}</h2>
              <span className={`state-badge ${picked.state}`}>
                {RESULT_LABELS[picked.state as Result] ?? picked.state}
              </span>
            </div>
          </div>
          <pre className="history-sql m">{picked.sql}</pre>
          {picked.error && <div className="history-error">{picked.error}</div>}
          <dl className="history-facts">
            <dt>Run by</dt>
            <dd>{RUN_BY_LABELS[picked.runBy] ?? picked.runBy}</dd>
            <dt>Connection</dt>
            <dd>
              {picked.connection}
              {picked.environment && (
                <span className={`env-badge ${picked.environment}`}>{envLabel(picked.environment)}</span>
              )}
            </dd>
            <dt>Duration</dt>
            <dd>{fmtMs(picked.elapsedMs)}</dd>
            {picked.state === "done" && (
              <>
                <dt>{picked.write ? "Rows changed" : "Rows returned"}</dt>
                <dd>{picked.rows.toLocaleString("en-US")}</dd>
              </>
            )}
            {picked.tag && (
              <>
                <dt>Command</dt>
                <dd className="m">{picked.tag}</dd>
              </>
            )}
          </dl>
          <RunsBefore all={all ?? []} entry={picked} onShow={() => update({ same: sqlKey(picked.sql), when: "all" })} />
          <div className="details-actions">
            <button className="btn" onClick={() => onOpen(picked.sql, false)}>
              Open in editor
            </button>
            <button
              className="btn"
              onClick={() => onOpen(picked.sql, true)}
              disabled={picked.connectionId !== connectionId || busy}
              title={
                picked.connectionId !== connectionId
                  ? `Ran on ${picked.connection}; connect to it to run this again`
                  : busy
                    ? "Wait for the running query to finish"
                    : "Run this statement again in a new tab"
              }
            >
              Run again
            </button>
            <button
              className="btn"
              onClick={() =>
                Clipboard.SetText(picked.sql)
                  .then(() => {
                    setCopied(true);
                    setTimeout(() => setCopied(false), 1500);
                  })
                  .catch((e) => setError(String(e)))
              }
            >
              {copied ? "Copied" : "Copy SQL"}
            </button>
            {picked.undoable && (
              <button
                className="btn"
                onClick={() => setUndoing(picked.id)}
                disabled={picked.connectionId !== connectionId || busy}
                title={
                  picked.connectionId !== connectionId
                    ? `Committed on ${picked.connection}; connect to it to undo`
                    : busy
                      ? "Wait for the running query to finish"
                      : "Put the rows back as they were, where nobody changed them since"
                }
              >
                Undo…
              </button>
            )}
          </div>
          {picked.connectionId !== connectionId && (
            <div className="muted">Ran on {picked.connection}. Open in editor puts it in a tab on this connection.</div>
          )}
        </aside>
      )}
      {undoing && (
        <UndoDialog
          sessionId={sessionId}
          commitId={undoing}
          onClose={() => setUndoing(null)}
          onDone={(msg) => {
            setUndoing(null);
            onToast(msg);
          }}
        />
      )}
    </div>
  );
}

function RunsBefore({ all, entry, onShow }: { all: HistoryEntry[]; entry: HistoryEntry; onShow: () => void }) {
  const n = useMemo(() => runsBefore(all, entry), [all, entry]);
  if (n === 0) return <div className="muted">First run of this statement on {entry.connection}.</div>;
  return (
    <div className="history-runs">
      <span>
        Run {n === 1 ? "once" : `${n.toLocaleString("en-US")} times`} before on {entry.connection}
      </span>
      <button className="link" onClick={onShow}>
        Show all runs
      </button>
    </div>
  );
}

function FacetGroup({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <section className="facet-group">
      <h3>{title}</h3>
      <ul>{children}</ul>
    </section>
  );
}

function Facet({ label, count, on, onClick }: { label: string; count: number; on: boolean; onClick: () => void }) {
  return (
    <li>
      <button className={`facet${on ? " on" : ""}`} aria-pressed={on} onClick={onClick}>
        <span>{label}</span>
        <span className="facet-count">{count.toLocaleString("en-US")}</span>
      </button>
    </li>
  );
}

/** A statement on one line, for the list. */
function oneLine(sql: string): string {
  const s = sql.replace(/\s+/g, " ").trim();
  return s.length > 300 ? s.slice(0, 300) + "…" : s;
}
