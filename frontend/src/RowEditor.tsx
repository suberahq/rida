import { useEffect, useMemo, useReducer, useState } from "react";
import {
  api,
  engineInfo,
  RowChangeKind,
  type Column,
  type ColumnRef,
  type DbObject,
  type RowChange,
  type RowsPlanData,
  type SessionInfo,
  type TableColumn,
} from "./api";
import { envLabel } from "./ConnectForm";
import {
  changeId,
  formatJson,
  keyLabel,
  listWords,
  nowFor,
  plural,
  rowKey,
  rowMap,
  validJson,
  type FieldInfo,
  type PendingChange,
  type Value,
} from "./edits";
import type { RowCache } from "./grid/rowCache";
import { SqlText } from "./SavedView";
import { MOD } from "./TabView";

/** The row the editor shows: one in the grid, or a new one. */
export type EditTarget = { mode: "update"; index: number } | { mode: "insert"; n: number; from: Record<string, Value> };

interface Props {
  session: SessionInfo;
  table: DbObject;
  environment: string;
  columns: Column[];
  tableColumns: TableColumn[];
  /** What each column is; null while it is being read. */
  fields: FieldInfo[] | null;
  cache: RowCache;
  rowCount: number;
  target: EditTarget;
  pending: PendingChange[];
  busyElsewhere: boolean;
  onTarget: (t: EditTarget) => void;
  onPending: (p: PendingChange) => void;
  onRemovePending: (id: string) => void;
  /** Commits the pending changes with this one; resolves with an error, or "" when committed. */
  onCommit: (current: PendingChange | null) => Promise<string>;
  onReview: () => void;
  onClose: () => void;
  onFollow: (ref: ColumnRef, value: string) => void;
}

const message = (err: unknown) => (err instanceof Error ? err.message : String(err));
const isBusy = (err: unknown) => message(err).includes("already running");

/** How many rows the list beside the editor shows. */
const LIST_ROWS = 24;

/**
 * RowEditor is the design's row editor: one row's fields to change, the SQL
 * that would run beside them with what it would set off, and what would
 * fail, found before anything is sent. Changes wait as pending changes
 * until committed, all in one transaction.
 */
