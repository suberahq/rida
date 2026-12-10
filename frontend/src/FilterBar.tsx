import { Fragment, useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  FilterOp,
  type BrowseView,
  type DbObject,
  type Filter,
  type Near,
  type SortKey,
  type StructIndex,
} from "./api";
import { filterText, newFilter, opsFor, takesValue } from "./filters";
import { SqlText } from "./SavedView";

/** A table column, as the toolbar needs it. */
export interface ViewColumn {
  name: string;
  type: string;
  primaryKey: boolean;
}

/** Which columns show, in what order. Null means all, in table order. */
export interface ColumnLayout {
  order: string[];
  hidden: string[];
}

type Panel = "filter" | "sort" | "columns" | "near";

interface Props {
  sessionId: string;
  object: DbObject;
  /** The view the rows on screen were read with. */
  view: BrowseView;
  layout: ColumnLayout | null;
  /** The columns of the table. */
  columns: ViewColumn[];
  /** The table's indexes, once read, to warn about a sort none of them serve. */
  indexes: StructIndex[] | null;
  onFilters: (filters: Filter[]) => void;
  onSort: (sort: SortKey[]) => void;
  onLayout: (layout: ColumnLayout | null) => void;
  /** Orders the rows by meaning, or stops; absent when the engine cannot. */
  onNear?: (near: Near | null) => void;
  /** Called when the sort panel opens, so the indexes can be read. */
  onWantIndexes?: () => void;
  /** Shown at the right, such as the row count. */
  meta?: React.ReactNode;
}

/**
 * FilterBar is the table browser's toolbar: the filters as chips, and the
 * filter, sort and columns panels behind its buttons, as in the design.
 */
export function FilterBar(props: Props) {
  const { view, columns, layout, meta } = props;
  const [panel, setPanel] = useState<Panel | null>(null);
  const [focus, setFocus] = useState<number | null>(null);
  const bar = useRef<HTMLDivElement>(null);

  // A click outside the toolbar and its panel closes the panel.
  useEffect(() => {
    if (!panel) return;
    const down = (e: MouseEvent) => {
      if (bar.current && !bar.current.contains(e.target as Node)) setPanel(null);
    };
    document.addEventListener("mousedown", down);
    return () => document.removeEventListener("mousedown", down);
  }, [panel]);

  function toggle(p: Panel, at: number | null = null) {
    setFocus(at);
    setPanel(panel === p && at === null ? null : p);
    if (p === "sort") props.onWantIndexes?.();
  }

  const shown = layoutColumns(columns, layout);
  const hidden = columns.length - shown.length;
  const filters = view.filters;
  const near = view.near ?? null;

  return (
    <div
      className="filter-bar"
      ref={bar}
      onKeyDown={(e) => {
        if (e.key === "Escape" && panel) {
          e.stopPropagation();
          setPanel(null);
        }
      }}
    >
      {filters.map((f, i) => (
        <Fragment key={i}>
          {i > 0 && f.or && <span className="chip-or">or</span>}
          <span className="chip m">
            <button className="chip-text" onClick={() => toggle("filter", i)} title="Change this filter">
              {filterText(f)}
            </button>
            <button
              className="chip-remove"
              aria-label={`Remove filter ${filterText(f)}`}
              onClick={() => {
                setPanel(null);
                props.onFilters(withoutFilter(filters, i));
              }}
            >
              ×
            </button>
          </span>
        </Fragment>
      ))}
      {near && props.onNear && (
        <span className="chip m">
          <button className="chip-text" onClick={() => toggle("near")} title="Change what the rows are ordered by">
            {nearText(near)}
          </button>
          <button
            className="chip-remove"
            aria-label="Stop ordering by meaning"
            onClick={() => {
              setPanel(null);
              props.onNear?.(null);
            }}
          >
            ×
          </button>
        </span>
      )}
      <button
        className={`btn small${panel === "filter" ? " on" : ""}${filters.length === 0 ? " add" : ""}`}
        disabled={columns.length === 0}
        aria-expanded={panel === "filter"}
        onClick={() => toggle("filter")}
      >
        {filters.length > 0 ? "Filters" : "+ Add filter"}
      </button>
      {props.onNear && (
        <button
          className={`btn small${panel === "near" ? " on" : ""}`}
          aria-expanded={panel === "near"}
          onClick={() => toggle("near")}
          title="Order the rows by how near they are in meaning to a text"
        >
          By meaning
        </button>
      )}
      <button
        className={`btn small${panel === "sort" ? " on" : ""}`}
        disabled={columns.length === 0 || !!near}
        title={near ? "Rows ordered by meaning come nearest first" : undefined}
        aria-expanded={panel === "sort"}
        onClick={() => toggle("sort")}
      >
        {view.sort.length > 0 ? `Sort · ${view.sort.map((k) => k.column).join(", ")}` : "Sort"}
      </button>
      <button
        className={`btn small${panel === "columns" ? " on" : ""}`}
        disabled={columns.length === 0}
        aria-expanded={panel === "columns"}
        onClick={() => toggle("columns")}
      >
        {hidden > 0 ? `Columns · ${shown.length} of ${columns.length}` : "Columns"}
      </button>
      <div className="spacer" />
      {meta}
      {panel === "filter" && (
        <FilterPanel
          {...props}
          focus={focus}
          onApply={(next) => {
            setPanel(null);
            props.onFilters(next);
          }}
          onClose={() => setPanel(null)}
        />
      )}
      {panel === "sort" && <SortPanel {...props} />}
      {panel === "near" && props.onNear && (
        <NearPanel
          near={near}
          onApply={(next) => {
            setPanel(null);
            props.onNear?.(next);
          }}
          onClose={() => setPanel(null)}
        />
      )}
      {panel === "columns" && <ColumnsPanel {...props} />}
    </div>
  );
}

