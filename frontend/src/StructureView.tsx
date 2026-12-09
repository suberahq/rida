import { Clipboard } from "@wailsio/runtime";
import { useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  type ColumnChange,
  type DbObject,
  type PlanData,
  type SessionInfo,
  type StructColumnData,
  type StructureData,
} from "./api";
import { fmtEstimate } from "./objects";
import { SqlText } from "./SavedView";
import { fmtBytes } from "./SchemaView";

type Pane = "columns" | "indexes" | "constraints" | "triggers";

/** One row of the columns editor: a column as it is, and as it is to become. */
interface Draft {
  key: string;
  /** The column as the table has it; null for a new one. */
  orig: StructColumnData | null;
  name: string;
  type: string;
  default: string;
  notNull: boolean;
  drop: boolean;
}

interface Props {
  session: SessionInfo;
  table: DbObject;
  active: boolean;
  /** The connection's environment: on production, Apply asks once more. */
  environment: string;
  /** Another tab's query is running; catalog reads wait for it. */
  busyElsewhere: boolean;
  onBack: () => void;
  onOpenData: () => void;
  /** Called after a change is applied, so lists of columns can reload. */
  onChanged: () => void;
  onToast: (text: string) => void;
}

/** Types offered while typing; any type the server knows is accepted. */
const COMMON_TYPES = [
  "bigint",
  "integer",
  "smallint",
  "numeric",
  "numeric(12,2)",
  "real",
  "double precision",
  "boolean",
  "text",
  "varchar(255)",
  "uuid",
  "date",
  "timestamptz",
  "timestamp",
  "interval",
  "jsonb",
  "bytea",
  "text[]",
  "inet",
];

/** SQLite's types: what a STRICT table takes, and the usual names. */
const SQLITE_TYPES = [
  "INTEGER",
  "REAL",
  "TEXT",
  "BLOB",
  "ANY",
  "NUMERIC",
  "DATE",
  "DATETIME",
  "BOOLEAN",
  "VARCHAR(255)",
];

const isBusy = (err: unknown) => String(err instanceof Error ? err.message : err).includes("already running");
const message = (err: unknown) => (err instanceof Error ? err.message : String(err));

function drafts(s: StructureData): Draft[] {
  return s.columns.map((c) => ({
    key: c.name,
    orig: c,
    name: c.name,
    type: c.type,
    default: c.default,
    notNull: c.notNull,
    drop: false,
  }));
}

/** The change a draft asks for, or null when it asks for none. */
function change(d: Draft): ColumnChange | null {
  if (!d.orig) {
    if (d.drop || (!d.name.trim() && !d.type.trim())) return null;
    return { name: "", newName: d.name, type: d.type, default: d.default, notNull: d.notNull, drop: false };
  }
  const o = d.orig;
  if (!d.drop && d.name === o.name && d.type === o.type && d.default === o.default && d.notNull === o.notNull)
    return null;
  return {
    name: o.name,
    newName: d.name === o.name ? "" : d.name,
    type: d.type,
    default: d.default,
    notNull: d.notNull,
    drop: d.drop,
  };
}

/**
 * StructureView is the design's structure editor: a table's columns to
 * rename, retype, add or drop, with the statements that would run and what
 * they would cost beside them, and its indexes, constraints and triggers.
 */