export function RowEditor(props: Props) {
  const { session, table, environment, columns, tableColumns, fields, cache, rowCount, target, pending } = props;
  const keyCols = useMemo(() => tableColumns.filter((c) => c.primaryKey), [tableColumns]);
  const [, rerender] = useReducer((n: number) => n + 1, 0);
  useEffect(() => cache.onChange(rerender), [cache]);

  const insert = target.mode === "insert";
  const row = target.mode === "update" ? cache.get(target.index) : undefined;
  const original = useMemo(() => (row ? rowMap(columns, row) : {}), [row, columns]);
  const key = row ? rowKey(columns, row, keyCols) : null;
  const targetId = insert ? changeId(RowChangeKind.RowInsert, null, target.n) : key ? JSON.stringify(key) : "";
  const waiting = pending.find((p) =>
    insert ? p.id === targetId : p.change.kind !== RowChangeKind.RowInsert && JSON.stringify(p.change.key) === targetId,
  );
  const deleting = waiting?.change.kind === RowChangeKind.RowDelete;

  // The draft holds only the fields set here: for an update, what differs
  // from the row; for an insert, what is not left to its default.
  const [draft, setDraft] = useState<Record<string, Value>>({});
  const [onlyChanged, setOnlyChanged] = useState(false);
  const [plan, setPlan] = useState<RowsPlanData | null>(null);
  const [planError, setPlanError] = useState("");
  const [checking, setChecking] = useState(false);
  const [committing, setCommitting] = useState(false);
  const [commitError, setCommitError] = useState("");
  const [confirmClose, setConfirmClose] = useState(false);

  // A new target starts from its pending change, if one waits.
  useEffect(() => {
    if (insert) setDraft(waiting ? values(waiting.change) : { ...target.from });
    else if (waiting?.change.kind === RowChangeKind.RowUpdate) setDraft(values(waiting.change));
    else setDraft({});
    setCommitError("");
    setConfirmClose(false);
  }, [targetId]);

  // Keep the rows around the edited one loaded, for the list.
  const listStart = insert ? 0 : Math.max(0, Math.min(target.index - 8, rowCount - LIST_ROWS));
  const listEnd = Math.min(rowCount, listStart + LIST_ROWS);
  useEffect(() => {
    if (rowCount > 0) cache.request(listStart, listEnd, rowCount);
  }, [listStart, listEnd, rowCount, cache]);

  const change: RowChange | null = useMemo(() => {
    if (insert) return { kind: RowChangeKind.RowInsert, key: null, values: { ...draft }, original: null };
    if (!key) return null;
    const values: Record<string, Value> = {};
    for (const [name, v] of Object.entries(draft)) if (v !== original[name]) values[name] = v;
    if (Object.keys(values).length === 0) return null;
    return { kind: RowChangeKind.RowUpdate, key, values, original };
  }, [insert, draft, key && JSON.stringify(key), original]);
  const changeKey = JSON.stringify(change);
  const changedNames = change && !insert ? Object.keys(change.values ?? {}) : Object.keys(draft);
  const current: PendingChange | null = change && {
    id: insert ? targetId : changeId(RowChangeKind.RowUpdate, key),
    change,
    label: insert ? "new row" : keyLabel(key!),
  };

  // Check the change a moment after the last keystroke. A row marked for
  // deletion is checked as that, for what the delete takes with it.
  const checked = deleting ? waiting!.change : change;
  const checkedKey = JSON.stringify(checked);
  useEffect(() => {
    if (!checked) {
      setPlan(null);
      setPlanError("");
      setChecking(false);
      return;
    }
    if (props.busyElsewhere) return;
    let live = true;
    setChecking(true);
    const t = setTimeout(() => {
      api.edits
        .check(session.id, table, [checked])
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
        .finally(() => live && setChecking(false));
    }, 300);
    return () => {
      live = false;
      clearTimeout(t);
    };
  }, [checkedKey, session.id, table.ref, props.busyElsewhere]);

  // Client-side problems the server would also find, shown without waiting.
  const localProblems: Record<string, string> = {};
  for (const f of fields ?? []) {
    const v = draft[f.name];
    if (f.kind === "json" && typeof v === "string" && v.trim() !== "" && !validJson(v))
      localProblems[f.name] = "This is not valid JSON.";
  }
  const fresh = plan && !checking ? plan : null;
  const problems = [
    ...Object.entries(localProblems).map(([column, msg]) => ({ column, message: msg })),
    ...(fresh?.problems ?? []).filter((p) => !(p.column in localProblems)),
  ];
  const fieldProblem = (name: string) => problems.find((p) => p.column === name)?.message ?? "";
  const rowProblems = problems.filter((p) => p.column === "" || !columns.some((c) => c.name === p.column));
  const others = pending.filter((p) => p.id !== current?.id && p !== waiting);
  const production = environment === "production";
  const dirty = !!change && !deleting && (insert || !waiting || JSON.stringify(waiting.change) !== changeKey);
  const toCommit = others.length + (current && !deleting ? 1 : 0) + (deleting ? 1 : 0);
  const canCommit =
    toCommit > 0 &&
    problems.length === 0 &&
    !planError &&
    !checking &&
    !committing &&
    !props.busyElsewhere &&
    (!checked || !!fresh);

  function set(name: string, v: Value | undefined) {
    setCommitError("");
    setDraft((d) => {
      const next = { ...d };
      if (v === undefined) delete next[name];
      else next[name] = v;
      return next;
    });
  }

  /** Keeps the current change as pending, if it has one. */
  function keep() {
    if (current && dirty) props.onPending(current);
  }

  function go(next: EditTarget) {
    keep();
    props.onTarget(next);
  }

  function step(by: number) {
    if (target.mode !== "update") return;
    const i = target.index + by;
    if (i >= 0 && i < rowCount && cache.get(i)) go({ mode: "update", index: i });
  }

  function duplicate() {
    keep();
    const from: Record<string, Value> = {};
    for (const f of fields ?? []) {
      if (f.readOnly || (f.primaryKey && f.default)) continue;
      const v = insert ? draft[f.name] : (draft[f.name] ?? original[f.name]);
      if (v !== undefined && !(f.primaryKey && !insert)) from[f.name] = v;
    }
    props.onTarget({ mode: "insert", n: Date.now(), from });
  }

  function remove() {
    if (insert) {
      if (waiting) props.onRemovePending(waiting.id);
      props.onClose();
      return;
    }
    if (!key) return;
    if (deleting) {
      props.onRemovePending(waiting!.id);
      return;
    }
    props.onPending({
      id: changeId(RowChangeKind.RowDelete, key),
      change: { kind: RowChangeKind.RowDelete, key, values: null, original },
      label: keyLabel(key),
    });
    setDraft({});
  }

  async function commit() {
    if (!canCommit) return;
    // Production commits go through the review, which asks for the name.
    if (production) {
      if (!deleting) keep();
      props.onReview();
      return;
    }
    setCommitting(true);
    setCommitError("");
    const err = await props.onCommit(deleting ? null : current);
    setCommitting(false);
    if (err) setCommitError(err);
  }

  function close(how: "ask" | "keep" | "discard") {
    if (how === "ask" && dirty) {
      setConfirmClose(true);
      return;
    }
    if (how === "keep") keep();
    props.onClose();
  }

  function onKeyDown(e: React.KeyboardEvent) {
    const mod = e.metaKey || e.ctrlKey;
    if (mod && e.key.toLowerCase() === "s") {
      e.preventDefault();
      commit();
    } else if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      if (confirmClose) setConfirmClose(false);
      else close("ask");
    } else if (e.altKey && (e.key === "ArrowUp" || e.key === "ArrowDown")) {
      e.preventDefault();
      step(e.key === "ArrowUp" ? -1 : 1);
    }
  }

  const title = insert ? "New row" : key ? `Row ${Object.values(key).join(", ")}` : "Row";
  const labelCol = useMemo(() => pickLabelColumn(columns, keyCols), [columns, keyCols]);
  const keyIdx = keyCols.map((k) => columns.findIndex((c) => c.name === k.name));
  const pendingByKey = new Map(
    pending
      .filter((p) => p.change.kind !== RowChangeKind.RowInsert)
      .map((p) => [JSON.stringify(p.change.key), p.change.kind as string]),
  );
  const shown = (fields ?? []).filter((f) => !onlyChanged || changedNames.includes(f.name) || !!fieldProblem(f.name));
  const envName = environment ? envLabel(environment) : "This connection";

  return (
    <div className="row-editor" role="region" aria-label={`Edit ${table.name}`} onKeyDown={onKeyDown}>
      <header className="re-head">
        <span className="muted m">{table.name}</span>
        <span className="muted" aria-hidden="true">
          /
        </span>
        <h1>{title}</h1>
        {waiting && !deleting && !dirty && <span className="pill">pending</span>}
        <div className="spacer" />
        {!insert && (
          <>
            <button
              className="btn"
              onClick={() => step(-1)}
              disabled={target.index === 0}
              title="Previous row (Alt ↑)"
              aria-label="Previous row"
            >
              ↑ Previous
            </button>
            <button
              className="btn"
              onClick={() => step(1)}
              disabled={target.index >= rowCount - 1}
              title="Next row (Alt ↓)"
              aria-label="Next row"
            >
              ↓ Next
            </button>
          </>
        )}
        <button className="btn" onClick={duplicate} disabled={!fields}>
          Duplicate row
        </button>
        <button className="btn danger" onClick={remove}>
          {insert ? "Drop new row" : deleting ? "Keep row" : "Delete row"}
        </button>
        <button className="btn icon" onClick={() => close("ask")} aria-label="Close the editor" title="Close (Esc)">
          ×
        </button>
      </header>
      <div className="re-body">
        <nav className="re-list" aria-label="Rows in view">
          <div className="re-list-head m">
            <span>{keyCols.map((k) => k.name).join(", ") || "#"}</span>
            <span>{labelCol >= 0 ? columns[labelCol].name : ""}</span>
          </div>
          <div className="re-list-rows">
            {insert && (
              <button className="re-list-row m on" aria-current="true">
                <span>new</span>
                <span className="muted">not saved</span>
              </button>
            )}
            {Array.from({ length: listEnd - listStart }, (_, n) => {
              const i = listStart + n;
              const r = cache.get(i);
              if (!r) return null;
              const on = !insert && i === target.index;
              const rk = rowKey(columns, r, keyCols);
              const mark = rk ? pendingByKey.get(JSON.stringify(rk)) : undefined;
              return (
                <button
                  key={i}
                  className={`re-list-row m${on ? " on" : ""}${mark ? ` ${mark}` : ""}`}
                  aria-current={on ? "true" : undefined}
                  onClick={() => go({ mode: "update", index: i })}
                  title={mark ? `Pending ${mark}` : undefined}
                >
                  <span className="re-key">{keyIdx.map((k) => (k < 0 ? "" : r[k])).join(", ") || i + 1}</span>
                  <span>{labelCol >= 0 ? (r[labelCol] ?? "NULL") : ""}</span>
                </button>
              );
            })}
          </div>
          <p className="muted re-list-note">
            {others.length > 0 ? (
              <>
                {plural(others.length, "other change")} waiting.{" "}
                <button className="link" onClick={props.onReview}>
                  Review
                </button>
              </>
            ) : (
              "The grid stays in place behind the editor."
            )}
          </p>
        </nav>
        <main className="re-main">
          <div className="re-main-head">
            <h2>{insert ? "New row" : "Edit row"}</h2>
            {changedNames.length > 0 && !deleting && (
              <span className="pill changed">
                {`${plural(changedNames.length, "field")} ${insert ? "set" : "changed"}`}
              </span>
            )}
            {problems.length > 0 && <span className="pill bad">{plural(problems.length, "problem")}</span>}
            <div className="spacer" />
            <button
              className="btn small"
              aria-pressed={onlyChanged}
              onClick={() => setOnlyChanged((v) => !v)}
              disabled={changedNames.length === 0 && !onlyChanged}
            >
              Show only changed
            </button>
          </div>
          {deleting && (
            <div className="re-banner bad">
              This row is marked for deletion. It goes when the pending changes are committed.{" "}
              <button className="link" onClick={remove}>
                Keep it
              </button>
            </div>
          )}
          {!insert && !row ? (
            <div className="empty">Loading the row…</div>
          ) : !fields ? (
            <div className="empty">Reading the table…</div>
          ) : (
            <div className="re-fields">
              {shown.map((f, n) => (
                <Field
                  key={f.name}
                  info={f}
                  insert={insert}
                  value={f.name in draft ? draft[f.name] : insert ? undefined : original[f.name]}
                  original={insert ? undefined : original[f.name]}
                  problem={fieldProblem(f.name)}
                  disabled={deleting}
                  onChange={(v) => set(f.name, v)}
                  onFollow={props.onFollow}
                  autoFocus={n === shown.findIndex((x) => !x.readOnly && !(x.primaryKey && !insert))}
                />
              ))}
              {shown.length === 0 && <div className="empty">No field is changed.</div>}
            </div>
          )}
        </main>
        <aside className="re-plan" aria-label="Change preview">
          <h2>What will run</h2>
          {!checked ? (
            <p className="muted">
              Change a field and the{" "}
              {engineInfo(session.driver)?.editLanguage || engineInfo(session.driver)?.queryLanguage || "SQL"} appears
              here, checked against the database before anything is sent.
            </p>
          ) : planError ? (
            <div className="message failed">{planError}</div>
          ) : plan ? (
            <SqlText sql={plan.statements[0] ?? ""} />
          ) : (
            <p className="muted">{checking ? "Checking…" : ""}</p>
          )}
          {problems.length > 0 && (
            <div className="re-card bad">
              <strong>This would fail</strong>
              <ul>
                {problems.map((p, i) => (
                  <li key={i}>
                    {p.column && !p.message.startsWith(p.column) && <span className="m">{p.column}: </span>}
                    {p.message}
                  </li>
                ))}
              </ul>
              <span className="muted">Rida found this before sending anything to the database.</span>
              {(() => {
                const col = problems.find((p) => p.column && !insert && p.column in draft)?.column;
                if (!col) return null;
                const was = original[col];
                return (
                  <button className="btn small" onClick={() => set(col, undefined)}>
                    Restore {col} to {was === null ? "NULL" : shorten(was!)}
                  </button>
                );
              })()}
            </div>
          )}
          {rowProblems.length === 0 && changedNames.length > 0 && !deleting && (
            <section>
              <h3>{insert ? "Values" : "Changes"}</h3>
              <dl className="re-diff m">
                {changedNames.map((name) => (
                  <div key={name}>
                    <dt>{name}</dt>
                    <dd>
                      {!insert && (
                        <>
                          <del>{showValue(original[name])}</del>
                          <span aria-hidden="true"> → </span>
                        </>
                      )}
                      <ins>{showValue((change?.values ?? draft)[name])}</ins>
                    </dd>
                  </div>
                ))}
              </dl>
            </section>
          )}
          {fresh && checked && (fresh.triggers.length > 0 || fresh.effects.length > 0) && (
            <div className="re-card">
              <strong>Side effects</strong>
              {fresh.triggers.length > 0 && (
                <span>
                  {fresh.triggers.length === 1 ? "Trigger " : "Triggers "}
                  <span className="m">{listWords(fresh.triggers)}</span>{" "}
                  {fresh.triggers.length === 1 ? "fires" : "fire"}.
                </span>
              )}
              {fresh.effects.map((e) => (
                <span key={e}>{e}</span>
              ))}
            </div>
          )}
          {fresh && checked && fresh.triggers.length === 0 && fresh.effects.length === 0 && problems.length === 0 && (
            <p className="muted">No triggers fire, and no other table changes.</p>
          )}
          <div className="spacer" />
          {commitError && <div className="message failed">{commitError}</div>}
          <p className="muted re-note">
            {production
              ? "This is a production connection: Commit opens the review, where you type the connection's name to commit."
              : session.capabilities.Transactions
                ? "Commits run in one transaction: all of them, or none. If someone else changed the row since it was read, nothing is saved."
                : "The database has no transactions: changes run one by one, and one that fails keeps those before it. A row is changed only when its values find it alone."}
          </p>
        </aside>
      </div>
      <footer className="re-foot">
        {confirmClose ? (
          <>
            <span className="warn">This row has changes that are not kept yet.</span>
            <div className="spacer" />
            <button className="btn" onClick={() => setConfirmClose(false)}>
              Keep editing
            </button>
            <button className="btn" onClick={() => close("discard")}>
              Discard and close
            </button>
            <button className="btn primary" onClick={() => close("keep")}>
              Add to pending and close
            </button>
          </>
        ) : (
          <>
            <span className="muted re-foot-note">{envName} · writes need a commit · Alt ↑ ↓ moves between rows</span>
            <button className="btn" onClick={() => setDraft({})} disabled={Object.keys(draft).length === 0 || deleting}>
              Discard changes
            </button>
            {insert && (
              <button
                className="btn"
                onClick={() => {
                  keep();
                  props.onTarget({ mode: "insert", n: Date.now(), from: {} });
                }}
                disabled={!dirty || problems.length > 0}
                title="Keep this row as pending and start another"
              >
                Add and new
              </button>
            )}
            <button className="btn" onClick={keep} disabled={!dirty}>
              Add to pending changes
            </button>
            <button className="btn primary" onClick={commit} disabled={!canCommit}>
              {committing
                ? "Committing…"
                : production
                  ? "Review and commit…"
                  : toCommit > 1
                    ? `Commit ${toCommit} changes`
                    : "Commit"}{" "}
              <span className="kbd">{MOD} S</span>
            </button>
          </>
        )}
      </footer>
    </div>
  );
}

