import { Clipboard } from "@wailsio/runtime";
import { useEffect, useMemo, useRef, useState } from "react";
import { api, ObjectKind, type DbObject, type SchemaData, type SchemaTable, type SessionInfo } from "./api";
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
  /** Opens the structure editor on a table. */
  onEditStructure: (o: DbObject) => void;
  onToast: (text: string) => void;
  /** Selects one table; a new n selects it again. */
  focus?: { name: string; n: number } | null;
  /** Shows the objects page: views, functions, sequences, types and roles. */
  onObjects?: () => void;
  /** Shows the semantic notes page. */
  onNotes?: () => void;
}

const isBusy = (err: unknown) => String(err instanceof Error ? err.message : err).includes("already running");
const message = (err: unknown) => (err instanceof Error ? err.message : String(err));

/**
 * SchemaView is the design's schema viewer: a schema's tables listed with
 * their sizes, drawn as a diagram of foreign keys or listed by column,
 * index or DDL, with the selected table's size, upkeep and structure
 * beside them.
 */
export function SchemaView(props: Props) {
  const { id, session, schema, schemas, active, busyElsewhere, objectsKey } = props;
  const [info, setInfo] = useState<SchemaData | null>(null);
  const [error, setError] = useState("");
  const [waiting, setWaiting] = useState(false);
  const [readAt, setReadAt] = useState<number | null>(null);
  const [reloadN, setReloadN] = useState(0);
  const [view, setView] = useState<View>("diagram");
  const [selected, setSelected] = useState<string | null>(props.focus?.name ?? null);
  // Set when a table is asked for, so a schema change in the same render
  // does not undo it.
  const justFocused = useRef(false);
  useEffect(() => {
    if (!props.focus) return;
    setSelected(props.focus.name);
    justFocused.current = true;
  }, [props.focus?.n]);
  // Only the selected table and those linked to it, for large schemas.
  const [linkedOnly, setLinkedOnly] = useState(false);
  const [hidden, setHidden] = useState<Set<string>>(new Set());
  const [filter, setFilter] = useState("");
  const [zoom, setZoom] = useState(1);
  const [moved, setMoved] = useState<Map<string, Box>>(new Map());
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
        else setError(message(err));
      });
    return () => {
      live = false;
    };
  }, [session.id, schema, objectsKey, reloadN, busyElsewhere]);

  // A new schema starts afresh, on the table asked for if any.
  useEffect(() => {
    if (!justFocused.current) setSelected(null);
    setHidden(new Set());
    setMoved(new Map());
    setLinkedOnly(false);
  }, [schema]);
  useEffect(() => {
    justFocused.current = false;
  });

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
  const current = selected ? byName.get(selected) : undefined;
  // What the diagram and lists show: every table not hidden, or the
  // selected one and those linked to it.
  const shown = useMemo(() => {
    if (linkedOnly && current) {
      const names = new Set([current.object.name]);
      for (const fk of localFks)
        if (fk.table === current.object.name || fk.refTable === current.object.name)
          names.add(fk.table).add(fk.refTable);
      return tables.filter((t) => names.has(t.object.name));
    }
    return tables.filter((t) => !hidden.has(t.object.name));
  }, [linkedOnly, current, localFks, tables, hidden]);
  const shownNames = useMemo(() => new Set(shown.map((t) => t.object.name)), [shown]);
  const shownFks = useMemo(
    () => localFks.filter((fk) => shownNames.has(fk.table) && shownNames.has(fk.refTable)),
    [localFks, shownNames],
  );
  const base = useMemo(
    () =>
      layout(
        new Map(shown.map((t) => [t.object.name, t.columns.length])),
        shownFks.map((fk) => ({ from: fk.table, to: fk.refTable })),
      ),
    [shown, shownFks],
  );
  // What is shown starts with its own layout.
  useEffect(() => setMoved(new Map()), [shownNames.size, linkedOnly]);
  const box = (name: string) => moved.get(name) ?? base.get(name)!;
  const ddl = useMemo(() => shown.map((t) => t.ddl).join("\n"), [shown]);
  const totalBytes = tables.reduce((n, t) => n + t.size.totalBytes, 0);
  const listed = tables.filter((t) => !filter || t.object.name.toLowerCase().includes(filter.toLowerCase()));

  function toggleHidden(name: string) {
    setHidden((h) => {
      const next = new Set(h);
      if (next.has(name)) next.delete(name);
      else next.add(name);
      return next;
    });
  }

  async function copy(text: string, what: string) {
    try {
      await Clipboard.SetText(text);
      props.onToast(`Copied ${what}`);
    } catch (err) {
      props.onToast(`Not copied: ${message(err)}`);
    }
  }

  async function exportDiagram() {
    try {
      const svg = diagramSvg(shown, shownFks, box, current?.object.name ?? null);
      const path = await api.saveDiagram(schema, svg);
      if (path) props.onToast(`Saved to ${path}`);
    } catch (err) {
      props.onToast(`Not saved: ${message(err)}`);
    }
  }

  let body: React.ReactNode;
  if (error) body = <div className="message failed">{error}</div>;
  else if (!info)
    body = <div className="empty">{waiting ? "Waiting for the running query to finish…" : "Reading the schema…"}</div>;
  else if (tables.length === 0) body = <div className="empty">No tables in {schema}.</div>;
  else if (shown.length === 0)
    body = <div className="empty">Every table is hidden. Pick one on the left to show it.</div>;
  else if (view === "diagram")
    body = (
      <Diagram
        tables={shown}
        fks={shownFks}
        box={box}
        selected={selected}
        onSelect={setSelected}
        zoom={zoom}
        onMove={(name, b) => setMoved((m) => new Map(m).set(name, b))}
      />
    );
  else if (view === "columns") body = <ColumnsList tables={shown} selected={selected} onSelect={setSelected} />;
  else if (view === "indexes") body = <IndexesList tables={shown} selected={selected} onSelect={setSelected} />;
  else body = <SourceView text={ddl} label={`DDL of ${schema}`} />;

  return (
    <div
      className={`tab-view${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Schema"
      inert={!active}
    >
      <nav className="objects schema-nav" aria-label="Tables">
        <div className="objects-tools">
          <input
            type="search"
            placeholder="Filter tables"
            aria-label="Filter tables"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
          />
        </div>
        <div className="group-label schema-nav-head">
          {schemas.length > 1 ? (
            <select aria-label="Schema" value={schema} onChange={(e) => props.onSchemaChange(e.target.value)}>
              {schemas.map((s) => (
                <option key={s}>{s}</option>
              ))}
            </select>
          ) : (
            <span>Schema · {schema}</span>
          )}
          {info && <span>{fmtBytes(totalBytes)}</span>}
        </div>
        <div className="schema-nav-list">
          {listed.map((t) => {
            const name = t.object.name;
            const isHidden = !shownNames.has(name);
            return (
              <button
                key={name}
                className={`objects-item${name === selected ? " selected" : ""}${isHidden ? " hidden-table" : ""}`}
                aria-current={name === selected ? "true" : undefined}
                onClick={() => {
                  setSelected(name);
                  if (hidden.has(name)) toggleHidden(name);
                }}
              >
                <span className="objects-name">{name}</span>
                <span className="m muted">{isHidden ? "hidden" : fmtBytes(t.size.totalBytes)}</span>
              </button>
            );
          })}
          {info && listed.length === 0 && <div className="objects-note">No table matches.</div>}
        </div>
      </nav>
      <div className="tab-main">
        <div className="schema-bar">
          <div className="underline-tabs" role="tablist" aria-label="View">
            {VIEWS.map((v) => (
              <button key={v.view} role="tab" aria-selected={view === v.view} onClick={() => setView(v.view)}>
                {v.label}
              </button>
            ))}
          </div>
          <div className="spacer" />
          {info && (
            <span className="muted">
              {shown.length === tables.length
                ? plural(tables.length, "table")
                : `${shown.length.toLocaleString("en-US")} of ${plural(tables.length, "table")}`}{" "}
              · {plural(shownFks.length, "foreign key")}
            </span>
          )}
          {current && (
            <button
              className="btn small"
              aria-pressed={linkedOnly}
              onClick={() => setLinkedOnly((l) => !l)}
              title={`Show only ${current.object.name} and the tables linked to it`}
            >
              Linked to {current.object.name} only
            </button>
          )}
          {view === "diagram" && shown.length > 0 && (
            <>
              <button
                className="btn small"
                aria-label="Zoom out"
                onClick={() => setZoom((z) => Math.max(0.3, round1(z - 0.1)))}
              >
                −
              </button>
              <span className="m zoom-level">{Math.round(zoom * 100)}%</span>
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
              <button className="btn small" onClick={exportDiagram}>
                Export diagram
              </button>
            </>
          )}
          {info && shown.length > 0 && (
            <button className="btn small" onClick={() => copy(ddl, `the DDL of ${plural(shown.length, "table")}`)}>
              Copy DDL
            </button>
          )}
          {props.onObjects && (
            <button
              className="btn small"
              onClick={props.onObjects}
              title="Views, functions, sequences, types and roles"
            >
              Objects and roles
            </button>
          )}
          {props.onNotes && (
            <button className="btn small" onClick={props.onNotes} title="Your team's terms and column notes">
              Semantic notes
            </button>
          )}
        </div>
        <div className="results">{body}</div>
        <div className="schema-foot muted">
          {view === "diagram" && (
            <span>
              Arrows point from a foreign key to the table it references. Drag a table by its name to move it.
            </span>
          )}
          <div className="spacer" />
          {readAt && <span>Schema read {fmtAgo(new Date(readAt).toISOString())}</span>}
          <button className="btn small" onClick={() => setReloadN((n) => n + 1)} disabled={!info && !error}>
            Refresh
          </button>
        </div>
      </div>
      {current && (
        <TableDetails
          key={current.object.name}
          table={current}
          hidden={!shownNames.has(current.object.name)}
          onClose={() => setSelected(null)}
          onOpen={() => props.onOpen(current.object)}
          onEditStructure={
            current.object.kind === ObjectKind.KindTable ? () => props.onEditStructure(current.object) : undefined
          }
          onCopyDDL={() => copy(current.ddl, `the DDL of ${current.object.name}`)}
          onToggleHidden={linkedOnly ? undefined : () => toggleHidden(current.object.name)}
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
  /** Where each table's card is. */
  box: (name: string) => Box;
  zoom: number;
  onMove: (name: string, box: Box) => void;
}

const MARGIN = 24;

/** The diagram: cards over an SVG of arrows. Cards move by dragging their header. */
function Diagram({ tables, fks, selected, onSelect, zoom, box, onMove }: DiagramProps) {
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
                    d={edgeFor(tables, fk, box)}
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
                      {keyNote(c)}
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

type Fk = SchemaData["foreignKeys"][number];

const colIndex = (t: SchemaTable | undefined, col: string) => t?.columns.findIndex((c) => c.name === col) ?? -1;

/** The path of a foreign key's arrow, from its first column to the one it references. */
function edgeFor(tables: SchemaTable[], fk: Fk, box: (name: string) => Box): string {
  return edgePath(
    box(fk.table),
    colIndex(
      tables.find((t) => t.object.name === fk.table),
      fk.columns?.[0] ?? "",
    ),
    box(fk.refTable),
    colIndex(
      tables.find((t) => t.object.name === fk.refTable),
      fk.refColumns?.[0] ?? "",
    ),
  );
}

const keyNote = (c: SchemaTable["columns"][number]) => (c.primaryKey ? " · pk" : c.references ? " · fk" : "");

const esc = (s: string) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");

/** The diagram as a standalone SVG drawing, as it is laid out now. */
export function diagramSvg(
  tables: SchemaTable[],
  fks: Fk[],
  box: (name: string) => Box,
  selected: string | null,
): string {
  let w = 0;
  let h = 0;
  for (const t of tables) {
    const b = box(t.object.name);
    w = Math.max(w, b.x + b.w);
    h = Math.max(h, b.y + b.h);
  }
  w += MARGIN * 2;
  h += MARGIN * 2;
  const out: string[] = [
    `<svg xmlns="http://www.w3.org/2000/svg" width="${w}" height="${h}" viewBox="0 0 ${w} ${h}" font-family="JetBrains Mono, Menlo, monospace" font-size="12">`,
    `<defs><marker id="a" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto"><path d="M0 0L10 5L0 10z" fill="#5b6470"/></marker>` +
      `<marker id="b" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto"><path d="M0 0L10 5L0 10z" fill="#0e6ba8"/></marker></defs>`,
    `<rect width="${w}" height="${h}" fill="#fafafb"/>`,
    `<g transform="translate(${MARGIN} ${MARGIN})">`,
  ];
  for (const fk of fks) {
    const on = selected !== null && (fk.table === selected || fk.refTable === selected);
    out.push(
      `<path d="${edgeFor(tables, fk, box)}" fill="none" stroke="${on ? "#0e6ba8" : "#a9b1bb"}" stroke-width="${on ? 2 : 1.3}" marker-end="url(#${on ? "b" : "a"})"/>`,
    );
  }
  for (const t of tables) {
    const name = t.object.name;
    const b = box(name);
    const on = name === selected;
    const rows = t.columns.length > MAX_CARD_ROWS ? t.columns.slice(0, MAX_CARD_ROWS) : t.columns;
    out.push(
      `<g transform="translate(${b.x} ${b.y})"><rect width="${CARD_W}" height="${b.h}" rx="8" fill="#fff" stroke="${on ? "#0e6ba8" : "#c9ced4"}" stroke-width="${on ? 2 : 1}"/>` +
        `<path d="M0 ${HEADER_H}H${CARD_W}" stroke="#edeff1"/>` +
        `<text x="10" y="${HEADER_H / 2 + 4}" font-weight="600" fill="#1a1d21">${esc(name)}</text>`,
    );
    rows.forEach((c, i) => {
      const y = HEADER_H + i * ROW_H + ROW_H / 2 + 4;
      out.push(
        `<text x="10" y="${y}" fill="#1a1d21">${esc(c.name)}</text><text x="${CARD_W - 10}" y="${y}" text-anchor="end" fill="#5b6470">${esc(c.type + keyNote(c))}</text>`,
      );
    });
    if (t.columns.length > rows.length)
      out.push(
        `<text x="10" y="${HEADER_H + rows.length * ROW_H + ROW_H / 2 + 4}" fill="#5b6470">+${t.columns.length - rows.length} more columns</text>`,
      );
    out.push("</g>");
  }
  out.push("</g></svg>\n");
  return out.join("\n");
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

type DetailPane = "overview" | "columns" | "indexes" | "ddl";

/** A column's keys as the design's chips: PK, FK, not null. */
function ColumnChips({ c }: { c: SchemaTable["columns"][number] }) {
  return (
    <>
      {c.primaryKey && <span className="pill pk">PK</span>}
      {c.references && <span className="pill fk">FK</span>}
      {c.notNull && !c.primaryKey && <span className="pill">not null</span>}
    </>
  );
}

/** The selected table's size, upkeep and structure, as in the design. */
function TableDetails({
  table,
  hidden,
  onClose,
  onOpen,
  onEditStructure,
  onCopyDDL,
  onToggleHidden,
}: {
  table: SchemaTable;
  /** Whether the diagram leaves the table out. */
  hidden: boolean;
  onClose: () => void;
  onOpen: () => void;
  /** Opens the structure editor; absent for what is not a plain table. */
  onEditStructure?: () => void;
  onCopyDDL: () => void;
  onToggleHidden?: () => void;
}) {
  const [pane, setPane] = useState<DetailPane>("overview");
  const { size, stats, object } = table;
  const rows = object.rowEstimate >= 0 ? object.rowEstimate : stats.liveRows;
  const parts = [
    { label: "Data", bytes: size.dataBytes, cls: "data" },
    { label: "Indexes", bytes: size.indexBytes, cls: "indexes" },
    { label: "TOAST", bytes: size.toastBytes, cls: "toasted" },
  ];
  const pct = (b: number) => (size.totalBytes > 0 ? Math.round((b / size.totalBytes) * 100) : 0);
  const dead = stats.liveRows + stats.deadRows > 0 ? (stats.deadRows / (stats.liveRows + stats.deadRows)) * 100 : 0;
  const avgRow = rows > 0 ? Math.round(size.dataBytes / rows) : 0;
  const upkeep = [
    `Dead rows ${dead < 0.1 && dead > 0 ? "<0.1" : dead.toFixed(1)}%`,
    stats.lastVacuum ? `last vacuum ${fmtAgo(stats.lastVacuum)}` : "never vacuumed",
  ];
  const biggest = Math.max(1, ...table.indexes.map((ix) => ix.sizeBytes));
  const kind = object.kind === ObjectKind.KindTable ? "table" : object.kind;

  return (
    <aside className="table-details" aria-label="Table details">
      <div className="table-details-head">
        <h2 className="m">{object.name}</h2>
        <span className="pill">{kind}</span>
        <div className="spacer" />
        <button className="btn small" onClick={onOpen}>
          Open data
        </button>
        <button className="btn icon" onClick={onClose} aria-label="Close table details" title="Close">
          ×
        </button>
      </div>
      <div className="underline-tabs small" role="tablist" aria-label="Table details">
        {(["overview", "columns", "indexes", "ddl"] as DetailPane[]).map((p) => (
          <button key={p} role="tab" aria-selected={pane === p} onClick={() => setPane(p)}>
            {p === "ddl" ? "DDL" : p[0].toUpperCase() + p.slice(1)}
          </button>
        ))}
      </div>
      <div className="table-details-body">
        {pane === "overview" && (
          <>
            <div className="stat-tiles">
              <div className="stat-tile">
                <b>{rows >= 0 ? fmtEstimate(rows) : "?"}</b>
                <span className="muted">rows{object.rowEstimate >= 0 ? ", about" : ""}</span>
              </div>
              <div className="stat-tile">
                <b>{fmtBytes(size.totalBytes)}</b>
                <span className="muted">total size</span>
              </div>
              <div className="stat-tile">
                <b>{avgRow > 0 ? fmtBytes(avgRow) : "–"}</b>
                <span className="muted">avg row</span>
              </div>
            </div>
            <section className="detail-card">
              <div className="detail-card-head">
                <h3>Storage</h3>
                <span className="muted">{fmtBytes(size.totalBytes)}</span>
              </div>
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
                    <span className="m muted">
                      {" "}
                      {fmtBytes(p.bytes)} · {pct(p.bytes)}%
                    </span>
                  </li>
                ))}
              </ul>
              <div className="muted detail-card-foot">{upkeep.join(" · ")}</div>
            </section>
            <section className="detail-card">
              <div className="detail-card-head">
                <h3>Columns</h3>
                <span className="muted">{table.columns.length}</span>
              </div>
              {table.columns.map((c) => (
                <div key={c.name} className="detail-row m">
                  <span className="detail-row-name">
                    <span className="strong">{c.name}</span>
                    <ColumnChips c={c} />
                  </span>
                  <span className="muted">{c.type}</span>
                </div>
              ))}
            </section>
            {table.indexes.length > 0 && (
              <section className="detail-card">
                <div className="detail-card-head">
                  <h3>Indexes</h3>
                  <span className="muted">{fmtBytes(size.indexBytes)}</span>
                </div>
                {table.indexes.map((ix) => (
                  <IndexRow key={ix.name} ix={ix} biggest={biggest} />
                ))}
              </section>
            )}
          </>
        )}
        {pane === "columns" && (
          <section className="detail-card">
            {table.columns.map((c) => (
              <div key={c.name} className="detail-row m">
                <span className="detail-row-name">
                  <span className="strong">{c.name}</span>
                  <ColumnChips c={c} />
                </span>
                <span className="muted">
                  {c.type}
                  {c.references && (
                    <>
                      <br />→ {c.references.schema === object.schema ? "" : c.references.schema + "."}
                      {c.references.table}.{c.references.column}
                    </>
                  )}
                </span>
              </div>
            ))}
          </section>
        )}
        {pane === "indexes" &&
          (table.indexes.length === 0 ? (
            <div className="muted">{object.name} has no indexes.</div>
          ) : (
            <section className="detail-card">
              {table.indexes.map((ix) => (
                <IndexRow key={ix.name} ix={ix} biggest={biggest} />
              ))}
            </section>
          ))}
        {pane === "ddl" && <SourceView text={table.ddl} label={`DDL of ${object.name}`} />}
      </div>
      <div className="table-details-foot">
        {onEditStructure && (
          <button className="btn small" onClick={onEditStructure}>
            Edit structure
          </button>
        )}
        <button className="btn small" onClick={onCopyDDL}>
          Copy DDL
        </button>
        <div className="spacer" />
        {onToggleHidden && (
          <button className="btn small" onClick={onToggleHidden}>
            {hidden ? "Show in diagram" : "Hide from diagram"}
          </button>
        )}
      </div>
    </aside>
  );
}

/** An index with its size against the table's largest, and how often it is read. */
function IndexRow({ ix, biggest }: { ix: SchemaTable["indexes"][number]; biggest: number }) {
  const kind = ix.primary ? "primary key" : ix.unique ? "unique" : "";
  return (
    <div className="index-row">
      <div className="index-row-line">
        <span className="m strong index-name" title={ix.name}>
          {ix.name}
        </span>
        <span className="m">{fmtBytes(ix.sizeBytes)}</span>
      </div>
      <div className="index-bar" aria-hidden="true">
        <span style={{ width: `${Math.max(2, Math.round((ix.sizeBytes / biggest) * 100))}%` }} />
      </div>
      <div className="index-row-line muted">
        <span className="m">
          ({ix.columns.join(", ")}){kind && ` · ${kind}`}
        </span>
        <span>{ix.scans === 0 ? "Not used yet" : `${plural(ix.scans, "scan")}`}</span>
      </div>
    </div>
  );
}

function plural(n: number, word: string, words = word + "s"): string {
  return `${n.toLocaleString("en-US")} ${n === 1 ? word : words}`;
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
