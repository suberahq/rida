import { useEffect, useMemo, useState } from "react";
import {
  api,
  RowChangeKind,
  type Column,
  type DbObject,
  type Row,
  type RowsPlanData,
  type SessionInfo,
  type TableColumn,
} from "./api";
import {
  changeId,
  keyLabel,
  listWords,
  nowFor,
  plural,
  rowKey,
  rowMap,
  sqlIdent,
  sqlLiteral,
  validJson,
  type FieldInfo,
  type PendingChange,
  type Value,
} from "./edits";
import { SqlText } from "./SavedView";

/** The most rows one bulk change takes, as the core allows in one commit. */
export const MAX_BULK = 500;

interface Props {
  session: SessionInfo;
  table: DbObject;
  columns: Column[];
  tableColumns: TableColumn[];
  fields: FieldInfo[] | null;
  /** The selected rows, as read. */
  rows: Row[];
  busyElsewhere: boolean;
  onAdd: (changes: PendingChange[]) => void;
  onClose: () => void;
}

const message = (err: unknown) => (err instanceof Error ? err.message : String(err));
const isBusy = (err: unknown) => message(err).includes("already running");

/** Values of the column that NULL stands for in a select. */
const NULL_OPTION = "\u0000null";

/**
 * BulkEdit is the design's "edit many rows at once": one column of the
 * selected rows set to one value, optionally only where it holds a given
 * value now. It adds one update per row to the pending changes, each made
 * only if its row is unchanged when committed.
 */
