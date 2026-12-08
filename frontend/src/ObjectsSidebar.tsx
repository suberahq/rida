import { useCallback, useEffect, useMemo, useState } from "react";
import { api, ObjectKind, type DbObject, type SavedQueryData, type TableColumn } from "./api";
import { didYouMean } from "./States";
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
  /** Saved queries, of which favorites and the latest run are listed. */
  saved?: SavedQueryData[];
  onOpenSaved?: (q: SavedQueryData) => void;
}

/** How many saved queries the sidebar lists. */
const SIDEBAR_SAVED = 6;

type Load = { state: "loading" } | { state: "ready"; objects: DbObject[] } | { state: "failed"; error: string };

/** The database objects sidebar: tables, views, functions and procedures, loaded when the session opens. */
export function ObjectsSidebar({
  sessionId,
  reloadKey,
  idleKey,
  selected,
  columns,
  onSelect,
  onLoaded,
  saved = [],
  onOpenSaved,
}: Props) {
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
      .catch(
        (e) =>
          live &&
          setLoad({
            state: "failed",
            error: e instanceof Error ? e.message : String(e),
          }),
      );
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
    const guess = didYouMean(
      filter,
      load.objects.map((o) => o.name),
    );
    body = (
      <div className="objects-note objects-nomatch" role="status">
        <span className="strong">Nothing matches “{filter.trim()}”</span>
        {guess && <span className="muted">Did you mean {guess}?</span>}
        <div className="row-gap">
          {guess && (
            <button className="btn small primary" onClick={() => setFilter(guess)}>
              Search {guess}
            </button>
          )}
          <button className="btn small" onClick={() => setFilter("")}>
            Clear search
          </button>
        </div>
      </div>
    );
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
      <SavedGroup saved={saved} filter={filter} onOpen={onOpenSaved} />
    </nav>
  );
}

/** Favorite saved queries first, then the latest run, as in the design's sidebar. */
function SavedGroup({
  saved,
  filter,
  onOpen,
}: {
  saved: SavedQueryData[];
  filter: string;
  onOpen?: (q: SavedQueryData) => void;
}) {
  const f = filter.trim().toLowerCase();
  const at = (q: SavedQueryData) => (q.lastRun ? Date.parse(q.lastRun.at) : 0);
  const shown = saved
    .filter((q) => !f || q.name.toLowerCase().includes(f))
    .sort((a, b) => Number(b.favorite) - Number(a.favorite) || at(b) - at(a) || a.name.localeCompare(b.name))
    .slice(0, SIDEBAR_SAVED);
  if (shown.length === 0 || !onOpen) return null;
  return (
    <section className="objects-group" aria-label="Saved queries">
      <div className="group-label">Saved queries</div>
      <ul>
        {shown.map((q) => (
          <li key={q.path}>
            <button className="objects-item" title={q.description || q.path} onClick={() => onOpen(q)}>
              <span className="objects-name">{q.name}</span>
              {q.favorite && (
                <span className="muted" aria-label="Favorite">
                  ★
                </span>
              )}
            </button>
          </li>
        ))}
      </ul>
    </section>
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
