import { Clipboard } from "@wailsio/runtime";
import { useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  BackupFormat,
  BackupStage,
  BackupVerified,
  onBackupProgress,
  type BackupInfo,
  type BackupOptions,
  type BackupPrep,
  type BackupProgress,
  type DbObject,
  type Environment,
  type SessionInfo,
} from "./api";
import { fmtBytes } from "./SchemaView";
import { fmtMs } from "./TabView";
import { isRoutine } from "./objects";

interface Props {
  id: string;
  active: boolean;
  session: SessionInfo;
  environment: Environment | "";
  /** The tables and views, for backing up some of them. */
  objects: DbObject[];
  onToast: (msg: string) => void;
  /** Opens a backup on the Restore screen. */
  onRestore: (path: string) => void;
}

type What = "all" | "some" | "structure";

const FORMATS: { format: BackupFormat; label: string }[] = [
  { format: BackupFormat.FormatCustom, label: "Archive (.dump)" },
  { format: BackupFormat.FormatPlain, label: "Plain SQL (.sql)" },
  { format: BackupFormat.FormatDirectory, label: "Folder" },
];

const EXT: Record<string, string> = {
  [BackupFormat.FormatCustom]: ".dump",
  [BackupFormat.FormatPlain]: ".sql",
  [BackupFormat.FormatDirectory]: "",
  [BackupFormat.FormatCopy]: "",
};

/** A file name's stem for backups of a database: shop.db is shop. */
function stemOf(database: string, copy: boolean): string {
  return (copy ? database.replace(/\.[^.]+$/, "") : database).replace(/[^A-Za-z0-9_.-]+/g, "_");
}

/** Replaces a backup file name's ending with the one for format. */
function withExt(name: string, format: BackupFormat): string {
  const stem = name.replace(/\.(dump|sql|backup)$/i, "");
  return stem + EXT[format];
}

/**
 * BackupView is the design's Backup screen: the backups already taken of
 * this database on the left, a new one in the middle, and what it will
 * cost on the right. For PostgreSQL it runs the pg_dump found on this
 * computer; an engine that copies its database itself needs no tool. The
 * password goes to it through its environment, never its command line.
 */
