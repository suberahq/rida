import { Clipboard } from "@wailsio/runtime";
import { useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  BackupFormat,
  BackupStage,
  onRestoreProgress,
  RestoreInto,
  type BackupInfo,
  type Environment,
  type RestoreCheck,
  type RestoreOptions,
  type RestorePrep,
  type RestoreProgress,
  type SessionInfo,
} from "./api";
import { describe, fmtTaken, verifiedLabel } from "./BackupView";
import { fmtBytes } from "./SchemaView";
import { fmtMs } from "./TabView";

interface Props {
  id: string;
  active: boolean;
  session: SessionInfo;
  environment: Environment | "";
  /** A backup to open, as chosen on the Backup screen; n changes to open it again. */
  request: { path: string; n: number } | null;
  /** Called after a restore into the current database, whose objects changed. */
  onChangedHere: () => void;
  onToast: (msg: string) => void;
}

const JOBS = [1, 2, 4, 8];

/** What the archive holds, as "7 tables, 2 views, 7 functions". */
function holds(counts: Record<string, number>): string {
  const kinds: [string, string, string][] = [
    ["TABLE", "table", "tables"],
    ["VIEW", "view", "views"],
    ["MATERIALIZED VIEW", "materialized view", "materialized views"],
    ["FUNCTION", "function", "functions"],
    ["PROCEDURE", "procedure", "procedures"],
    ["TRIGGER", "trigger", "triggers"],
    ["INDEX", "index", "indexes"],
    ["DICTIONARY", "dictionary", "dictionaries"],
    ["SEQUENCE", "sequence", "sequences"],
    ["TYPE", "type", "types"],
  ];
  const parts = kinds
    .filter(([k]) => (counts[k] ?? 0) > 0)
    .map(([k, one, many]) => `${counts[k]} ${counts[k] === 1 ? one : many}`);
  return parts.length ? parts.join(", ") : "nothing Rida lists";
}

/** "shop_restore_1206", from the day the backup was taken, kept new. */
function defaultName(database: string, taken: string, used: string[]): string {
  const d = new Date(taken);
  const two = (n: number) => String(n).padStart(2, "0");
  const base = `${database}_restore_${two(d.getMonth() + 1)}${two(d.getDate())}`
    .replace(/[^A-Za-z0-9_$-]+/g, "_")
    .slice(0, 60);
  let name = base;
  for (let n = 2; used.includes(name); n++) name = `${base}_${n}`;
  return name;
}

const NAME_RE = /^[A-Za-z_][A-Za-z0-9_$-]*$/;

/**
 * RestoreView is the design's Restore screen: a backup, where it goes,
 * which of its tables, and the checks before anything runs. Into a new
 * database nothing that exists is touched; into the current one the
 * restore runs in one transaction, so it changes all or nothing.
 */
