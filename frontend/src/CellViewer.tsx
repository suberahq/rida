import { useEffect, useMemo, useRef, useState } from "react";
import { api, type Column, type DbObject, type Row, type SessionInfo, type TableColumn } from "./api";
import { FilterOp } from "../bindings/github.com/suberahq/rida/internal/driver/models";
import { formatJson, type FieldInfo } from "./edits";
import {
  byteaHex,
  fmtSize,
  formatArray,
  hexHead,
  hexToBase64,
  hexToText,
  highlightJson,
  jsonPathSql,
  parseArray,
  sniff,
  textStats,
  viewerKind,
  type JsonStep,
} from "./cells";
import { fmtEstimate } from "./objects";

interface Props {
  session: SessionInfo;
  findTable: (schema: string, name: string) => DbObject | undefined;
  column: Column;
  /** What the table says about the column; null for a query's result. */
  field: FieldInfo | null;
  value: string | null;
  /** "row 48211", for the header and file names. */
  rowLabel: string;
  /** Whether Apply may stage a change: a table's row with a key, and a column it may set. */
  editable: boolean;
  onApply: (v: string | null) => void;
  onClose: () => void;
  onToast: (text: string) => void;
}

/**
 * CellViewer opens one cell's value in the viewer that fits it, as in the
 * design: JSON as text or a tree, long text with its line count, arrays as
 * items, binary by what it looks like, and a foreign key as a search of the
 * table it points at. Apply stages the change with the row's other edits.
 */
export function CellViewer(props: Props) {
  const { column, field, value, editable } = props;
  const type = field?.type || column.type;
  const kind = viewerKind(type);
  const refs = field?.references ?? null;
  const [mode, setMode] = useState<"lookup" | "value">(refs ? "lookup" : "value");
  const [draft, setDraft] = useState<string | null>(value);
  const changed = draft !== value;
  const canNull = editable && !field?.notNull;

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        props.onClose();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [props.onClose]);

  const apply = (v: string | null) => {
    props.onApply(v);
    props.onClose();
  };

  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && props.onClose()}>
      <div
        className="modal cell-viewer"
        role="dialog"
        aria-modal="true"
        aria-label={`${column.name}, ${props.rowLabel}`}
      >
        <header className="cell-head">
          <span className="m cell-name">{column.name}</span>
          <span className="muted">
            {type} · {props.rowLabel}
            {!editable && " · read only"}
          </span>
          <div className="spacer" />
          {refs && (
            <div className="segmented" role="group" aria-label="Show">
              <button aria-pressed={mode === "lookup"} onClick={() => setMode("lookup")}>
                Find in {refs.table}
              </button>
              <button aria-pressed={mode === "value"} onClick={() => setMode("value")}>
                Value
              </button>
            </div>
          )}
          <button className="btn small" aria-label="Close" onClick={props.onClose}>
            ✕
          </button>
        </header>
        {refs && mode === "lookup" ? (
          <Lookup {...props} refs={refs} onUse={apply} />
        ) : value === null && !editable ? (
          <div className="cell-body">
            <p className="muted cell-null">NULL</p>
          </div>
        ) : kind === "json" ? (
          <JsonViewer
            {...props}
            draft={draft}
            setDraft={setDraft}
            changed={changed}
            canNull={canNull}
            onApplyDraft={apply}
          />
        ) : kind === "array" && (draft === null || parseArray(draft) !== null) ? (
          <ArrayViewer
            {...props}
            draft={draft}
            setDraft={setDraft}
            changed={changed}
            canNull={canNull}
            onApplyDraft={apply}
          />
        ) : kind === "binary" && (draft === null || byteaHex(draft) !== null) ? (
          <BinaryViewer
            {...props}
            draft={draft}
            setDraft={setDraft}
            changed={changed}
            canNull={canNull}
            onApplyDraft={apply}
          />
        ) : (
          <TextViewer
            {...props}
            draft={draft}
            setDraft={setDraft}
            changed={changed}
            canNull={canNull}
            onApplyDraft={apply}
          />
        )}
      </div>
    </div>
  );
}

interface ViewerProps extends Props {
  draft: string | null;
  setDraft: (v: string | null) => void;
  changed: boolean;
  canNull: boolean;
  onApplyDraft: (v: string | null) => void;
}