export function BulkEdit(props: Props) {
  const { session, table, columns, tableColumns, fields, rows } = props;
  const keyCols = useMemo(() => tableColumns.filter((c) => c.primaryKey), [tableColumns]);
  const editable = (fields ?? []).filter((f) => !f.readOnly && !f.primaryKey);
  const [colName, setColName] = useState("");
  const field = editable.find((f) => f.name === colName) ?? editable.find((f) => f.choices.length > 0) ?? editable[0];
  const [value, setValue] = useState<Value>("");
  const [onlyWhen, setOnlyWhen] = useState(false);
  const [whenValue, setWhenValue] = useState<Value>(null);
  const [plan, setPlan] = useState<RowsPlanData | null>(null);
  const [planError, setPlanError] = useState("");
  const [checking, setChecking] = useState(false);
  const [retry, setRetry] = useState(0);

  const maps = useMemo(() => rows.map((r) => rowMap(columns, r)), [rows, columns]);

  // What the column holds now, most common first, for "only where".
  const current = useMemo(() => {
    if (!field) return [];
    const counts = new Map<Value, number>();
    for (const m of maps) counts.set(m[field.name], (counts.get(m[field.name]) ?? 0) + 1);
    return [...counts.entries()].sort((a, b) => b[1] - a[1]).slice(0, 30);
  }, [maps, field?.name]);

  // A new column starts from its first allowed value, and from the most
  // common current value for "only where".
  useEffect(() => {
    if (!field) return;
    const choices = field.kind === "bool" ? ["true", "false"] : field.choices;
    const common = current[0]?.[0] ?? null;
    setValue(choices.find((c) => c !== common) ?? choices[0] ?? "");
    setWhenValue(common);
    setOnlyWhen(false);
  }, [field?.name]);

  const target = maps.filter((m) => !onlyWhen || (field && m[field.name] === whenValue));
  const same = field ? target.filter((m) => m[field.name] === value).length : 0;
  const changes: PendingChange[] = useMemo(() => {
    if (!field) return [];
    const out: PendingChange[] = [];
    for (const m of target) {
      if (m[field.name] === value) continue;
      const key = rowKey(columns, rows[maps.indexOf(m)], keyCols);
      if (!key) continue;
      out.push({
        id: changeId(RowChangeKind.RowUpdate, key),
        change: { kind: RowChangeKind.RowUpdate, key, values: { [field.name]: value }, original: m },
        label: keyLabel(key),
      });
    }
    return out;
  }, [field?.name, value, onlyWhen, whenValue, maps]);
  const changesKey = JSON.stringify(changes.map((c) => c.change));
  const tooMany = changes.length > MAX_BULK;
  const jsonBad = field?.kind === "json" && typeof value === "string" && value.trim() !== "" && !validJson(value);
  const nullBad = field?.notNull && value === null;

  useEffect(() => {
    setPlan(null);
    setPlanError("");
    if (changes.length === 0 || tooMany || jsonBad || props.busyElsewhere) return;
    let live = true;
    setChecking(true);
    const t = setTimeout(() => {
      api.edits
        .check(
          session.id,
          table,
          changes.map((c) => c.change),
        )
        .then((p) => live && setPlan(p))
        .catch((err) => {
          if (!live) return;
          if (isBusy(err)) setTimeout(() => live && setRetry((n) => n + 1), 200);
          else setPlanError(message(err));
        })
        .finally(() => live && setChecking(false));
    }, 300);
    return () => {
      live = false;
      clearTimeout(t);
    };
  }, [changesKey, props.busyElsewhere, retry]);

  const problems = plan?.problems ?? [];
  const canAdd =
    !!field && changes.length > 0 && !tooMany && !jsonBad && !nullBad && !!plan && problems.length === 0 && !checking;

  function add() {
    if (!canAdd || !field) return;
    const group = { id: `bulk:${Date.now()}`, label: `${field.name} → ${value === null ? "NULL" : value}` };
    props.onAdd(changes.map((c) => ({ ...c, group })));
  }

  function onKeyDown(e: React.KeyboardEvent) {
    if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      props.onClose();
    } else if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      add();
    }
  }

  const summary = field ? summarySql(table, field, value, changes, keyCols, onlyWhen ? whenValue : undefined) : "";
  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && props.onClose()}>
      <div
        className="modal bulk-edit"
        role="dialog"
        aria-modal="true"
        aria-label="Edit many rows"
        onKeyDown={onKeyDown}
      >
        <header className="dialog-head">
          <h2>Edit many rows</h2>
          <span className="pill sel">{plural(rows.length, "row")} selected</span>
          <span className="muted">in {table.name}</span>
          <div className="spacer" />
          <button className="btn icon" onClick={props.onClose} aria-label="Close" title="Close (Esc)">
            ×
          </button>
        </header>
        {!fields ? (
          <div className="empty">Reading the table…</div>
        ) : editable.length === 0 || !field ? (
          <div className="empty">{table.name} has no column that can be set.</div>
        ) : (
          <div className="dialog-body">
            <label className="form-field">
              Column to change
              <select className="re-input m" value={field.name} onChange={(e) => setColName(e.target.value)} autoFocus>
                {editable.map((f) => (
                  <option key={f.name} value={f.name}>
                    {f.name}
                  </option>
                ))}
              </select>
              <span className="muted m">{field.type}</span>
            </label>
            <div className="form-field">
              <span>Set to</span>
              <ValueInput field={field} value={value} onChange={setValue} />
              {nullBad && <span className="bad">{field.name} cannot be NULL.</span>}
              {jsonBad && <span className="bad">This is not valid JSON.</span>}
            </div>
            {current.length > 1 && (
              <div className="check-row">
                <input
                  id="bulk-only-when"
                  type="checkbox"
                  checked={onlyWhen}
                  onChange={(e) => setOnlyWhen(e.target.checked)}
                />
                <label htmlFor="bulk-only-when">Only rows where {field.name} is currently</label>
                <select
                  className="re-input m inline"
                  aria-label={`Current value of ${field.name}`}
                  value={whenValue === null ? NULL_OPTION : whenValue}
                  onChange={(e) => {
                    setWhenValue(e.target.value === NULL_OPTION ? null : e.target.value);
                    setOnlyWhen(true);
                  }}
                >
                  {current.map(([v, n]) => (
                    <option key={v ?? NULL_OPTION} value={v ?? NULL_OPTION}>
                      {v === null ? "NULL" : v.length > 40 ? v.slice(0, 40) + "…" : v} ({n})
                    </option>
                  ))}
                </select>
              </div>
            )}
            {changes.length > 0 ? <SqlText sql={summary} /> : null}
            <p className="muted">
              {changes.length === 0
                ? target.length === 0
                  ? "No selected row matches."
                  : `All ${plural(target.length, "matching row")} already hold this value.`
                : `${plural(changes.length, "update")}, each made only if its row is unchanged when you commit.`}
              {changes.length > 0 && same > 0
                ? ` ${plural(same, "row")} already holding this value ${same === 1 ? "is" : "are"} left out.`
                : ""}
            </p>
            {tooMany && (
              <div className="re-card bad">
                <strong>Too many rows at once</strong>
                <span>
                  One commit takes at most {MAX_BULK} changes. Narrow the selection, or use a query for a change this
                  size.
                </span>
              </div>
            )}
            {planError && <div className="message failed">{planError}</div>}
            {problems.length > 0 && (
              <div className="re-card bad">
                <strong>This would fail for {plural(new Set(problems.map((p) => p.change)).size, "row")}</strong>
                <ul>
                  {problems.slice(0, 5).map((p, i) => (
                    <li key={i}>
                      {changes[p.change]?.label}: {p.message}
                    </li>
                  ))}
                  {problems.length > 5 && <li>and {problems.length - 5} more</li>}
                </ul>
              </div>
            )}
            {plan && plan.triggers.length > 0 && problems.length === 0 && (
              <div className="re-card warn">
                <strong>
                  {plan.triggers.length === 1 ? "A trigger fires" : "Triggers fire"} for{" "}
                  {changes.length === 1 ? "the row" : `each of the ${changes.length} rows`}
                </strong>
                <span>
                  <span className="m">{listWords(plan.triggers)}</span>
                </span>
              </div>
            )}
          </div>
        )}
        <footer className="dialog-foot">
          <span className="muted re-foot-note">Nothing reaches the database until you commit.</span>
          <button className="btn" onClick={props.onClose}>
            Cancel
          </button>
          <button className="btn primary" onClick={add} disabled={!canAdd}>
            {checking ? "Checking…" : `Add ${plural(changes.length, "update")} to pending`}
          </button>
        </footer>
      </div>
    </div>
  );
}