/** What the rows are ordered by, as its chip shows it. */
function nearText(n: Near): string {
  return n.key ? `like ${n.key}` : `≈ ${JSON.stringify(n.text)}`;
}

/** Asks for a text to order the rows by, by meaning. */
function NearPanel(props: { near: Near | null; onApply: (near: Near | null) => void; onClose: () => void }) {
  const [text, setText] = useState(props.near?.text ?? "");
  return (
    <form
      className="view-panel filter-panel"
      role="dialog"
      aria-label="Order by meaning"
      onSubmit={(e) => {
        e.preventDefault();
        props.onApply(text.trim() ? { text: text.trim(), key: "" } : null);
      }}
    >
      <input
        className="input"
        autoFocus
        value={text}
        placeholder="What the rows are about, such as wolves in winter"
        aria-label="Text to search for by meaning"
        onChange={(e) => setText(e.target.value)}
      />
      <div className="row-gap">
        <span className="muted">
          The nearest come first, with their distance; filters still pick the rows. Find similar, in a row's details,
          orders them by that row.
        </span>
        <div className="spacer" />
        <button type="button" className="btn small" onClick={props.onClose}>
          Cancel
        </button>
        <button type="submit" className="btn small primary">
          Search
        </button>
      </div>
    </form>
  );
}

/** The filters without the i-th; the next one starts its group if i did. */
function withoutFilter(filters: Filter[], i: number): Filter[] {
  const next = filters.filter((_, j) => j !== i);
  if (filters[i]?.or && next[i] && !next[i].or) next[i] = { ...next[i], or: true };
  if (next[0]) next[0] = { ...next[0], or: false };
  return next;
}

/** A filter with everything it needs: a column, and a value if it takes one. */
function complete(f: Filter): boolean {
  return !!f.column && (!takesValue(f.op) || f.value.trim() !== "");
}

/** Counts stop here; more shows as "more than". */
const COUNT_MAX = 1_000_000;

