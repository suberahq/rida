import { Clipboard } from "@wailsio/runtime";
import { useEffect, useMemo, useRef, useState } from "react";
import { api, type DbObject, type SchemaData, type SchemaTable, type SessionInfo } from "./api";
import { fmtEstimate } from "./objects";
import { CARD_W, edgePath, HEADER_H, layout, MAX_CARD_ROWS, ROW_H, type Box } from "./schemaLayout";
import { SourceView } from "./TabView";

type View = "diagram" | "columns" | "indexes" | "ddl";
const VIEWS: { view: View; label: string }[] = [
  { view: "diagram", label: "Diagram" },
  { view: "columns", label: "Columns" },
  { view: "indexes", label: "Indexes" },
  { view: "ddl", label: "DDL" },
];

interface Props {
  id: string;
  session: SessionInfo;
  schema: string;
  /** Schemas with tables, for the schema menu. */
  schemas: string[];
  active: boolean;
  /** Another tab's query is running; catalog reads wait for it. */
  busyElsewhere: boolean;
  /** Bumped when the schema may have changed, to read it again. */
  objectsKey: number;
  onSchemaChange: (schema: string) => void;
  onOpen: (o: DbObject) => void;
  /** Shows one table; a new n shows it again. */
  focus?: { name: string; n: number } | null;
}

const isBusy = (err: unknown) => String(err instanceof Error ? err.message : err).includes("already running");

/**
 * SchemaView is the design's schema viewer: a schema's tables as a diagram
 * of foreign keys, or as lists of columns and indexes, or as DDL, with the
 * selected table's size, upkeep and structure beside it.
 */
