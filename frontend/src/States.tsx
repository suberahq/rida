import { useEffect, useRef, useState } from "react";
import { api, type ServerSessionData } from "./api";

// Empty, loading and error states, as in the design: what a screen shows
// when there is nothing to show, or something went wrong.

const ICONS = {
  table: (
    <>
      <rect x="3" y="4" width="18" height="16" rx="2" />
      <path d="M3 10h18M9 4v16" />
    </>
  ),
  saved: <path d="M7 4h10v16l-5-4-5 4z" />,
  lost: <path d="M4 4l16 16M8.5 8.5A6 6 0 0 0 6 13M12 7a6 6 0 0 1 6 6M12 17h.01" />,
  shield: <path d="M12 3l7 3v5c0 5-3 8-7 10-4-2-7-5-7-10V6z" />,
  search: (
    <>
      <circle cx="11" cy="11" r="7" />
      <path d="M21 21l-4.3-4.3" />
    </>
  ),
  filter: <path d="M4 5h16l-6 7v6l-4 2v-8z" />,
};

/** A state that fills its area: an icon, what is going on, and what to do. */
export function StatePanel({
  icon,
  title,
  children,
  actions,
}: {
  icon: keyof typeof ICONS;
  title: React.ReactNode;
  children?: React.ReactNode;
  actions?: React.ReactNode;
}) {
  return (
    <div className="state-panel" role="status">
      <svg
        width="36"
        height="36"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        className="state-icon"
        strokeWidth="1.5"
        strokeLinecap="round"
        strokeLinejoin="round"
        aria-hidden="true"
      >
        {ICONS[icon]}
      </svg>
      <span className="state-title">{title}</span>
      {children && <span className="state-text muted">{children}</span>}
      {actions && <div className="state-actions">{actions}</div>}
    </div>
  );
}

const SKELETON_WIDTHS = [
  [60, 70, 45, 80],
  [60, 65, 52, 80],
  [60, 60, 59, 80],
  [60, 55, 66, 80],
  [60, 50, 73, 80],
  [60, 45, 80, 80],
  [60, 70, 47, 80],
];

/** Rows that are on their way: placeholder bars, how long it has taken, and Cancel. */
export function LoadingRows({ label, onCancel }: { label: string; onCancel?: () => void }) {
  const started = useRef(performance.now());
  const [, tick] = useState(0);
  useEffect(() => {
    const t = setInterval(() => tick((n) => n + 1), 100);
    return () => clearInterval(t);
  }, []);
  const s = (performance.now() - started.current) / 1000;
  // A quick query is done before the placeholder would be seen.
  if (s < 0.2) return <div className="loading-rows" />;
  return (
    <div className="loading-rows" role="status" aria-label={label}>
      <div aria-hidden="true">
        {SKELETON_WIDTHS.map((w, i) => (
          <div key={i} className={`skeleton-row${i === 0 ? " head" : ""}`}>
            {w.map((pct, j) => (
              <span key={j} style={{ width: `${pct}%` }} />
            ))}
          </div>
        ))}
      </div>
      <div className="spacer" />
      <div className="loading-foot muted">
        {label} {s.toFixed(1)} s
        {onCancel && (
          <>
            {" · "}
            <button className="link-button" onClick={onCancel}>
              Cancel
            </button>
          </>
        )}
      </div>
    </div>
  );
}

/** Seconds between attempts to reconnect; the last repeats. */
const RETRY_SECONDS = [2, 5, 10, 20, 30];

/** Whether an error says the session's connection is gone. */
export const isLostError = (message: string) => message.startsWith("lost the connection to the server");

/**
 * The connection is gone: try again on a schedule, or now, keeping the
 * tab's pending changes. onReconnected runs once a connection is back.
 */
