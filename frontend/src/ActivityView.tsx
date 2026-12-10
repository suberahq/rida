import { useEffect, useMemo, useRef, useState } from "react";
import { api, type ServerActivity, type ServerSessionData, type SessionInfo, type SessionLock } from "./api";
import { SqlText } from "./SavedView";

interface Props {
  id: string;
  active: boolean;
  session: SessionInfo;
  /** The connection's environment; "production" and "" ask for the number to end a session. */
  environment: string;
}

type View = "sessions" | "locks" | "slow";
type State = "waiting" | "idle-tx" | "active" | "idle" | "other";

/** How often the page reads the server's sessions while shown. */
const REFRESH_MS = 2000;
/** A statement running this long is slow. */
const SLOW_MS = 5000;

/**
 * ActivityView is the activity monitor, as in the design: the server's
 * sessions with the ones causing trouble first, the locks they wait for,
 * and the statements running long, read every two seconds over a
 * connection of its own, so it answers while a query here runs.
 */
export function ActivityView({ id, active, session, environment }: Props) {
  const supported = session.capabilities.Activity;
  const [data, setData] = useState<ServerActivity | null>(null);
  const [error, setError] = useState("");
  const [paused, setPaused] = useState(false);
  const [view, setView] = useState<View>("sessions");
  const [hideIdle, setHideIdle] = useState(true);
  const [picked, setPicked] = useState<number | null>(null);
  const inFlight = useRef(false);

  async function read() {
    if (inFlight.current) return;
    inFlight.current = true;
    try {
      setData(await api.monitor.activity(session.id));
      setError("");
    } catch (err) {
      setError(errText(err));
    } finally {
      inFlight.current = false;
    }
  }

  useEffect(() => {
    if (!active || !supported || paused) return;
    read();
    const t = setInterval(() => document.visibilityState === "visible" && read(), REFRESH_MS);
    return () => clearInterval(t);
  }, [active, supported, paused, session.id]);

  const sessions = data?.sessions ?? [];
  const blocking = useMemo(() => blockingMap(sessions), [sessions]);
  const ordered = useMemo(
    () => [...sessions].sort((a, b) => rank(a, blocking) - rank(b, blocking) || age(b) - age(a)),
    [sessions, blocking],
  );
  const waiting = ordered.filter((s) => s.waitingLock);
  const slow = sessions
    .filter((s) => s.clientSession && (s.state === "active" || s.waitingLock) && s.queryMs >= SLOW_MS)
    .sort((a, b) => b.queryMs - a.queryMs);
  const listed =
    view === "locks"
      ? waiting
      : view === "slow"
        ? slow
        : hideIdle
          ? ordered.filter((s) => s.state !== "idle")
          : ordered;

  // The first session in trouble is shown until another is picked.
  const shownPid = picked ?? (listed[0] && rank(listed[0], blocking) < 3 ? listed[0].pid : null);
  const shown = sessions.find((s) => s.pid === shownPid) ?? null;

  if (!supported) {
    return (
      <div
        className={`tab-view activity-page${active ? "" : " inactive"}`}
        role="region"
        id={`page-${id}`}
        aria-label="Activity"
        inert={!active}
      >
        <header className="page-head">
          <h1>Activity</h1>
        </header>
        <p className="muted activity-empty">This database cannot list its sessions.</p>
      </div>
    );
  }

  return (
    <div
      className={`tab-view activity-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Activity"
      inert={!active}
    >
      <header className="page-head">
        <h1>Activity</h1>
        <div className="spacer" />
        <span className="muted">{paused ? "Paused" : `Refreshing every ${REFRESH_MS / 1000} s`}</span>
        <button className="btn" onClick={() => setPaused(!paused)}>
          {paused ? "Resume" : "Pause"}
        </button>
      </header>
      <div className="activity-tabs" role="tablist" aria-label="What to show">
        {(
          [
            ["sessions", "Sessions", sessions.length],
            ["locks", "Locks", waiting.length],
            ["slow", "Slow now", slow.length],
          ] as const
        ).map(([v, label, n]) => (
          <button
            key={v}
            role="tab"
            aria-selected={view === v}
            className={`activity-tab${view === v ? " on" : ""}`}
            onClick={() => setView(v)}
          >
            {label} · {data ? n.toLocaleString("en-US") : "…"}
          </button>
        ))}
        <div className="spacer" />
        {view === "sessions" && (
          <button
            className={`btn small${hideIdle ? " on" : ""}`}
            aria-pressed={hideIdle}
            onClick={() => setHideIdle(!hideIdle)}
          >
            Hide idle
          </button>
        )}
      </div>
      <div className="activity-body">
        <main className="activity-main">
          {error && <div className="re-card bad">{error}</div>}
          <div className="activity-scroll">
            <div className="activity-table m" role="table" aria-label={VIEW_LABEL[view]}>
              <div className={`activity-row activity-head ${view}`} role="row">
                <span role="columnheader">{sessions.some((s) => s.ref) ? "Query" : "PID"}</span>
                {view === "locks" ? (
                  <>
                    <span role="columnheader">Waits for</span>
                    <span role="columnheader">Blocked by</span>
                  </>
                ) : (
                  <>
                    <span role="columnheader">User</span>
                    <span role="columnheader">State</span>
                  </>
                )}
                <span role="columnheader">For</span>
                <span role="columnheader">Statement</span>
              </div>
              {listed.map((s) => (
                <button
                  key={s.pid}
                  role="row"
                  className={`activity-row ${view}${s.pid === shownPid ? " picked" : ""}`}
                  aria-selected={s.pid === shownPid}
                  onClick={() => setPicked(s.pid)}
                >
                  <span>
                    {s.pid}
                    {s.pid === session.processId && <span className="you-tag">this window</span>}
                  </span>
                  {view === "locks" ? (
                    <>
                      <span title={waitsFor(s)}>{waitsFor(s)}</span>
                      <span>{s.blockedBy.join(", ")}</span>
                    </>
                  ) : (
                    <>
                      <span title={s.application ? `${s.user} · ${s.application}` : s.user}>{s.user || s.kind}</span>
                      <span>
                        <StatePill s={s} />
                      </span>
                    </>
                  )}
                  <span>{fmtAge(age(s))}</span>
                  <span className={s.query ? undefined : "muted"}>{oneLine(s)}</span>
                </button>
              ))}
              {data && listed.length === 0 && <p className="muted activity-none">{EMPTY[view]}</p>}
            </div>
          </div>
          <p className="muted activity-note">
            {listNote(view, listed.length, sessions.length)}
            {data?.truncated && " Only the first 2,000 sessions are read."}
            {sessions.some((s) => s.hidden) &&
              " Some statements are hidden: this user may not see other users' sessions."}
          </p>
        </main>
        <aside className="activity-side" aria-label="Selected session">
          {shown ? (
            <SessionDetails
              key={shown.pid}
              s={shown}
              all={sessions}
              blocks={blocking.get(shown.pid) ?? []}
              own={shown.pid === session.processId}
              confirm={environment === "production" || environment === ""}
              noCancel={data?.noCancel ?? ""}
              noEnd={data?.noEnd ?? ""}
              sessionId={session.id}
              onPick={setPicked}
              onDone={read}
            />
          ) : picked !== null && data ? (
            <p className="muted">Session {picked} has ended.</p>
          ) : (
            <p className="muted">
              {data ? "Nothing is waiting or blocking. Pick a session to see what it holds." : "Reading the sessions…"}
            </p>
          )}
        </aside>
      </div>
    </div>
  );
}

function SessionDetails({
  s,
  all,
  blocks,
  own,
  confirm,
  noCancel,
  noEnd,
  sessionId,
  onPick,
  onDone,
}: {
  s: ServerSessionData;
  all: ServerSessionData[];
  blocks: number[];
  own: boolean;
  confirm: boolean;
  /** Why the engine cannot cancel a statement, or end a session, if it cannot. */
  noCancel: string;
  noEnd: string;
  sessionId: string;
  onPick: (pid: number) => void;
  onDone: () => void;
}) {
  const [ending, setEnding] = useState(false);
  const [typed, setTyped] = useState("");
  const [working, setWorking] = useState(false);
  const [error, setError] = useState("");
  const [done, setDone] = useState("");
  const state = stateOf(s);
  const held = s.locks.filter((l) => l.granted);
  const blocked = blocks.map((pid) => all.find((x) => x.pid === pid)).filter((x): x is ServerSessionData => !!x);
  const running = s.state === "active" || s.waitingLock;

  async function act(what: "cancel" | "end") {
    setWorking(true);
    setError("");
    try {
      if (what === "cancel") await api.monitor.cancelStatement(sessionId, s.pid);
      else await api.monitor.endSession(sessionId, s.pid, typed);
      setDone(what === "cancel" ? "Statement cancelled." : "Session ended.");
      setEnding(false);
      onDone();
    } catch (err) {
      setError(errText(err));
    } finally {
      setWorking(false);
    }
  }

  return (
    <>
      <div className="activity-title">
        <span>
          {s.ref ? "Query" : "Session"} <span className="m">{s.pid}</span>
        </span>
        <span className={STATE_TONE[state]}>
          {capitalize(stateLabel(s, true))} · {fmtAge(age(s))}
        </span>
      </div>
      {s.query ? (
        <SqlText sql={s.query} />
      ) : (
        <p className="muted">{s.hidden ? "The statement is hidden from this user." : `No statement: ${s.kind}.`}</p>
      )}
      <dl className="kv-list activity-kv">
        <div>
          <dt>User and app</dt>
          <dd>{[s.user, s.application].filter(Boolean).join(" · ") || s.kind}</dd>
        </div>
        {s.ref && (
          <div>
            <dt>Query ID</dt>
            <dd className="m">{s.ref}</dd>
          </div>
        )}
        {s.client && (
          <div>
            <dt>Client</dt>
            <dd className="m">{s.client}</dd>
          </div>
        )}
        {s.database && (
          <div>
            <dt>Database</dt>
            <dd>{s.database}</dd>
          </div>
        )}
        {s.xactMs >= 0 && (
          <div>
            <dt>Transaction open for</dt>
            <dd>{fmtAge(s.xactMs)}</dd>
          </div>
        )}
        {held.length > 0 && (
          <div>
            <dt>Holds</dt>
            <dd>
              {held.slice(0, 3).map((l, i) => (
                <span key={i} className="activity-lock">
                  {lockText(l)}
                </span>
              ))}
              {held.length > 3 && <span className="muted">and {held.length - 3} more</span>}
            </dd>
          </div>
        )}
        {s.waitingLock && (
          <div>
            <dt>Waits for</dt>
            <dd>{waitsFor(s)}</dd>
          </div>
        )}
        {s.blockedBy.length > 0 && (
          <div>
            <dt>Blocked by</dt>
            <dd>
              <PidLinks pids={s.blockedBy} onPick={onPick} />
            </dd>
          </div>
        )}
        <div>
          <dt>Blocking</dt>
          <dd className={blocks.length ? "bad" : undefined}>
            {blocks.length ? (
              <>
                {plural(blocks.length, "session")} (<PidLinks pids={blocks} onPick={onPick} />)
              </>
            ) : (
              "None"
            )}
          </dd>
        </div>
      </dl>
      {blocked.length > 0 && (
        <div className="re-card bad-soft">
          <strong className="bad">
            This session is blocking {blocked.length === 1 ? "another" : `${blocked.length} others`}
          </strong>
          <span>
            {blocked[0].pid} has waited {fmtAge(age(blocked[0]))} for {waitsFor(blocked[0])}.
            {state === "idle-tx" && " The transaction was opened and never finished."}
          </span>
        </div>
      )}
      {done && <span className="ok">{done}</span>}
      {error && <div className="re-card bad">{error}</div>}
      {ending ? (
        <div className="re-card warn activity-confirm">
          <strong>End session {s.pid}?</strong>
          <span>
            Its open transaction is rolled back and its client is disconnected.
            {own && " It is this window's own connection: the query running here stops."}
          </span>
          {confirm && (
            <label className="field">
              Type {s.pid} to confirm
              <input
                className="re-input m narrow"
                value={typed}
                inputMode="numeric"
                autoFocus
                onChange={(e) => setTyped(e.target.value)}
                onKeyDown={(e) => e.key === "Enter" && typed.trim() === String(s.pid) && act("end")}
              />
            </label>
          )}
          <div className="row-gap">
            <button
              className="btn danger"
              disabled={working || (confirm && typed.trim() !== String(s.pid))}
              onClick={() => act("end")}
            >
              End session
            </button>
            <button className="btn" onClick={() => setEnding(false)}>
              Keep it
            </button>
          </div>
        </div>
      ) : (
        <div className="row-gap">
          {!noCancel && (
            <button
              className="btn"
              disabled={working || !running}
              title={running ? "Stop the statement; the session stays" : "Nothing is running"}
              onClick={() => act("cancel")}
            >
              Cancel statement
            </button>
          )}
          {!noEnd && (
            <button className="btn danger" disabled={working} onClick={() => setEnding(true)}>
              End session
            </button>
          )}
        </div>
      )}
      <div className="spacer-v" />
      <p className="muted activity-foot-note">
        {noEnd ? `${noEnd} ` : "Ending a session rolls back its open transaction."}
        {noCancel && ` ${noCancel}.`}
        {confirm && !noEnd && " On production, and on connections without an environment, you type its number first."}
        {own && " This is Rida's own connection for this window."}
      </p>
    </>
  );
}

function StatePill({ s }: { s: ServerSessionData }) {
  return <span className={`state-pill ${stateOf(s)}`}>{stateLabel(s, false)}</span>;
}

function PidLinks({ pids, onPick }: { pids: number[]; onPick: (pid: number) => void }) {
  return (
    <>
      {pids.map((p, i) => (
        <span key={p}>
          {i > 0 && ", "}
          <button className="link-btn m" onClick={() => onPick(p)}>
            {p}
          </button>
        </span>
      ))}
    </>
  );
}

const VIEW_LABEL: Record<View, string> = {
  sessions: "Sessions",
  locks: "Sessions waiting for a lock",
  slow: "Statements running long",
};

const EMPTY: Record<View, string> = {
  sessions: "No other sessions.",
  locks: "No session is waiting for a lock.",
  slow: `No statement has run longer than ${SLOW_MS / 1000} s.`,
};

const STATE_TONE: Record<State, string> = {
  waiting: "bad",
  "idle-tx": "warn",
  active: "ok",
  idle: "muted",
  other: "muted",
};

function stateOf(s: ServerSessionData): State {
  if (s.waitingLock) return "waiting";
  if (s.state.startsWith("idle in transaction")) return "idle-tx";
  if (s.state === "active") return "active";
  if (s.state === "idle") return "idle";
  return "other";
}

function stateLabel(s: ServerSessionData, long: boolean): string {
  switch (stateOf(s)) {
    case "waiting":
      return "waiting";
    case "idle-tx":
      if (s.state.includes("aborted")) return long ? "idle in a failed transaction" : "idle in failed tx";
      return long ? "idle in transaction" : "idle in tx";
    default:
      return s.state;
  }
}

/** Which sessions each session blocks. */
function blockingMap(sessions: ServerSessionData[]): Map<number, number[]> {
  const m = new Map<number, number[]>();
  for (const s of sessions)
    for (const b of s.blockedBy) {
      const list = m.get(b) ?? [];
      list.push(s.pid);
      m.set(b, list);
    }
  return m;
}

/** Problems first: blocking others, waiting, idle in a transaction; then the rest. */
function rank(s: ServerSessionData, blocking: Map<number, number[]>): number {
  if (blocking.has(s.pid)) return 0;
  switch (stateOf(s)) {
    case "waiting":
      return 1;
    case "idle-tx":
      return 2;
    case "active":
      return s.clientSession ? 3 : 4;
    case "other":
      return 5;
    default:
      return 6;
  }
}

/** How long the session has been as it is: its statement while running, else its state. */
function age(s: ServerSessionData): number {
  return s.state === "active" || s.waitingLock ? s.queryMs : s.stateMs;
}

function waitsFor(s: ServerSessionData): string {
  const l = s.locks.find((x) => !x.granted);
  if (!l) return s.waitEvent ? `a lock (${s.waitEvent})` : "a lock";
  // A session first in line for a row holds the row's lock and waits for
  // the transaction that changed it; the row says more than the transaction.
  if (l.kind === "transaction") {
    const row = s.locks.find((x) => x.granted && x.kind === "row");
    if (row) return lockText(row);
  }
  return lockText(l);
}

function lockText(l: SessionLock): string {
  if (l.kind === "transaction") return "a row another transaction changed";
  if (l.kind === "row") return l.relation ? `a row in ${l.relation}` : "a row";
  if (l.kind === "table") return `${l.mode} on ${l.relation || "a table in another database"}`;
  return `${l.mode} ${l.kind}`.trim();
}

function oneLine(s: ServerSessionData): string {
  if (s.hidden) return "(hidden)";
  if (!s.query) return s.clientSession ? "" : s.kind;
  return s.query.replace(/\s+/g, " ").trim();
}

function listNote(view: View, shown: number, total: number): string {
  if (view === "sessions")
    return shown === total
      ? `${plural(total, "session")}, problems first.`
      : `${shown.toLocaleString("en-US")} of ${plural(total, "session")} shown, problems first.`;
  if (view === "locks") return "Sessions waiting for a lock another session holds.";
  return `Statements running longer than ${SLOW_MS / 1000} s, longest first.`;
}

/** A duration as the design writes it: 0.2 s, 38 s, 12 min, 3 h 5 min. */
export function fmtAge(ms: number): string {
  if (ms < 0) return "";
  if (ms < 10_000) return `${(ms / 1000).toFixed(1).replace(/\.0$/, "")} s`;
  if (ms < 60_000) return `${Math.floor(ms / 1000)} s`;
  const min = Math.floor(ms / 60_000);
  if (min < 60) return `${min} min`;
  const h = Math.floor(min / 60);
  if (h < 48) return min % 60 ? `${h} h ${min % 60} min` : `${h} h`;
  return `${Math.floor(h / 24)} days`;
}

function plural(n: number, word: string): string {
  return `${n.toLocaleString("en-US")} ${n === 1 ? word : `${word}s`}`;
}

function capitalize(s: string): string {
  return s.charAt(0).toUpperCase() + s.slice(1);
}

function errText(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}