/** The footer every viewer shares: what it says about the value, then Set NULL and Apply. */
function Foot({
  p,
  children,
  valid = true,
  extra,
}: {
  p: ViewerProps;
  children?: React.ReactNode;
  valid?: boolean;
  extra?: React.ReactNode;
}) {
  return (
    <footer className="cell-foot">
      {children}
      <div className="spacer" />
      {extra}
      {p.editable && (
        <>
          {p.canNull && p.draft !== null && (
            <button className="btn" onClick={() => p.setDraft(null)}>
              Set NULL
            </button>
          )}
          <button
            className="btn primary"
            disabled={!p.changed || !valid}
            title="Stage the change with the row's other edits; ⌘Enter"
            onClick={() => p.onApplyDraft(p.draft)}
          >
            Apply
          </button>
        </>
      )}
    </footer>
  );
}

function NullNote({ p }: { p: ViewerProps }) {
  return (
    <div className="cell-body cell-null-body">
      <p className="muted">The value is NULL.</p>
      {p.editable && (
        <button className="btn" onClick={() => p.setDraft(p.value ?? "")}>
          {p.value === null ? "Give it a value" : "Undo Set NULL"}
        </button>
      )}
    </div>
  );
}

function applyKeys(p: ViewerProps, valid = true) {
  return (e: React.KeyboardEvent) => {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && p.editable && p.changed && valid) {
      e.preventDefault();
      p.onApplyDraft(p.draft);
    }
  };
}

function TextViewer(p: ViewerProps) {
  const [wrap, setWrap] = useState(true);
  if (p.draft === null)
    return (
      <>
        <NullNote p={p} />
        <Foot p={p} />
      </>
    );
  return (
    <>
      <div className="cell-tools">
        <label className="check-row">
          <input type="checkbox" checked={wrap} onChange={(e) => setWrap(e.target.checked)} />
          Wrap
        </label>
      </div>
      <textarea
        className={`cell-text${wrap ? "" : " nowrap"}`}
        aria-label={p.column.name}
        value={p.draft}
        readOnly={!p.editable}
        wrap={wrap ? "soft" : "off"}
        spellCheck={false}
        autoFocus
        onChange={(e) => p.setDraft(e.target.value)}
        onKeyDown={applyKeys(p)}
      />
      <Foot
        p={p}
        extra={
          <button className="btn" onClick={() => copy(p.draft ?? "", p.onToast)}>
            Copy
          </button>
        }
      >
        <span className="muted">{textStats(p.draft)}</span>
      </Foot>
    </>
  );
}

function JsonViewer(p: ViewerProps) {
  const [view, setView] = useState<"tree" | "text">("text");
  const [path, setPath] = useState<{ steps: JsonStep[]; leaf: boolean } | null>(null);
  const parsed = useMemo(() => {
    if (p.draft === null) return { ok: true, value: null as unknown, error: "" };
    try {
      return { ok: true, value: JSON.parse(p.draft) as unknown, error: "" };
    } catch (err) {
      return { ok: false, value: undefined, error: err instanceof Error ? err.message : String(err) };
    }
  }, [p.draft]);
  if (p.draft === null)
    return (
      <>
        <NullNote p={p} />
        <Foot p={p} />
      </>
    );
  const v = parsed.value;
  const size = new TextEncoder().encode(p.draft).length;
  const shape = Array.isArray(v)
    ? `${v.length} ${v.length === 1 ? "item" : "items"}`
    : v && typeof v === "object"
      ? `${Object.keys(v).length} ${Object.keys(v).length === 1 ? "key" : "keys"}`
      : "";
  return (
    <>
      <div className="cell-tools">
        <div className="segmented" role="group" aria-label="View">
          <button aria-pressed={view === "tree"} onClick={() => setView("tree")} disabled={!parsed.ok}>
            Tree
          </button>
          <button aria-pressed={view === "text"} onClick={() => setView("text")}>
            Text
          </button>
        </div>
        {p.editable && view === "text" && (
          <button className="btn small" disabled={!parsed.ok} onClick={() => p.setDraft(formatJson(p.draft!))}>
            Format
          </button>
        )}
        {path && view === "tree" && (
          <span className="m muted cell-path">{jsonPathSql(p.column.name, path.steps, path.leaf)}</span>
        )}
      </div>
      {view === "tree" && parsed.ok ? (
        <div className="cell-body json-tree m" role="tree">
          <JsonNode value={v} steps={[]} label={null} depth={0} picked={path?.steps ?? null} onPick={setPath} />
        </div>
      ) : p.editable ? (
        <textarea
          className="cell-text m nowrap"
          aria-label={p.column.name}
          value={p.draft}
          wrap="off"
          spellCheck={false}
          autoFocus
          onChange={(e) => p.setDraft(e.target.value)}
          onKeyDown={applyKeys(p, parsed.ok)}
        />
      ) : (
        <pre className="cell-body m cell-pre">
          {highlightJson(formatJson(p.draft)).map((t, i) =>
            t.kind ? (
              <span key={i} className={`json-${t.kind}`}>
                {t.text}
              </span>
            ) : (
              t.text
            ),
          )}
        </pre>
      )}
      <Foot
        p={p}
        valid={parsed.ok}
        extra={
          <button
            className="btn"
            disabled={!path}
            title={view === "tree" ? "Copy the picked value's path as SQL" : "Pick a value in the tree first"}
            onClick={() => path && copy(jsonPathSql(p.column.name, path.steps, path.leaf), p.onToast)}
          >
            Copy path
          </button>
        }
      >
        {parsed.ok ? (
          <span className="ok">Valid JSON</span>
        ) : (
          <span className="bad" title={parsed.error}>
            Not valid JSON
          </span>
        )}
        <span className="muted">{[shape, fmtSize(size)].filter(Boolean).join(" · ")}</span>
      </Foot>
    </>
  );
}