function FilterPanel(
  props: Props & { focus: number | null; onApply: (filters: Filter[]) => void; onClose: () => void },
) {
  const { sessionId, object, view, columns, focus } = props;
  const [drafts, setDrafts] = useState<Filter[]>(() =>
    view.filters.length > 0 ? view.filters : [newFilter(columns[0]?.name ?? "")],
  );
  const [where, setWhere] = useState("");
  const [count, setCount] = useState<string>("");
  const ready = useMemo(() => normalize(drafts.filter(complete)), [drafts]);
  const key = JSON.stringify(ready);

  // The statement, from the server so it is what runs, and how many rows
  // match, both a moment after the last change.
  useEffect(() => {
    let live = true;
    const t = setTimeout(async () => {
      const base = { sort: [], columns: [] };
      try {
        const [all, some] = await Promise.all([
          api.previewSelect(sessionId, object, { ...base, filters: [] }),
          api.previewSelect(sessionId, object, { ...base, filters: ready }),
        ]);
        const prefix = all.replace(/ LIMIT 1$/, "");
        if (live)
          setWhere(some.startsWith(prefix) ? breakConditions(some.slice(prefix.length).replace(/ LIMIT 1$/, "")) : "");
      } catch {
        if (live) setWhere("");
      }
      try {
        setCount("Counting…");
        const sel = {
          schema: object.schema,
          name: object.name,
          filters: ready,
          sort: [],
          columns: [],
          orderBy: [],
          limit: 1,
        };
        const [n] = await api.countRows(sessionId, [sel], COUNT_MAX);
        if (!live) return;
        if (n === undefined || n < 0) setCount("Not counted: it took too long, or a value does not fit its column.");
        else if (n > COUNT_MAX) setCount(`More than ${COUNT_MAX.toLocaleString("en-US")} rows match`);
        else setCount(`${n.toLocaleString("en-US")} ${n === 1 ? "row matches" : "rows match"}`);
      } catch {
        // The session is busy with another query: no count this time.
        if (live) setCount("");
      }
    }, 300);
    return () => {
      live = false;
      clearTimeout(t);
    };
  }, [key, sessionId, object]);

  const set = (i: number, d: Partial<Filter>) => setDrafts(drafts.map((f, j) => (j === i ? { ...f, ...d } : f)));
  const typeOf = (name: string) => columns.find((c) => c.name === name)?.type ?? "";
  const left = drafts.length - drafts.filter(complete).length;

  return (
    <form
      className="view-panel filter-panel"
      role="dialog"
      aria-label="Filter rows"
      onSubmit={(e) => {
        e.preventDefault();
        props.onApply(ready);
      }}
    >
      {drafts.map((f, i) => {
        const type = typeOf(f.column);
        const ops = opsFor(type);
        return (
          <div className="filter-row" key={i}>
            <span className="muted">{i === 0 ? "where" : f.or ? "or" : "and"}</span>
            <select
              className="m"
              aria-label={`Column of filter ${i + 1}`}
              value={f.column}
              onChange={(e) => {
                const t = typeOf(e.target.value);
                set(i, { column: e.target.value, op: opsFor(t).some((o) => o.op === f.op) ? f.op : FilterOp.OpEq });
              }}
            >
              {columns.map((c) => (
                <option key={c.name} value={c.name}>
                  {c.name}
                </option>
              ))}
            </select>
            <select
              aria-label={`Comparison of filter ${i + 1}`}
              value={f.op}
              onChange={(e) => set(i, { op: e.target.value as FilterOp })}
            >
              {ops.map((o) => (
                <option key={o.op} value={o.op}>
                  {o.word}
                </option>
              ))}
            </select>
            {!takesValue(f.op) ? (
              <span />
            ) : type === "boolean" && f.op !== FilterOp.OpContains ? (
              <select
                className="m"
                aria-label={`Value for ${f.column}`}
                value={f.value}
                onChange={(e) => set(i, { value: e.target.value })}
              >
                <option value="">choose…</option>
                <option value="true">true</option>
                <option value="false">false</option>
              </select>
            ) : (
              <input
                className="m"
                aria-label={`Value for ${f.column}`}
                placeholder={f.op === FilterOp.OpInLast ? "7 days" : type || "value"}
                value={f.value}
                onChange={(e) => set(i, { value: e.target.value })}
                autoFocus={focus === i || (focus === null && i === drafts.length - 1 && !f.value)}
                spellCheck={false}
              />
            )}
            <button
              type="button"
              className="icon-btn"
              aria-label={`Remove filter on ${f.column}`}
              onClick={() => setDrafts(withoutFilter(drafts, i))}
            >
              ✕
            </button>
          </div>
        );
      })}
      <div className="row-gap">
        <button
          type="button"
          className="btn small"
          onClick={() => setDrafts([...drafts, newFilter(columns[0]?.name ?? "")])}
        >
          Add filter
        </button>
        <button
          type="button"
          className="btn small"
          disabled={drafts.length === 0}
          onClick={() => setDrafts([...drafts, newFilter(columns[0]?.name ?? "", true)])}
          title="Rows matching this group or the filters before it"
        >
          Add group (or)
        </button>
      </div>
      {where && (
        <div className="filter-sql m">
          <SqlText sql={where} />
        </div>
      )}
      <div className="row-gap">
        <span className="muted">
          {count}
          {left > 0 &&
            ` ${left === 1 ? "A filter without a value is" : `${left} filters without a value are`} left out.`}
        </span>
        <div className="spacer" />
        <button type="button" className="btn small" onClick={props.onClose}>
          Cancel
        </button>
        <button type="submit" className="btn small primary">
          Apply
        </button>
      </div>
    </form>
  );
}

