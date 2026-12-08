import { useEffect, useRef, useState } from "react";
import { api, FilterOp, type Column, type DbObject, type Filter, type Reference } from "./api";
import type { PickedRow } from "./RowDetails";

/** Counts stop here; more reads as "1,000+". */
export const REF_COUNT_MAX = 1000;

/** A table whose foreign key points at the picked row, and the filters that find its rows. */
export interface RefLink {
  ref: Reference;
  filters: Filter[];
  /** undefined while counting or when no count came back; -1 when it timed out or failed. */
  count?: number;
}

/**
 * refLinks pairs each reference with the picked row's key values. A key
 * with a NULL, or a column missing from the result, has no rows pointing at
 * it and is left out.
 */
export function refLinks(refs: Reference[], columns: Column[], values: (string | null)[]): RefLink[] {
  const links: RefLink[] = [];
  for (const ref of refs) {
    const cols = ref.columns ?? [];
    const refCols = ref.refColumns ?? [];
    if (cols.length === 0 || cols.length !== refCols.length) continue;
    const filters: Filter[] = [];
    for (let i = 0; i < cols.length; i++) {
      const at = columns.findIndex((c) => c.name === refCols[i]);
      const v = at < 0 ? null : values[at];
      if (v === null || v === undefined) break;
      filters.push({ column: cols[i], op: FilterOp.OpEq, value: v, or: false });
    }
    if (filters.length === cols.length) links.push({ ref, filters });
  }
  return links;
}

/** "3 rows", "1 row", "1,000+ rows", or "" when unknown. */
export function countText(count: number | undefined): string {
  if (count === undefined || count < 0) return "";
  if (count > REF_COUNT_MAX) return `${REF_COUNT_MAX.toLocaleString("en-US")}+ rows`;
  return count === 1 ? "1 row" : `${count.toLocaleString("en-US")} rows`;
}

/**
 * useReferencedBy finds the rows in other tables that point at the picked
 * row: null until known, then the links, counted once the counts arrive.
 * References are read once per table; picking waits a moment, so holding
 * an arrow key does not count for every row passed.
 */
export function useReferencedBy(
  sessionId: string,
  table: DbObject | null,
  columns: Column[],
  picked: PickedRow | null,
  reloadKey: number,
): RefLink[] | null {
  const [links, setLinks] = useState<RefLink[] | null>(null);
  const cache = useRef(new Map<string, Reference[]>());
  useEffect(() => cache.current.clear(), [reloadKey]);
  // Progress events may bring a new columns array for the same columns.
  const columnsRef = useRef(columns);
  columnsRef.current = columns;
  const columnNames = columns.map((c) => c.name).join("\u0000");

  useEffect(() => {
    setLinks(null);
    if (!table || !picked) return;
    let live = true;
    const timer = setTimeout(async () => {
      try {
        let refs = cache.current.get(table.ref);
        if (!refs) {
          refs = await api.references(sessionId, table);
          cache.current.set(table.ref, refs);
        }
        const found = refLinks(refs, columnsRef.current, picked.values);
        if (!live) return;
        setLinks(found);
        if (found.length === 0) return;
        const counts = await api.countRows(
          sessionId,
          found.map((l) => ({
            schema: l.ref.schema,
            name: l.ref.table,
            filters: l.filters,
            orderBy: [],
            sort: [],
            columns: [],
            limit: 1,
          })),
          REF_COUNT_MAX,
        );
        if (live) setLinks(found.map((l, i) => ({ ...l, count: counts[i] })));
      } catch {
        // Busy or failed: the section stays as it is, without counts.
        if (live) setLinks((l) => l ?? []);
      }
    }, 200);
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [sessionId, table, columnNames, picked]);

  return links;
}