export function BackupView({ id, active, session, environment, objects, onToast, onRestore }: Props) {
  const [prep, setPrep] = useState<BackupPrep | null>(null);
  const [prepError, setPrepError] = useState("");
  const [backups, setBackups] = useState<BackupInfo[]>([]);
  const [what, setWhat] = useState<What>("all");
  const [tables, setTables] = useState<string[]>([]);
  const [tableFilter, setTableFilter] = useState("");
  const [post, setPost] = useState(true);
  const [privileges, setPrivileges] = useState(true);
  const [roles, setRoles] = useState(false);
  const [format, setFormat] = useState<BackupFormat>(BackupFormat.FormatCustom);
  const [exclude, setExclude] = useState("");
  const [dir, setDir] = useState("");
  const [fileName, setFileName] = useState("");
  /** Set once the file name is typed; until then it moves past names taken. */
  const [nameTyped, setNameTyped] = useState(false);
  const [verify, setVerify] = useState(true);
  const [command, setCommand] = useState("");
  const [free, setFree] = useState(-1);
  const [job, setJob] = useState<BackupProgress | null>(null);
  const [error, setError] = useState("");
  const loaded = useRef(false);

  const data = what !== "structure";
  const options: BackupOptions = useMemo(
    () => ({
      tables: what === "some" ? tables : [],
      data,
      post,
      privileges,
      roles,
      format,
      excludeData: exclude
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean),
      dir,
      fileName,
      verify,
    }),
    [what, tables, data, post, privileges, roles, format, exclude, dir, fileName, verify],
  );

  async function load() {
    try {
      const p = await api.backup.prepare(session.id);
      setPrep(p);
      setPrepError("");
      if (!loaded.current) {
        loaded.current = true;
        setDir(p.dirShown);
        // An engine that copies its database has one format, its own file.
        if (p.copy) setFormat(BackupFormat.FormatCopy);
        if (p.script) setFormat(BackupFormat.FormatPlain);
        const ext = p.copy || p.script ? p.ext : EXT[BackupFormat.FormatCustom];
        setFileName(`${stemOf(p.database, p.copy)}_${p.stamp}`.replace(/[^A-Za-z0-9_.-]+/g, "_") + ext);
      }
    } catch (e) {
      setPrepError(String(e instanceof Error ? e.message : e));
    }
  }

  // Read once the screen is first shown.
  useEffect(() => {
    if (active && !prep) load();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active]);

  // The backups in the folder, and its free space, follow the folder.
  async function reloadList(d = dir) {
    if (!d) return;
    try {
      setBackups(await api.backup.list(d));
    } catch {
      setBackups([]);
    }
    setFree(await api.backup.free(d).catch(() => -1));
  }
  useEffect(() => {
    if (!active || !dir) return;
    const t = setTimeout(() => reloadList(dir), 250);
    return () => clearTimeout(t);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, dir]);

  // The command follows the form.
  useEffect(() => {
    if (!prep || prep.problem) return;
    const t = setTimeout(() => {
      api.backup
        .command(session.id, options)
        .then(setCommand)
        .catch(() => setCommand(""));
    }, 120);
    return () => clearTimeout(t);
  }, [prep, options, session.id]);

  // Progress of the backup this screen started.
  const jobId = useRef("");
  useEffect(
    () =>
      onBackupProgress((p) => {
        if (p.id !== jobId.current) return;
        setJob(p);
        if (p.state === "running") return;
        jobId.current = "";
        if (p.state === "done") {
          onToast(p.warning ? `Backup saved, with a problem: ${p.warning}` : `Backup saved: ${p.info?.name}`);
          if (p.warning) setError(p.warning);
          setFileName((f) => nextName(f));
          reloadList();
        } else if (p.state === "failed") {
          setError(p.error);
        } else {
          onToast("Backup stopped; nothing was kept");
        }
      }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [dir],
  );

  /** A new file name after a backup, so the next does not clash. */
  function nextName(f: string): string {
    if (!prep) return f;
    const now = new Date();
    const two = (n: number) => String(n).padStart(2, "0");
    const stamp = `${now.getFullYear()}-${two(now.getMonth() + 1)}-${two(now.getDate())}_${two(now.getHours())}${two(now.getMinutes())}`;
    const base = `${stemOf(prep.database, prep.copy)}_${stamp}`;
    const taken = new Set(backups.map((b) => b.name).concat(f));
    const ext = prep.copy || prep.script ? prep.ext : EXT[format];
    let name = base + ext;
    for (let n = 2; taken.has(name); n++) name = `${base}-${n}${ext}`;
    return name;
  }

  async function start() {
    setError("");
    try {
      const id = await api.backup.start(session.id, options);
      jobId.current = id;
      setJob({
        id,
        state: "running",
        stage: BackupStage.StageDumping,
        bytes: 0,
        table: "",
        elapsedMs: 0,
      } as BackupProgress);
    } catch (e) {
      setError(String(e instanceof Error ? e.message : e));
    }
  }

  const running = job?.state === "running";
  const tableObjects = objects.filter((o) => !isRoutine(o) && o.kind === "table");
  const shownTables = tableObjects.filter((o) =>
    `${o.schema}.${o.name}`.toLowerCase().includes(tableFilter.trim().toLowerCase()),
  );
  const nameTaken = backups.some((b) => b.name === fileName.trim());
  // A name made up here moves on when a backup already has it.
  useEffect(() => {
    if (nameTaken && !nameTyped) setFileName((f) => nextName(f));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nameTaken, nameTyped]);
  const blocked =
    !prep ||
    !!prep.problem ||
    !!prep.toolProblem ||
    running ||
    !fileName.trim() ||
    !dir.trim() ||
    nameTaken ||
    (what === "some" && tables.length === 0);
  const estimate = estimateFrom(backups, prep, options);
  const last = backups.find((b) => b.meta);
  const production = environment === "production";

  return (
    <div
      className={`tab-view backup-view${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Backup"
      inert={!active}
    >
      <nav className="backup-list" aria-label="Backups of this database">
        <div className="backup-list-head">
          <span className="group-label">Backups of {prep?.database ?? "this database"}</span>
        </div>
        {backups.length === 0 ? (
          <div className="muted backup-empty">None in this folder yet.</div>
        ) : (
          <ul>
            {backups.map((b) => (
              <li key={b.path} className="backup-item">
                <span className="backup-when">{fmtTaken(b.taken)}</span>
                <span className="m muted">{fmtBytes(b.size)}</span>
                <span className="muted backup-what">{describe(b)}</span>
                <span className={b.meta?.verified === BackupVerified.VerifyFailed ? "bad" : "muted"}>
                  {verifiedLabel(b)}
                </span>
                <span className="backup-actions">
                  <button
                    className="btn small backup-reveal"
                    title={b.path}
                    onClick={() => api.backup.reveal(b.path).catch((e) => onToast(String(e?.message ?? e)))}
                  >
                    Show
                  </button>
                  <button className="btn small backup-reveal" onClick={() => onRestore(b.path)}>
                    Restore…
                  </button>
                </span>
              </li>
            ))}
          </ul>
        )}
        <div className="spacer" />
        <div className="muted backup-where">
          Stored in <span className="m">{dir || "…"}</span>.
        </div>
      </nav>

      <div className="tab-main backup-main">
        <div className="backup-body">
          <h2 className="result-title">New backup</h2>
          {prepError && (
            <div className="alert" role="alert">
              {prepError}{" "}
              <button className="btn small" onClick={load}>
                Try again
              </button>
            </div>
          )}
          {prep?.problem && <div className="alert">{prep.problem}</div>}
          {prep?.toolProblem && <div className="alert">{prep.toolProblem}</div>}
          <div className="backup-grid">
            {prep?.copy && (
              <p className="backup-wide muted">
                The whole database, copied by {prep.tool.version} itself into one file, while it stays in use.
              </p>
            )}
            {!prep?.copy && (
              <>
                <fieldset className="backup-group">
                  <legend>What to back up</legend>
                  {(
                    [
                      ["all", "The whole database"],
                      ["some", "Chosen tables"],
                      ["structure", "Structure only, no rows"],
                    ] as [What, string][]
                  )
                    // An engine whose script is only keys and values has no structure to save alone.
                    .filter(([w]) => w !== "structure" || !prep?.script || prep.structure)
                    .map(([w, label]) => (
                      <label key={w} className="check">
                        <input type="radio" name="backup-what" checked={what === w} onChange={() => setWhat(w)} />
                        <span>{label}</span>
                      </label>
                    ))}
                </fieldset>
                {!prep?.script && (
                  <fieldset className="backup-group">
                    <legend>Include</legend>
                    <label className="check">
                      <input type="checkbox" checked={data} disabled={what === "structure"} readOnly />
                      <span>Table data {what === "structure" && <span className="muted">left out</span>}</span>
                    </label>
                    <label className="check">
                      <input type="checkbox" checked={post} onChange={(e) => setPost(e.target.checked)} />
                      <span>Indexes, constraints and triggers</span>
                    </label>
                    <label className="check">
                      <input type="checkbox" checked={privileges} onChange={(e) => setPrivileges(e.target.checked)} />
                      <span>Ownership and privileges</span>
                    </label>
                    <label className="check">
                      <input type="checkbox" checked={roles} onChange={(e) => setRoles(e.target.checked)} />
                      <span>
                        Roles <span className="muted">to a file beside it, without passwords</span>
                      </span>
                    </label>
                  </fieldset>
                )}
                {what === "some" && (
                  <div className="backup-tables backup-wide">
                    <div className="backup-tables-head">
                      <span className="field-label">Tables</span>
                      <span className="muted">
                        {tables.length} of {tableObjects.length} chosen
                      </span>
                      <span className="spacer" />
                      <input
                        className="input"
                        placeholder="Filter"
                        aria-label="Filter tables"
                        value={tableFilter}
                        onChange={(e) => setTableFilter(e.target.value)}
                      />
                      <button
                        className="btn small"
                        onClick={() =>
                          setTables((t) =>
                            t.length === tableObjects.length ? [] : tableObjects.map((o) => `${o.schema}.${o.name}`),
                          )
                        }
                      >
                        {tables.length === tableObjects.length ? "Clear" : "Select all"}
                      </button>
                    </div>
                    <div className="backup-table-list">
                      {shownTables.map((o) => {
                        const key = `${o.schema}.${o.name}`;
                        return (
                          <label key={key} className="check m">
                            <input
                              type="checkbox"
                              checked={tables.includes(key)}
                              onChange={(e) =>
                                setTables((t) => (e.target.checked ? [...t, key] : t.filter((x) => x !== key)))
                              }
                            />
                            <span>{o.schema === "public" ? o.name : key}</span>
                          </label>
                        );
                      })}
                      {shownTables.length === 0 && <span className="muted">No table matches.</span>}
                    </div>
                  </div>
                )}
                {!prep?.script && (
                  <label className="field">
                    <span className="field-label">Format</span>
                    <select
                      className="input"
                      value={format}
                      onChange={(e) => {
                        const f = e.target.value as BackupFormat;
                        setFormat(f);
                        setFileName((n) => withExt(n, f));
                      }}
                    >
                      {FORMATS.map((f) => (
                        <option key={f.format} value={f.format}>
                          {f.label}
                        </option>
                      ))}
                    </select>
                    <span className="muted">
                      {format === BackupFormat.FormatPlain
                        ? "Readable, but restores whole, with psql"
                        : format === BackupFormat.FormatDirectory
                          ? "Dumps and restores in parallel"
                          : "Compressed, restores selectively: the safest default"}
                    </span>
                  </label>
                )}
                {(!prep?.script || prep.structure) && (
                  <label className="field">
                    <span className="field-label">Leave out the rows of</span>
                    <input
                      className="input m"
                      placeholder="sessions, audit_tmp_*"
                      value={exclude}
                      disabled={!data}
                      onChange={(e) => setExclude(e.target.value)}
                    />
                    <span className="muted">Their structure is still saved</span>
                  </label>
                )}
              </>
            )}
            <label className="field">
              <span className="field-label">Save to</span>
              <span className="backup-row">
                <input className="input m" value={dir} onChange={(e) => setDir(e.target.value)} />
                <button
                  type="button"
                  className="btn"
                  onClick={async (e) => {
                    e.preventDefault();
                    const d = await api.backup.chooseFolder(dir).catch(() => "");
                    if (d) setDir(d);
                  }}
                >
                  Browse
                </button>
              </span>
            </label>
            <label className="field">
              <span className="field-label">File name</span>
              <input
                className={`input m${nameTaken ? " bad" : ""}`}
                value={fileName}
                aria-invalid={nameTaken}
                onChange={(e) => {
                  setNameTyped(true);
                  setFileName(e.target.value);
                }}
              />
              {nameTaken && <span className="bad">A backup with this name is already there</span>}
            </label>
          </div>
          <div className="backup-checks">
            <label className="check">
              <input type="checkbox" checked={verify} onChange={(e) => setVerify(e.target.checked)} />
              <span>
                Verify by reading it back afterwards{" "}
                <span className="muted">
                  {format === BackupFormat.FormatCopy
                    ? "checks every page of the copy"
                    : prep?.script
                      ? "reads the script through to its end"
                      : format === BackupFormat.FormatPlain
                        ? "checks the script is whole"
                        : "lists the archive"}
                </span>
              </span>
            </label>
          </div>
          {!prep?.copy && !prep?.script && (
            <div className="backup-command">
              <span className="group-label">What will run</span>
              <pre className="m code-block">{command || " "}</pre>
            </div>
          )}
        </div>
        <footer className="backup-foot">
          {running ? (
            <>
              <span className="backup-progress" role="status">
                <span className="spinner" aria-hidden="true" />
                {job?.stage === BackupStage.StageVerifying
                  ? "Reading it back"
                  : job?.stage === BackupStage.StageRoles
                    ? "Saving roles"
                    : "Backing up"}
                {job && job.bytes > 0 && <span className="m"> · {fmtBytes(job.bytes)}</span>}
                {job?.table && <span className="m muted"> · {job.table}</span>}
                {job && <span className="m muted"> · {fmtMs(job.elapsedMs)}</span>}
              </span>
              <span className="spacer" />
              <button className="btn" onClick={() => job && api.backup.cancel(job.id)}>
                Stop
              </button>
            </>
          ) : (
            <>
              {error ? (
                <span className="bad backup-error" role="alert">
                  {error}
                </span>
              ) : (
                <span className="muted">
                  {last
                    ? `Last backup ${fmtTaken(last.taken).replace(/^(Today|Yesterday)/, (w) => w.toLowerCase())} · ${verifiedLabel(last).toLowerCase()}`
                    : "No backup of this database yet"}
                </span>
              )}
              <span className="spacer" />
              {!prep?.copy && !prep?.script && (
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
              <button className="btn primary" disabled={blocked} onClick={start}>
                Start backup
              </button>
            </>
          )}
        </footer>
      </div>

      <aside className="row-details backup-side" aria-label="Before you start">
        <h3 className="backup-side-title">Before you start</h3>
        <dl className="backup-facts">
          <dt>Database size</dt>
          <dd className="m">{prep && prep.databaseSize > 0 ? fmtBytes(prep.databaseSize) : "—"}</dd>
          {estimate && (
            <>
              <dt>Estimated file size</dt>
              <dd className="m">about {fmtBytes(estimate.bytes)}</dd>
              <dt>Estimated time</dt>
              <dd className="m">about {fmtMs(estimate.ms)}</dd>
            </>
          )}
          <dt>Free space at the folder</dt>
          <dd className={free >= 0 && estimate && free < estimate.bytes * 1.2 ? "bad" : "ok"}>
            {free >= 0 ? fmtBytes(free) : "—"}
          </dd>
          <dt>Blocks writes</dt>
          <dd className="ok" title="Changing a table's structure waits for the backup to end; writing rows does not.">
            No
          </dd>
        </dl>
        {prep?.note ? (
          <div className="side-card side-info">
            <strong>While it runs</strong>
            <span>{prep.note}</span>
          </div>
        ) : (
          <div className="side-card side-info">
            <strong>A consistent snapshot</strong>
            <span>
              The backup sees the database as it was the moment it starts. People can keep working while it runs.
            </span>
          </div>
        )}
        {production && (
          <div className="side-card side-warn">
            <strong>Reading from production</strong>
            <span>A backup adds read load while it runs. Back up from a replica when there is one.</span>
          </div>
        )}
        <div className="spacer" />
        <div className="muted backup-tool">
          {prep?.copy ? (
            <>Copied by {prep.tool.version} itself, with no other tools. </>
          ) : prep?.script ? (
            <>Written by Rida as {prep.tool.version} statements, with no other tools. </>
          ) : prep?.tool.path ? (
            <>
              Uses pg_dump {prep.tool.version} found at <span className="m">{prep.tool.path}</span>.{" "}
            </>
          ) : null}
          Backups only read, so they need no approval. Each is still recorded in History.
        </div>
      </aside>
    </div>
  );
}

/** "Today 02:00", "Yesterday 02:00", "6 Dec 17:42". */
export function fmtTaken(iso: string, now = new Date()): string {
  const d = new Date(iso);
  const two = (n: number) => String(n).padStart(2, "0");
  const time = `${two(d.getHours())}:${two(d.getMinutes())}`;
  const day = (x: Date) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
  const diff = Math.round((day(now) - day(d)) / 86_400_000);
  if (diff === 0) return `Today ${time}`;
  if (diff === 1) return `Yesterday ${time}`;
  const month = d.toLocaleString("en-GB", { month: "short" });
  return `${d.getDate()} ${month}${d.getFullYear() === now.getFullYear() ? "" : ` ${d.getFullYear()}`} ${time}`;
}

/** What a backup holds: "Manual · whole database", "Manual · orders only". */
export function describe(b: BackupInfo): string {
  const m = b.meta;
  if (!m) return b.format === BackupFormat.FormatPlain ? "SQL script" : "Not taken by Rida";
  const tables = (m.options.tables ?? []).map((t) => t.replace(/^public\./, ""));
  let what = "whole database";
  if (tables.length > 0) what = tables.length <= 2 ? `${tables.join(", ")} only` : `${tables.length} tables`;
  if (!m.options.data) what = tables.length > 0 ? `${what}, structure` : "structure only";
  return `Manual · ${what}`;
}

export function verifiedLabel(b: BackupInfo): string {
  switch (b.meta?.verified) {
    case BackupVerified.VerifyPassed:
      return "Verified";
    case BackupVerified.VerifyFailed:
      return "Failed check";
  }
  return "Not verified";
}

/**
 * The size and time of a backup like the last comparable one, scaled by
 * how the database has grown; null when there is none to go by.
 */
function estimateFrom(
  backups: BackupInfo[],
  prep: BackupPrep | null,
  o: BackupOptions,
): { bytes: number; ms: number } | null {
  if (!prep || prep.databaseSize <= 0) return null;
  const like = backups.find(
    (b) =>
      b.meta &&
      b.meta.database === prep.database &&
      b.meta.databaseSize > 0 &&
      b.meta.options.format === o.format &&
      b.meta.options.data === o.data &&
      (b.meta.options.tables ?? []).length === 0 &&
      o.tables.length === 0,
  );
  if (!like?.meta) return null;
  const scale = prep.databaseSize / like.meta.databaseSize;
  return { bytes: like.size * scale, ms: Math.max(like.meta.durationMs * scale, 500) };
}