function JsonNode({
  value,
  steps,
  label,
  depth,
  picked,
  onPick,
}: {
  value: unknown;
  steps: JsonStep[];
  label: string | null;
  depth: number;
  picked: JsonStep[] | null;
  onPick: (p: { steps: JsonStep[]; leaf: boolean }) => void;
}) {
  const [open, setOpen] = useState(depth < 2);
  const branch = value !== null && typeof value === "object";
  const isPicked = picked !== null && picked.length === steps.length && picked.every((s, i) => s === steps[i]);
  const entries: [JsonStep, unknown][] = branch
    ? Array.isArray(value)
      ? value.map((x, i) => [i, x])
      : Object.entries(value as Record<string, unknown>)
    : [];
  const name = label !== null && <span className="json-key">{label}</span>;
  return (
    <div role="treeitem" aria-expanded={branch ? open : undefined} aria-selected={isPicked}>
      <div
        className={`json-line${isPicked ? " picked" : ""}`}
        style={{ paddingLeft: depth * 16 }}
        onClick={() => onPick({ steps, leaf: !branch })}
      >
        {branch ? (
          <button
            className="json-toggle"
            aria-label={open ? "Fold" : "Unfold"}
            onClick={(e) => {
              e.stopPropagation();
              setOpen(!open);
            }}
          >
            {open ? "▾" : "▸"}
          </button>
        ) : (
          <span className="json-toggle" />
        )}
        {name}
        {label !== null && <span>: </span>}
        {branch ? (
          <span className="muted">{Array.isArray(value) ? `[${entries.length}]` : `{${entries.length}}`}</span>
        ) : (
          <JsonScalar v={value} />
        )}
      </div>
      {branch &&
        open &&
        entries.map(([k, x]) => (
          <JsonNode
            key={String(k)}
            value={x}
            steps={[...steps, k]}
            label={typeof k === "number" ? `${k}` : JSON.stringify(k)}
            depth={depth + 1}
            picked={picked}
            onPick={onPick}
          />
        ))}
    </div>
  );
}

function JsonScalar({ v }: { v: unknown }) {
  if (typeof v === "string") return <span className="json-s">{JSON.stringify(v)}</span>;
  if (v === null || typeof v === "boolean") return <span className="json-k">{String(v)}</span>;
  return <span>{String(v)}</span>;
}

function ArrayViewer(p: ViewerProps) {
  const [adding, setAdding] = useState("");
  const items = p.draft === null ? null : (parseArray(p.draft) ?? []);
  const elementType = (p.field?.type || p.column.type).replace(/\[\]$/, "").replace(/^_/, "");
  const set = (next: (string | null)[]) => p.setDraft(formatArray(next));
  if (items === null)
    return (
      <>
        <NullNote p={p} />
        <Foot p={p} />
      </>
    );
  return (
    <>
      <div className="cell-body cell-array">
        <span className="muted">
          {elementType}[] · {items.length} {items.length === 1 ? "item" : "items"}
        </span>
        <div className="array-chips">
          {items.map((it, i) => (
            <span key={i} className={`chip m${it === null ? " null" : ""}`}>
              {it === null ? "NULL" : it === "" ? '""' : it}
              {p.editable && (
                <button
                  className="chip-x"
                  aria-label={`Remove ${it ?? "NULL"}`}
                  onClick={() => set(items.filter((_, j) => j !== i))}
                >
                  ✕
                </button>
              )}
            </span>
          ))}
          {items.length === 0 && <span className="muted">No items</span>}
        </div>
        {p.editable && (
          <form
            className="row-gap"
            onSubmit={(e) => {
              e.preventDefault();
              if (adding === "") return;
              set([...items, adding]);
              setAdding("");
            }}
          >
            <input
              className="re-input m"
              aria-label="New item"
              placeholder={`A ${elementType}`}
              value={adding}
              autoFocus
              onChange={(e) => setAdding(e.target.value)}
              onKeyDown={applyKeys(p)}
            />
            <button className="btn" type="submit" disabled={adding === ""}>
              Add
            </button>
          </form>
        )}
        <span className="m muted cell-literal" title="As it is stored">
          {p.draft}
        </span>
      </div>
      <Foot p={p}>
        <span className="muted">Items keep their order; the database checks each is a {elementType}.</span>
      </Foot>
    </>
  );
}