/** One value of a column, edited by its type. */
function ValueInput({ field: f, value, onChange }: { field: FieldInfo; value: Value; onChange: (v: Value) => void }) {
  const choices = f.kind === "bool" ? ["true", "false"] : f.choices;
  if (choices.length > 0) {
    return (
      <select
        className="re-input m"
        aria-label="New value"
        value={value === null ? NULL_OPTION : value}
        onChange={(e) => onChange(e.target.value === NULL_OPTION ? null : e.target.value)}
      >
        {!f.notNull && <option value={NULL_OPTION}>NULL</option>}
        {choices.map((c) => (
          <option key={c} value={c}>
            {c}
          </option>
        ))}
      </select>
    );
  }
  const text = value ?? "";
  return (
    <div className="value-input">
      {f.kind === "json" ? (
        <textarea
          className="re-input m"
          rows={3}
          aria-label="New value"
          value={text}
          placeholder={value === null ? "NULL" : ""}
          onChange={(e) => onChange(e.target.value)}
          spellCheck={false}
        />
      ) : (
        <input
          className="re-input m"
          aria-label="New value"
          value={text}
          placeholder={value === null ? "NULL" : ""}
          onChange={(e) => onChange(e.target.value)}
          spellCheck={false}
        />
      )}
      <span className="muted">
        {!f.notNull && (
          <label className="re-null inline">
            <input type="checkbox" checked={value === null} onChange={(e) => onChange(e.target.checked ? null : "")} />
            NULL
          </label>
        )}
        {f.kind === "time" && (
          <button className="link" onClick={() => onChange(nowFor(f.type))}>
            Set to now
          </button>
        )}
      </span>
    </div>
  );
}

/** The changes written as one UPDATE, for reading; what runs is one update per row. */
function summarySql(
  table: DbObject,
  f: FieldInfo,
  value: Value,
  changes: PendingChange[],
  keyCols: TableColumn[],
  when: Value | undefined,
): string {
  const keys = changes.map((c) => {
    const vals = keyCols.map((k) => {
      const v = c.change.key?.[k.name] ?? "";
      return /^-?\d+$/.test(v) ? v : sqlLiteral(v);
    });
    return vals.length === 1 ? vals[0] : `(${vals.join(", ")})`;
  });
  const shown = keys.length > 3 ? `${keys.slice(0, 2).join(", ")}, … ${keys.length - 2} more` : keys.join(", ");
  const keyExpr =
    keyCols.length === 1 ? sqlIdent(keyCols[0].name) : `(${keyCols.map((k) => sqlIdent(k.name)).join(", ")})`;
  let sql = `UPDATE ${sqlIdent(table.schema)}.${sqlIdent(table.name)}\nSET ${sqlIdent(f.name)} = ${sqlLiteral(value, f)}\nWHERE ${keyExpr} IN (${shown})`;
  if (when !== undefined)
    sql += `\n  AND ${sqlIdent(f.name)} ${when === null ? "IS NULL" : `= ${sqlLiteral(when, f)}`}`;
  return sql + ";";
}