export function StructureView(props: Props) {
  const { session, table, active, environment, busyElsewhere } = props;
  const [st, setSt] = useState<StructureData | null>(null);
  const [rows, setRows] = useState<Draft[]>([]);
  const [error, setError] = useState("");
  const [waiting, setWaiting] = useState(false);
  const [reloadN, setReloadN] = useState(0);
  const [pane, setPane] = useState<Pane>("columns");
  const [plan, setPlan] = useState<PlanData | null>(null);
  const [planError, setPlanError] = useState("");
  const [planning, setPlanning] = useState(false);
  const [applying, setApplying] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const newKey = useRef(0);
  const lastFocus = useRef<HTMLInputElement | null>(null);
  const production = environment === "production";
  // Engines Rida cannot change structure on show it to read.
  const editable = session.capabilities.EditStructure;

  useEffect(() => {
    if (busyElsewhere) {
      setWaiting(true);
      return;
    }
    let live = true;
    setWaiting(false);
    setError("");
    api.structure
      .read(session.id, table)
      .then((s) => {
        if (!live) return;
        setSt(s);
        setRows(drafts(s));
      })
      .catch((err) => {
        if (!live) return;
        if (isBusy(err)) setTimeout(() => live && setReloadN((n) => n + 1), 200);
        else setError(message(err));
      });
    return () => {
      live = false;
    };
  }, [session.id, table.schema, table.name, table.ref, reloadN, busyElsewhere]);

  const changes = useMemo(() => rows.map(change).filter((c): c is ColumnChange => c !== null), [rows]);
  const changesKey = JSON.stringify(changes);

  // Plan the changes a moment after the last keystroke.
  useEffect(() => {
    setConfirm(false);
    if (changes.length === 0 || busyElsewhere) {
      setPlan(null);
      setPlanError("");
      setPlanning(false);
      return;
    }
    let live = true;
    setPlanning(true);
    const t = setTimeout(() => {
      api.structure
        .plan(session.id, table, changes)
        .then((p) => {
          if (!live) return;
          setPlan(p);
          setPlanError("");
        })
        .catch((err) => {
          if (!live) return;
          setPlan(null);
          setPlanError(isBusy(err) ? "" : message(err));
        })
        .finally(() => live && setPlanning(false));
    }, 300);
    return () => {
      live = false;
      clearTimeout(t);
    };
  }, [changesKey, session.id, table.ref, busyElsewhere]);

  useEffect(() => {
    lastFocus.current?.focus();
    lastFocus.current = null;
  }, [rows.length]);

  function update(key: string, patch: Partial<Draft>) {
    setRows((rs) => rs.map((r) => (r.key === key ? { ...r, ...patch } : r)));
  }

  function addColumn() {
    setPane("columns");
    const key = `new-${++newKey.current}`;
    setRows((rs) => [...rs, { key, orig: null, name: "", type: "", default: "", notNull: false, drop: false }]);
  }

  async function apply() {
    if (!plan) return;
    if ((production || plan.rewrites || plan.scans || plan.warnings.length > 0) && !confirm) {
      setConfirm(true);
      return;
    }
    setConfirm(false);
    setApplying(true);
    try {
      const done = await api.structure.apply(session.id, table, changes);
      props.onToast(`Applied to ${table.name}: ${done.summary}`);
      props.onChanged();
      setReloadN((n) => n + 1);
    } catch (err) {
      setPlanError(message(err));
    } finally {
      setApplying(false);
    }
  }

  async function saveMigration() {
    if (!plan) return;
    try {
      const path = await api.structure.saveMigration(
        session.id,
        `${table.schema}.${table.name}`,
        plan.summary,
        plan.statements,
      );
      if (path) props.onToast(`Saved to ${path}`);
    } catch (err) {
      props.onToast(`Not saved: ${message(err)}`);
    }
  }

  async function copyDDL() {
    try {
      const info = await api.schema(session.id, table.schema);
      const t = info.tables.find((x) => x.object.name === table.name);
      if (!t) throw new Error(`${table.name} is not in ${table.schema} any more`);
      await Clipboard.SetText(t.ddl);
      props.onToast(`Copied the DDL of ${table.name}`);
    } catch (err) {
      props.onToast(`Not copied: ${message(err)}`);
    }
  }

  const counts: Record<Pane, number> = {
    columns: st?.columns.length ?? 0,
    indexes: st?.indexes.length ?? 0,
    constraints: st?.constraints.length ?? 0,
    triggers: st?.triggers.length ?? 0,
  };
  const panes: { pane: Pane; label: string }[] = [
    { pane: "columns", label: "Columns" },
    { pane: "indexes", label: "Indexes" },
    { pane: "constraints", label: "Constraints" },
    { pane: "triggers", label: "Triggers" },
  ];
  const envName = environment || "this database";
  const rowsAbout = table.rowEstimate >= 0 ? `about ${fmtEstimate(table.rowEstimate)} rows` : "";

  let body: React.ReactNode;
  if (error) body = <div className="message failed">{error}</div>;
  else if (!st)
    body = (
      <div className="empty">{waiting ? "Waiting for the running query to finish…" : "Reading the structure…"}</div>
    );
  else if (pane === "columns" && !editable)
    body = (
      <ReadList
        empty={`${table.name} has no columns.`}
        head={["Name", "Type", "Default", "Null", "Keys and checks"]}
        rows={st.columns.map((c) => [
          c.name,
          c.type,
          c.identity ? `identity, ${c.identity}` : c.generated ? `generated: ${c.generated}` : c.default,
          c.notNull ? "not null" : "",
          c.keys.join(", "),
        ])}
      />
    );
  else if (pane === "columns")
    body = (
      <ColumnsEditor
        sqlite={session.driver === "sqlite"}
        rows={rows}
        onChange={update}
        onRemoveNew={(key) => setRows((rs) => rs.filter((r) => r.key !== key))}
        inputRef={(el) => (lastFocus.current = el)}
      />
    );
  else if (pane === "indexes")
    body = (
      <ReadList
        empty={`${table.name} has no indexes.`}
        head={["Name", "Definition", "Kind", "Size"]}
        rows={st.indexes.map((ix) => [
          ix.name,
          ix.definition.replace(/^CREATE (UNIQUE )?INDEX \S+ ON \S+ (USING btree )?/, ""),
          [ix.primary ? "primary key" : ix.unique ? "unique" : "", ix.valid ? "" : "invalid"]
            .filter(Boolean)
            .join(", "),
          fmtBytes(ix.sizeBytes),
        ])}
      />
    );
  else if (pane === "constraints")
    body = (
      <ReadList
        empty={`${table.name} has no constraints.`}
        head={["Name", "Kind", "Definition", ""]}
        rows={st.constraints.map((k) => [k.name, k.kind, k.definition, k.validated ? "" : "not validated"])}
      />
    );
  else
    body = (
      <ReadList
        empty={`${table.name} has no triggers.`}
        head={["Name", "Definition", ""]}
        rows={st.triggers.map((t) => [
          t.name,
          t.definition.replace(/^CREATE (CONSTRAINT )?TRIGGER \S+ /, ""),
          t.enabled ? "" : "disabled",
        ])}
      />
    );

  return (
    <div
      className={`tab-view page-col${active ? "" : " inactive"}`}
      role="region"
      aria-label={`Structure of ${table.name}`}
      inert={!active}
    >
      <div className="page-head struct-head">
        <button className="crumb" onClick={props.onBack} title="Back to the schema">
          {table.schema}
        </button>
        <span className="muted" aria-hidden="true">
          /
        </span>
        <span className="m">{table.name}</span>
        <span className="muted" aria-hidden="true">
          /
        </span>
        <h1>Structure</h1>
        {rowsAbout && <span className="muted">{rowsAbout}</span>}
        <div className="spacer" />
        <button className="btn" onClick={props.onOpenData}>
          Open data
        </button>
        <button className="btn" onClick={copyDDL}>
          Copy DDL
        </button>
      </div>
      <div className="struct-tabs" role="tablist" aria-label="Parts of the table">
        {panes.map((p) => (
          <button
            key={p.pane}
            role="tab"
            aria-selected={pane === p.pane}
            className={pane === p.pane ? "on" : ""}
            onClick={() => setPane(p.pane)}
          >
            {p.label}
            {st && ` · ${counts[p.pane]}`}
          </button>
        ))}
        <div className="spacer" />
        {pane === "columns" && st && editable && (
          <button className="btn small" onClick={addColumn}>
            Add column
          </button>
        )}
      </div>
      <div className="struct-body">
        <main className="struct-main">{body}</main>
        {pane === "columns" && st && editable && (
          <aside className="struct-plan" aria-label="Pending structure change">
            <h2>What will run</h2>
            {changes.length === 0 ? (
              <p className="muted">
                Change a name, type, default or NOT NULL, add a column or remove one, and the SQL appears here before
                anything runs.
              </p>
            ) : planError ? (
              <div className="message failed">{planError}</div>
            ) : plan ? (
              <>
                {plan.statements.map((s, i) => (
                  <SqlText key={i} sql={s} />
                ))}
                <dl className="kv-list">
                  <div>
                    <dt>Rewrites the table</dt>
                    <dd className={plan.rewrites ? "warn" : "ok"}>
                      {plan.rewrites ? `Yes${rowsAbout ? `, ${rowsAbout}` : ""}` : "No"}
                    </dd>
                  </div>
                  <div>
                    <dt>Lock</dt>
                    <dd className={plan.rewrites || plan.scans ? "warn" : "ok"}>{plan.lock}</dd>
                  </div>
                  <div>
                    <dt>Views that read {table.name}</dt>
                    <dd>{st.views.length === 0 ? "None" : st.views.join(", ")}</dd>
                  </div>
                </dl>
                {plan.warnings.length > 0 && (
                  <ul className="struct-warnings">
                    {plan.warnings.map((w) => (
                      <li key={w}>{w}</li>
                    ))}
                  </ul>
                )}
              </>
            ) : (
              <p className="muted">{planning ? "Working out the SQL…" : ""}</p>
            )}
            <div className="spacer" />
            <p className="muted struct-note">
              {production
                ? "This is a production connection. Apply asks once more, then runs the changes in one transaction: all of them, or none. If another session is using the table, Rida stops waiting after 3 seconds and changes nothing."
                : "Changes run in one transaction: all of them, or none. If another session is using the table, Rida stops waiting after 3 seconds and changes nothing."}
            </p>
          </aside>
        )}
      </div>
      {pane === "columns" && st && editable && (
        <footer className="struct-foot">
          {plan && changes.length > 0 && !planError && <span className="pill ok">{plan.summary}</span>}
          {confirm && plan && (
            <span className="warn">
              {plan.rewrites
                ? `This rewrites ${table.name} and blocks it until done. Apply${production ? " on production" : ""}?`
                : plan.scans
                  ? `This reads all of ${table.name} and blocks it until done. Apply${production ? " on production" : ""}?`
                  : plan.warnings.length > 0
                    ? `Read the notes beside the SQL. Apply${production ? " on production" : ""}?`
                    : `Change ${table.name} on ${envName}?`}
            </span>
          )}
          <div className="spacer" />
          <button
            className="btn"
            onClick={() => {
              if (st) setRows(drafts(st));
            }}
            disabled={changes.length === 0 || applying}
          >
            Discard
          </button>
          <button className="btn" onClick={saveMigration} disabled={!plan || changes.length === 0 || !!planError}>
            Save as migration file
          </button>
          <button
            className={production ? "btn prod" : "btn primary"}
            onClick={apply}
            disabled={!plan || changes.length === 0 || !!planError || planning || applying || busyElsewhere}
          >
            {applying ? "Applying…" : confirm ? "Apply" : `Apply to ${envName}`}
          </button>
        </footer>
      )}
    </div>
  );
}