export function LostPanel({
  sessionId,
  name,
  pending,
  error,
  onReconnected,
}: {
  sessionId: string;
  name: string;
  pending: number;
  error: string;
  onReconnected: () => void;
}) {
  const [attempt, setAttempt] = useState(1);
  const [wait, setWait] = useState(RETRY_SECONDS[0]);
  const [trying, setTrying] = useState(false);
  const [lastError, setLastError] = useState(error);
  const [details, setDetails] = useState(false);
  const done = useRef(false);

  async function tryNow() {
    if (trying || done.current) return;
    setTrying(true);
    try {
      await api.reconnect(sessionId);
      done.current = true;
      onReconnected();
    } catch (err) {
      setLastError(err instanceof Error ? err.message : String(err));
      setAttempt((a) => a + 1);
      setWait(RETRY_SECONDS[Math.min(attempt, RETRY_SECONDS.length - 1)]);
    } finally {
      setTrying(false);
    }
  }

  // Count down to the next attempt, one second at a time.
  useEffect(() => {
    if (trying || done.current) return;
    if (wait <= 0) {
      void tryNow();
      return;
    }
    const t = setTimeout(() => setWait((w) => w - 1), 1000);
    return () => clearTimeout(t);
  }, [wait, trying]);

  return (
    <StatePanel
      icon="lost"
      title={`Lost the connection to ${name}`}
      actions={
        <>
          <button className="btn primary" disabled={trying} onClick={() => void tryNow()}>
            {trying ? "Reconnecting…" : "Reconnect now"}
          </button>
          <button className="btn" aria-expanded={details} onClick={() => setDetails(!details)}>
            Details
          </button>
        </>
      }
    >
      {pending > 0 && `Your ${pending === 1 ? "pending change is" : `${pending} pending changes are`} kept. `}
      {trying ? `Trying again, attempt ${attempt}.` : `Trying again in ${wait} s, attempt ${attempt}.`}
      {details && <span className="m state-details">{lastError}</span>}
    </StatePanel>
  );
}

/** Quotes a name for SQL when it needs it. */
export function quoteIdent(name: string): string {
  return /^[a-z_][a-z0-9_$]*$/.test(name) ? name : `"${name.replace(/"/g, '""')}"`;
}

/**
 * The database refused to let this role read a table. The fix is a grant,
 * which whoever runs the database can give.
 */
export function PermissionPanel({
  schema,
  name,
  role,
  error,
  onToast,
}: {
  schema: string;
  name: string;
  role: string;
  error: string;
  onToast: (t: string) => void;
}) {
  const [details, setDetails] = useState(false);
  const who = role ? quoteIdent(role) : "CURRENT_USER";
  // A schema the role cannot use stops it before any table's rights count.
  const onSchema = /permission denied for schema/i.test(error);
  const grant = onSchema
    ? `GRANT USAGE ON SCHEMA ${quoteIdent(schema)} TO ${who};`
    : `GRANT SELECT ON ${quoteIdent(schema)}.${quoteIdent(name)} TO ${who};`;
  const roleText = role ? `The role ${role}` : "This connection's role";
  return (
    <StatePanel
      icon="shield"
      title={`You cannot read ${name}`}
      actions={
        <>
          <button
            className="btn"
            onClick={() =>
              navigator.clipboard
                .writeText(grant)
                .then(() => onToast("Copied the GRANT. Whoever runs the database can run it."))
                .catch(() => onToast("Could not copy"))
            }
          >
            Copy the GRANT to request
          </button>
          <button className="btn" aria-expanded={details} onClick={() => setDetails(!details)}>
            Details
          </button>
        </>
      }
    >
      {onSchema
        ? `${roleText} has no USAGE right on the schema ${schema}. `
        : `${roleText} has no SELECT right on this table. `}
      This comes from the database, not from a Rida policy.
      {details && (
        <span className="m state-details">
          {error}
          {"\n\n"}
          {grant}
        </span>
      )}
    </StatePanel>
  );
}

/** The closest name to a search that found nothing, if one is close enough to be a typo. */
export function didYouMean(query: string, names: string[]): string | null {
  const q = query.trim().toLowerCase();
  if (q.length < 3) return null;
  let best: string | null = null;
  let bestDist = Math.max(1, Math.floor(q.length / 4)) + 1;
  for (const n of new Set(names)) {
    const d = distance(q, n.toLowerCase());
    if (d < bestDist) {
      best = n;
      bestDist = d;
    }
  }
  return best;
}

