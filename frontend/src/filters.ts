import { FilterOp, type Filter } from "./api";

/** The operators offered, in menu order, with how a chip shows them. */
export const FILTER_OPS: { op: FilterOp; label: string }[] = [
  { op: FilterOp.OpEq, label: "=" },
  { op: FilterOp.OpNe, label: "≠" },
  { op: FilterOp.OpLt, label: "<" },
  { op: FilterOp.OpLe, label: "≤" },
  { op: FilterOp.OpGt, label: ">" },
  { op: FilterOp.OpGe, label: "≥" },
  { op: FilterOp.OpContains, label: "contains" },
  { op: FilterOp.OpIsNull, label: "is null" },
  { op: FilterOp.OpNotNull, label: "is not null" },
];

export function takesValue(op: FilterOp): boolean {
  return op !== FilterOp.OpIsNull && op !== FilterOp.OpNotNull;
}

/** A filter as a chip shows it, as in the design: status = 'paid', total ≥ 10. */
export function filterText(f: Filter): string {
  const label = FILTER_OPS.find((o) => o.op === f.op)?.label ?? f.op;
  if (!takesValue(f.op)) return `${f.column} ${label}`;
  return `${f.column} ${label} ${literal(f.value)}`;
}

/** Numbers and booleans bare, anything else in single quotes. */
function literal(v: string): string {
  if (/^-?\d+(\.\d+)?$/.test(v) || v === "true" || v === "false") return v;
  return `'${v.replace(/'/g, "''")}'`;
}
