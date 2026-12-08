// Layout for the schema diagram: table cards in columns, referenced tables
// to the left of the tables that point at them, as in the design.

export const CARD_W = 220;
export const HEADER_H = 30;
export const ROW_H = 20;
const CARD_PAD = 8;
const COL_GAP = 110;
const ROW_GAP = 28;
/** Columns a card lists before "+N more". */
export const MAX_CARD_ROWS = 12;

export interface Box {
  x: number;
  y: number;
  w: number;
  h: number;
}

export interface LayoutEdge {
  /** The table with the foreign key. */
  from: string;
  /** The table it references. */
  to: string;
}

/** A card's height for a table with this many columns. */
export function cardHeight(columns: number): number {
  const rows = columns > MAX_CARD_ROWS ? MAX_CARD_ROWS + 1 : Math.max(1, columns);
  return HEADER_H + rows * ROW_H + CARD_PAD;
}

/**
 * layout places tables, given as name → column count. A table's rank is
 * the length of the longest chain of foreign keys from it, so referenced
 * tables sit left of those that reference them; cycles and self references
 * are cut. Within a rank, tables follow the average position of what they
 * reference, which keeps arrows short. Tables with no foreign key either way
 * go last, in columns no taller than the rest of the diagram.
 */
export function layout(tables: Map<string, number>, edges: LayoutEdge[]): Map<string, Box> {
  const out = new Map<string, Box>();
  const parents = new Map<string, Set<string>>();
  const linked = new Set<string>();
  for (const e of edges) {
    if (e.from === e.to || !tables.has(e.from) || !tables.has(e.to)) continue;
    if (!parents.has(e.from)) parents.set(e.from, new Set());
    parents.get(e.from)!.add(e.to);
    linked.add(e.from).add(e.to);
  }

  const rank = new Map<string, number>();
  const visiting = new Set<string>();
  const rankOf = (t: string): number => {
    const known = rank.get(t);
    if (known !== undefined) return known;
    if (visiting.has(t)) return 0; // a cycle: cut here
    visiting.add(t);
    let r = 0;
    for (const p of parents.get(t) ?? []) r = Math.max(r, rankOf(p) + 1);
    visiting.delete(t);
    rank.set(t, r);
    return r;
  };

  const names = [...tables.keys()].sort();
  const columns: string[][] = [];
  for (const t of names) {
    if (!linked.has(t)) continue;
    const r = rankOf(t);
    (columns[r] ??= []).push(t);
  }

  // Referenced more often first in the leftmost column; later columns by
  // where their parents are.
  const incoming = new Map<string, number>();
  for (const ps of parents.values()) for (const p of ps) incoming.set(p, (incoming.get(p) ?? 0) + 1);
  const centre = new Map<string, number>();
  let height = 0;
  columns.forEach((col, r) => {
    if (r === 0) {
      col.sort((a, b) => (incoming.get(b) ?? 0) - (incoming.get(a) ?? 0) || a.localeCompare(b));
    } else {
      const key = (t: string) => {
        const ys = [...(parents.get(t) ?? [])].map((p) => centre.get(p)).filter((y): y is number => y !== undefined);
        return ys.length ? ys.reduce((a, b) => a + b, 0) / ys.length : Infinity;
      };
      col.sort((a, b) => key(a) - key(b) || a.localeCompare(b));
    }
    let y = 0;
    for (const t of col) {
      const h = cardHeight(tables.get(t)!);
      out.set(t, { x: r * (CARD_W + COL_GAP), y, w: CARD_W, h });
      centre.set(t, y + h / 2);
      y += h + ROW_GAP;
    }
    height = Math.max(height, y - ROW_GAP);
  });

  // Unlinked tables wrap into columns after the linked ones, about as tall
  // as the rest of the diagram, or tall enough to make a squarish block.
  let stacked = 0;
  for (const t of names) if (!linked.has(t)) stacked += cardHeight(tables.get(t)!) + ROW_GAP;
  const limit = Math.max(height, 600, Math.sqrt(stacked * (CARD_W + COL_GAP / 2)));
  let x = columns.length * (CARD_W + COL_GAP);
  let y = 0;
  for (const t of names) {
    if (linked.has(t)) continue;
    const h = cardHeight(tables.get(t)!);
    if (y > 0 && y + h > limit) {
      x += CARD_W + COL_GAP / 2;
      y = 0;
    }
    out.set(t, { x, y, w: CARD_W, h });
    y += h + ROW_GAP;
  }
  return out;
}

/** The y of a card's row, or of its header when the row is not shown. */
export function rowY(box: Box, row: number): number {
  if (row < 0 || row >= MAX_CARD_ROWS) return box.y + HEADER_H / 2;
  return box.y + HEADER_H + row * ROW_H + ROW_H / 2;
}

/**
 * edgePath draws an arrow from a foreign key's row in one card to the
 * referenced row in another: a curve between facing sides, or a loop out
 * of the right side when the cards share a column.
 */
export function edgePath(from: Box, fromRow: number, to: Box, toRow: number): string {
  const y1 = rowY(from, fromRow);
  const y2 = rowY(to, toRow);
  if (from.x + from.w < to.x) {
    const x1 = from.x + from.w;
    const x2 = to.x;
    const dx = Math.max(40, (x2 - x1) / 2);
    return `M ${x1} ${y1} C ${x1 + dx} ${y1}, ${x2 - dx} ${y2}, ${x2} ${y2}`;
  }
  if (to.x + to.w < from.x) {
    const x1 = from.x;
    const x2 = to.x + to.w;
    const dx = Math.max(40, (x1 - x2) / 2);
    return `M ${x1} ${y1} C ${x1 - dx} ${y1}, ${x2 + dx} ${y2}, ${x2} ${y2}`;
  }
  const x = Math.max(from.x + from.w, to.x + to.w);
  const bulge = 36 + Math.min(80, Math.abs(y2 - y1) / 6);
  return `M ${from.x + from.w} ${y1} C ${x + bulge} ${y1}, ${x + bulge} ${y2}, ${to.x + to.w} ${y2}`;
}