export function SchemaView(props: Props) {
  const { id, session, schema, schemas, active, busyElsewhere, objectsKey } = props;
  const [info, setInfo] = useState<SchemaData | null>(null);
  const [error, setError] = useState("");
  const [waiting, setWaiting] = useState(false);
  const [readAt, setReadAt] = useState<number | null>(null);
  const [reloadN, setReloadN] = useState(0);
  const [view, setView] = useState<View>("diagram");
  // The table the views show, with null for all of them; undefined until
  // picked, which shows the first table.
  const [scope, setScope] = useState<string | null | undefined>(props.focus?.name);
  // Set when a table is asked for, so a schema change in the same render
  // does not undo it.
  const justFocused = useRef(false);
  useEffect(() => {
    if (!props.focus) return;
    setScope(props.focus.name);
    justFocused.current = true;
  }, [props.focus?.n]);
  // All tables: the table whose details are open.
  const [selected, setSelected] = useState<string | null>(null);
  // One table: whether its details are open.
  const [details, setDetails] = useState(true);
  const [zoom, setZoom] = useState(1);
  const [moved, setMoved] = useState<Map<string, Box>>(new Map());
  const [copied, setCopied] = useState(false);
  const [, tick] = useState(0);

  // Read the schema; while another tab's query runs, wait for it.
  useEffect(() => {
    if (busyElsewhere) {
      setWaiting(true);
      return;
    }
    let live = true;
    setWaiting(false);
    setError("");
    api
      .schema(session.id, schema)
      .then((s) => {
        if (!live) return;
        setInfo(s);
        setReadAt(Date.now());
        setSelected((sel) => (sel && s.tables.some((t) => t.object.name === sel) ? sel : null));
      })
      .catch((err) => {
        if (!live) return;
        if (isBusy(err)) setTimeout(() => live && setReloadN((n) => n + 1), 200);
        else setError(err instanceof Error ? err.message : String(err));
      });
    return () => {
      live = false;
    };
  }, [session.id, schema, objectsKey, reloadN, busyElsewhere]);

  // A new schema starts with its own layout, on the table asked for if any.
  useEffect(() => {
    if (!justFocused.current) setScope(undefined);
    setSelected(null);
  }, [schema]);
  useEffect(() => {
    justFocused.current = false;
  });

  // Each table, and all of them, start with their own layout.
  useEffect(() => setMoved(new Map()), [schema, scope]);

  // Keep "read 2 min ago" current.
  useEffect(() => {
    const t = setInterval(() => tick((n) => n + 1), 30_000);
    return () => clearInterval(t);
  }, []);

  const tables = info?.tables ?? [];
  const byName = useMemo(() => new Map(tables.map((t) => [t.object.name, t])), [tables]);
  const localFks = useMemo(
    () => (info?.foreignKeys ?? []).filter((fk) => fk.refSchema === schema && byName.has(fk.refTable)),
    [info, schema, byName],
  );
  // A table that has gone, after a refresh, falls back to the first.
  const focus = scope === null ? null : ((scope ? byName.get(scope) : undefined) ?? tables[0] ?? null);
  const focusName = focus?.object.name ?? null;
  const focusFks = useMemo(
    () => (focusName ? localFks.filter((fk) => fk.table === focusName || fk.refTable === focusName) : localFks),
    [focusName, localFks],
  );
  // One table: it and the tables it is linked to, both ways.
  const shown = useMemo(() => {
    if (!focus) return tables;
    const names = new Set([focus.object.name]);
    for (const fk of focusFks) names.add(fk.table).add(fk.refTable);
    return tables.filter((t) => names.has(t.object.name));
  }, [focus, focusFks, tables]);
  const listed = focus ? [focus] : tables;
  const current = focus ? (details ? focus : undefined) : selected ? byName.get(selected) : undefined;
  const ddl = useMemo(() => listed.map((t) => t.ddl).join("\n"), [listed]);
  const pick = (name: string | null) => {
    setScope(name);
    setDetails(true);
  };

  let body: React.ReactNode;
  if (error) body = <div className="message failed">{error}</div>;
  else if (!info)
    body = <div className="empty">{waiting ? "Waiting for the running query to finish…" : "Reading the schema…"}</div>;
  else if (tables.length === 0) body = <div className="empty">No tables in {schema}.</div>;
  else if (view === "diagram")
    body = (
      <Diagram
        tables={shown}
        fks={focusFks}
        selected={focus ? focusName : selected}
        onSelect={(name) => (focus ? name && pick(name) : setSelected(name))}
        zoom={zoom}
        moved={moved}
        onMove={(name, box) => setMoved((m) => new Map(m).set(name, box))}
      />
    );
  else if (view === "columns")
    body = <ColumnsList tables={listed} selected={focus ? null : selected} onSelect={setSelected} />;
  else if (view === "indexes")
    body =
      focus && focus.indexes.length === 0 ? (
        <div className="empty">{focusName} has no indexes.</div>
      ) : (
        <IndexesList tables={listed} selected={focus ? null : selected} onSelect={setSelected} />
      );
  else body = <SourceView text={ddl} label={`DDL of ${focusName ?? schema}`} />;

  return (
    <div
      className={`tab-view${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Schema"
      inert={!active}
    >
      <div className="tab-main">
        <div className="schema-bar">
          <div className="segmented" role="group" aria-label="View">
            {VIEWS.map((v) => (
              <button key={v.view} aria-pressed={view === v.view} onClick={() => setView(v.view)}>
                {v.label}
              </button>
            ))}
          </div>
          {schemas.length > 1 && (
            <select aria-label="Schema" value={schema} onChange={(e) => props.onSchemaChange(e.target.value)}>
              {schemas.map((s) => (
                <option key={s}>{s}</option>
              ))}
            </select>
          )}
          {info && tables.length > 0 && (
            <select aria-label="Table" value={focusName ?? ""} onChange={(e) => pick(e.target.value || null)}>
              <option value="">All tables</option>
              {tables.map((t) => (
                <option key={t.object.name} value={t.object.name}>
                  {t.object.name}
                </option>
              ))}
            </select>
          )}
          {info && (
            <span className="muted">
              {focus
                ? `${plural(focus.columns.length, "column")} · ${plural(focus.indexes.length, "index", "indexes")} · ${linkText(shown.length - 1)}`
                : `${plural(tables.length, "table")} · ${plural(localFks.length, "foreign key")}`}
            </span>
          )}
          <div className="spacer" />
          {view === "diagram" && info && tables.length > 0 && (
            <>
              <button
                className="btn small"
                aria-label="Zoom out"
                onClick={() => setZoom((z) => Math.max(0.3, round1(z - 0.1)))}
              >
                −
              </button>
              <span className="muted zoom-level">{Math.round(zoom * 100)}%</span>
              <button
                className="btn small"
                aria-label="Zoom in"
                onClick={() => setZoom((z) => Math.min(2, round1(z + 0.1)))}
              >
                +
              </button>
              <button className="btn small" onClick={() => setMoved(new Map())} disabled={moved.size === 0}>
                Auto layout
              </button>
            </>
          )}
          {view === "ddl" && info && (
            <button
              className="btn small"
              onClick={() =>
                Clipboard.SetText(ddl)
                  .then(() => {
                    setCopied(true);
                    setTimeout(() => setCopied(false), 1500);
                  })
                  .catch((e) => setError(String(e)))
              }
            >
              {copied ? "Copied" : focus ? "Copy DDL" : "Copy all DDL"}
            </button>
          )}
        </div>
        <div className="results">{body}</div>
        <div className="schema-foot muted">
          {view === "diagram" && (
            <span>
              {focus
                ? `${focusName} and the tables linked to it. Arrows point from a foreign key to the table it references; click a table to go to it.`
                : "Arrows point from a foreign key to the table it references. Blue marks the selected table's links."}
            </span>
          )}
          <div className="spacer" />
          {readAt && <span>Read {fmtAgo(new Date(readAt).toISOString())}</span>}
          <button className="btn small" onClick={() => setReloadN((n) => n + 1)} disabled={!info && !error}>
            Refresh
          </button>
        </div>
      </div>
      {current && (
        <TableDetails
          table={current}
          onClose={() => (focus ? setDetails(false) : setSelected(null))}
          onOpen={() => props.onOpen(current.object)}
          onFocus={focus ? undefined : () => pick(current.object.name)}
        />
      )}
    </div>
  );
}

interface DiagramProps {
  tables: SchemaTable[];
  fks: SchemaData["foreignKeys"];
  selected: string | null;
  onSelect: (name: string | null) => void;
  zoom: number;
  moved: Map<string, Box>;
  onMove: (name: string, box: Box) => void;
}

const MARGIN = 24;

/** The diagram: cards over an SVG of arrows. Cards move by dragging their header. */
function Diagram({ tables, fks, selected, onSelect, zoom, moved, onMove }: DiagramProps) {
  const base = useMemo(
    () =>
      layout(
        new Map(tables.map((t) => [t.object.name, t.columns.length])),
        fks.map((fk) => ({ from: fk.table, to: fk.refTable })),
      ),
    [tables, fks],
  );
  const box = (name: string) => moved.get(name) ?? base.get(name)!;
  const drag = useRef<{
    name: string;
    x: number;
    y: number;
    start: Box;
    moved: boolean;
  } | null>(null);

  let w = 0;
  let h = 0;
  for (const t of tables) {
    const b = box(t.object.name);
    w = Math.max(w, b.x + b.w);
    h = Math.max(h, b.y + b.h);
  }
  w += MARGIN * 2 + 120;
  h += MARGIN * 2;

  const linked = new Set<string>();
  if (selected) {
    for (const fk of fks) {
      if (fk.table === selected) linked.add(fk.refTable);
      if (fk.refTable === selected) linked.add(fk.table);
    }
  }
  const colIndex = (t: SchemaTable | undefined, col: string) => t?.columns.findIndex((c) => c.name === col) ?? -1;

  return (
    <div className="schema-canvas" onClick={(e) => e.target === e.currentTarget && onSelect(null)}>
      <div style={{ width: w * zoom, height: h * zoom, position: "relative" }}>
        <div
          className="schema-plane"
          style={{ width: w, height: h, transform: `scale(${zoom})` }}
          onClick={(e) => e.target === e.currentTarget && onSelect(null)}
        >
          <svg width={w} height={h} className="schema-edges" aria-hidden="true">
            <defs>
              {["", "-active"].map((k) => (
                <marker
                  key={k}
                  id={`arrow${k}`}
                  viewBox="0 0 10 10"
                  refX="9"
                  refY="5"
                  markerWidth="7"
                  markerHeight="7"
                  orient="auto"
                >
                  <path d="M 0 0 L 10 5 L 0 10 z" className={`schema-arrow${k}`} />
                </marker>
              ))}
            </defs>
            <g transform={`translate(${MARGIN} ${MARGIN})`}>
              {fks.map((fk) => {
                const from = box(fk.table);
                const to = box(fk.refTable);
                if (!from || !to) return null;
                const isActive = selected !== null && (fk.table === selected || fk.refTable === selected);
                return (
                  <path
                    key={`${fk.table}.${fk.name}`}
                    d={edgePath(
                      from,
                      colIndex(
                        tables.find((t) => t.object.name === fk.table),
                        fk.columns?.[0] ?? "",
                      ),
                      to,
                      colIndex(
                        tables.find((t) => t.object.name === fk.refTable),
                        fk.refColumns?.[0] ?? "",
                      ),
                    )}
                    className={`schema-edge${isActive ? " active" : ""}`}
                    markerEnd={`url(#arrow${isActive ? "-active" : ""})`}
                  />
                );
              })}
            </g>
          </svg>
          {tables.map((t) => {
            const name = t.object.name;
            const b = box(name);
            const shown = t.columns.length > MAX_CARD_ROWS ? t.columns.slice(0, MAX_CARD_ROWS) : t.columns;
            const more = t.columns.length - shown.length;
            const cls = `schema-card${name === selected ? " selected" : linked.has(name) ? " linked" : ""}`;
            return (
              <div
                key={name}
                className={cls}
                style={{
                  left: b.x + MARGIN,
                  top: b.y + MARGIN,
                  width: CARD_W,
                  minHeight: b.h,
                }}
                onClick={() => {
                  if (!drag.current?.moved) onSelect(name);
                }}
              >
                <div
                  className="schema-card-head"
                  style={{ height: HEADER_H }}
                  title={`${name}: drag to move`}
                  onPointerDown={(e) => {
                    e.currentTarget.setPointerCapture(e.pointerId);
                    drag.current = {
                      name,
                      x: e.clientX,
                      y: e.clientY,
                      start: b,
                      moved: false,
                    };
                  }}
                  onPointerMove={(e) => {
                    const d = drag.current;
                    if (!d || d.name !== name) return;
                    const dx = (e.clientX - d.x) / zoom;
                    const dy = (e.clientY - d.y) / zoom;
                    if (!d.moved && Math.hypot(dx, dy) < 3) return;
                    d.moved = true;
                    onMove(name, {
                      ...d.start,
                      x: Math.max(0, d.start.x + dx),
                      y: Math.max(0, d.start.y + dy),
                    });
                  }}
                  onPointerUp={() => {
                    // Let the click that follows see whether this was a drag.
                    setTimeout(() => (drag.current = null), 0);
                  }}
                >
                  <b>{name}</b>
                </div>
                {shown.map((c) => (
                  <div key={c.name} className="schema-card-row m" style={{ height: ROW_H }}>
                    <span className="schema-col">{c.name}</span>
                    <span className="muted">
                      {c.type}
                      {c.primaryKey ? " · pk" : c.references ? " · fk" : ""}
                    </span>
                  </div>
                ))}
                {more > 0 && (
                  <div className="schema-card-row muted" style={{ height: ROW_H }}>
                    +{more} more columns
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </div>
    </div>
  );
}

interface ListProps {
  tables: SchemaTable[];
  selected: string | null;
  onSelect: (name: string) => void;
}

/** Every column of the schema, by table. */
function ColumnsList({ tables, selected, onSelect }: ListProps) {
  return (
    <div className="schema-list">
      <table className="data-table">
        <thead>
          <tr>
            <th>Table</th>
            <th>Column</th>
            <th>Type</th>
            <th>Null</th>
            <th>Key</th>
            <th>References</th>
          </tr>
        </thead>
        <tbody>
          {tables.flatMap((t) =>
            t.columns.map((c, i) => (
              <tr
                key={`${t.object.name}.${c.name}`}
                className={t.object.name === selected ? "selected" : ""}
                onClick={() => onSelect(t.object.name)}
              >
                <td className={i === 0 ? "" : "muted"}>{i === 0 ? t.object.name : ""}</td>
                <td className="m">{c.name}</td>
                <td className="m muted">{c.type}</td>
                <td>{c.notNull ? "not null" : ""}</td>
                <td>{c.primaryKey ? "pk" : c.references ? "fk" : ""}</td>
                <td className="m">
                  {c.references
                    ? `${c.references.schema === t.object.schema ? "" : c.references.schema + "."}${c.references.table}.${c.references.column}`
                    : ""}
                </td>
              </tr>
            )),
          )}
        </tbody>
      </table>
    </div>
  );
}

/** Every index of the schema, by table. */
function IndexesList({ tables, selected, onSelect }: ListProps) {
  return (
    <div className="schema-list">
      <table className="data-table">
        <thead>
          <tr>
            <th>Table</th>
            <th>Index</th>
            <th>Columns</th>
            <th>Kind</th>
            <th className="num">Size</th>
          </tr>
        </thead>
        <tbody>
          {tables.flatMap((t) =>
            (t.indexes ?? []).map((ix, i) => (
              <tr
                key={`${t.object.name}.${ix.name}`}
                className={t.object.name === selected ? "selected" : ""}
                onClick={() => onSelect(t.object.name)}
              >
                <td className={i === 0 ? "" : "muted"}>{i === 0 ? t.object.name : ""}</td>
                <td className="m">{ix.name}</td>
                <td className="m">{(ix.columns ?? []).join(", ")}</td>
                <td>{ix.primary ? "primary key" : ix.unique ? "unique" : ""}</td>
                <td className="num">{fmtBytes(ix.sizeBytes)}</td>
              </tr>
            )),
          )}
        </tbody>
      </table>
    </div>
  );
}

/** The selected table's size, upkeep and structure, as in the design. */
function TableDetails({
  table,
  onClose,
  onOpen,
  onFocus,
}: {
  table: SchemaTable;
  onClose: () => void;
  onOpen: () => void;
  /** Shows only this table; absent when it already is. */
  onFocus?: () => void;
}) {
  const { size, stats, object } = table;
  const rows = object.rowEstimate >= 0 ? object.rowEstimate : stats.liveRows;
  const parts = [
    { label: "Data", bytes: size.dataBytes, cls: "data" },
    { label: "Indexes", bytes: size.indexBytes, cls: "indexes" },
    { label: "TOAST", bytes: size.toastBytes, cls: "toast" },
  ];
  const pct = (b: number) => (size.totalBytes > 0 ? Math.round((b / size.totalBytes) * 100) : 0);
  const dead = stats.liveRows + stats.deadRows > 0 ? (stats.deadRows / (stats.liveRows + stats.deadRows)) * 100 : 0;
  const avgRow = rows > 0 ? Math.round(size.dataBytes / rows) : 0;
  const upkeep = [
    avgRow > 0 && `Avg row ${fmtBytes(avgRow)}`,
    `dead rows ${dead < 0.1 && dead > 0 ? "<0.1" : dead.toFixed(1)}%`,
    stats.lastVacuum ? `last vacuum ${fmtAgo(stats.lastVacuum)}` : "never vacuumed",
  ].filter(Boolean);

  return (
    <aside className="row-details" aria-label="Table details">
      <div className="row-details-head">
        <div style={{ minWidth: 0 }}>
          <h2 className="row-details-title">{object.name}</h2>
          <div className="muted">{rows >= 0 ? `about ${fmtEstimate(rows)} rows` : "row count unknown"}</div>
        </div>
        <button className="btn icon" onClick={onClose} aria-label="Close table details" title="Close">
          ×
        </button>
      </div>
      <section className="row-refs">
        <h3>Storage · {fmtBytes(size.totalBytes)}</h3>
        <div
          className="storage-bar"
          role="img"
          aria-label={parts.map((p) => `${p.label} ${fmtBytes(p.bytes)}`).join(", ")}
        >
          {parts.map((p) =>
            p.bytes > 0 ? <span key={p.cls} className={p.cls} style={{ flexGrow: p.bytes }} /> : null,
          )}
        </div>
        <ul className="storage-legend">
          {parts.map((p) => (
            <li key={p.cls}>
              <span className={`swatch ${p.cls}`} aria-hidden="true" />
              {p.label}
              <span className="muted">
                {" "}
                {fmtBytes(p.bytes)} · {pct(p.bytes)}%
              </span>
            </li>
          ))}
        </ul>
        <div className="muted">{upkeep.join(" · ")}</div>
      </section>
      <section className="row-refs">
        <h3>Columns</h3>
        <ul className="m detail-list">
          {table.columns.map((c) => (
            <li key={c.name}>
              {c.name}
              <span className="muted">
                {" "}
                {c.type}
                {c.primaryKey && " · pk"}
                {c.references && " · fk"}
                {c.notNull && !c.primaryKey && " · not null"}
              </span>
            </li>
          ))}
        </ul>
      </section>
      {(table.indexes ?? []).length > 0 && (
        <section className="row-refs">
          <h3>Indexes · {fmtBytes(size.indexBytes)}</h3>
          <ul className="m detail-list">
            {table.indexes.map((ix) => (
              <li key={ix.name}>
                {ix.name} ({(ix.columns ?? []).join(", ")})<span className="muted"> {fmtBytes(ix.sizeBytes)}</span>
              </li>
            ))}
          </ul>
        </section>
      )}
      <div className="details-actions">
        <button className="btn" onClick={onOpen}>
          Open data
        </button>
        {onFocus && (
          <button className="btn" onClick={onFocus}>
            Show this table only
          </button>
        )}
      </div>
    </aside>
  );
}

function plural(n: number, word: string, words = word + "s"): string {
  return `${n.toLocaleString("en-US")} ${n === 1 ? word : words}`;
}

function linkText(n: number): string {
  return n === 0 ? "no linked tables" : `linked to ${plural(n, "table")}`;
}

const round1 = (z: number) => Math.round(z * 10) / 10;

/** Sizes as PostgreSQL's pg_size_pretty writes them: 8 kB, 412 MB. */
export function fmtBytes(b: number): string {
  if (b < 1024) return `${b} B`;
  const units = ["kB", "MB", "GB", "TB"];
  let v = b / 1024;
  let u = 0;
  while (v >= 1024 && u < units.length - 1) {
    v /= 1024;
    u++;
  }
  return `${v < 10 ? v.toFixed(1).replace(/\.0$/, "") : Math.round(v)} ${units[u]}`;
}

/** "just now", "2 min ago", "3 h ago", "5 days ago". */
export function fmtAgo(iso: string, now = Date.now()): string {
  const s = Math.max(0, (now - Date.parse(iso)) / 1000);
  if (s < 60) return "just now";
  if (s < 3600) return `${Math.floor(s / 60)} min ago`;
  if (s < 86400) return `${Math.floor(s / 3600)} h ago`;
  const d = Math.floor(s / 86400);
  return d === 1 ? "1 day ago" : `${d} days ago`;
}