interface FieldProps {
  info: FieldInfo;
  insert: boolean;
  /** The value shown; undefined in a new row means the column's default. */
  value: Value | undefined;
  original: Value | undefined;
  problem: string;
  disabled: boolean;
  onChange: (v: Value | undefined) => void;
  onFollow: (ref: ColumnRef, value: string) => void;
  autoFocus: boolean;
}

const DEFAULT = "\u0000default";

function Field({ info: f, insert, value, original, problem, disabled, onChange, onFollow, autoFocus }: FieldProps) {
  const readOnly = f.readOnly || (f.primaryKey && !insert);
  const isNull = value === null;
  const isDefault = insert && value === undefined;
  const changed = insert ? value !== undefined : value !== original;
  const cls = `re-input m${readOnly ? " ro" : ""}${problem ? " bad" : changed ? " changed" : ""}`;
  const text = value ?? "";
  const placeholder = isNull
    ? "NULL"
    : isDefault
      ? f.default
        ? f.primaryKey
          ? nextFrom(f.default)
          : `default: ${f.default}`
        : f.notNull
          ? "required"
          : "NULL"
      : "";
  const common = {
    "aria-label": f.name,
    "aria-invalid": problem ? true : undefined,
    disabled: disabled,
    autoFocus,
  };

  let input: React.ReactNode;
  const choices = f.kind === "bool" ? ["true", "false"] : f.choices;
  if (readOnly) {
    input = (
      <input
        className={cls}
        value={isDefault ? "" : text}
        placeholder={placeholder || "set by the database"}
        readOnly
        aria-label={f.name}
      />
    );
  } else if (choices.length > 0) {
    const options = value && !choices.includes(value) ? [value, ...choices] : choices;
    input = (
      <select
        className={cls}
        value={isDefault ? DEFAULT : isNull ? "" : text}
        onChange={(e) =>
          onChange(e.target.value === DEFAULT ? undefined : e.target.value === "" ? null : e.target.value)
        }
        {...common}
      >
        {isDefault && <option value={DEFAULT}>{placeholder}</option>}
        {(isNull || !f.notNull) && <option value="">NULL</option>}
        {options.map((c) => (
          <option key={c} value={c}>
            {c}
          </option>
        ))}
      </select>
    );
  } else if (f.kind === "json" || text.length > 60 || text.includes("\n")) {
    input = (
      <textarea
        className={cls}
        rows={f.kind === "json" ? Math.min(8, Math.max(3, text.split("\n").length)) : 2}
        value={text}
        placeholder={placeholder}
        onChange={(e) => onChange(e.target.value)}
        spellCheck={false}
        {...common}
      />
    );
  } else {
    input = (
      <input
        className={cls}
        value={text}
        placeholder={placeholder}
        onChange={(e) => onChange(e.target.value)}
        spellCheck={false}
        inputMode={f.kind === "number" ? "decimal" : undefined}
        {...common}
      />
    );
  }

  const sub = [
    f.type,
    f.primaryKey ? "primary key" : "",
    f.references ? `references ${f.references.table}` : "",
    f.readOnly ? "generated" : "",
    !f.primaryKey && !f.readOnly && f.default ? `default ${f.default}` : "",
    f.checks.length > 0 && !f.references ? "check constraint" : "",
  ].filter(Boolean);

  const hints: React.ReactNode[] = [];
  if (problem) hints.push(<span className="bad">{problem}</span>);
  if (isDefault && f.primaryKey && f.default) hints.push(<>Filled by the database</>);
  if (changed && !insert)
    hints.push(
      <>
        Was <span className="m">{showValue(original)}</span>.{" "}
        <button className="link" onClick={() => onChange(undefined)} disabled={disabled}>
          Restore
        </button>
      </>,
    );
  if (insert && value !== undefined && (f.default || !f.notNull))
    hints.push(
      <button className="link" onClick={() => onChange(undefined)} disabled={disabled}>
        {f.default ? "Use the default" : "Leave out"}
      </button>,
    );
  if (!readOnly && f.kind === "time")
    hints.push(
      <button className="link" onClick={() => onChange(nowFor(f.type))} disabled={disabled}>
        Set to now
      </button>,
    );
  if (f.kind === "json" && text.trim() !== "" && !problem)
    hints.push(
      <>
        Valid JSON ·{" "}
        <button className="link" onClick={() => onChange(formatJson(text))} disabled={disabled || readOnly}>
          Format
        </button>
      </>,
    );
  if (f.choices.length > 0 && f.checks.length > 0 && f.kind !== "bool" && changed && !problem)
    hints.push(
      <>
        Choices come from the check constraint <span className="m">{f.checks[0]}</span>.
      </>,
    );
  if (f.references && value)
    hints.push(
      <button className="link" onClick={() => onFollow(f.references!, value)}>
        Open {f.references.table} row
      </button>,
    );

  return (
    <div className="re-field">
      <span className="re-label">
        <span className="m strong">{f.name}</span>
        <span className="m muted">{sub.join(" · ")}</span>
      </span>
      {input}
      {!readOnly && !f.notNull ? (
        <label className="re-null">
          <input
            type="checkbox"
            checked={isNull}
            disabled={disabled}
            onChange={(e) =>
              onChange(e.target.checked ? null : original !== undefined && original !== null ? original : "")
            }
          />
          NULL
        </label>
      ) : (
        <span />
      )}
      {hints.length > 0 && (
        <span className="re-hint muted">
          {hints.map((h, i) => (
            <span key={i}>
              {i > 0 && " · "}
              {h}
            </span>
          ))}
        </span>
      )}
    </div>
  );
}

/** What fills in a key: "next from orders_id_seq", or the identity. */
function nextFrom(def: string): string {
  const seq = /^nextval\('([^']+)'/.exec(def);
  if (seq) return `next from ${seq[1]}`;
  if (def.includes("identity")) return "next from the identity";
  return `default: ${def}`;
}

/** The column that best names a row in the list: name, title, email, status… */
function pickLabelColumn(columns: Column[], keyCols: TableColumn[]): number {
  const keys = new Set(keyCols.map((k) => k.name));
  for (const want of ["name", "title", "email", "status", "label", "slug", "code"]) {
    const i = columns.findIndex((c) => c.name === want);
    if (i >= 0) return i;
  }
  return columns.findIndex((c) => !keys.has(c.name));
}

/** A change's values, with none left undefined. */
function values(c: RowChange): Record<string, Value> {
  const out: Record<string, Value> = {};
  for (const [k, v] of Object.entries(c.values ?? {})) if (v !== undefined) out[k] = v;
  return out;
}

function showValue(v: Value | undefined): string {
  if (v === undefined) return "default";
  if (v === null) return "NULL";
  return shorten(v);
}

function shorten(v: string): string {
  return v.length > 40 ? v.slice(0, 40) + "…" : v;
}
