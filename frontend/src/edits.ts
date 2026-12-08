// The row edits a table tab holds before they are committed, and the helpers
// the row editor and the pending changes review share.
import { RowChangeKind, type Column, type Row, type RowChange, type StructColumnData, type TableColumn } from "./api";

/** A value as edited: text, or null for NULL. */
export type Value = string | null;

/** One change waiting to be committed. */
export interface PendingChange {
  /** Stable while the change waits; "update:48211", "insert:3". */
  id: string;
  change: RowChange;
  /** "row 48211", or "new row". */
  label: string;
  /** Set for changes made together, which the review shows as one. */
  group?: { id: string; label: string };
}

/** The row's primary key values, or null when one is missing or NULL. */
export function rowKey(columns: Column[], values: Row, keyCols: TableColumn[]): Record<string, string> | null {
  if (keyCols.length === 0) return null;
  const key: Record<string, string> = {};
  for (const k of keyCols) {
    const i = columns.findIndex((c) => c.name === k.name);
    const v = i < 0 ? null : values[i];
    if (v === null || v === undefined) return null;
    key[k.name] = v;
  }
  return key;
}

/** "row 48211", or "row 7, 3" for a key of two columns. */
export function keyLabel(key: Record<string, string>): string {
  return `row ${Object.values(key).join(", ")}`;
}

/** The row as a map of column to value. */
export function rowMap(columns: Column[], values: Row): Record<string, Value> {
  const out: Record<string, Value> = {};
  columns.forEach((c, i) => (out[c.name] = values[i] ?? null));
  return out;
}

export function changeId(kind: RowChangeKind, key: Record<string, string> | null, n = 0): string {
  return key ? `${kind}:${JSON.stringify(key)}` : `${kind}:${n}`;
}

/** How many fields an update sets or an insert gives; 0 for a delete. */
export function fieldCount(c: RowChange): number {
  return c.kind === RowChangeKind.RowDelete ? 0 : Object.keys(c.values ?? {}).length;
}

/** "Update", "Insert" or "Delete". */
export function kindLabel(kind: RowChangeKind): string {
  return kind === RowChangeKind.RowInsert ? "Insert" : kind === RowChangeKind.RowDelete ? "Delete" : "Update";
}

/**
 * Adds a change, replacing the one waiting for the same row. With merge, an
 * update joins the update already waiting for its row: a bulk change to one
 * column keeps the edits made to the others.
 */
export function upsertPending(list: PendingChange[], p: PendingChange, merge = false): PendingChange[] {
  const i = list.findIndex((x) => sameRow(x, p));
  if (i < 0) return [...list, p];
  const old = list[i];
  const both = old.change.kind === RowChangeKind.RowUpdate && p.change.kind === RowChangeKind.RowUpdate;
  const next = list.slice();
  next[i] =
    merge && both
      ? {
          ...p,
          change: {
            ...p.change,
            values: { ...old.change.values, ...p.change.values },
            original: old.change.original,
          },
        }
      : p;
  return next;
}

/** Adds many changes, as upsertPending does one at a time. */
export function upsertAll(list: PendingChange[], ps: PendingChange[], merge = false): PendingChange[] {
  return ps.reduce((acc, p) => upsertPending(acc, p, merge), list);
}

/** A row's values for a copy of it: what the database fills in itself, and the key, left out. */
export function duplicateOf(fields: FieldInfo[], row: Record<string, Value>): Record<string, Value> {
  const out: Record<string, Value> = {};
  for (const f of fields) {
    if (f.readOnly || f.primaryKey || !(f.name in row)) continue;
    out[f.name] = row[f.name];
  }
  return out;
}

const plainIdent = /^[a-z_][a-z0-9_]*$/;

/** A name as SQL, quoted when it needs to be. Reserved words are quoted by the server's preview; this is for summaries. */
export function sqlIdent(name: string): string {
  return plainIdent.test(name) ? name : `"${name.replace(/"/g, '""')}"`;
}

const NUMBER = /^-?(\d+(\.\d*)?|\.\d+)([eE][-+]?\d+)?$/;

/** A value as SQL, for reading: numbers and booleans bare in columns of those types. */
export function sqlLiteral(v: Value | undefined, f?: FieldInfo): string {
  if (v === null || v === undefined) return "NULL";
  if (f?.kind === "number" && NUMBER.test(v)) return v;
  if (f?.kind === "bool" && (v === "true" || v === "false")) return v;
  return `'${v.replace(/'/g, "''")}'`;
}

