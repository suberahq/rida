import { useEffect, useRef, useState } from "react";
import {
  api,
  ChangeKind,
  EffectMethod,
  Level,
  type ChangeProgress,
  type ChangeReviewData,
  type SessionInfo,
  type StagingRunData,
} from "./api";
import { SqlCode } from "./SqlCode";

/** A schema change to review, and where it was proposed. */
export interface ChangeOpen {
  sql: string;
  /** The query that suggested it, compared first. */
  context?: string;
  /** Where it came from, in words: "a query tab", "the Health dashboard". */
  source: string;
  /** The agent's request it answers, resolved when it runs. */
  agentRequest?: string;
  at: number;
  n: number;
}

interface Props {
  id: string;
  active: boolean;
  session: SessionInfo;
  environment: string;
  /** The connection's name. */
  connection: string;
  request: ChangeOpen | null;
  onOpenSql: (sql: string) => void;
  /** Heard after a change ran, so the schema is read again. */
  onChanged: () => void;
  /** Leaves the page, after a change is rejected or done. */
  onDone: () => void;
  onToast: (text: string) => void;
}

type RunState =
  | { state: "idle" }
  | { state: "running"; started: number }
  | { state: "done"; ms: number }
  | { state: "failed"; error: string; invalid: string }
  | { state: "stopped"; invalid: string };

const errText = (e: unknown) => String(e instanceof Error ? e.message : e);

/**
 * ChangeView reviews a schema change before it runs: what Rida changed to
 * make it safer, what it locks, costs and needs, how it changes the
 * connection's queries, and how to undo it. It runs on staging first when
 * there is one, then here.
 */