function BinaryViewer(p: ViewerProps) {
  const hex = p.draft === null ? null : byteaHex(p.draft);
  const [replaced, setReplaced] = useState("");
  if (hex === null)
    return (
      <>
        <NullNote p={p} />
        <Foot p={p} extra={p.editable && <ReplaceButton p={p} onName={setReplaced} />} />
      </>
    );
  const bytes = hex.length / 2;
  const what = sniff(hex);
  const showImage = what?.mime && bytes <= 8 << 20;
  const showText = what?.ext === "txt" && bytes <= 1 << 20;
  const fileName = `${p.column.name}-${p.rowLabel.replace(/^row /, "").replace(/[^\w.-]+/g, "_")}.${what?.ext ?? "bin"}`;
  return (
    <>
      <div className="cell-body cell-binary">
        <span className="muted">
          bytea · {fmtSize(bytes)}
          {replaced && ` · from ${replaced}, not applied yet`}
        </span>
        <div className="m muted cell-hex">{hexHead(hex, 24) || "No bytes"}</div>
        {what && <span className="chip">{what.label}</span>}
        {showImage && (
          <img
            className="cell-image"
            alt={`${p.column.name}, ${p.rowLabel}`}
            src={`data:${what!.mime};base64,${hexToBase64(hex)}`}
          />
        )}
        {showText && <pre className="m cell-pre cell-bytes-text">{hexToText(hex)}</pre>}
      </div>
      <Foot
        p={p}
        extra={
          <>
            <button
              className="btn"
              onClick={() =>
                api.cells
                  .saveValue(fileName, p.draft!, true)
                  .then((path) => path && p.onToast(`Saved ${path}`))
                  .catch((err) => p.onToast(`Not saved: ${err instanceof Error ? err.message : String(err)}`))
              }
            >
              Save to file
            </button>
            {p.editable && <ReplaceButton p={p} onName={setReplaced} />}
          </>
        }
      />
    </>
  );
}

function ReplaceButton({ p, onName }: { p: ViewerProps; onName: (name: string) => void }) {
  return (
    <button
      className="btn"
      onClick={() =>
        api.cells
          .readBinary()
          .then((f) => {
            if (!f) return;
            p.setDraft(f.value);
            onName(`${f.name}, ${fmtSize(f.size)}`);
          })
          .catch((err) => p.onToast(err instanceof Error ? err.message : String(err)))
      }
    >
      Replace from file
    </button>
  );
}

const TEXT_TYPES = /^(text|character varying|varchar|character|char|citext|name)\b/;

