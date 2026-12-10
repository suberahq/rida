import { Clipboard } from "@wailsio/runtime";
import { useEffect, useState } from "react";
import {
  api,
  RowChangeKind,
  type Column,
  type ColumnRef,
  type DbObject,
  type Row,
  type RowEventData,
  type TableColumn,
} from "./api";
import { fmtAt } from "./UndoDialog";
import { countText, type RefLink } from "./referencedBy";

/** A result row picked in the grid, with its values copied out of the row cache. */
export interface PickedRow {
  queryId: string;
  index: number;
  values: Row;
}

interface Props {
  row: PickedRow;
  /** The result's columns, in the order of row.values. */
  columns: Column[];
  /** The table or view the result was read from, or null for a query. */
  table: DbObject | null;
  /** That table's columns, for keys and foreign keys; null if unknown. */
  tableColumns: TableColumn[] | null;
  onClose: () => void;
  /** Opens the row a foreign key value points to. */
  onFollow?: (ref: ColumnRef, value: string) => void;
  /** Tables pointing at this row: null while looking, empty when none. */
  referencedBy?: RefLink[] | null;
  onOpenReferencing?: (link: RefLink) => void;
  /** Opens the row in the editor; absent when the table cannot be edited. */
  onEdit?: () => void;
  /** The kind of edit waiting for this row, if one is. */
  pendingKind?: string;
  /** The open session, for the row's history; absent shows none. */
  sessionId?: string;
  /** Orders the table's rows by how near they are to this one in meaning. */
  onSimilar?: () => void;
}

type Pane = "details" | "related" | "history";

/**
 * RowDetails shows one row as in the design's table browser: each field
 * with its type and full value, foreign keys leading to the row they point
 * at, and the rows elsewhere that point here.
 */
