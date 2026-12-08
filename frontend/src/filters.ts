import { FilterOp, type Filter } from "./api";

/** The operators offered, in menu order: how a chip shows them, and the words the builder uses. */
export const FILTER_OPS: { op: FilterOp; label: string; word: string }[] = [
  { op: FilterOp.OpEq, label: "=", word: "is" },
  { op: FilterOp.OpNe, label: "≠", word: "is not" },
  { op: FilterOp.OpLt, label: "<", word: "less than" },
  { op: FilterOp.OpLe, label: "≤", word: "at most" },
  { op: FilterOp.OpGt, label: ">", word: "greater than" },
  { op: FilterOp.OpGe, label: "≥", word: "at least" },
  { op: FilterOp.OpContains, label: "contains", word: "contains" },
  { op: FilterOp.OpInLast, label: "in the last", word: "in the last" },
  { op: FilterOp.OpIsNull, label: "is null", word: "is empty (NULL)" },
  { op: FilterOp.OpNotNull, label: "is not null", word: "is not empty" },
];

/** Whether a column type holds times, for "in the last". */
export function isTimeType(type: string): boolean {
  return /^(timestamp|date|time)/.test(type);
}

/** The operators that make sense for a column of this type. */
export function opsFor(type: string) {
  return FILTER_OPS.filter((o) => o.op !== FilterOp.OpInLast || isTimeType(type));
}

export function takesValue(op: FilterOp): boolean {
  return op !== FilterOp.OpIsNull && op !== FilterOp.OpNotNull;
}

/** A filter as a chip shows it, as in the design: status = 'paid', total ≥ 10. */
export function filterText(f: Filter): string {
  const label = FILTER_OPS.find((o) => o.op === f.op)?.label ?? f.op;
  if (!takesValue(f.op)) return `${f.column} ${label}`;
  if (f.op === FilterOp.OpInLast) return `${f.column} in the last ${f.value}`;
  return `${f.column} ${label} ${literal(f.value)}`;
}

/** A new filter on a column. */
export function newFilter(column: string, or = false): Filter {
  return { column, op: FilterOp.OpEq, value: "", or };
}

/** Numbers and booleans bare, anything else in single quotes. */
function literal(v: string): string {
  if (/^-?\d+(\.\d+)?$/.test(v) || v === "true" || v === "false") return v;
  return `'${v.replace(/'/g, "''")}'`;
}