export function ChangeView({
  id,
  active,
  session,
  environment,
  connection,
  request,
  onOpenSql,
  onChanged,
  onDone,
  onToast,
}: Props) {
  const [sql, setSql] = useState("");
  const [asWritten, setAsWritten] = useState(false);
  const [review, setReview] = useState<ChangeReviewData | null>(null);
  const [checking, setChecking] = useState<"" | "review" | "trial">("");
  const [error, setError] = useState("");
  const [editing, setEditing] = useState<string | null>(null);
  const [run, setRun] = useState<RunState>({ state: "idle" });
  const [armed, setArmed] = useState(false);
  const [progress, setProgress] = useState<ChangeProgress | null>(null);
  const [now, setNow] = useState(Date.now());
  const [stagingId, setStagingId] = useState("");
  const [staging, setStaging] = useState<
    { state: "running"; name: string } | { state: "done"; result: StagingRunData; statement: string } | null
  >(null);
  const seq = useRef(0);
  const runCall = useRef<{ cancel: () => void } | null>(null);
  const editRef = useRef<HTMLTextAreaElement>(null);
  const production = environment === "production";
  const running = run.state === "running";

  async function check(text: string, opts: { asWritten: boolean; trial?: boolean }) {
    const n = ++seq.current;
    setChecking(opts.trial ? "trial" : "review");
    setError("");
    try {
      const r = await api.change.review(session.id, {
        sql: text,
        asWritten: opts.asWritten,
        trial: opts.trial,
        context: request?.context,
      });
      if (n !== seq.current) return;
      setReview(r);
      setStagingId((id) => (r.staging.some((s) => s.id === id) ? id : (r.staging[0]?.id ?? "")));
    } catch (e) {
      if (n !== seq.current) return;
      setError(errText(e));
      if (!opts.trial) setReview(null);
    } finally {
      if (n === seq.current) setChecking("");
    }
  }

  /** Reviews another statement from the start, such as the rollback. */
  function reviewNew(text: string) {
    setSql(text);
    setAsWritten(false);
    setEditing(null);
    setRun({ state: "idle" });
    setStaging(null);
    setArmed(false);
    setReview(null);
    check(text, { asWritten: false });
  }

  useEffect(() => {
    if (request && !running) reviewNew(request.sql);
    // A new request starts over; the rest of the state follows it.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [request?.n]);

  useEffect(() => {
    if (editing !== null) editRef.current?.focus();
  }, [editing !== null]);

  // While an index builds, how far it is, every second.
  useEffect(() => {
    if (!running || !review) return;
    const t = setInterval(() => {
      setNow(Date.now());
      if (review.kind === ChangeKind.ChangeCreateIndex || review.kind === ChangeKind.ChangeReindex)
        api.change
          .progress(session.id, review.schema, review.table)
          .then(setProgress)
          .catch(() => {});
    }, 1000);
    return () => clearInterval(t);
  }, [running, review, session.id]);

  useEffect(() => {
    if (!armed) return;
    const t = setTimeout(() => setArmed(false), 6000);
    return () => clearTimeout(t);
  }, [armed]);

  function start() {
    if (!review) return;
    if (production && !armed) {
      setArmed(true);
      return;
    }
    setArmed(false);
    setProgress(null);
    const statement = review.statement;
    const started = Date.now();
    setNow(started);
    setRun({ state: "running", started });
    const call = api.change.run(session.id, statement);
    runCall.current = call;
    call.then(
      (out) => {
        runCall.current = null;
        if (out.error) setRun({ state: "failed", error: out.error, invalid: out.invalid });
        else {
          setRun({ state: "done", ms: out.ms });
          onToast(`${review.summary}: done`);
          if (request?.agentRequest) {
            api.agents
              .resolve(request.agentRequest, true, `Ran from Review change in ${Math.round(out.ms)} ms.`)
              .catch(() => {});
          }
        }
        onChanged();
      },
      (e) => {
        runCall.current = null;
        const msg = errText(e);
        if (!/cancel/i.test(msg)) {
          setRun({ state: "failed", error: msg, invalid: "" });
          return;
        }
        // A stopped concurrent build leaves an invalid index; look for it.
        setRun({ state: "stopped", invalid: "" });
        api.change
          .leftover(session.id, statement)
          .then((invalid) => setRun({ state: "stopped", invalid }))
          .catch(() => {});
        onChanged();
      },
    );
  }

  async function runOnStaging() {
    const target = review?.staging.find((s) => s.id === stagingId);
    if (!review || !target) return;
    setStaging({ state: "running", name: target.name });
    try {
      const result = await api.change.runOnStaging(target.id, review.statement);
      setStaging({ state: "done", result, statement: review.statement });
    } catch (e) {
      setStaging({
        state: "done",
        result: { connection: target.name, ms: 0, invalid: "", error: errText(e), checks: [] },
        statement: review.statement,
      });
    }
  }

  async function saveFile() {
    if (!review) return;
    try {
      const path = await api.change.saveFile(session.id, review);
      if (path) onToast(`Saved to ${path}`);
    } catch (e) {
      onToast(errText(e));
    }
  }

  function reject() {
    seq.current++;
    setReview(null);
    setSql("");
    setEditing(null);
    setRun({ state: "idle" });
    setStaging(null);
    onToast("Rejected. Nothing ran.");
    onDone();
  }

  const proposed = request
    ? `Proposed from ${request.source} · ${new Date(request.at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}`
    : "";

  const head = (
    <header className="page-head change-head">
      {production ? (
        <div className="change-env production">
          <span className="change-env-dot" aria-hidden="true" />
          <span className="strong">{connection}</span>
          <span>Production · schema changes run after you approve them here</span>
        </div>
      ) : (
        <div className="change-env">
          <span className="strong">{connection}</span>
          <span className={`env-badge ${environment}`}>{environment || "local"}</span>
        </div>
      )}
      <div className="spacer" />
      {proposed && <span className="muted">{proposed}</span>}
    </header>
  );

  const page = (body: React.ReactNode, foot?: React.ReactNode) => (
    <div
      className={`tab-view change-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Review a schema change"
      inert={!active}
    >
      {head}
      {body}
      {foot}
    </div>
  );

  if (!request || (!review && !checking && !error && !sql))
    return page(
      <div className="change-empty muted">
        <p>Nothing to review.</p>
        <p>
          Schema changes come here from a query tab's <span className="strong">Review change</span>, an index a plan
          suggests, or a Health check's fix.
        </p>
      </div>,
    );

  if (!review)
    return page(
      <div className="change-empty">
        {checking ? (
          <p className="muted">Reading what this change would do…</p>
        ) : (
          <>
            <div className="message failed">{error}</div>
            <SqlCode sql={sql} />
            <div className="change-actions">
              <button className="btn" onClick={() => onOpenSql(sql)}>
                Open in a query tab
              </button>
              <button className="btn" onClick={reject}>
                Close
              </button>
            </div>
          </>
        )}
      </div>,
    );

  const rv = review;
  const indexKind = rv.kind === ChangeKind.ChangeCreateIndex || rv.kind === ChangeKind.ChangeDropIndex;
  const finished = run.state === "done";
  const blocked = rv.blocked !== "";
  const busy = checking !== "" || running || staging?.state === "running";
  // The policy asks for a staging run first, and none has passed here.
  const needsStaging =
    !!review?.needsStaging &&
    !(staging?.state === "done" && !staging.result.error && staging.statement === review.statement);
  const subtitle =
    run.state === "done"
      ? `Done in ${seconds(run.ms)}.`
      : run.state === "running"
        ? "Running now."
        : run.state === "failed"
          ? "It failed; see below."
          : run.state === "stopped"
            ? "Stopped."
            : "Nothing has run yet.";

  const effectsTitle =
    rv.effectMethod === EffectMethod.EffectHypothetical
      ? rv.kind === ChangeKind.ChangeDropIndex
        ? "Effect on queries, with the index hidden from the planner"
        : "Effect on queries, tested with a hypothetical index"
      : rv.effectMethod === EffectMethod.EffectTrial
        ? "Effect on queries, tried in a transaction that was rolled back"
        : `Queries that read ${rv.table}`;
  const measured = rv.effectMethod !== EffectMethod.$zero;

  const body = (
    <div className="change-body">
      <main className="change-main">
        <div className="change-title">
          <h1>Review this schema change</h1>
          <span className="muted">
            {rv.summary}. {subtitle}
          </span>
        </div>

        {editing !== null ? (
          <div className="change-edit">
            <textarea
              ref={editRef}
              className="m"
              value={editing}
              spellCheck={false}
              aria-label="The statement"
              rows={Math.min(14, Math.max(3, editing.split("\n").length + 1))}
              onChange={(e) => setEditing(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
                  e.preventDefault();
                  reviewNew(editing);
                } else if (e.key === "Escape") setEditing(null);
              }}
            />
            <div className="change-actions">
              <button className="btn primary" disabled={!editing.trim()} onClick={() => reviewNew(editing)}>
                Check again
              </button>
              <button className="btn" onClick={() => setEditing(null)}>
                Cancel
              </button>
            </div>
          </div>
        ) : (
          <SqlCode sql={rv.statement + (rv.statement.trim().endsWith(";") ? "" : ";")} />
        )}

        {blocked && (
          <div className="change-card tone-bad" role="alert">
            <span className="strong">It cannot run as it is</span>
            <span>{rv.blocked}</span>
          </div>
        )}

        {rv.edits.length > 0 && (
          <div className="change-card tone-info">
            <span className="strong">
              Rida changed {rv.edits.length === 1 ? "one thing" : `${rv.edits.length} things`}
            </span>
            {rv.edits.map((e, i) => (
              <span key={i}>
                {e.what}. {e.why}
              </span>
            ))}
            {!running && !finished && (
              <button
                className="link-btn"
                onClick={() => {
                  setAsWritten(true);
                  check(sql, { asWritten: true });
                }}
              >
                Run it as I wrote it
              </button>
            )}
          </div>
        )}
        {asWritten && rv.edits.length === 0 && !running && !finished && (
          <div className="change-note-line muted">
            Running it as you wrote it.{" "}
            <button
              className="link-btn"
              onClick={() => {
                setAsWritten(false);
                check(sql, { asWritten: false });
              }}
            >
              Use Rida's safer form
            </button>
          </div>
        )}

        <RunResult
          run={run}
          now={now}
          progress={progress}
          production={production}
          connection={connection}
          rollback={rv.rollback}
          onStop={() => runCall.current?.cancel()}
          onReview={reviewNew}
        />

        {staging && (
          <div
            className={`change-card ${staging.state === "running" ? "tone-info" : staging.result.error ? "tone-bad" : "tone-good"}`}
            role="status"
          >
            {staging.state === "running" ? (
              <span>Running it on {staging.name}…</span>
            ) : staging.result.error ? (
              <>
                <span className="strong">It failed on {staging.result.connection}</span>
                <span>{staging.result.error}</span>
                {staging.result.invalid && (
                  <span>
                    It left an invalid index there, <span className="m">{staging.result.invalid}</span>, to drop on{" "}
                    {staging.result.connection}.
                  </span>
                )}
              </>
            ) : (
              <>
                <span className="strong">
                  Done on {staging.result.connection} in {seconds(staging.result.ms)}
                </span>
                <span>
                  {stagingSize(staging.result)}
                  Review the results there, then approve it here.
                </span>
              </>
            )}
          </div>
        )}

        {(rv.effects.length > 0 || (indexKind && rv.effectNote)) && (
          <section className="change-effects" aria-label="Effect on queries">
            {rv.effects.length > 0 && <div className="strong">{effectsTitle}</div>}
            {rv.effects.length > 0 && (
              <div className="change-table-wrap">
                <table className="change-table">
                  <thead>
                    <tr>
                      <th>Query</th>
                      {measured ? (
                        <>
                          <th className="num">Cost before</th>
                          <th className="num">Cost after</th>
                          <th className="num">Change</th>
                        </>
                      ) : (
                        <th className="num">Cost now</th>
                      )}
                    </tr>
                  </thead>
                  <tbody>
                    {rv.effects.map((e, i) => {
                      const c = costChange(e.before, e.after);
                      return (
                        <tr key={i}>
                          <td>
                            <button className="link-btn change-query" title={e.sql} onClick={() => onOpenSql(e.sql)}>
                              {e.label}
                            </button>
                          </td>
                          <td className="num m">{cost(e.before)}</td>
                          {measured && (
                            <>
                              <td className="num m">{cost(e.after)}</td>
                              <td className={`num ${c.level}`}>{c.text}</td>
                            </>
                          )}
                        </tr>
                      );
                    })}
                    {measured && indexKind && rv.indexes >= 0 && (
                      <tr>
                        <td>Writes to {rv.table}</td>
                        <td className="num muted">{plural(rv.indexes, "index", "indexes")}</td>
                        <td className="num muted">{plural(rv.indexesAfter, "index", "indexes")}</td>
                        <td className={`num ${rv.indexesAfter > rv.indexes ? "warn" : "ok"}`}>
                          {rv.indexesAfter > rv.indexes ? "Slightly slower" : "Slightly faster"}
                        </td>
                      </tr>
                    )}
                  </tbody>
                </table>
              </div>
            )}
            {rv.effectNote && <div className="muted">{rv.effectNote}</div>}
            {rv.canTrial && !running && !finished && (
              <div className="change-trial">
                <button
                  className="btn"
                  disabled={busy}
                  onClick={() => check(sql, { asWritten, trial: true })}
                  title={rv.trialLock}
                >
                  {checking === "trial" ? "Trying…" : "Try it in a rolled-back transaction"}
                </button>
                <span className="muted">{rv.trialLock}</span>
              </div>
            )}
          </section>
        )}
        {error && review && <div className="message failed">{error}</div>}
      </main>

      <aside className="change-aside" aria-label="Safety checks">
        <div className="change-aside-title">Safety checks</div>
        {rv.checks.map((c, i) => (
          <div key={i} className="change-kv">
            <span>{c.name}</span>
            <span className={levelClass(c.level)}>{c.value}</span>
          </div>
        ))}
        {rv.notes.map((n, i) => (
          <div
            key={i}
            className={`change-card ${n.level === Level.LevelBad ? "tone-bad" : n.level === Level.LevelWarn ? "tone-warn" : "tone-plain"}`}
          >
            <span className="strong">{n.title}</span>
            <span>{n.detail}</span>
          </div>
        ))}
        {rv.rollback ? (
          <div className="change-rollback">
            <div className="change-aside-sub">To undo it</div>
            <SqlCode sql={rv.rollback} />
          </div>
        ) : (
          rv.rollbackNote && <div className="muted change-rollback">{rv.rollbackNote}</div>
        )}
        <div className="spacer" />
        <div className="muted change-aside-foot">
          Running it keeps the statement in History. The checks read the catalog and statistics only; nothing ran.
        </div>
      </aside>
    </div>
  );

  const foot = (
    <footer className="change-foot">
      <span className="muted">
        {rv.policy ? `Policy: ${rv.policy} · ` : ""}
        {needsStaging
          ? rv.staging.length > 0
            ? "runs on staging first, then here after you approve it"
            : "needs a staging run first, and no saved connection is marked staging"
          : production
            ? "Production: changes run after you approve them here"
            : environment === "staging"
              ? "Staging: changes run when you choose"
              : "Local: changes run when you choose"}
      </span>
      {checking === "review" && <span className="muted">Checking…</span>}
      <div className="spacer" />
      {finished ? (
        <>
          <button className="btn" onClick={saveFile}>
            Save as migration file
          </button>
          <button className="btn primary" onClick={onDone}>
            Done
          </button>
        </>
      ) : (
        <>
          <button className="btn" onClick={reject} disabled={running}>
            Reject
          </button>
          <button className="btn" onClick={() => setEditing(rv.statement)} disabled={busy || editing !== null}>
            Edit SQL
          </button>
          <button className="btn" onClick={saveFile} disabled={blocked}>
            Save as migration file
          </button>
          {rv.staging.length > 1 && (
            <select
              className="select"
              aria-label="Staging connection"
              value={stagingId}
              onChange={(e) => setStagingId(e.target.value)}
              disabled={busy}
            >
              {rv.staging.map((s) => (
                <option key={s.id} value={s.id}>
                  {s.name}
                </option>
              ))}
            </select>
          )}
          {rv.staging.length > 0 && (
            <button
              className="btn"
              onClick={runOnStaging}
              disabled={busy || blocked || editing !== null}
              title={`Runs this statement on ${rv.staging.find((s) => s.id === stagingId)?.name ?? "staging"}, as written`}
            >
              {rv.staging.length === 1 ? `Run on ${rv.staging[0].name} first` : "Run on staging first"}
            </button>
          )}
          <button
            className={`btn ${production ? "prod" : "primary"}`}
            onClick={start}
            disabled={busy || blocked || editing !== null || needsStaging}
            title={
              needsStaging ? `The policy ${rv.policy} runs schema changes on a staging connection first` : undefined
            }
          >
            {production
              ? armed
                ? `Click again to run on ${connection}`
                : "Approve and run on production"
              : `Run on ${connection}`}
          </button>
        </>
      )}
    </footer>
  );

  return page(body, foot);
}

function RunResult({
  run,
  now,
  progress,
  production,
  connection,
  rollback,
  onStop,
  onReview,
}: {
  run: RunState;
  now: number;
  progress: ChangeProgress | null;
  production: boolean;
  connection: string;
  rollback: string;
  onStop: () => void;
  onReview: (sql: string) => void;
}) {
  switch (run.state) {
    case "idle":
      return null;
    case "running": {
      const pct =
        progress && progress.total > 0 ? Math.min(100, Math.round((progress.done / progress.total) * 100)) : -1;
      return (
        <div className="change-card tone-info" role="status">
          <span className="strong">
            Running on {connection} · {seconds(now - run.started)}
          </span>
          {progress?.phase && (
            <span>
              {progress.phase}
              {pct >= 0 && ` · ${pct}%`}
            </span>
          )}
          {pct >= 0 && (
            <div className="change-bar" aria-hidden="true">
              <div style={{ width: `${pct}%` }} />
            </div>
          )}
          <div>
            <button className="btn danger" onClick={onStop}>
              Stop
            </button>
          </div>
        </div>
      );
    }
    case "done":
      return (
        <div className="change-card tone-good" role="status">
          <span className="strong">
            Done on {connection}
            {production ? " (production)" : ""} in {seconds(run.ms)}
          </span>
          <span>It is kept in History with the statement.</span>
          {rollback && (
            <div>
              <button className="btn" onClick={() => onReview(rollback)}>
                Review the rollback
              </button>
            </div>
          )}
        </div>
      );
    case "failed":
    case "stopped":
      return (
        <div className="change-card tone-bad" role="alert">
          <span className="strong">{run.state === "failed" ? "It failed" : "Stopped"}</span>
          {run.state === "failed" && <span>{run.error}</span>}
          {run.invalid ? (
            <>
              <span>
                It left an invalid index, <span className="m">{run.invalid}</span>, which slows writes and serves no
                query.
              </span>
              <div>
                <button className="btn" onClick={() => onReview(`DROP INDEX CONCURRENTLY IF EXISTS ${run.invalid}`)}>
                  Review dropping it
                </button>
              </div>
            </>
          ) : (
            run.state === "stopped" && <span>Nothing was left behind.</span>
          )}
        </div>
      );
  }
}

function stagingSize(r: StagingRunData) {
  const size = r.checks.find((c) => c.name === "Table size");
  return size ? `The table there: ${size.value}. ` : "";
}

function levelClass(l: string) {
  return l === Level.LevelBad ? "bad" : l === Level.LevelWarn ? "warn" : "ok";
}

function seconds(ms: number) {
  if (ms < 1000) return `${Math.max(0, Math.round(ms))} ms`;
  const s = ms / 1000;
  if (s < 90) return `${s < 10 ? s.toFixed(1) : Math.round(s)} s`;
  return `${Math.floor(s / 60)} min ${Math.round(s % 60)} s`;
}

function cost(c: number) {
  return c < 0 ? "–" : Math.round(c).toLocaleString("en-US");
}

function plural(n: number, one: string, many: string) {
  return `${n} ${n === 1 ? one : many}`;
}

/** How a query's cost changed, in words. */
export function costChange(before: number, after: number): { text: string; level: string } {
  if (before < 0 || after < 0) return { text: "–", level: "muted" };
  if (after < before * 0.95) return { text: `${times(before / Math.max(after, 0.01))} lower`, level: "ok" };
  if (after > before * 1.05) return { text: `${times(after / Math.max(before, 0.01))} higher`, level: "bad" };
  return { text: "No change", level: "muted" };
}

function times(r: number) {
  return `${r >= 10 ? Math.round(r) : r.toFixed(1).replace(/\.0$/, "")}×`;
}