export function RowDetails({
  row,
  columns,
  table,
  tableColumns,
  onClose,
  onFollow,
  referencedBy,
  onOpenReferencing,
  onEdit,
  pendingKind,
  sessionId,
  onSimilar,
}: Props) {
  const [pane, setPane] = useState<Pane>("details");
  const [events, setEvents] = useState<RowEventData[] | null>(null);
  const [eventsError, setEventsError] = useState("");
  const [copied, setCopied] = useState("");
  const byName = new Map((tableColumns ?? []).map((c) => [c.name, c]));
  const keyCols = (tableColumns ?? []).filter((c) => c.primaryKey);
  const title = rowTitle(row, columns, keyCols);
  const related = referencedBy ?? [];

  // The row's key, as text, when every key column is in the result.
  const key: Record<string, string> | null = (() => {
    if (keyCols.length === 0) return null;
    const out: Record<string, string> = {};
    for (const k of keyCols) {
      const at = columns.findIndex((c) => c.name === k.name);
      const v = at < 0 ? null : row.values[at];
      if (v === null) return null;
      out[k.name] = v;
    }
    return out;
  })();
  const keyText = key ? JSON.stringify(key) : "";
  const canHistory = !!table && !!key && !!sessionId;

  useEffect(() => {
    if (pane !== "history" || !canHistory) return;
    setEvents(null);
    setEventsError("");
    let live = true;
    api.edits
      .history(sessionId!, table!, key!)
      .then((e) => live && setEvents(e))
      .catch((e) => live && setEventsError(String(e).replace(/^Error: /, "")));
    return () => {
      live = false;
    };
  }, [pane, keyText, table?.name, sessionId]);

  async function copy(what: string, text: string) {
    try {
      await Clipboard.SetText(text);
      setCopied(what);
    } catch {
      setCopied("");
    }
    setTimeout(() => setCopied(""), 1500);
  }

  return (
    <aside className="row-panel" aria-label="Row details">
      <div className="row-panel-head">
        <h2 className="row-panel-title" title={title}>
          {title}
        </h2>
        <span className="pill m">{table ? table.name : "query result"}</span>
        <div className="spacer" />
        {onSimilar && (
          <button
            className="btn small"
            onClick={onSimilar}
            title="Order the rows by how near they are to this one in meaning"
          >
            Find similar
          </button>
        )}
        {onEdit && (
          <button className="btn small" onClick={onEdit} title="Edit this row (E)">
            Edit <span className="kbd">E</span>
          </button>
        )}
        <button className="btn icon" onClick={onClose} aria-label="Close row details" title="Close">
          ×
        </button>
      </div>
      {table && (
        <div className="underline-tabs small" role="tablist" aria-label="Row">
          <button role="tab" aria-selected={pane === "details"} onClick={() => setPane("details")}>
            Details
          </button>
          <button role="tab" aria-selected={pane === "related"} onClick={() => setPane("related")}>
            Related{referencedBy ? ` · ${related.length}` : ""}
          </button>
          {canHistory && (
            <button role="tab" aria-selected={pane === "history"} onClick={() => setPane("history")}>
              History
            </button>
          )}
        </div>
      )}
      <div className="row-panel-body">
        {pendingKind && (
          <div className={`row-pending ${pendingKind}`}>
            {pendingKind === "delete"
              ? "Marked for deletion: it goes at the next commit."
              : "Has a pending update, not committed yet. The values here are as read."}
          </div>
        )}
        {pane === "history" ? (
          <RowHistory events={events} error={eventsError} />
        ) : pane === "details" ? (
          <>
            <dl className="row-fields">
              {columns.map((col, i) => {
                const v = row.values[i];
                const tc = byName.get(col.name);
                const ref = tc?.references;
                return (
                  <div key={i} className="row-field">
                    <dt>
                      <span className="m strong">{col.name}</span>
                      <span className="m muted">
                        {col.type}
                        {tc?.primaryKey && " · pk"}
                        {ref && " · fk"}
                      </span>
                    </dt>
                    <dd className={v === null ? "m grid-null" : "m"}>
                      {v === null ? (
                        "NULL"
                      ) : ref && onFollow ? (
                        <button
                          className="row-ref-link m"
                          title={`Open ${ref.schema}.${ref.table} where ${ref.column} = ${v}`}
                          onClick={() => onFollow(ref, v)}
                        >
                          {v} <span aria-hidden="true">→</span> {ref.table}
                        </button>
                      ) : (
                        v
                      )}
                    </dd>
                  </div>
                );
              })}
            </dl>
            {related.length > 0 && (
              <RelatedList links={related} onOpen={onOpenReferencing} title="Rows that point here" />
            )}
          </>
        ) : referencedBy === null || referencedBy === undefined ? (
          <div className="muted">Looking for rows that point here…</div>
        ) : related.length === 0 ? (
          <div className="muted">No other table has a foreign key to {table?.name ?? "this table"}.</div>
        ) : (
          <RelatedList links={related} onOpen={onOpenReferencing} title="Rows that point here" />
        )}
      </div>
      <div className="row-panel-foot">
        <button className="btn small" onClick={() => copy("json", rowJson(columns, row.values))}>
          {copied === "json" ? "Copied" : "Copy as JSON"}
        </button>
        {table && (
          <button className="btn small" onClick={() => copy("insert", rowInsert(table, columns, row.values))}>
            {copied === "insert" ? "Copied" : "Copy as INSERT"}
          </button>
        )}
        <div className="spacer" />
        <span className="muted">↑ ↓ move between rows</span>
      </div>
    </aside>
  );
}

/** The changes Rida committed to a row, newest first. */
function RowHistory({ events, error }: { events: RowEventData[] | null; error: string }) {
  if (error) return <div className="alert">{error}</div>;
  if (!events) return <div className="muted">Reading the row's history…</div>;
  return (
    <div className="row-history">
      {events.length === 0 && <div className="muted">No change to this row was committed in Rida.</div>}
      {events.map((e, i) => (
        <div key={i} className="row-event">
          <span className="m muted">{fmtAt(e.at)}</span>
          <span>
            <span className="strong">
              {e.kind === RowChangeKind.RowInsert
                ? "Added in Rida"
                : e.kind === RowChangeKind.RowDelete
                  ? "Deleted in Rida"
                  : "Changed in Rida"}
            </span>
            {e.kind === RowChangeKind.RowUpdate &&
              e.columns.map((c) => (
                <span key={c.column} className="m row-event-change">
                  {c.column}: {shown(c.restores)} → {shown(c.now)}
                </span>
              ))}
          </span>
        </div>
      ))}
      <p className="muted row-history-note">
        Only changes committed in Rida are kept, on this computer. For every change, the database needs its own audit
        trigger.
      </p>
    </div>
  );
}

