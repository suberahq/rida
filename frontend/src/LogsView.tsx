import { Clipboard } from "@wailsio/runtime";
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { api, type ActivityLine, type LogCursor, type LogLine, type SessionInfo } from "./api";
import { fmtLogTime, LEVEL_GROUPS, levelGroup, matches, parseSearch, pidsIn, type LevelGroup } from "./logs";

type Source = "server" | "activity";

interface Props {
  id: string;
  active: boolean;
  session: SessionInfo;
  /** A query is running in the session; reads of the server log wait for it. */
  busy: boolean;
  /** Opens SQL in a new query tab. */
  onOpenSql: (sql: string) => void;
}

/** Lines kept per source; older ones are dropped. */
const KEEP = 5000;
/** Lines drawn; the latest matching ones. */
const DRAW = 1000;
const POLL_MS = 2000;

interface ServerRow extends LogLine {
  key: number;
}

const isBusy = (err: unknown) => String(err instanceof Error ? err.message : err).includes("already running");

/**
 * LogsView is the design's log viewer: the server's log, read over the
 * connection and followed as it grows, and Rida's own activity log.
 */
export function LogsView({ id, active, session, busy, onOpenSql }: Props) {
  const canRead = session.capabilities.ServerLog;
  const [source, setSource] = useState<Source>(canRead ? "server" : "activity");
  const [lines, setLines] = useState<ServerRow[]>([]);
  const [activity, setActivity] = useState<ActivityLine[]>([]);
  const [file, setFile] = useState("");
  const [unavailable, setUnavailable] = useState<{ kind: string; reason: string } | null>(null);
  const [error, setError] = useState("");
  const [loaded, setLoaded] = useState(false);
  const [live, setLive] = useState(true);
  const [levels, setLevels] = useState<Set<LevelGroup>>(new Set());
  const [search, setSearch] = useState("");
  const [picked, setPicked] = useState<number | null>(null);
  const [copied, setCopied] = useState(false);

  const cursor = useRef<LogCursor>({ file: "", offset: 0 });
  const seq = useRef(0);
  const nextKey = useRef(0);
  const inFlight = useRef(false);
  const busyRef = useRef(busy);
  busyRef.current = busy;
  const scroller = useRef<HTMLDivElement>(null);
  const atBottom = useRef(true);

  async function readServer() {
    if (!canRead || inFlight.current || busyRef.current) return;
    inFlight.current = true;
    try {
      const r = await api.logs.server(session.id, cursor.current);
      if (r.unavailable) {
        setUnavailable({ kind: r.unavailable, reason: r.reason });
        return;
      }
      setUnavailable(null);
      setError("");
      const c = r.chunk;
      cursor.current = c.next;
      setFile(c.next.file);
      const fresh = c.lines.map((l) => ({ ...l, key: ++nextKey.current }));
      setLines((old) => {
        const all = c.rotated ? fresh : old.concat(fresh);
        return all.length > KEEP ? all.slice(all.length - KEEP) : all;
      });
    } catch (err) {
      if (!isBusy(err)) setError(err instanceof Error ? err.message : String(err));
    } finally {
      inFlight.current = false;
      setLoaded(true);
    }
  }

  async function readActivity() {
    try {
      const fresh = await api.logs.activity(seq.current);
      if (fresh.length === 0) return;
      seq.current = fresh[fresh.length - 1].seq;
      setActivity((old) => {
        const all = old.concat(fresh);
        return all.length > KEEP ? all.slice(all.length - KEEP) : all;
      });
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    }
  }

  // Read when shown, then follow while live. Reading the server log
  // waits while a query runs, since it uses the same connection.
  useEffect(() => {
    if (!active) return;
    const read = () => (source === "server" ? readServer() : readActivity());
    read();
    if (!live) return;
    const t = setInterval(read, POLL_MS);
    return () => clearInterval(t);
  }, [active, live, source, busy]);

  const query = useMemo(() => parseSearch(search), [search]);
  const shownServer = useMemo(
    () =>
      lines.filter(
        (l) =>
          (levels.size === 0 || levels.has(levelGroup(l.level))) &&
          matches([l.message, l.detail, l.statement, l.user, l.sqlState, l.hint, l.context], l.pid, query),
      ),
    [lines, levels, query],
  );
  const shownActivity = useMemo(
    () =>
      activity.filter(
        (e) => (levels.size === 0 || levels.has(levelGroup(e.level))) && matches([e.message, ...e.attrs], -1, { ...query, pid: null }),
      ),
    [activity, levels, query],
  );
  const counts = useMemo(() => {
    const c: Record<LevelGroup, number> = { error: 0, warning: 0, log: 0 };
    if (source === "server") for (const l of lines) c[levelGroup(l.level)]++;
    else for (const e of activity) c[levelGroup(e.level)]++;
    return c;
  }, [source, lines, activity]);

  const shownCount = source === "server" ? shownServer.length : shownActivity.length;
  const drawnServer = shownServer.slice(-DRAW);
  const drawnActivity = shownActivity.slice(-DRAW);
  const pickedLine = source === "server" ? lines.find((l) => l.key === picked) : undefined;
  const pickedEntry = source === "activity" ? activity.find((e) => e.seq === picked) : undefined;

  // Follow the end of the log while it is in view.
  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && atBottom.current) el.scrollTop = el.scrollHeight;
  }, [drawnServer.length, drawnActivity.length, source, lines, activity]);

  const toggleLevel = (g: LevelGroup) =>
    setLevels((s) => {
      const n = new Set(s);
      if (n.has(g)) n.delete(g);
      else n.add(g);
      return n;
    });
  const switchSource = (s: Source) => {
    setSource(s);
    setPicked(null);
    atBottom.current = true;
  };
  const copy = (text: string) =>
    Clipboard.SetText(text)
      .then(() => {
        setCopied(true);
        setTimeout(() => setCopied(false), 1500);
      })
      .catch((e) => setError(String(e)));

  let body: React.ReactNode;
  if (source === "server" && !canRead) body = <div className="empty">This database has no server log Rida can read.</div>;
  else if (source === "server" && unavailable) body = <Unavailable kind={unavailable.kind} reason={unavailable.reason} />;
  else if (error && (source === "activity" || lines.length === 0)) body = <div className="message failed">{error}</div>;
  else if (source === "server" && !loaded)
    body = <div className="empty">{busy ? "Waiting for the running query to finish…" : "Reading the server log…"}</div>;
  else if (shownCount === 0)
    body = <div className="empty">{(source === "server" ? lines.length : activity.length) === 0 ? "Nothing logged yet." : "No lines match."}</div>;
  else if (source === "server")
    body = (
      <table className="data-table log-table">
        <thead>
          <tr>
            <th className="col-time">Time</th>
            <th className="col-level">Level</th>
            <th className="col-pid num">PID</th>
            <th className="col-user">User</th>
            <th>Message</th>
          </tr>
        </thead>
        <tbody>
          {drawnServer.map((l) => (
            <tr key={l.key} className={l.key === picked ? "selected" : ""} aria-selected={l.key === picked} onClick={() => setPicked(l.key)}>
              <td className="m muted">{fmtLogTime(l.time)}</td>
              <td>
                <span className={`level-badge ${levelGroup(l.level)}`}>{l.level || "—"}</span>
              </td>
              <td className="m num">{l.pid || ""}</td>
              <td>{l.user}</td>
              <td className="m" title={l.message}>
                {oneLine(l.message)}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    );
  else
    body = (
      <table className="data-table log-table">
        <thead>
          <tr>
            <th className="col-time">Time</th>
            <th className="col-level">Level</th>
            <th className="col-msg">Message</th>
            <th>Details</th>
          </tr>
        </thead>
        <tbody>
          {drawnActivity.map((e) => (
            <tr key={e.seq} className={e.seq === picked ? "selected" : ""} aria-selected={e.seq === picked} onClick={() => setPicked(e.seq)}>
              <td className="m muted">{fmtLogTime(e.time.replace("T", " ").replace(/Z$/, " UTC"))}</td>
              <td>
                <span className={`level-badge ${levelGroup(e.level)}`}>{e.level}</span>
              </td>
              <td>{e.message}</td>
              <td className="m muted">{e.attrs.join("  ")}</td>
            </tr>
          ))}
        </tbody>
      </table>
    );

  return (
    <div
      className={`tab-view${active ? "" : " inactive"}`}
      role="tabpanel"
      id={`tabpanel-${id}`}
      aria-labelledby={`tab-${id}`}
      inert={!active}
    >
      <div className="tab-main">
        <div className="schema-bar">
          <div className="segmented" role="group" aria-label="Log">
            <button aria-pressed={source === "server"} onClick={() => switchSource("server")}>
              Server log
            </button>
            <button aria-pressed={source === "activity"} onClick={() => switchSource("activity")}>
              Rida activity
            </button>
          </div>
          <div className="level-toggles" role="group" aria-label="Levels">
            {LEVEL_GROUPS.map((g) => (
              <button
                key={g.group}
                className={`level-toggle ${g.group}${levels.has(g.group) ? " on" : ""}`}
                aria-pressed={levels.has(g.group)}
                onClick={() => toggleLevel(g.group)}
              >
                {g.label} · {counts[g.group].toLocaleString("en-US")}
              </button>
            ))}
          </div>
          <input
            className="history-search"
            type="search"
            aria-label="Search logs"
            placeholder={source === "server" ? "Search messages, or type pid:8812" : "Search messages"}
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
          <div className="spacer" />
          <button className={`btn small live-toggle${live ? " on" : ""}`} aria-pressed={live} onClick={() => setLive((l) => !l)}>
            {live ? "Live tail on" : "Live tail off"}
          </button>
        </div>
        <div
          className="results log-scroller"
          ref={scroller}
          onScroll={(e) => {
            const el = e.currentTarget;
            atBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
          }}
        >
          {body}
        </div>
        <div className="schema-foot muted">
          <span>
            {source === "server"
              ? file
                ? `Reading ${file} over the connection.`
                : "Reading the server log over the connection."
              : "Rida's own log: IDs, states and timings, never SQL or passwords."}
          </span>
          <div className="spacer" />
          <span>
            {shownCount > DRAW ? `latest ${DRAW.toLocaleString("en-US")} of ` : ""}
            {shownCount.toLocaleString("en-US")} {shownCount === 1 ? "line" : "lines"}
            {live ? (busy && source === "server" ? " · waiting for the query" : " · following") : " · paused"}
          </span>
          <button className="btn small" onClick={() => setLive((l) => !l)}>
            {live ? "Pause" : "Follow"}
          </button>
        </div>
      </div>
      {pickedLine && (
        <aside className="row-details" aria-label="Selected log line">
          <div className="row-details-head">
            <div style={{ minWidth: 0 }}>
              <span className={`level-badge ${levelGroup(pickedLine.level)}`}>{pickedLine.level || "Line"}</span>
              <h2 className="row-details-title log-message">{pickedLine.message}</h2>
            </div>
            <button className="btn icon" onClick={() => setPicked(null)} aria-label="Close line details" title="Close">
              ×
            </button>
          </div>
          {pickedLine.detail && <div className="log-detail">{pickedLine.detail}</div>}
          <dl className="history-facts">
            <Fact label="Time" value={pickedLine.time} mono />
            <Fact label="PID" value={pickedLine.pid ? String(pickedLine.pid) : ""} mono />
            <Fact label="User" value={pickedLine.user} />
            <Fact label="Database" value={pickedLine.database} />
            <Fact label="Application" value={pickedLine.application} />
            <Fact label="SQLSTATE" value={pickedLine.sqlState} mono />
          </dl>
          {pickedLine.statement && (
            <section className="row-refs">
              <h3>Statement</h3>
              <pre className="history-sql m">{pickedLine.statement}</pre>
            </section>
          )}
          {pickedLine.hint && (
            <section className="row-refs">
              <h3>Hint</h3>
              <div>{pickedLine.hint}</div>
            </section>
          )}
          {pickedLine.context && (
            <section className="row-refs">
              <h3>Context</h3>
              <pre className="history-sql m">{pickedLine.context}</pre>
            </section>
          )}
          <div className="details-actions">
            {pickedLine.pid > 0 && (
              <button className="btn" onClick={() => setSearch(`pid:${pickedLine.pid}`)}>
                Show lines from PID {pickedLine.pid}
              </button>
            )}
            {pidsIn(pickedLine.detail, pickedLine.pid).map((p) => (
              <button key={p} className="btn" onClick={() => setSearch(`pid:${p}`)}>
                Show lines from PID {p}
              </button>
            ))}
            <button className="btn" onClick={() => copy(lineText(pickedLine))}>
              {copied ? "Copied" : "Copy line"}
            </button>
            {pickedLine.statement && (
              <button className="btn" onClick={() => onOpenSql(pickedLine.statement)}>
                Open statement in editor
              </button>
            )}
          </div>
        </aside>
      )}
      {pickedEntry && (
        <aside className="row-details" aria-label="Selected log line">
          <div className="row-details-head">
            <div style={{ minWidth: 0 }}>
              <span className={`level-badge ${levelGroup(pickedEntry.level)}`}>{pickedEntry.level}</span>
              <h2 className="row-details-title log-message">{pickedEntry.message}</h2>
            </div>
            <button className="btn icon" onClick={() => setPicked(null)} aria-label="Close line details" title="Close">
              ×
            </button>
          </div>
          <dl className="history-facts">
            <Fact label="Time" value={pickedEntry.time} mono />
            {pickedEntry.attrs.map((a) => {
              const i = a.indexOf("=");
              return <Fact key={a} label={a.slice(0, i)} value={a.slice(i + 1)} mono />;
            })}
          </dl>
          <div className="details-actions">
            <button className="btn" onClick={() => copy(`${pickedEntry.time} ${pickedEntry.level} ${pickedEntry.message} ${pickedEntry.attrs.join(" ")}`)}>
              {copied ? "Copied" : "Copy line"}
            </button>
          </div>
        </aside>
      )}
    </div>
  );
}

function Fact({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  if (!value) return null;
  return (
    <>
      <dt>{label}</dt>
      <dd className={mono ? "m" : ""}>{value}</dd>
    </>
  );
}

function Unavailable({ kind, reason }: { kind: string; reason: string }) {
  return (
    <div className="empty log-unavailable">
      {kind === "no-access" ? (
        <p>Your user isn't allowed to read the server log. It needs a superuser, or EXECUTE on pg_current_logfile, pg_stat_file and pg_read_binary_file.</p>
      ) : kind === "no-file" ? (
        <p>
          This server doesn't write its log to a file, so there is nothing to read over the connection. Turn on logging_collector, ideally with
          jsonlog in log_destination, to see it here.
        </p>
      ) : (
        <p>This database has no server log Rida can read.</p>
      )}
      <p className="muted">{reason}</p>
    </div>
  );
}

/** A log line as the server would print it, for copying. */
function lineText(l: LogLine): string {
  const out = [`${l.time}${l.pid ? ` [${l.pid}]` : ""} ${l.level}:  ${l.message}`];
  if (l.sqlState) out[0] += ` (SQLSTATE ${l.sqlState})`;
  if (l.detail) out.push(`DETAIL:  ${l.detail}`);
  if (l.hint) out.push(`HINT:  ${l.hint}`);
  if (l.context) out.push(`CONTEXT:  ${l.context}`);
  if (l.statement) out.push(`STATEMENT:  ${l.statement}`);
  return out.join("\n");
}

function oneLine(s: string): string {
  const t = s.replace(/\s+/g, " ").trim();
  return t.length > 400 ? t.slice(0, 400) + "…" : t;
}
