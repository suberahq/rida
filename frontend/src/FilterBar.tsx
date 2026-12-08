import { useState } from "react";
import { FilterOp, type Filter } from "./api";
import { FILTER_OPS, filterText, takesValue } from "./filters";

interface Props {
  filters: Filter[];
  /** The columns that can be filtered on. */
  columns: { name: string; type: string }[];
  onChange: (filters: Filter[]) => void;
  /** Shown at the right, such as the row count. */
  meta?: React.ReactNode;
}

interface Editing {
  /** The filter being changed, or null for a new one. */
  index: number | null;
  draft: Filter;
}

/**
 * FilterBar shows a browsed table's filters as chips, as in the design's
 * table browser, with a small form to add or change one.
 */
export function FilterBar({ filters, columns, onChange, meta }: Props) {
  const [editing, setEditing] = useState<Editing | null>(null);

  function apply(e: React.FormEvent) {
    e.preventDefault();
    if (!editing || !editing.draft.column) return;
    const f = { ...editing.draft, value: takesValue(editing.draft.op) ? editing.draft.value : "" };
    const next = editing.index === null ? [...filters, f] : filters.map((g, i) => (i === editing.index ? f : g));
    setEditing(null);
    onChange(next);
  }

  const draft = editing?.draft;
  const setDraft = (d: Partial<Filter>) => editing && setEditing({ ...editing, draft: { ...editing.draft, ...d } });

  return (
    <div className="filter-bar">
      {filters.map((f, i) => (
        <span key={i} className={`chip m${editing?.index === i ? " editing" : ""}`}>
          <button className="chip-text" onClick={() => setEditing({ index: i, draft: f })} title="Change this filter">
            {filterText(f)}
          </button>
          <button
            className="chip-remove"
            aria-label={`Remove filter ${filterText(f)}`}
            onClick={() => {
              setEditing(null);
              onChange(filters.filter((_, j) => j !== i));
            }}
          >
            ×
          </button>
        </span>
      ))}
      {!editing && (
        <button
          className="btn small"
          disabled={columns.length === 0}
          onClick={() => setEditing({ index: null, draft: { column: columns[0]?.name ?? "", op: FilterOp.OpEq, value: "" } })}
        >
          + Add filter
        </button>
      )}
      {editing && draft && (
        <form
          className="filter-form"
          onSubmit={apply}
          onKeyDown={(e) => {
            if (e.key === "Escape") {
              e.stopPropagation();
              setEditing(null);
            }
          }}
        >
          <select aria-label="Column" value={draft.column} onChange={(e) => setDraft({ column: e.target.value })}>
            {columns.map((c) => (
              <option key={c.name} value={c.name}>
                {c.name}
              </option>
            ))}
          </select>
          <select aria-label="Operator" value={draft.op} onChange={(e) => setDraft({ op: e.target.value as FilterOp })}>
            {FILTER_OPS.map((o) => (
              <option key={o.op} value={o.op}>
                {o.label}
              </option>
            ))}
          </select>
          {takesValue(draft.op) && (
            <input
              className="m"
              aria-label="Value"
              placeholder={columns.find((c) => c.name === draft.column)?.type ?? "value"}
              value={draft.value}
              onChange={(e) => setDraft({ value: e.target.value })}
              autoFocus
              spellCheck={false}
            />
          )}
          <button className="btn small primary" type="submit">
            Apply
          </button>
          <button className="btn small" type="button" onClick={() => setEditing(null)}>
            Cancel
          </button>
        </form>
      )}
      <div className="spacer" />
      {meta}
    </div>
  );
}