/** Edit distance: insertions, deletions, substitutions and swaps of neighbours. */
function distance(a: string, b: string): number {
  if (Math.abs(a.length - b.length) > 3) return Infinity;
  const d: number[][] = Array.from({ length: a.length + 1 }, (_, i) => [i, ...Array(b.length).fill(0)]);
  for (let j = 1; j <= b.length; j++) d[0][j] = j;
  for (let i = 1; i <= a.length; i++) {
    for (let j = 1; j <= b.length; j++) {
      const cost = a[i - 1] === b[j - 1] ? 0 : 1;
      d[i][j] = Math.min(d[i - 1][j] + 1, d[i][j - 1] + 1, d[i - 1][j - 1] + cost);
      if (i > 1 && j > 1 && a[i - 1] === b[j - 2] && a[i - 2] === b[j - 1])
        d[i][j] = Math.min(d[i][j], d[i - 2][j - 2] + 1);
    }
  }
  return d[a.length][b.length];
}

/** What the server says a running statement is doing, in words. */
export function serverDoing(s: ServerSessionData | undefined): string {
  if (!s) return "";
  if (s.waitingLock) {
    const lock = s.locks.find((l) => !l.granted && l.relation);
    const on = lock ? ` on ${lock.relation}` : "";
    const by =
      s.blockedBy.length === 1
        ? `, held by process ${s.blockedBy[0]}`
        : s.blockedBy.length > 1
          ? `, held by processes ${s.blockedBy.join(", ")}`
          : "";
    return `Waiting for a lock${on}${by}`;
  }
  switch (s.waitEvent) {
    case "":
      return s.state === "active" ? "The server is working on it" : "";
    case "DataFileRead":
      return "Reading table data from disk";
    case "ClientWrite":
      return "Sending rows";
    case "BufFileRead":
    case "BufFileWrite":
      return "Sorting or hashing in temporary files on disk";
    case "WALWrite":
    case "WALSync":
      return "Writing to the write-ahead log";
    case "PgSleep":
      return "Sleeping, as asked";
  }
  return `Waiting: ${s.waitEvent}`;
}

/**
 * RunningQuery is a statement while it runs: how long, what the server
 * says it is doing, and Cancel, which stops it on the server.
 */
export function RunningQuery({
  sessionId,
  pid,
  watch,
  onCancel,
}: {
  sessionId: string;
  /** The session's process on the server, to find it in the activity. */
  pid: number;
  /** The server can list its sessions, so what it does is shown. */
  watch: boolean;
  onCancel: () => void;
}) {
  const started = useRef(performance.now());
  const [, tick] = useState(0);
  const [doing, setDoing] = useState("");
  useEffect(() => {
    const t = setInterval(() => tick((n) => n + 1), 100);
    return () => clearInterval(t);
  }, []);
  useEffect(() => {
    if (!watch || !pid) return;
    let stop = false;
    let timer = 0;
    const look = async () => {
      try {
        const a = await api.monitor.activity(sessionId);
        if (!stop) setDoing(serverDoing(a.sessions.find((s) => s.pid === pid)));
      } catch {
        // Not knowing what the server does leaves the line out.
      }
      if (!stop) timer = window.setTimeout(look, 2000);
    };
    // A quick statement is done before it is worth asking.
    timer = window.setTimeout(look, 1000);
    return () => {
      stop = true;
      window.clearTimeout(timer);
    };
  }, [sessionId, pid, watch]);
  const s = (performance.now() - started.current) / 1000;
  if (s < 0.2) return <div className="running-query" />;
  return (
    <div className="running-query" role="status">
      <div className="running-bar" aria-hidden="true">
        <span />
      </div>
      <b>Running for {s.toFixed(1)} s</b>
      {doing && <span className="muted">{doing}</span>}
      <button className="btn small" onClick={onCancel}>
        Cancel <span className="kbd">Esc</span>
      </button>
      <span className="muted">Cancel stops the query on the server, not only here.</span>
    </div>
  );
}
