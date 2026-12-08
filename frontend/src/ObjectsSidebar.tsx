import { useCallback, useEffect, useMemo, useState } from "react";
import { api, ObjectKind, type DbObject, type TableColumn } from "./api";
import { displayName, fmtEstimate, groupObjects, isRoutine, sameObject } from "./objects";

interface Props {
  sessionId: string;
  /** Changes when the schema may have changed, to reload the list. */
  reloadKey: number;
  /**
   * Changes whenever a query ends. A load that failed, typically because a
   * query was running, is retried then.
   */
  idleKey: number;
  /** The table or view whose rows are shown. */
  selected: DbObject | null;
  /** The selected table's columns, listed under it; null while unknown. */
  columns: TableColumn[] | null;
  onSelect: (o: DbObject) => void;
  /** Called with the objects each time the list loads. */
  onLoaded?: (objects: DbObject[]) => void;
}

type Load = { state: "loading" } | { state: "ready"; objects: DbObject[] } | { state: "failed"; error: string };

/** The database objects sidebar: tables, views, functions and procedures, loaded when the session opens. */
export function ObjectsSidebar({ sessionId, reloadKey, idleKey, selected, columns, onSelect, onLoaded }: Props) {
  const [load, setLoad] = useState<Load>({ state: "loading" });
  useEffect(() => {
    if (load.state === "ready") onLoaded?.(load.objects);
    // Only a new list matters, not a new callback.
  }, [load]);
  const [filter, setFilter] = useState("");

  const reload = useCallback(() => {
    let live = true;
    setLoad((l) => (l.state === "ready" ? l : { state: "loading" }));
    api
      .objects(sessionId)
      .then((objects) => live && setLoad({ state: "ready", objects }))
      .catch((e) => live && setLoad({ state: "failed", error: e instanceof Error ? e.message : String(e) }));
    return () => {
      live = false;
    };
  }, [sessionId]);

  useEffect(() => reload(), [reload, reloadKey]);

  const failed = load.state === "failed";
  useEffect(() => {
    if (failed) return reload();
    // Only a change of idleKey should retry, not the failure itself.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [idleKey]);

  const groups = useMemo(() => (load.state === "ready" ? groupObjects(load.objects, filter) : []), [load, filter]);

  let body: React.ReactNode;
  if (load.state === "loading") {
    body = <div className="objects-note">Loading…</div>;
  } else if (load.state === "failed") {
    body = (
      <div className="objects-note error" role="alert">
        Could not list objects: {load.error}
      </div>
    );
  } else if (load.objects.length === 0) {
    body = <div className="objects-note">No tables, views or functions in this database.</div>;
  } else if (groups.length === 0) {
    body = <div className="objects-note">Nothing matches “{filter}”.</div>;
  } else {
    body = groups.map((g) => (
      <section key={g.label} className="objects-group" aria-label={g.label}>
        <div className="group-label">{g.label}</div>
        <ul>
          {g.objects.map((o) => {
            const current = sameObject(o, selected);
            return (
              <li key={`${o.kind}:${o.schema}.${displayName(o)}`}>
                <button
                  className={`objects-item${current ? " selected" : ""}${isRoutine(o) ? " m" : ""}`}
                  aria-current={current}
                  title={describe(o)}
                  onClick={() => onSelect(o)}
                >
                  <span className="objects-name">{displayName(o)}</span>
                  {isRoutine(o) ? (
                    <span className="m muted">{o.language}</span>
                  ) : (
                    o.rowEstimate >= 0 && <span className="m muted">{fmtEstimate(o.rowEstimate)}</span>
                  )}
                </button>
                {current && columns && columns.length > 0 && <ColumnList columns={columns} />}
              </li>
            );
          })}
        </ul>
      </section>
    ));
  }

  return (
    <nav className="objects" aria-label="Database objects">
      <div className="objects-tools">
        <input
          type="search"
          placeholder="Filter"
          aria-label="Filter tables, views and functions"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
          spellCheck={false}
        />
        <button className="btn icon" onClick={reload} title="Refresh" aria-label="Refresh the list">
          ↻
        </button>
      </div>
      {body}
    </nav>
  );
}

/** The selected table's columns, as in the design: "customer_id int8 · fk". */
function ColumnList({ columns }: { columns: TableColumn[] }) {
  return (
    <ul className="objects-columns m" aria-label="Columns">
      {columns.map((c) => {
        const ref = c.references;
        const target = ref && `${ref.schema}.${ref.table}.${ref.column}`;
        return (
          <li key={c.name} title={target ? `References ${target}` : undefined}>
            {c.name}{" "}
            <span className="muted">
              {c.type}
              {c.primaryKey && " · pk"}
              {ref && " · fk"}
            </span>
          </li>
        );
      })}
    </ul>
  );
}

function describe(o: DbObject): string {
  const kind = o.kind === ObjectKind.KindMaterializedView ? "materialized view" : o.kind;
  const name = o.schema ? `${o.schema}.${displayName(o)}` : displayName(o);
  if (isRoutine(o)) return `${kind} ${name}, ${o.language}`;
  const rows = o.rowEstimate >= 0 ? `, about ${o.rowEstimate.toLocaleString("en-US")} rows` : "";
  return `${kind} ${name}${rows}`;
}