function shown(v: string | null) {
  if (v === null) return "NULL";
  return v.length > 40 ? JSON.stringify(v.slice(0, 40) + "…") : v;
}

function RelatedList({ links, onOpen, title }: { links: RefLink[]; onOpen?: (l: RefLink) => void; title: string }) {
  return (
    <section className="row-refs" aria-label={title}>
      <h3>{title}</h3>
      <ul>
        {links.map((l) => {
          const count = countText(l.count);
          // The same table twice (created_by, approved_by) needs its columns.
          const twice = links.filter((o) => o.ref.schema === l.ref.schema && o.ref.table === l.ref.table).length > 1;
          const name = twice ? `${l.ref.table} (${(l.ref.columns ?? []).join(", ")})` : l.ref.table;
          return (
            <li key={`${l.ref.schema}.${l.ref.table}.${l.ref.name}`}>
              <button
                className={`row-ref-item${l.count === 0 ? " none" : ""}`}
                onClick={() => onOpen?.(l)}
                disabled={!onOpen}
                title={`Open ${l.ref.schema}.${l.ref.table} where ${l.filters.map((f) => `${f.column} = ${f.value}`).join(" and ")}`}
              >
                <span className="m">{name}</span>
                <span className="muted">
                  {count}
                  <span aria-hidden="true"> ›</span>
                </span>
              </button>
            </li>
          );
        })}
      </ul>
    </section>
  );
}

/** "Row 48213" from a one-column primary key, else "Row 12" by position. */
export function rowTitle(row: PickedRow, columns: Column[], keyCols: TableColumn[]): string {
  if (keyCols.length > 0) {
    const parts = keyCols.map((k) => {
      const i = columns.findIndex((c) => c.name === k.name);
      return i < 0 ? undefined : row.values[i];
    });
    if (parts.every((p) => p !== undefined && p !== null)) return `Row ${parts.join(", ")}`;
  }
  return `Row ${(row.index + 1).toLocaleString("en-US")}`;
}

/** The row as a JSON object of its text values, null for NULL. */
export function rowJson(columns: Column[], values: Row): string {
  const o: Record<string, string | null> = {};
  columns.forEach((c, i) => (o[c.name] = values[i] ?? null));
  return JSON.stringify(o, null, 2);
}

const plainIdent = /^[a-z_][a-z0-9_]*$/;
/** PostgreSQL's reserved words, which are quoted even when lower case. */
const RESERVED = new Set(
  `all analyse analyze and any array as asc asymmetric authorization binary both case cast check collate collation
  column concurrently constraint create cross current_catalog current_date current_role current_schema current_time
  current_timestamp current_user default deferrable desc distinct do else end except false fetch for foreign freeze
  from full grant group having ilike in initially inner intersect into is isnull join lateral leading left like limit
  localtime localtimestamp natural not notnull null offset on only or order outer overlaps placing primary references
  returning right select session_user similar some symmetric system_user table tablesample then to trailing true
  union unique user using variadic verbose when where window with`.split(/\s+/),
);
const quoteIdent = (s: string) => (plainIdent.test(s) && !RESERVED.has(s) ? s : `"${s.replace(/"/g, '""')}"`);
const quoteLiteral = (s: string) => `'${s.replace(/'/g, "''")}'`;

/**
 * The row as an INSERT into its table. Values are quoted literals, which
 * PostgreSQL casts to each column's type; NULL stays NULL.
 */
export function rowInsert(table: DbObject, columns: Column[], values: Row): string {
  const cols = columns.map((c) => quoteIdent(c.name)).join(", ");
  const vals = columns
    .map((_, i) => (values[i] === null || values[i] === undefined ? "NULL" : quoteLiteral(values[i]!)))
    .join(", ");
  return `INSERT INTO ${quoteIdent(table.schema)}.${quoteIdent(table.name)} (${cols})\nVALUES (${vals});\n`;
}