export function RestoreView({ id, active, session, environment, request, onChangedHere, onToast }: Props) {
  const [prep, setPrep] = useState<RestorePrep | null>(null);
  const [prepError, setPrepError] = useState("");
  const [path, setPath] = useState("");
  const [check, setCheck] = useState<RestoreCheck | null>(null);
  const [checking, setChecking] = useState(false);
  const [checkError, setCheckError] = useState("");
  const [into, setInto] = useState<RestoreInto>(RestoreInto.IntoNew);
  const [newName, setNewName] = useState("");
  const [typed, setTyped] = useState("");
  const [skip, setSkip] = useState<string[]>([]);
  const [data, setData] = useState(true);
  const [post, setPost] = useState(true);
  const [privileges, setPrivileges] = useState(false);
  const [jobs, setJobs] = useState(4);
  const [command, setCommand] = useState("");
  const [job, setJob] = useState<RestoreProgress | null>(null);
  const [finished, setFinished] = useState<RestoreProgress | null>(null);
  const [error, setError] = useState("");
  const [added, setAdded] = useState("");
  const jobId = useRef("");
  const scriptRef = useRef(false);

  async function load() {
    try {
      const p = await api.restore.prepare(session.id);
      setPrep(p);
      if (p.copy) setInto(RestoreInto.IntoCurrent);
      setPrepError("");
    } catch (e) {
      setPrepError(String(e instanceof Error ? e.message : e));
    }
  }
  useEffect(() => {
    if (active) load();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active]);

  // A backup chosen on the Backup screen.
  useEffect(() => {
    if (request) open(request.path);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [request?.n]);

  async function open(p: string) {
    setPath(p);
    setCheck(null);
    setCheckError("");
    setError("");
    setFinished(null);
    setAdded("");
    setSkip([]);
    setTyped("");
    if (!p) return;
    setChecking(true);
    try {
      const c = await api.restore.inspect(session.id, p);
      setCheck(c);
      // A server whose databases are fixed restores only into the current one.
      if (c.script && !c.newDatabase) setInto(RestoreInto.IntoCurrent);
      const db = prep?.database ?? c.archive.info.meta?.database ?? "database";
      setNewName(defaultName(c.archive.info.meta?.database || db, c.archive.info.taken, c.databases));
      setData(true);
      setPost(true);
    } catch (e) {
      setCheckError(String(e instanceof Error ? e.message : e));
    } finally {
      setChecking(false);
    }
  }

  const database = prep?.database ?? "";
  const options: RestoreOptions = useMemo(
    () => ({
      path,
      into,
      database: into === RestoreInto.IntoNew ? newName.trim() : typed.trim(),
      skip,
      data,
      post,
      privileges,
      jobs: into === RestoreInto.IntoNew ? jobs : 1,
    }),
    [path, into, newName, typed, skip, data, post, privileges, jobs],
  );

  // The command follows the form.
  useEffect(() => {
    if (!check || !path) {
      setCommand("");
      return;
    }
    const t = setTimeout(() => {
      const o = into === RestoreInto.IntoCurrent ? { ...options, database } : options;
      api.restore
        .command(session.id, o)
        .then(setCommand)
        .catch(() => setCommand(""));
    }, 120);
    return () => clearTimeout(t);
  }, [check, path, options, into, database, session.id]);

  // Progress of the restore this screen started.
  useEffect(
    () =>
      onRestoreProgress((p) => {
        if (p.id !== jobId.current) return;
        setJob(p);
        if (p.state === "running") return;
        jobId.current = "";
        setJob(null);
        if (p.state === "done") {
          setFinished(p);
          if (p.into === RestoreInto.IntoCurrent) {
            onChangedHere();
            setTyped("");
          }
          onToast(
            p.errors > 0
              ? `Restored into ${p.database}, with ${p.errors} ${p.errors === 1 ? "error" : "errors"}`
              : `Restored into ${p.database}`,
          );
        } else if (p.state === "failed") {
          setError(p.error);
        } else {
          onToast(
            p.into === RestoreInto.IntoNew
              ? `Restore stopped; ${p.database} was removed`
              : scriptRef.current
                ? "Restore stopped; what ran before it stopped stays"
                : "Restore stopped; nothing changed",
          );
        }
      }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [],
  );

  async function start() {
    setError("");
    setFinished(null);
    setAdded("");
    try {
      const id = await api.restore.start(session.id, options);
      jobId.current = id;
      setJob({
        id,
        state: "running",
        stage: BackupStage.$zero,
        done: 0,
        total: 0,
        item: "",
        elapsedMs: 0,
        into: options.into,
        database: options.database,
      } as RestoreProgress);
    } catch (e) {
      setError(String(e instanceof Error ? e.message : e));
    }
  }

  async function addConnection(name: string) {
    try {
      const r = await api.addDatabase(session.id, name);
      setAdded(r.connection.name);
      onToast(
        r.keychainError
          ? `Added ${r.connection.name}, but its password was not saved: ${r.keychainError}`
          : `Added ${r.connection.name}; open it from the connection list`,
      );
    } catch (e) {
      onToast(String(e instanceof Error ? e.message : e));
    }
  }

  const a = check?.archive;
  const plain = a?.info.format === BackupFormat.FormatPlain;
  // A copy replaces the whole database; there is nothing to choose in it.
  const copy = !!check?.copy;
  // A script Rida runs itself, statement by statement; structure changes
  // in it cannot be rolled back.
  const script = !!check?.script;
  scriptRef.current = script;
  const tables = a?.tables ?? [];
  const running = job?.state === "running";
  const current = into === RestoreInto.IntoCurrent;
  const production = environment === "production";
  const replaced = tables.filter((t) => check && `${t.schema}.${t.name}` in check.existing);
  const blockers = current ? (check?.blockers ?? []).filter((b) => !skip.includes(b.table)) : [];
  const nameProblem = !newName.trim()
    ? "Name the new database"
    : !NAME_RE.test(newName.trim())
      ? "Use letters, digits, _ and -, starting with a letter"
      : check?.databases.includes(newName.trim())
        ? "A database with this name is already there"
        : "";
  const confirmed = typed.trim() === database && database !== "";
  const blocked =
    !check ||
    !!check.toolProblem ||
    running ||
    (!current && !!nameProblem) ||
    (current && (!confirmed || blockers.length > 0 || check.missingExtensions.length > 0)) ||
    (!plain && tables.length > 0 && skip.length === tables.length);
  const target = current ? database : newName.trim() || "a new database";

  if (!path || (!check && !checking && !checkError)) {
    return (
      <div
        className={`tab-view restore-view${active ? "" : " inactive"}`}
        role="region"
        id={`page-${id}`}
        aria-label="Restore"
        inert={!active}
      >
        <div className="tab-main restore-main">
          <div className="restore-body">
            <h2 className="result-title">Restore a backup</h2>
            {prepError && <div className="alert">{prepError}</div>}
            {prep?.problem && <div className="alert">{prep.problem}</div>}
            <div className="restore-pick">
              <div className="restore-pick-head">
                <span className="group-label">Backups of {database || "this database"}</span>
                <span className="spacer" />
                <button
                  className="btn"
                  disabled={!!prep?.problem}
                  onClick={async () => {
                    const p = await api.restore.chooseFile(prep?.dirShown ?? "~").catch(() => "");
                    if (p) open(p);
                  }}
                >
                  Open a file…
                </button>
              </div>
              {(prep?.backups ?? []).length === 0 ? (
                <div className="muted restore-pick-empty">
                  None in <span className="m">{prep?.dirShown ?? "…"}</span> yet. Open a file to restore one from
                  elsewhere.
                </div>
              ) : (
                <ul>
                  {prep!.backups.map((b) => (
                    <li key={b.path}>
                      <button className="restore-pick-item" disabled={!!prep?.problem} onClick={() => open(b.path)}>
                        <span className="m restore-file">{b.name}</span>
                        <span className="muted">{backupLine(b)}</span>
                      </button>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </div>
        </div>
      </div>
    );
  }

  return (
    <div
      className={`tab-view restore-view${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Restore"
      inert={!active}
    >
      <div className="tab-main restore-main">
        <div className="restore-body">
          <div className="restore-file-card">
            <span className="restore-file-text">
              <span className="m restore-file">{a?.info.name ?? path.split("/").pop()}</span>
              <span className="muted">{a ? backupLine(a.info, a.dumpedFrom) : checking ? "Reading…" : path}</span>
            </span>
            <span className="spacer" />
            <button className="btn" disabled={running} onClick={() => open("")}>
              Choose another
            </button>
          </div>
          {checkError && (
            <div className="alert" role="alert">
              {checkError}{" "}
              <button className="btn small" onClick={() => open(path)}>
                Try again
              </button>
            </div>
          )}
          {check?.toolProblem && <div className="alert">{check.toolProblem}</div>}
          {finished && (
            <div className={`side-card ${finished.errors > 0 ? "side-warn" : "side-info"} restore-done`} role="status">
              <strong>
                Restored into {finished.database} in {fmtMs(finished.elapsedMs)}
                {finished.errors > 0 && `, with ${finished.errors} ${finished.errors === 1 ? "error" : "errors"}`}
              </strong>
              {finished.warning && <pre className="m restore-errors">{finished.warning}</pre>}
              {finished.into === RestoreInto.IntoNew ? (
                <span className="restore-done-actions">
                  {added ? (
                    <span>
                      Saved as the connection <strong>{added}</strong>. Open it from the connection list to compare it
                      with this one.
                    </span>
                  ) : (
                    <>
                      <span>Nothing that existed changed. Add it as a connection to look inside and compare.</span>
                      <button className="btn small" onClick={() => addConnection(finished.database)}>
                        Add as a connection
                      </button>
                    </>
                  )}
                </span>
              ) : (
                <span>The tables list is reloaded.</span>
              )}
            </div>
          )}

          <fieldset className="restore-into" disabled={running}>
            <legend>Restore into</legend>
            {!copy && !(script && !check?.newDatabase) && (
              <label className={`restore-choice${!current ? " on" : ""}`}>
                <input
                  type="radio"
                  name="restore-into"
                  checked={!current}
                  onChange={() => setInto(RestoreInto.IntoNew)}
                />
                <span>
                  <strong>A new database</strong> <span className="chip">Recommended</span>
                  <br />
                  <span className="muted">
                    Nothing existing is touched. Compare, then switch over when you are sure.
                  </span>
                  <br />
                  <input
                    className={`input m restore-name${!current && nameProblem ? " bad" : ""}`}
                    value={newName}
                    aria-label="New database name"
                    aria-invalid={!current && !!nameProblem}
                    onFocus={() => setInto(RestoreInto.IntoNew)}
                    onChange={(e) => setNewName(e.target.value)}
                  />
                  {!current && nameProblem && <span className="bad restore-hint">{nameProblem}</span>}
                </span>
              </label>
            )}
            <label className={`restore-choice${current ? " on" : ""}`}>
              <input
                type="radio"
                name="restore-into"
                checked={current}
                onChange={() => setInto(RestoreInto.IntoCurrent)}
              />
              <span>
                <strong>The current database, {database}</strong>
                <br />
                <span className="muted">
                  {copy
                    ? "Replaces everything in it with the copy, all at once: anyone using it sees it as it was or as restored, never between. What changed since the copy was taken is lost."
                    : script
                      ? `Runs the script here, statement by statement${replaced.length > 0 ? `, making ${replaced.length} ${replaced.length === 1 ? "table" : "tables"} that already ${replaced.length === 1 ? "exists" : "exist"} again` : ""}. Structure changes cannot be rolled back, so if it fails or is stopped part way, what ran stays.`
                      : plain
                        ? "Runs the script here in one transaction. It adds to what is there: tables that exist already make it stop, and then nothing changes."
                        : replaced.length > 0
                          ? `Replaces ${replaced.length} ${replaced.length === 1 ? "table" : "tables"} that already ${replaced.length === 1 ? "exists" : "exist"}, in one transaction: if anything fails, nothing changes.`
                          : "In one transaction: if anything fails, nothing changes."}
                  {" Needs you to type the database name"}
                  {production ? ", on production." : "."}
                </span>
                {current && (
                  <>
                    <br />
                    <input
                      className="input m restore-name"
                      value={typed}
                      placeholder={database}
                      aria-label={`Type ${database} to confirm`}
                      onChange={(e) => setTyped(e.target.value)}
                    />
                    <span className="muted restore-hint">Type {database} to confirm</span>
                  </>
                )}
              </span>
            </label>
          </fieldset>

          {!plain && !copy && a && (
            <>
              <div className="restore-what-head">
                <span className="group-label">What to restore</span>
                <span className="muted">The archive holds {holds(a.counts)}</span>
                <span className="spacer" />
                {tables.length > 0 && (
                  <button
                    className="btn small"
                    disabled={running}
                    onClick={() => setSkip((s) => (s.length === 0 ? tables.map((t) => `${t.schema}.${t.name}`) : []))}
                  >
                    {skip.length === 0 ? "Clear" : "Select all"}
                  </button>
                )}
              </div>
              {tables.length > 0 ? (
                <div className="restore-table-wrap">
                  <table className="restore-table m">
                    <thead>
                      <tr>
                        <th aria-label="Restore" />
                        <th>Object</th>
                        <th className="num">Rows</th>
                        <th className="num">Size</th>
                        <th>In the target now</th>
                      </tr>
                    </thead>
                    <tbody>
                      {tables.map((t) => {
                        const key = `${t.schema}.${t.name}`;
                        const here = check?.existing[key];
                        return (
                          <tr key={key}>
                            <td>
                              <input
                                type="checkbox"
                                aria-label={key}
                                disabled={running}
                                checked={!skip.includes(key)}
                                onChange={(e) =>
                                  setSkip((s) => (e.target.checked ? s.filter((x) => x !== key) : [...s, key]))
                                }
                              />
                            </td>
                            <td>{t.schema === "public" ? t.name : key}</td>
                            <td className="num">
                              {!t.data ? (
                                <span className="muted">structure only</span>
                              ) : t.rows >= 0 ? (
                                `≈ ${t.rows.toLocaleString("en-US")}`
                              ) : (
                                "—"
                              )}
                            </td>
                            <td className="num">{t.bytes >= 0 ? fmtBytes(t.bytes) : "—"}</td>
                            <td>
                              {!current || here === undefined ? (
                                "New"
                              ) : (
                                <span className="warn-text">
                                  Replaced{here >= 0 ? ` · ≈ ${here.toLocaleString("en-US")} rows` : ""}
                                </span>
                              )}
                            </td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </div>
              ) : (
                <div className="muted">It holds no tables.</div>
              )}
              {skip.length > 0 && (
                <div className="muted">
                  Views, keys and grants that need the tables left out are left out with them.
                </div>
              )}
              <div className="restore-options">
                <label className="check">
                  <input
                    type="checkbox"
                    checked={data}
                    disabled={running}
                    onChange={(e) => setData(e.target.checked)}
                  />
                  <span>Restore data</span>
                </label>
                <label className="check">
                  <input
                    type="checkbox"
                    checked={post}
                    disabled={running}
                    onChange={(e) => setPost(e.target.checked)}
                  />
                  <span>Restore indexes and constraints</span>
                </label>
                <label className="check">
                  <input
                    type="checkbox"
                    checked={privileges}
                    disabled={running}
                    onChange={(e) => setPrivileges(e.target.checked)}
                  />
                  <span>Restore ownership and privileges</span>
                </label>
                <label className="field restore-jobs">
                  <span className="field-label">Parallel jobs</span>
                  <select
                    className="input"
                    value={current ? 1 : jobs}
                    disabled={running || current || a.info.format === BackupFormat.FormatPlain}
                    title={current ? "One transaction runs one statement at a time" : undefined}
                    onChange={(e) => setJobs(Number(e.target.value))}
                  >
                    {JOBS.map((n) => (
                      <option key={n} value={n}>
                        {n}
                      </option>
                    ))}
                  </select>
                </label>
              </div>
            </>
          )}
          {script && a && (
            <div className="muted">
              The script holds {holds(a.counts)}. It runs whole, statement by statement, and stops at the first that
              fails.
            </div>
          )}
          {plain && !script && a && (
            <div className="muted">
              A SQL script restores whole, with psql, in one transaction that stops at the first error.
            </div>
          )}
        </div>
        <footer className="backup-foot">
          {running ? (
            <>
              <span className="backup-progress" role="status">
                <span className="spinner" aria-hidden="true" />
                {job?.stage === BackupStage.StageCreating
                  ? "Creating the database"
                  : job?.stage === BackupStage.StageCleaning
                    ? "Undoing"
                    : "Restoring"}
                {job && job.total > 0 && script && (
                  <span className="m">
                    {" "}
                    · {fmtBytes(job.done)} of {fmtBytes(job.total)}
                  </span>
                )}
                {job && job.total > 0 && !copy && !script && (
                  <span className="m">
                    {" "}
                    · {job.done} of {job.total}
                  </span>
                )}
                {job?.item && <span className="m muted restore-item"> · {job.item}</span>}
                {job && <span className="m muted"> · {fmtMs(job.elapsedMs)}</span>}
              </span>
              <span className="spacer" />
              <button className="btn" onClick={() => job && api.restore.cancel(job.id)}>
                Stop
              </button>
            </>
          ) : (
            <>
              {error ? (
                <span className="bad backup-error" role="alert">
                  {current && !script ? `Nothing changed. ${error}` : error}
                </span>
              ) : (
                <span className="muted">
                  {copy
                    ? "Replaces the whole database at once"
                    : current && script
                      ? "Runs the script on what is there; it cannot be rolled back"
                      : current
                        ? "Replaces what is there, in one transaction"
                        : "Restoring into a new database changes nothing that exists"}
                </span>
              )}
              <span className="spacer" />
              <button className="btn" onClick={() => open("")}>
                Cancel
              </button>
              {!copy && !script && (
                <button
                  className="btn"
                  disabled={!command}
                  onClick={() =>
                    Clipboard.SetText(command)
                      .then(() => onToast("Command copied; it asks for the password"))
                      .catch(() => onToast("Could not copy"))
                  }
                >
                  Copy command
                </button>
              )}
              <button
                className={`btn ${current && production ? "prod" : "primary"}`}
                disabled={blocked}
                title={
                  current && !confirmed
                    ? `Type ${database} to restore into it`
                    : blockers.length > 0
                      ? "Objects outside the backup need tables it replaces"
                      : undefined
                }
                onClick={start}
              >
                Restore into {target}
              </button>
            </>
          )}
        </footer>
      </div>

      <aside className="row-details backup-side" aria-label="Checks before restoring">
        <h3 className="backup-side-title">Checks</h3>
        {check && copy ? (
          <CopyChecks check={check} />
        ) : check ? (
          <Checks check={check} current={current} privileges={privileges} plain={plain} blockers={blockers.length} />
        ) : (
          <div className="muted">{checking ? "Reading the backup…" : "—"}</div>
        )}
        {check && check.missingRoles.length > 0 && !plain && (
          <div className="side-card side-warn">
            <strong>
              {check.missingRoles.length === 1
                ? `Role ${check.missingRoles[0]} does not exist here`
                : `${check.missingRoles.length} roles do not exist here`}
            </strong>
            <span>
              {privileges
                ? "Restoring ownership and privileges fails for what they own or are granted. Leave that off, or create the roles first."
                : "What they own will be owned by you instead. Privileges are not restored."}
            </span>
          </div>
        )}
        {check?.versionProblem && (
          <div className="side-card side-warn">
            <strong>An older server</strong>
            <span>{check.versionProblem}</span>
          </div>
        )}
        {blockers.length > 0 && (
          <div className="side-card side-warn">
            <strong>In the way</strong>
            <span>
              These are not in the backup and need a table it replaces, so the restore would stop and change nothing.
              Leave the table out, drop them first, or restore into a new database.
            </span>
            <ul className="m restore-blockers">
              {blockers.slice(0, 8).map((b) => (
                <li key={b.object + b.table}>
                  {b.object} <span className="muted">needs {b.table}</span>
                </li>
              ))}
              {blockers.length > 8 && <li className="muted">and {blockers.length - 8} more</li>}
            </ul>
          </div>
        )}
        {command && (
          <div className="backup-command">
            <span className="group-label">What will run</span>
            <pre className="m code-block">{command}</pre>
            {command.includes("chosen-objects.list") && (
              <span className="muted">Rida writes the list of chosen objects when it runs.</span>
            )}
          </div>
        )}
        <div className="spacer" />
        <div className="side-card">
          <strong>After it finishes</strong>
          <span className="muted">
            {copy
              ? "The tables list reloads. Each restore is recorded in History. Back up first to be able to go back."
              : current
                ? "The tables list reloads. Each restore is recorded in History."
                : "Rida offers to add the new database as a connection, to compare it with this one. Each restore is recorded in History."}
          </span>
        </div>
      </aside>
    </div>
  );
}

/** "Taken 6 Dec 17:42 from shop-prod · PostgreSQL 16.4 · 408 MB · verified". */
function backupLine(b: BackupInfo, dumpedFrom?: string): string {
  const m = b.meta;
  const parts = [`Taken ${fmtTaken(b.taken)}${m?.connection ? ` from ${m.connection}` : ""}`];
  // A backup the engine took itself names the engine, as "MySQL 8.4.3";
  // pg_dump's name only its version.
  if (b.format === BackupFormat.FormatCopy || /^[A-Za-z]/.test(m?.tool ?? "")) {
    if (m?.tool) parts.push(m.tool);
  } else if (m?.server || dumpedFrom) {
    parts.push(`PostgreSQL ${m?.server || dumpedFrom}`);
  }
  parts.push(fmtBytes(b.size));
  if (m) {
    parts.push(describe(b).replace(/^Manual · /, ""));
    parts.push(verifiedLabel(b).toLowerCase());
  } else {
    parts.push(b.format === BackupFormat.FormatPlain ? "SQL script" : "archive");
  }
  return parts.join(" · ");
}

function Checks({
  check,
  current,
  privileges,
  plain,
  blockers,
}: {
  check: RestoreCheck;
  current: boolean;
  privileges: boolean;
  plain: boolean;
  blockers: number;
}) {
  const a = check.archive;
  const meta = a.info.meta;
  const schemas = current ? check.missingSchemasHere : check.missingSchemas;
  return (
    <dl className="backup-facts">
      <dt>Archive is readable</dt>
      <dd className="ok">{plain ? "A whole script" : "Passed"}</dd>
      <dt>Version</dt>
      <dd className={check.versionProblem ? "warn-text" : "ok"}>
        {a.dumpedFrom || "?"} → {check.server || "?"}
      </dd>
      <dt>Space it needs</dt>
      <dd className="m">{check.needed > 0 ? `about ${fmtBytes(check.needed)}` : "—"}</dd>
      {!plain && (
        <>
          <dt>Roles used by the backup</dt>
          <dd className={check.missingRoles.length > 0 ? (privileges ? "bad" : "warn-text") : "ok"}>
            {check.missingRoles.length === 0
              ? "All here"
              : `${check.missingRoles.length} missing: ${check.missingRoles.slice(0, 3).join(", ")}${check.missingRoles.length > 3 ? "…" : ""}`}
          </dd>
          <dt>Extensions</dt>
          <dd className={check.missingExtensions.length > 0 ? "bad" : "ok"}>
            {a.extensions.length === 0
              ? "None needed"
              : check.missingExtensions.length === 0
                ? "All available"
                : `Not on this server: ${check.missingExtensions.join(", ")}`}
          </dd>
          {schemas.length > 0 && (
            <>
              <dt>Schemas</dt>
              <dd className="m" title="The backup holds chosen tables, without their schemas">
                Makes {schemas.join(", ")} first
              </dd>
            </>
          )}
          {current && (
            <>
              <dt>In the way</dt>
              <dd className={blockers > 0 ? "bad" : "ok"}>{blockers > 0 ? `${blockers} objects` : "Nothing"}</dd>
            </>
          )}
        </>
      )}
      {meta && meta.durationMs > 0 && (
        <>
          <dt>The backup took</dt>
          <dd className="m" title="A restore usually takes longer, as it builds the indexes again">
            {fmtMs(meta.durationMs)}
          </dd>
        </>
      )}
    </dl>
  );
}

/** The checks on a copy: the engine read it through. */
function CopyChecks({ check }: { check: RestoreCheck }) {
  const meta = check.archive.info.meta;
  return (
    <dl className="backup-facts">
      <dt>The copy is whole</dt>
      <dd className={check.toolProblem ? "bad" : "ok"}>{check.toolProblem ? "No" : "Passed"}</dd>
      <dt>Version</dt>
      <dd className="m">
        {check.archive.dumpedFrom || "?"} → {check.server || "?"}
      </dd>
      <dt>Size</dt>
      <dd className="m">{check.needed > 0 ? fmtBytes(check.needed) : "—"}</dd>
      {meta?.connection && (
        <>
          <dt>Taken from</dt>
          <dd className="m">{meta.connection}</dd>
        </>
      )}
    </dl>
  );
}