/** Filters as sent: the first never starts an OR group, and values are trimmed. */
function normalize(filters: Filter[]): Filter[] {
  return filters.map((f, i) => ({
    ...f,
    or: i > 0 && f.or,
    value: takesValue(f.op) ? (f.op === FilterOp.OpInLast ? f.value.trim() : f.value) : "",
  }));
}

/** Puts each top-level AND or OR of a WHERE clause on its own line, outside quotes and parentheses. */
export function breakConditions(where: string): string {
  let out = "";
  let quote = "";
  let depth = 0;
  for (let i = 0; i < where.length; i++) {
    const ch = where[i];
    if (quote) {
      if (ch === quote) quote = "";
    } else if (ch === "'" || ch === '"') quote = ch;
    else if (ch === "(") depth++;
    else if (ch === ")") depth--;
    else if (depth === 0 && ch === " ") {
      const rest = where.slice(i, i + 5);
      if (rest === " AND " || rest.startsWith(" OR ")) {
        out += "\n  ";
        continue;
      }
    }
    out += ch;
  }
  return out.trim();
}

function SortPanel({ view, columns, indexes, object, onSort }: Props) {
  const sort = view.sort;
  const [drag, setDrag] = useState<number | null>(null);
  const set = (i: number, k: Partial<SortKey>) => onSort(sort.map((s, j) => (j === i ? { ...s, ...k } : s)));
  const unused = columns.filter((c) => !sort.some((k) => k.column === c.name));
  const slow = slowSort(sort, indexes);

  return (
    <div className="view-panel sort-panel" role="dialog" aria-label="Sort rows">
      {sort.length === 0 && <span className="muted">Rows are in key order.</span>}
      {sort.map((k, i) => (
        <div
          className={`sort-row${drag === i ? " dragging" : ""}`}
          key={k.column}
          onDragOver={(e) => {
            if (drag === null || drag === i) return;
            e.preventDefault();
          }}
          onDrop={(e) => {
            e.preventDefault();
            if (drag === null || drag === i) return;
            const next = [...sort];
            const [moved] = next.splice(drag, 1);
            next.splice(i, 0, moved);
            setDrag(null);
            onSort(next);
          }}
        >
          <span
            className="drag-handle"
            draggable
            onDragStart={() => setDrag(i)}
            onDragEnd={() => setDrag(null)}
            title="Drag to change the order"
            aria-hidden="true"
          >
            ⋮⋮
          </span>
          <select
            className="m"
            aria-label={`Sort column ${i + 1}`}
            value={k.column}
            onChange={(e) => set(i, { column: e.target.value })}
          >
            {columns
              .filter((c) => c.name === k.column || !sort.some((s) => s.column === c.name))
              .map((c) => (
                <option key={c.name} value={c.name}>
                  {c.name}
                </option>
              ))}
          </select>
          <select
            aria-label={`Direction of sort on ${k.column}`}
            value={k.desc ? "desc" : "asc"}
            onChange={(e) => set(i, { desc: e.target.value === "desc" })}
          >
            <option value="asc">Ascending</option>
            <option value="desc">Descending</option>
          </select>
          <button
            className="icon-btn"
            aria-label={`Remove sort on ${k.column}`}
            onClick={() => onSort(sort.filter((_, j) => j !== i))}
          >
            ✕
          </button>
        </div>
      ))}
      <div className="row-gap">
        <button
          className="btn small"
          disabled={unused.length === 0}
          onClick={() => onSort([...sort, { column: unused[0].name, desc: false }])}
        >
          Add sort
        </button>
        {sort.length > 0 && (
          <button className="btn small" onClick={() => onSort([])}>
            Clear
          </button>
        )}
      </div>
      <p className="muted">
        Sorting runs in the database with ORDER BY, so it covers all rows, not only the loaded ones. Click a column
        header to sort by it; Shift-click adds a second sort.
      </p>
      {slow && (object.rowEstimate < 0 || object.rowEstimate >= 10_000) && (
        <div className="re-card warn">
          <strong>{slow}</strong>
          <span>
            {object.rowEstimate > 0
              ? `On about ${compact(object.rowEstimate)} rows, the database reads every matching row to sort them.`
              : "The database reads every matching row to sort them."}
          </span>
        </div>
      )}
    </div>
  );
}