/** A foreign key: search the table it points at and use a row's key. */
function Lookup(p: Props & { refs: NonNullable<FieldInfo["references"]>; onUse: (v: string) => void }) {
  const { refs, session, value } = p;
  const [cols, setCols] = useState<TableColumn[] | null>(null);
  const [search, setSearch] = useState("");
  const [result, setResult] = useState<{ columns: Column[]; rows: Row[] } | null>(null);
  const [error, setError] = useState("");
  const [pick, setPick] = useState<string | null>(value);
  const seq = useRef(0);
  const target = useMemo(() => p.findTable(refs.schema, refs.table), [refs.schema, refs.table]);

  useEffect(() => {
    if (!target) {
      setError(`${refs.schema}.${refs.table} is not in the loaded schema; refresh the table list.`);
      return;
    }
    api
      .columns(session.id, target)
      .then(setCols)
      .catch((err) => setError(err instanceof Error ? err.message : String(err)));
  }, [session.id, target]);

  // Shown: the key, then up to three text columns, which are what is searched.
  const textCols = (cols ?? []).filter((c) => c.name !== refs.column && TEXT_TYPES.test(c.type)).slice(0, 3);
  const shown = [refs.column, ...textCols.map((c) => c.name)];

  useEffect(() => {
    if (!cols) return;
    const n = ++seq.current;
    const q = search.trim();
    const filters =
      q === ""
        ? value === null
          ? []
          : [{ column: refs.column, op: FilterOp.OpEq, value, or: false }]
        : [
            ...textCols.map((c, i) => ({ column: c.name, op: FilterOp.OpContains, value: q, or: i > 0 })),
            ...(/^-?\d+$/.test(q) || textCols.length === 0
              ? [{ column: refs.column, op: FilterOp.OpEq, value: q, or: textCols.length > 0 }]
              : []),
          ];
    const t = setTimeout(
      () =>
        api
          .lookup(session.id, {
            schema: refs.schema,
            name: refs.table,
            columns: shown,
            filters,
            sort: [],
            orderBy: [refs.column],
            limit: 50,
          })
          .then((r) => {
            if (n !== seq.current) return;
            setResult(r);
            setError("");
          })
          .catch((err) => n === seq.current && setError(err instanceof Error ? err.message : String(err))),
      q === "" ? 0 : 250,
    );
    return () => clearTimeout(t);
  }, [cols, search]);

  const searched = textCols.map((c) => c.name);
  return (
    <>
      <div className="cell-tools">
        <input
          className="re-input"
          type="search"
          autoFocus
          aria-label={`Search ${refs.table}`}
          placeholder={searched.length ? `Search ${listOr(searched)}` : `A ${refs.column}`}
          value={search}
          onChange={(e) => setSearch(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && p.editable && pick !== null && pick !== value) p.onUse(pick);
          }}
        />
      </div>
      <div className="cell-body cell-lookup">
        {error && <div className="re-card bad">{error}</div>}
        {result && result.rows.length > 0 && (
          <div className="lookup-table m" role="listbox" aria-label={`Rows of ${refs.table}`}>
            <div className="lookup-row lookup-head" style={{ gridTemplateColumns: lookupColumns(shown.length) }}>
              {result.columns.map((c) => (
                <span key={c.name}>{c.name}</span>
              ))}
            </div>
            {result.rows.map((r) => {
              const k = r[0];
              return (
                <button
                  key={k ?? ""}
                  role="option"
                  aria-selected={k === pick}
                  className={`lookup-row${k === pick ? " picked" : ""}${k === value ? " current" : ""}`}
                  style={{ gridTemplateColumns: lookupColumns(shown.length) }}
                  onClick={() => setPick(k)}
                  onDoubleClick={() => p.editable && k !== null && k !== value && p.onUse(k)}
                >
                  {r.map((v, i) => (
                    <span key={i} className={v === null ? "null" : undefined}>
                      {v ?? "NULL"}
                    </span>
                  ))}
                </button>
              );
            })}
          </div>
        )}
        {result && result.rows.length === 0 && (
          <p className="muted">
            {search.trim() ? "No row matches." : `No row of ${refs.table} has this ${refs.column}.`}
          </p>
        )}
      </div>
      <footer className="cell-foot">
        <span className="muted">
          {searched.length ? `Searches ${listOr(searched).replace(" or ", " and ")}.` : `Finds by ${refs.column}.`}
          {result &&
            search.trim() !== "" &&
            ` ${result.rows.length}${result.rows.length === 50 ? "+" : ""}${
              target && target.rowEstimate >= 0 ? ` of about ${fmtEstimate(target.rowEstimate)}` : ""
            }.`}
          {value !== null && search.trim() === "" && " Showing the row it points at now."}
        </span>
        <div className="spacer" />
        {p.editable && (
          <button
            className="btn primary"
            disabled={pick === null || pick === value}
            onClick={() => pick !== null && p.onUse(pick)}
          >
            {pick !== null && pick !== value ? `Use ${pick}` : "Use"}
          </button>
        )}
      </footer>
    </>
  );
}

function lookupColumns(n: number): string {
  return `minmax(80px, 0.6fr) repeat(${Math.max(n - 1, 0)}, minmax(140px, 1fr))`;
}

function listOr(words: string[]): string {
  return words.length <= 1 ? words.join("") : `${words.slice(0, -1).join(", ")} or ${words[words.length - 1]}`;
}

function copy(text: string, onToast: (t: string) => void) {
  navigator.clipboard
    .writeText(text)
    .then(() => onToast("Copied"))
    .catch(() => onToast("Could not copy"));
}