/** Whether two changes are to the same existing row. */
function sameRow(a: PendingChange, b: PendingChange): boolean {
  if (a.change.kind === RowChangeKind.RowInsert || b.change.kind === RowChangeKind.RowInsert) return a.id === b.id;
  return JSON.stringify(a.change.key) === JSON.stringify(b.change.key);
}

/** What a column is, for the editor: how to edit it and what it allows. */
export interface FieldInfo {
  name: string;
  /** The type as the engine writes it in full: "numeric(12,2)". */
  type: string;
  notNull: boolean;
  primaryKey: boolean;
  /** Set by the database: a generated column, or an identity GENERATED ALWAYS. */
  readOnly: boolean;
  /** The default expression; "" for none. An identity column has one. */
  default: string;
  choices: string[];
  checks: string[];
  references: TableColumn["references"];
  kind: "bool" | "json" | "time" | "number" | "text";
}

const NUMBER_TYPES = /^(smallint|integer|bigint|numeric|real|double precision)\b/;

/** Joins what the grid's columns, the table's columns and its structure say about each column. */
export function fieldInfo(columns: Column[], tableColumns: TableColumn[], structure: StructColumnData[]): FieldInfo[] {
  const tc = new Map(tableColumns.map((c) => [c.name, c]));
  const sc = new Map(structure.map((c) => [c.name, c]));
  return columns.map((col) => {
    const t = tc.get(col.name);
    const s = sc.get(col.name);
    const type = s?.type || col.type;
    const kind: FieldInfo["kind"] =
      type === "boolean"
        ? "bool"
        : type === "json" || type === "jsonb"
          ? "json"
          : /^(timestamp|date|time)\b/.test(type)
            ? "time"
            : NUMBER_TYPES.test(type)
              ? "number"
              : "text";
    return {
      name: col.name,
      type,
      notNull: s?.notNull ?? t?.notNull ?? false,
      primaryKey: t?.primaryKey ?? false,
      readOnly: !!s && (s.generated !== "" || s.identity === "always"),
      default: s ? (s.identity ? `generated ${s.identity} as identity` : tidySql(s.default)) : "",
      choices: s?.choices ?? [],
      checks: s?.checks ?? [],
      references: t?.references ?? null,
      kind,
    };
  });
}

/** An expression as PostgreSQL writes it back, without the casts it adds to literals: 'pending'::text is 'pending'. */
export function tidySql(expr: string): string {
  return expr.replace(/('(?:[^']|'')*')::[a-z ]+(\[\])?/g, "$1").replace(/\((-?[\d.]+)\)::[a-z ]+/g, "$1");
}

const pad = (n: number, w = 2) => String(n).padStart(w, "0");

/** Now, written the way PostgreSQL reads a value of this type. */
export function nowFor(type: string, d = new Date()): string {
  const date = `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
  const time = `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  const off = -d.getTimezoneOffset();
  const zone = `${off >= 0 ? "+" : "-"}${pad(Math.floor(Math.abs(off) / 60))}${off % 60 ? `:${pad(Math.abs(off) % 60)}` : ""}`;
  if (type === "date") return date;
  if (type.startsWith("time with")) return time + zone;
  if (type.startsWith("time")) {
    if (type.startsWith("timestamp with")) return `${date} ${time}${zone}`;
    if (type.startsWith("timestamp")) return `${date} ${time}`;
    return time;
  }
  return `${date} ${time}${zone}`;
}

/** Whether text parses as JSON. */
export function validJson(text: string): boolean {
  try {
    JSON.parse(text);
    return true;
  } catch {
    return false;
  }
}

/** JSON laid out with two-space indents, or the text as it was if it does not parse. */
export function formatJson(text: string): string {
  try {
    return JSON.stringify(JSON.parse(text), null, 2);
  } catch {
    return text;
  }
}

/** "status, total and paid_at" */
export function listWords(words: string[]): string {
  if (words.length <= 1) return words.join("");
  return `${words.slice(0, -1).join(", ")} and ${words[words.length - 1]}`;
}

export const plural = (n: number, word: string) => `${n.toLocaleString("en-US")} ${word}${n === 1 ? "" : "s"}`;