/** Why a sort needs a full read, or "" when an index serves it or the indexes are not known yet. */
export function slowSort(sort: SortKey[], indexes: StructIndex[] | null): string {
  if (!indexes || sort.length === 0) return "";
  const lists = indexes.filter((x) => x.valid).map((x) => indexColumns(x.definition));
  for (let i = 0; i < sort.length; i++) {
    const want = sort.slice(0, i + 1).map((k) => k.column);
    if (!lists.some((cols) => want.every((c, j) => cols[j] === c))) {
      return i === 0 ? `Sorting by ${sort[0].column} has no index` : `No index sorts by ${want.join(", then ")}`;
    }
  }
  return "";
}

/** The plain columns of a b-tree index, in order, from its definition; none for other or partial indexes. */
export function indexColumns(definition: string): string[] {
  const m = /USING btree \((.*)\)(\s+INCLUDE\s*\(.*\))?$/.exec(definition);
  if (!m) return [];
  const cols: string[] = [];
  for (const part of m[1].split(",")) {
    const name = /^\s*("(?:[^"]|"")+"|[a-z_][a-z0-9_$]*)(\s|$)/.exec(part);
    if (!name) break;
    cols.push(name[1].startsWith('"') ? name[1].slice(1, -1).replace(/""/g, '"') : name[1]);
  }
  return cols;
}

function compact(n: number): string {
  if (n >= 1e6) return `${(n / 1e6).toFixed(n >= 1e7 ? 0 : 1)}M`;
  if (n >= 1e3) return `${Math.round(n / 1e3)}k`;
  return String(n);
}

/**
 * The columns a layout shows, in order: key columns first and always,
 * columns new since the layout was made at the end, shown.
 */
export function layoutColumns<C extends ViewColumn>(columns: C[], layout: ColumnLayout | null): C[] {
  if (!layout) return columns;
  const byName = new Map(columns.map((c) => [c.name, c]));
  const order = [
    ...columns.filter((c) => c.primaryKey).map((c) => c.name),
    ...layout.order.filter((n) => byName.has(n) && !byName.get(n)!.primaryKey),
    ...columns.filter((c) => !c.primaryKey && !layout.order.includes(c.name)).map((c) => c.name),
  ];
  const hidden = new Set(layout.hidden);
  return order.map((n) => byName.get(n)!).filter((c) => c.primaryKey || !hidden.has(c.name));
}

