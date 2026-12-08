import { Clipboard } from "@wailsio/runtime";
import { useEffect, useState } from "react";
import { api, type DbObject, type RoutineData, type RoutineRef, type SessionInfo, type TryData } from "./api";
import { displayName } from "./objects";
import { fmtMs, SourceView } from "./TabView";

type Pane = "source" | "depends" | "used" | "permissions";

interface Props {
  routine: DbObject;
  session: SessionInfo;
  /** Another tab's query is running; reads wait for it. */
  busyElsewhere: boolean;
  /** Bumped when the schema may have changed, to read the routine again. */
  objectsKey: number;
  /** Opens what a dependency names, when it is a table, view or routine. */
  onOpenRef: (r: RoutineRef) => void;
}

const isBusy = (err: unknown) => String(err instanceof Error ? err.message : err).includes("already running");
const message = (err: unknown) => (err instanceof Error ? err.message : String(err));

/** Kinds a dependency link can open. */
const OPENABLE = new Set(["table", "view", "materialized view", "foreign table", "function", "procedure"]);

/**
 * RoutineView is the design's function viewer: a function or procedure's
 * source, what it depends on and what uses it, who may run it, a way to
 * run it read-only, and its attributes beside it.
 */
export function RoutineView({ routine, session, busyElsewhere, objectsKey, onOpenRef }: Props) {
  const [source, setSource] = useState<string | null>(null);
  const [info, setInfo] = useState<RoutineData | null>(null);
  const [error, setError] = useState("");
  const [infoError, setInfoError] = useState("");
  const [retry, setRetry] = useState(0);
  const [pane, setPane] = useState<Pane>("source");
  const [copied, setCopied] = useState(false);

  // Read the source, then the rest; wait while another tab's query runs.
  useEffect(() => {
    if (busyElsewhere) return;
    let live = true;
    const later = () => setTimeout(() => live && setRetry((n) => n + 1), 200);
    (async () => {
      try {
        const text = await api.definition(session.id, routine);
        if (!live) return;
        setSource(text);
        setError("");
      } catch (err) {
        if (!live) return;
        if (isBusy(err)) return later();
        setError(message(err));
        return;
      }
      try {
        const r = await api.routine(session.id, routine);
        if (!live) return;
        setInfo(r);
        setInfoError("");
      } catch (err) {
        if (!live) return;
        if (isBusy(err)) return later();
        setInfoError(message(err));
      }
    })();
    return () => {
      live = false;
    };
  }, [session.id, routine.ref, objectsKey, busyElsewhere, retry]);

  const name = displayName(routine);
  const panes: { pane: Pane; label: string }[] = [
    { pane: "source", label: "Source" },
    { pane: "depends", label: `Depends on${info ? ` · ${info.dependsOn.length}` : ""}` },
    { pane: "used", label: `Used by${info ? ` · ${info.usedBy.length}` : ""}` },
    { pane: "permissions", label: "Permissions" },
  ];

  let body: React.ReactNode;
  if (error) body = <div className="message failed">{error}</div>;
  else if (source === null)
    body = <div className="empty">{busyElsewhere ? "Waiting for the running query to finish…" : "Loading the definition…"}</div>;
  else if (pane === "source")
    body = (
      <div className="routine-source">
        <SourceView text={source} label={`Definition of ${name}`} />
        {info && <TryIt routine={routine} info={info} session={session} busyElsewhere={busyElsewhere} />}
      </div>
    );
  else if (!info) body = <div className={infoError ? "message failed" : "empty"}>{infoError || "Reading…"}</div>;
  else if (pane === "depends")
    body = (
      <RefList
        refs={info.dependsOn}
        empty={`${name} uses no tables, views or routines that Rida can find.`}
        note="PostgreSQL records what a routine uses only for SQL bodies written with BEGIN ATOMIC. Other names come from reading the source, which can mistake a variable or column for a table of the same name."
        onOpen={onOpenRef}
      />
    );
  else if (pane === "used")
    body = (
      <RefList
        refs={info.usedBy}
        empty={`Nothing Rida can find uses ${name}.`}
        note="Views, triggers, defaults, constraints and indexes are recorded by PostgreSQL. Routines that call it are found by its name in their source; dynamic SQL is missed."
        onOpen={onOpenRef}
      />
    );
  else
    body = (
      <div className="schema-list">
        <table className="data-table">
          <thead>
            <tr>
              <th>Role</th>
              <th>Privilege</th>
              <th>Granted by</th>
              <th>Can grant to others</th>
            </tr>
          </thead>
          <tbody>
            {info.grants.map((g) => (
              <tr key={`${g.grantee}.${g.privilege}`}>
                <td>{g.grantee === "PUBLIC" ? "PUBLIC (every role)" : g.grantee}</td>
                <td className="m">{g.privilege}</td>
                <td>{g.grantor}</td>
                <td>{g.grantable ? "yes" : ""}</td>
              </tr>
            ))}
          </tbody>
        </table>
        {info.grants.length === 0 && <div className="empty">No role may run {name}, apart from superusers.</div>}
        <p className="muted routine-note">
          Security {info.security}: it runs with the privileges of {info.security === "definer" ? `its owner, ${info.owner}` : "the role that calls it"}.
        </p>
      </div>
    );

  return (
    <>
      <div className="tab-main">
        <div className="results-bar">
          <span className="results-title m">{name}</span>
          <span className="results-meta">Read-only view · {routine.language}</span>
          <div className="spacer" />
          <button
            className="btn small"
            disabled={source === null}
            onClick={() =>
              source !== null &&
              Clipboard.SetText(source).then(() => {
                setCopied(true);
                setTimeout(() => setCopied(false), 1500);
              })
            }
          >
            {copied ? "Copied" : "Copy definition"}
          </button>
        </div>
        <div className="schema-bar">
          <div className="segmented" role="group" aria-label="Show">
            {panes.map((p) => (
              <button key={p.pane} aria-pressed={pane === p.pane} onClick={() => setPane(p.pane)}>
                {p.label}
              </button>
            ))}
          </div>
        </div>
        <div className="results">{body}</div>
      </div>
      <RoutineDetails routine={routine} info={info} error={infoError} onOpen={onOpenRef} />
    </>
  );
}