function ColumnsEditor({
  sqlite,
  rows,
  onChange,
  onRemoveNew,
  inputRef,
}: {
  sqlite: boolean;
  rows: Draft[];
  onChange: (key: string, patch: Partial<Draft>) => void;
  onRemoveNew: (key: string) => void;
  inputRef: (el: HTMLInputElement | null) => void;
}) {
  return (
    <div className="struct-scroll">
      <table className="struct-table">
        <thead>
          <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Default</th>
            <th>Null</th>
            <th>Keys and checks</th>
            <th aria-label="Remove" />
          </tr>
        </thead>
        <tbody>
          {rows.map((r, i) => {
            const o = r.orig;
            const fixed = !!o && (o.identity !== "" || o.generated !== "");
            const state = !o ? "new" : r.drop ? "dropped" : change(r) ? "changed" : "";
            const label = r.name || "new column";
            return (
              <tr key={r.key} className={state}>
                <td>
                  <input
                    className="m"
                    value={r.name}
                    aria-label={`Name of ${label}`}
                    placeholder="column_name"
                    disabled={r.drop}
                    ref={!o && i === rows.length - 1 ? inputRef : undefined}
                    onChange={(e) => onChange(r.key, { name: e.target.value })}
                  />
                </td>
                <td>
                  <input
                    className="m"
                    value={r.type}
                    list="struct-types"
                    aria-label={`Type of ${label}`}
                    placeholder="type"
                    disabled={r.drop || fixed}
                    onChange={(e) => onChange(r.key, { type: e.target.value })}
                  />
                </td>
                <td>
                  {fixed ? (
                    <span className="muted m">
                      {o!.identity ? `identity, ${o!.identity}` : `generated: ${o!.generated}`}
                    </span>
                  ) : (
                    <input
                      className="m"
                      value={r.default}
                      aria-label={`Default of ${label}`}
                      placeholder={o ? "" : "none"}
                      disabled={r.drop}
                      onChange={(e) => onChange(r.key, { default: e.target.value })}
                    />
                  )}
                </td>
                <td>
                  <label className="struct-check">
                    <input
                      type="checkbox"
                      checked={r.notNull}
                      disabled={r.drop || !!o?.keys.includes("pk")}
                      onChange={(e) => onChange(r.key, { notNull: e.target.checked })}
                    />
                    not null
                  </label>
                </td>
                <td className="muted keys">
                  {state === "new" ? (
                    <b className="ok">new</b>
                  ) : state === "dropped" ? (
                    <b className="bad">dropped</b>
                  ) : (
                    o!.keys.join(", ")
                  )}
                </td>
                <td>
                  {r.drop ? (
                    <button className="btn small" onClick={() => onChange(r.key, { drop: false })}>
                      Undo
                    </button>
                  ) : (
                    <button
                      className="icon-x"
                      aria-label={`Remove column ${label}`}
                      title="Remove"
                      onClick={() => (o ? onChange(r.key, { drop: true }) : onRemoveNew(r.key))}
                    >
                      ✕
                    </button>
                  )}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
      <datalist id="struct-types">
        {(sqlite ? SQLITE_TYPES : COMMON_TYPES).map((t) => (
          <option key={t} value={t} />
        ))}
      </datalist>
      {sqlite ? (
        <p className="muted struct-hint">
          Defaults are SQL: <span className="m">'pending'</span>, <span className="m">0</span>,{" "}
          <span className="m">CURRENT_TIMESTAMP</span>. SQLite changes a type, a default or NULL only by making the
          table again, which Rida does in one transaction; new columns go last.
        </p>
      ) : (
        <p className="muted struct-hint">
          Defaults are SQL: <span className="m">'pending'</span>, <span className="m">0</span>,{" "}
          <span className="m">now()</span>. PostgreSQL keeps columns in the order they were added, so new ones go last.
        </p>
      )}
    </div>
  );
}

function ReadList({ head, rows, empty }: { head: string[]; rows: string[][]; empty: string }) {
  if (rows.length === 0) return <div className="empty">{empty}</div>;
  return (
    <div className="struct-scroll">
      <table className="data-table struct-read">
        <thead>
          <tr>
            {head.map((h, i) => (
              <th key={i}>{h}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r, i) => (
            <tr key={i}>
              {r.map((c, j) => (
                <td key={j} className={j === 0 || head[j] === "Definition" ? "m" : ""}>
                  {c}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
      <p className="muted struct-hint">To change these, write the statement in a query tab.</p>
    </div>
  );
}
