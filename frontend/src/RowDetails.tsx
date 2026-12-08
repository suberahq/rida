import type { Column, ColumnRef, DbObject, Row, TableColumn } from "./api";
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
}

/**
 * RowDetails shows one row as a list of fields, as in the design's table
 * browser: full values, the primary key marked and foreign keys pointing
 * at the table they reference.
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
}: Props) {
  const byName = new Map((tableColumns ?? []).map((c) => [c.name, c]));
  const keyCols = (tableColumns ?? []).filter((c) => c.primaryKey);
  const title = rowTitle(row, columns, keyCols);

  return (
    <aside className="row-details" aria-label="Row details">
      <div className="row-details-head">
        <div style={{ minWidth: 0 }}>
          <h2 className="row-details-title m" title={title}>
            {title}
          </h2>
          <div className="muted">{table ? table.name : "Query result"}</div>
        </div>
        <button className="btn icon" onClick={onClose} aria-label="Close row details" title="Close">
          ×
        </button>
      </div>
      <dl className="row-fields">
        {columns.map((col, i) => {
          const v = row.values[i];
          const tc = byName.get(col.name);
          const ref = tc?.references;
          return (
            <div key={i} className="row-field">
              <dt className="m">
                {col.name}
                <span className="muted">
                  {" "}
                  {col.type}
                  {tc?.primaryKey && " · pk"}
                  {ref && " · fk"}
                </span>
              </dt>
              <dd className={v === null ? "m grid-null" : "m"}>
                {v === null ? "NULL" : v}
                {ref && v !== null && (
                  <>
                    {" "}
                    <button
                      className="row-ref-link"
                      title={`Open ${ref.schema}.${ref.table} where ${ref.column} = ${v}`}
                      onClick={() => onFollow?.(ref, v)}
                      disabled={!onFollow}
                    >
                      → {ref.table}
                    </button>
                  </>
                )}
              </dd>
            </div>
          );
        })}
      </dl>
      {referencedBy && referencedBy.length > 0 && (
        <section className="row-refs" aria-label="Referenced by">
          <h3>Referenced by</h3>
          <ul>
            {referencedBy.map((l) => {
              const count = countText(l.count);
              // The same table twice (created_by, approved_by) needs its columns.
              const twice = referencedBy.filter((o) => o.ref.schema === l.ref.schema && o.ref.table === l.ref.table).length > 1;
              const name = twice ? `${l.ref.table} (${(l.ref.columns ?? []).join(", ")})` : l.ref.table;
              return (
                <li key={`${l.ref.schema}.${l.ref.table}.${l.ref.name}`}>
                  <button
                    className={`row-ref-link${l.count === 0 ? " none" : ""}`}
                    onClick={() => onOpenReferencing?.(l)}
                    disabled={!onOpenReferencing}
                    title={`Open ${l.ref.schema}.${l.ref.table} where ${l.filters.map((f) => `${f.column} = ${f.value}`).join(" and ")}`}
                  >
                    {name}
                    {count && <span className="muted"> · {count}</span>}
                  </button>
                </li>
              );
            })}
          </ul>
        </section>
      )}
    </aside>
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