/** Why a routine cannot be tried, in words. */
function notCallable(routine: DbObject, info: RoutineData): string {
  if (routine.kind === "procedure") return "Procedures are not run from here: they can change data and manage transactions.";
  if (info.returns === "trigger" || info.returns === "event_trigger")
    return "Trigger functions run when their trigger fires; they cannot be called on their own.";
  return "It takes polymorphic arguments, such as anyelement, so it cannot be called with typed values here.";
}

function TryIt({ routine, info, session, busyElsewhere }: { routine: DbObject; info: RoutineData; session: SessionInfo; busyElsewhere: boolean }) {
  const inputs = info.args.filter((a) => a.mode === "in" || a.mode === "inout" || a.mode === "variadic");
  const [values, setValues] = useState<string[]>(() => inputs.map(() => ""));
  const [nulls, setNulls] = useState<boolean[]>(() => inputs.map((a) => a.hasDefault));
  const [result, setResult] = useState<TryData | null>(null);
  const [error, setError] = useState("");
  const [running, setRunning] = useState(false);

  if (!info.callable) {
    return (
      <section className="try-it" aria-label="Try it">
        <h3>Try it</h3>
        <p className="muted">{notCallable(routine, info)}</p>
      </section>
    );
  }

  async function run() {
    setRunning(true);
    setError("");
    try {
      const args = inputs.map((_, i) => (nulls[i] ? null : values[i]));
      setResult(await api.tryRoutine(session.id, routine, args));
    } catch (err) {
      setResult(null);
      setError(message(err));
    } finally {
      setRunning(false);
    }
  }

  const single = result && result.rows.length === 1 && result.columns.length === 1;
  return (
    <section className="try-it" aria-label="Try it">
      <h3>Try it</h3>
      <form
        className="try-form"
        onSubmit={(e) => {
          e.preventDefault();
          run();
        }}
      >
        {inputs.map((a, i) => (
          <label key={i} className="try-arg">
            <span className="m">
              {a.name || `$${i + 1}`} <span className="muted">{a.type}</span>
            </span>
            <span className="try-input">
              <input
                className="m"
                value={nulls[i] ? "" : values[i]}
                placeholder={nulls[i] ? (a.hasDefault ? "default" : "NULL") : ""}
                onChange={(e) => {
                  setValues((v) => v.map((x, j) => (j === i ? e.target.value : x)));
                  setNulls((n) => n.map((x, j) => (j === i ? false : x)));
                }}
              />
              <button
                type="button"
                className={`btn small${nulls[i] ? " on" : ""}`}
                aria-pressed={nulls[i]}
                title={a.hasDefault ? "Leave out, so the default applies" : "Pass NULL"}
                onClick={() => setNulls((n) => n.map((x, j) => (j === i ? !x : x)))}
              >
                {a.hasDefault ? "Default" : "NULL"}
              </button>
            </span>
          </label>
        ))}
        <div className="try-run">
          <button className="btn primary" type="submit" disabled={running || busyElsewhere}>
            {running ? "Running…" : "Run read-only"}
          </button>
          {result && single && (
            <span className="m try-value">
              {result.rows[0][0] ?? <span className="muted">NULL</span>}
              <span className="muted"> · {fmtMs(result.elapsedMs)}</span>
            </span>
          )}
          {result && !single && (
            <span className="muted">
              {result.rows.length}
              {result.truncated ? "+" : ""} {result.rows.length === 1 ? "row" : "rows"} · {fmtMs(result.elapsedMs)}
            </span>
          )}
        </div>
      </form>
      {error && <div className="history-error">{error}</div>}
      {result && !single && result.rows.length > 0 && (
        <div className="try-table">
          <table className="data-table">
            <thead>
              <tr>
                {result.columns.map((c, i) => (
                  <th key={i}>{c.name}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {result.rows.map((r, i) => (
                <tr key={i}>
                  {r.map((v, j) => (
                    <td key={j} className="m">
                      {v ?? <span className="muted">NULL</span>}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
          {result.truncated && <p className="muted routine-note">Showing the first {result.rows.length} rows.</p>}
        </div>
      )}
      <p className="muted routine-note">
        Runs in a read-only transaction that is rolled back, with a 5 second limit. Values are sent as bound parameters.
      </p>
    </section>
  );
}

function refName(r: RoutineRef): string {
  const routine = r.kind === "function" || r.kind === "procedure";
  return `${r.schema && r.schema !== "public" ? r.schema + "." : ""}${r.name}${routine ? `(${r.detail})` : ""}`;
}

function RefList({ refs, empty, note, onOpen }: { refs: RoutineRef[]; empty: string; note: string; onOpen: (r: RoutineRef) => void }) {
  return (
    <div className="schema-list">
      {refs.length === 0 ? (
        <div className="empty">{empty}</div>
      ) : (
        <table className="data-table">
          <thead>
            <tr>
              <th>Kind</th>
              <th>Name</th>
              <th>Detail</th>
              <th>Found</th>
            </tr>
          </thead>
          <tbody>
            {refs.map((r) => (
              <tr key={`${r.kind}.${r.schema}.${r.name}.${r.detail}`} className={OPENABLE.has(r.kind) ? "" : "static"}>
                <td>{r.kind}</td>
                <td className="m">
                  {OPENABLE.has(r.kind) ? (
                    <button className="link m" onClick={() => onOpen(r)}>
                      {refName(r)}
                    </button>
                  ) : (
                    refName(r)
                  )}
                </td>
                <td className="m muted">{r.kind === "function" || r.kind === "procedure" ? "" : r.detail}</td>
                <td className="muted">{r.fromSource ? "named in the source" : "recorded"}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <p className="muted routine-note">{note}</p>
    </div>
  );
}

function RoutineDetails({
  routine,
  info,
  error,
  onOpen,
}: {
  routine: DbObject;
  info: RoutineData | null;
  error: string;
  onOpen: (r: RoutineRef) => void;
}) {
  const args = info?.args.filter((a) => a.mode !== "table") ?? [];
  return (
    <aside className="row-details" aria-label="Function details">
      <div className="row-details-head">
        <div style={{ minWidth: 0 }}>
          <h2 className="row-details-title m">{routine.name}</h2>
          <div className="muted">{routine.kind}</div>
        </div>
      </div>
      {error && <div className="history-error">{error}</div>}
      {info && (
        <>
          <dl className="history-facts">
            <dt>Arguments</dt>
            <dd className="m routine-args">
              {args.length === 0
                ? "none"
                : args.map((a, i) => (
                    <span key={i}>
                      {a.mode !== "in" && <span className="muted">{a.mode} </span>}
                      {a.name} {a.type}
                      {a.hasDefault && <span className="muted"> = default</span>}
                    </span>
                  ))}
            </dd>
            {info.returns && (
              <>
                <dt>Returns</dt>
                <dd className="m">{info.returns}</dd>
              </>
            )}
            <dt>Language</dt>
            <dd>{routine.language}</dd>
            {routine.kind === "function" && (
              <>
                <dt>Volatility</dt>
                <dd>{cap(info.volatility)}</dd>
              </>
            )}
            <dt>Security</dt>
            <dd>{cap(info.security)}</dd>
            <dt>Owner</dt>
            <dd>{info.owner}</dd>
            <dt>Schema</dt>
            <dd>{routine.schema}</dd>
          </dl>
          <RefSection title="Depends on" refs={info.dependsOn} onOpen={onOpen} />
          <RefSection title="Used by" refs={info.usedBy} onOpen={onOpen} />
          <section className="row-refs">
            <h3>Call stats</h3>
            {info.stats ? (
              <div>
                {info.stats.calls.toLocaleString("en-US")} {info.stats.calls === 1 ? "call" : "calls"}
                {info.stats.calls > 0 && (
                  <>
                    {" "}
                    · {fmtCallMs(info.stats.totalMs / info.stats.calls)} average · {fmtMs(info.stats.totalMs)} total
                  </>
                )}
                <div className="muted">From pg_stat_user_functions.</div>
              </div>
            ) : (
              <div className="muted">{info.statsNote}</div>
            )}
          </section>
        </>
      )}
    </aside>
  );
}

function RefSection({ title, refs, onOpen }: { title: string; refs: RoutineRef[]; onOpen: (r: RoutineRef) => void }) {
  if (refs.length === 0) return null;
  return (
    <section className="row-refs">
      <h3>{title}</h3>
      <ul className="m detail-list">
        {refs.slice(0, 12).map((r) => (
          <li key={`${r.kind}.${r.schema}.${r.name}.${r.detail}`}>
            {OPENABLE.has(r.kind) ? (
              <button className="link m" onClick={() => onOpen(r)}>
                {refName(r)}
              </button>
            ) : (
              refName(r)
            )}
            <span className="muted"> {r.kind}</span>
          </li>
        ))}
        {refs.length > 12 && <li className="muted">and {refs.length - 12} more</li>}
      </ul>
    </section>
  );
}

/** Call times are often fractions of a millisecond: 0.03 ms, 2.1 ms, 140 ms. */
function fmtCallMs(ms: number): string {
  if (ms < 1) return `${ms.toFixed(ms < 0.1 ? 3 : 2).replace(/0+$/, "").replace(/\.$/, "")} ms`;
  if (ms < 10) return `${ms.toFixed(1)} ms`;
  return fmtMs(ms);
}

const cap = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);