/** The column list to ask for: none when the layout shows all columns in table order. */
export function browseColumns(columns: ViewColumn[], layout: ColumnLayout | null): string[] {
  const shown = layoutColumns(columns, layout);
  if (shown.length === columns.length && shown.every((c, i) => c.name === columns[i].name)) return [];
  return shown.map((c) => c.name);
}

function ColumnsPanel({ columns, layout, onLayout }: Props) {
  const [find, setFind] = useState("");
  const [drag, setDrag] = useState<string | null>(null);
  // Every column, keys first, in the layout's order, with whether it shows.
  const order = layoutColumns(columns, layout ? { ...layout, hidden: [] } : null);
  const hidden = new Set(layout?.hidden ?? []);
  const shown = order.filter((c) => c.primaryKey || !hidden.has(c.name)).length;
  const q = find.trim().toLowerCase();
  const list = q ? order.filter((c) => c.name.toLowerCase().includes(q)) : order;

  const save = (names: string[], hide: Set<string>) => {
    const next = { order: names, hidden: [...hide].filter((n) => names.includes(n)) };
    onLayout(browseColumns(columns, next).length === 0 ? null : next);
  };

  return (
    <div className="view-panel columns-panel" role="dialog" aria-label="Columns">
      <input
        className="re-input"
        type="search"
        placeholder="Find a column"
        aria-label="Find a column"
        value={find}
        onChange={(e) => setFind(e.target.value)}
        autoFocus
      />
      <div className="columns-list">
        {list.map((c) => {
          const on = c.primaryKey || !hidden.has(c.name);
          return (
            <div
              className={`columns-row${drag === c.name ? " dragging" : ""}`}
              key={c.name}
              onDragOver={(e) => {
                if (drag && drag !== c.name && !c.primaryKey) e.preventDefault();
              }}
              onDrop={(e) => {
                e.preventDefault();
                if (!drag || drag === c.name) return;
                const names = order.map((o) => o.name).filter((n) => n !== drag);
                names.splice(names.indexOf(c.name), 0, drag);
                setDrag(null);
                save(names, hidden);
              }}
            >
              <span
                className="drag-handle"
                draggable={!c.primaryKey && !q}
                onDragStart={() => setDrag(c.name)}
                onDragEnd={() => setDrag(null)}
                aria-hidden="true"
                title={c.primaryKey ? undefined : "Drag to move"}
              >
                {c.primaryKey ? "" : "⋮⋮"}
              </span>
              <input
                type="checkbox"
                checked={on}
                disabled={c.primaryKey || (on && shown === 1)}
                aria-label={`Show ${c.name}`}
                onChange={() => {
                  const next = new Set(hidden);
                  if (on) next.add(c.name);
                  else next.delete(c.name);
                  save(
                    order.map((o) => o.name),
                    next,
                  );
                }}
              />
              <span className="columns-name">
                <span className="m strong">{c.name}</span> <span className="m muted">{c.type}</span>
              </span>
              <span className="muted">{c.primaryKey ? "Key, always first" : ""}</span>
            </div>
          );
        })}
        {list.length === 0 && <span className="muted">No column matches.</span>}
      </div>
      <div className="row-gap">
        <span className="muted">
          {shown} of {columns.length} shown.{shown < columns.length && " Hidden columns are not fetched."}
        </span>
        <div className="spacer" />
        <button
          className="btn small"
          disabled={shown === columns.length}
          onClick={() =>
            save(
              order.map((o) => o.name),
              new Set(),
            )
          }
        >
          Show all
        </button>
        <button className="btn small" disabled={!layout} onClick={() => onLayout(null)}>
          Reset
        </button>
      </div>
    </div>
  );
}
