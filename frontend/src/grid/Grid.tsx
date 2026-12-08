import { useEffect, useLayoutEffect, useMemo, useReducer, useRef, useState } from "react";
import type { Column, Row } from "../api";
import type { RowCache } from "./rowCache";
import { rowHeight, useSettings } from "../settings";
import { loadLayout, ResizeHandle, saveLayout } from "../resize";

export const ROW_HEIGHT = 31;
const HEADER_HEIGHT = 34;
const OVERSCAN_ROWS = 8;
const OVERSCAN_COLS = 2;
const MAX_CELL_CHARS = 300;
/**
 * Browsers cap an element's height near 33.5 million pixels (WebKit and
 * Chromium) or 17.9 million (Firefox). Beyond MAX_SCROLL_PX the scrollbar is
 * scaled, so any row count fits.
 */
const MAX_SCROLL_PX = 15_000_000;

/** How a click picks a row: alone, added to or taken from the selection, or a range to it. */
export type SelectHow = "toggle" | "range";

export interface GridProps {
  columns: Column[];
  rowCount: number;
  cache: RowCache;
  /** Called once, on the first frame that shows real rows. */
  onFirstRows?: () => void;
  scrollerRef?: React.RefObject<HTMLDivElement | null>;
  /** The highlighted row, or null. */
  selectedRow?: number | null;
  /** Called when a row is clicked, or moved to with the arrow keys. */
  onSelectRow?: (index: number, how?: SelectHow) => void;
  /** Rows picked together for a bulk change, shown as selected. */
  selection?: Set<number>;
  /** The pending edit to a row, to mark it: "update" or "delete". */
  markOf?: (row: Row) => string | undefined;
  /** How the rows are sorted, shown on the headers. */
  sort?: { column: string; desc: boolean }[];
  /** Called when a header is clicked, with Shift to add to the sort. Headers are plain without it. */
  onSortColumn?: (column: string, add: boolean) => void;
  /** The focused column in the selected row, or null. */
  selectedCol?: number | null;
  /** Called when a cell is clicked, or the focus moved with the left and right arrows. */
  onSelectCol?: (col: number) => void;
  /** Called with Space on the focused cell, or a double-click, to open its viewer. */
  onOpenCell?: (row: number, col: number) => void;
  /** Where dragged column widths and row height are kept; without it they last until the grid goes. */
  layoutKey?: string;
  /** Keep them across launches, as for a table; a query's last for this run. */
  persistLayout?: boolean;
}

/** Column widths and row height the user dragged. */
interface GridLayout {
  widths: Record<string, number>;
  rowHeight?: number;
}

const MIN_COL = 48;
const MAX_COL = 1200;
/** Rows grow to at most this many times their height for the density. */
const MAX_ROW_FACTOR = 6;
/** The line height of wrapped text in a taller row. */
const LINE_PX = 18;

interface Viewport {
  top: number;
  left: number;
  width: number;
  height: number;
}

/**
 * Grid is a virtualized, read-only result grid. Only the visible rows and
 * columns are in the DOM, and rows come from a bounded RowCache.
 */
export function Grid({
  columns,
  rowCount,
  cache,
  onFirstRows,
  scrollerRef,
  selectedRow,
  onSelectRow,
  selection,
  markOf,
  sort,
  onSortColumn,
  selectedCol,
  onSelectCol,
  onOpenCell,
  layoutKey,
  persistLayout = false,
}: GridProps) {
  const { density, nullText } = useSettings();
  const baseRowH = rowHeight(density);
  const [layout, setLayout] = useState<GridLayout>(
    () => (layoutKey && loadLayout<GridLayout>(layoutKey, persistLayout)) || { widths: {} },
  );
  const updateLayout = (f: (l: GridLayout) => GridLayout) =>
    setLayout((l) => {
      const next = f(l);
      if (layoutKey) {
        const empty = Object.keys(next.widths).length === 0 && next.rowHeight === undefined;
        saveLayout(layoutKey, empty ? undefined : next, persistLayout);
      }
      return next;
    });
  const maxRowH = baseRowH * MAX_ROW_FACTOR;
  const rowH = Math.min(maxRowH, Math.max(baseRowH, layout.rowHeight ?? baseRowH));
  // Taller rows wrap their text over as many lines as fit.
  const lines = Math.max(1, Math.floor((rowH - 10) / LINE_PX));
  const ownRef = useRef<HTMLDivElement>(null);
  const ref = scrollerRef ?? ownRef;
  const [vp, setVp] = useState<Viewport>({ top: 0, left: 0, width: 0, height: 0 });
  const [, rerender] = useReducer((n: number) => n + 1, 0);
  const frame = useRef(0);
  const firstRowsSent = useRef(false);

  // Re-render when a block arrives.
  useEffect(() => cache.onChange(rerender), [cache]);

  // Track size and scroll, at most once per animation frame.
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const read = () =>
      setVp({ top: el.scrollTop, left: el.scrollLeft, width: el.clientWidth, height: el.clientHeight });
    const onScroll = () => {
      if (frame.current) return;
      frame.current = requestAnimationFrame(() => {
        frame.current = 0;
        read();
      });
    };
    read();
    const ro = new ResizeObserver(read);
    ro.observe(el);
    el.addEventListener("scroll", onScroll, { passive: true });
    return () => {
      ro.disconnect();
      el.removeEventListener("scroll", onScroll);
      cancelAnimationFrame(frame.current);
      frame.current = 0;
    };
  }, [ref]);

  const gutter = 0;
  const autoWidths = useColumnWidths(columns, cache, rowCount);
  const widths = useMemo(
    () => autoWidths.map((w, i) => layout.widths[columns[i]?.name] ?? w),
    [autoWidths, layout.widths, columns],
  );
  const setWidth = (name: string, w: number) => updateLayout((l) => ({ ...l, widths: { ...l.widths, [name]: w } }));
  // A double-click fits the column to its header and the rows read so far.
  const fitWidth = (c: number) => {
    let chars = 0;
    const sample = Math.min(rowCount, 500);
    for (let r = 0; r < sample; r++) {
      const v = cache.get(r)?.[c];
      if (v !== undefined) chars = Math.max(chars, v === null ? nullText.length : Math.min(v.length, MAX_CELL_CHARS));
    }
    setWidth(columns[c].name, Math.min(MAX_COL, Math.max(headerWidth(columns[c]), Math.ceil(chars * CHAR_PX) + 26)));
  };
  const rowHandle = {
    size: rowH,
    min: baseRowH,
    max: maxRowH,
    onSize: (h: number) => updateLayout((l) => ({ ...l, rowHeight: h })),
    onReset: () => updateLayout((l) => ({ ...l, rowHeight: undefined })),
  };
  const offsets = useMemo(() => {
    const o = [0];
    for (const w of widths) o.push(o[o.length - 1] + w);
    return o;
  }, [widths]);
  const totalWidth = gutter + offsets[offsets.length - 1];

  const { virtualHeight, firstVisible, frac } = verticalWindow(vp.top, vp.height, rowCount, rowH);
  const visibleCount = Math.ceil(Math.max(0, vp.height - HEADER_HEIGHT) / rowH) + 1;
  const start = Math.max(0, firstVisible - OVERSCAN_ROWS);
  const end = Math.min(rowCount, firstVisible + visibleCount + OVERSCAN_ROWS);
  const blockTop = vp.top - frac - (firstVisible - start) * rowH;

  // Visible columns.
  let c0 = 0;
  while (c0 < widths.length && gutter + offsets[c0 + 1] < vp.left) c0++;
  let c1 = c0;
  while (c1 < widths.length && gutter + offsets[c1] < vp.left + vp.width) c1++;
  c0 = Math.max(0, c0 - OVERSCAN_COLS);
  c1 = Math.min(widths.length, c1 + OVERSCAN_COLS);

  useEffect(() => {
    if (rowCount > 0) cache.request(start, end, rowCount);
  });

  const rows: React.ReactNode[] = [];
  for (let i = start; i < end; i++) {
    const row = cache.get(i);
    rows.push(
      <GridRow
        key={i % 256}
        index={i}
        row={row}
        top={(i - start) * rowH}
        height={rowH}
        nullText={nullText}
        width={totalWidth}
        gutter={gutter}
        c0={c0}
        c1={c1}
        offsets={offsets}
        widths={widths}
        selected={i === selectedRow || !!selection?.has(i)}
        focusCol={i === selectedRow ? (selectedCol ?? null) : null}
        mark={markOf && row ? markOf(row) : undefined}
        onSelect={onSelectRow}
        onSelectCol={onSelectCol}
        onOpenCell={onOpenCell}
        rowHandle={rowHandle}
      />,
    );
  }

  const showsRows = rowCount > 0 && cache.get(firstVisible) !== undefined;
  useLayoutEffect(() => {
    if (showsRows && !firstRowsSent.current && onFirstRows) {
      firstRowsSent.current = true;
      requestAnimationFrame(() => onFirstRows());
    }
  });

  const header: React.ReactNode[] = [];
  for (let c = c0; c < c1; c++) {
    const name = columns[c].name;
    const at = sort?.findIndex((k) => k.column === name) ?? -1;
    const key = at >= 0 ? sort![at] : null;
    header.push(
      <div
        key={c}
        role="columnheader"
        aria-colindex={c + 1}
        aria-sort={key && at === 0 ? (key.desc ? "descending" : "ascending") : undefined}
        className={`grid-hcell${onSortColumn ? " sortable" : ""}${key ? " sorted" : ""}`}
        style={{ left: gutter + offsets[c], width: widths[c] }}
        title={
          onSortColumn
            ? `${name} (${columns[c].type}). Click to sort; Shift-click adds a sort.`
            : `${name} (${columns[c].type})`
        }
        onClick={onSortColumn ? (e) => onSortColumn(name, e.shiftKey) : undefined}
      >
        <span className="grid-hname">{name}</span>
        <span className="grid-htype">{columns[c].type}</span>
        {key && (
          <span className="grid-hsort" aria-hidden="true">
            {key.desc ? "↓" : "↑"}
            {sort!.length > 1 ? at + 1 : ""}
          </span>
        )}
        <ResizeHandle
          edge="right"
          className="grid-col-resize"
          label={`Width of ${name}`}
          size={widths[c]}
          min={MIN_COL}
          max={MAX_COL}
          onSize={(w) => setWidth(name, w)}
          onReset={() => fitWidth(c)}
          noTab
        />
      </div>,
    );
  }

  // Arrow keys move the selection and keep it on screen; Space opens the focused cell.
  function onKeyDown(e: React.KeyboardEvent) {
    if (e.key === " " && onOpenCell && selectedRow != null && selectedCol != null) {
      e.preventDefault();
      onOpenCell(selectedRow, selectedCol);
      return;
    }
    if ((e.key === "ArrowLeft" || e.key === "ArrowRight") && onSelectCol && selectedRow != null) {
      e.preventDefault();
      const from = selectedCol ?? (e.key === "ArrowRight" ? -1 : columns.length);
      const next = Math.min(columns.length - 1, Math.max(0, from + (e.key === "ArrowRight" ? 1 : -1)));
      onSelectCol(next);
      const el = ref.current;
      if (el) {
        const left = gutter + offsets[next];
        const right = left + widths[next];
        if (left < el.scrollLeft) el.scrollLeft = left;
        else if (right > el.scrollLeft + el.clientWidth) el.scrollLeft = right - el.clientWidth;
      }
      return;
    }
    if (!onSelectRow || rowCount === 0 || (e.key !== "ArrowDown" && e.key !== "ArrowUp")) return;
    e.preventDefault();
    const from = selectedRow ?? (e.key === "ArrowDown" ? firstVisible - 1 : firstVisible + 1);
    const next = Math.min(rowCount - 1, Math.max(0, from + (e.key === "ArrowDown" ? 1 : -1)));
    onSelectRow(next, e.shiftKey ? "range" : undefined);
    const el = ref.current;
    if (el) {
      const top = scrollTopForRow(next, el.scrollTop, el.clientHeight, rowCount, rowH);
      if (top !== el.scrollTop) el.scrollTop = top;
    }
  }

  return (
    <div
      className={`grid-scroller${lines > 1 ? " wrapped" : ""}`}
      style={lines > 1 ? ({ "--grid-lines": lines } as React.CSSProperties) : undefined}
      ref={ref}
      tabIndex={0}
      role="grid"
      aria-rowcount={rowCount + 1}
      aria-colcount={columns.length}
      onKeyDown={onKeyDown}
    >
      <div className="grid-content" style={{ height: HEADER_HEIGHT + virtualHeight, width: totalWidth }}>
        <div className="grid-header" role="row" aria-rowindex={1} style={{ height: HEADER_HEIGHT, width: totalWidth }}>
          {header}
        </div>
        <div
          className="grid-block"
          style={{ transform: `translateY(${HEADER_HEIGHT + blockTop}px)`, width: totalWidth }}
        >
          {rows}
        </div>
      </div>
    </div>
  );
}

/**
 * verticalWindow maps a scroll offset to the rows on screen. When the content
 * is taller than the browser allows, the scroll range is scaled to it.
 */
export function verticalWindow(scrollTop: number, clientHeight: number, rowCount: number, rowH = ROW_HEIGHT) {
  const contentHeight = rowCount * rowH;
  const virtualHeight = Math.min(contentHeight, MAX_SCROLL_PX);
  const bodyHeight = Math.max(0, clientHeight - HEADER_HEIGHT);
  const maxScroll = Math.max(0, virtualHeight - bodyHeight);
  const contentMax = Math.max(0, contentHeight - bodyHeight);
  const pos = maxScroll > 0 ? (Math.min(Math.max(scrollTop, 0), maxScroll) / maxScroll) * contentMax : 0;
  const firstVisible = Math.floor(pos / rowH);
  const lastVisible = Math.min(rowCount, Math.ceil((pos + bodyHeight) / rowH));
  return { virtualHeight, firstVisible, lastVisible, frac: pos - firstVisible * rowH };
}

/**
 * scrollTopForRow returns the scroll offset that brings a row fully on
 * screen, moving as little as possible: scrollTop itself if it already is.
 */
export function scrollTopForRow(
  index: number,
  scrollTop: number,
  clientHeight: number,
  rowCount: number,
  rowH = ROW_HEIGHT,
): number {
  const contentHeight = rowCount * rowH;
  const virtualHeight = Math.min(contentHeight, MAX_SCROLL_PX);
  const bodyHeight = Math.max(0, clientHeight - HEADER_HEIGHT);
  const maxScroll = Math.max(0, virtualHeight - bodyHeight);
  const contentMax = Math.max(0, contentHeight - bodyHeight);
  if (maxScroll === 0) return scrollTop;
  const pos = (Math.min(Math.max(scrollTop, 0), maxScroll) / maxScroll) * contentMax;
  const rowTop = index * rowH;
  let want = pos;
  if (rowTop < pos) want = rowTop;
  else if (rowTop + rowH > pos + bodyHeight) want = rowTop + rowH - bodyHeight;
  if (want === pos) return scrollTop;
  // Content positions map back to scroll offsets through the same scale.
  return Math.round((Math.min(want, contentMax) / contentMax) * maxScroll);
}

interface GridRowProps {
  index: number;
  row: Row | undefined;
  top: number;
  width: number;
  gutter: number;
  c0: number;
  c1: number;
  offsets: number[];
  widths: number[];
  selected: boolean;
  height: number;
  nullText: string;
  focusCol: number | null;
  mark?: string;
  onSelect?: (index: number, how?: SelectHow) => void;
  onSelectCol?: (col: number) => void;
  onOpenCell?: (row: number, col: number) => void;
  /** The handle on the row's lower edge that sets every row's height. */
  rowHandle?: { size: number; min: number; max: number; onSize: (h: number) => void; onReset: () => void };
}

/** The column of the cell an event happened in, or -1. */
function cellCol(e: React.MouseEvent): number {
  const at = (e.target as HTMLElement).closest("[aria-colindex]")?.getAttribute("aria-colindex");
  return at ? Number(at) - 1 : -1;
}

function GridRow({
  index,
  row,
  top,
  width,
  gutter,
  c0,
  c1,
  offsets,
  widths,
  selected,
  height,
  nullText,
  focusCol,
  mark,
  onSelect,
  onSelectCol,
  onOpenCell,
  rowHandle,
}: GridRowProps) {
  const cells: React.ReactNode[] = [];
  for (let c = c0; c < c1; c++) {
    const v = row?.[c];
    const right = row !== undefined && v !== null && v !== undefined && NUMERIC.test(v);
    cells.push(
      <div
        key={c}
        role="gridcell"
        aria-colindex={c + 1}
        className={`grid-cell${v === null ? " grid-null" : ""}${c === focusCol ? " focused" : ""}`}
        style={{ left: gutter + offsets[c], width: widths[c], justifyContent: right ? "flex-end" : undefined }}
      >
        {row === undefined ? (
          <span className="grid-skeleton" />
        ) : (
          <span>{v === null ? nullText : v!.length > MAX_CELL_CHARS ? v!.slice(0, MAX_CELL_CHARS) + "…" : v}</span>
        )}
      </div>,
    );
  }
  return (
    <div
      className={`grid-row${selected ? " selected" : ""}${mark ? ` pending-${mark}` : ""}`}
      role="row"
      style={{ top, width, height }}
      aria-rowindex={index + 2}
      aria-selected={onSelect ? selected : undefined}
      onClick={
        onSelect &&
        ((e) => {
          if (e.shiftKey) window.getSelection()?.removeAllRanges();
          const col = cellCol(e);
          if (col >= 0 && !e.shiftKey && !e.metaKey && !e.ctrlKey) onSelectCol?.(col);
          onSelect(index, e.shiftKey ? "range" : e.metaKey || e.ctrlKey ? "toggle" : undefined);
        })
      }
      onDoubleClick={
        onOpenCell &&
        ((e) => {
          const col = cellCol(e);
          if (col < 0 || row === undefined) return;
          window.getSelection()?.removeAllRanges();
          onOpenCell(index, col);
        })
      }
    >
      {cells}
      {rowHandle && <ResizeHandle edge="bottom" className="grid-row-resize" label="Row height" {...rowHandle} noTab />}
    </div>
  );
}

/** Numbers are right-aligned, as in the design. */
const NUMERIC = /^-?\d+(\.\d+)?$/;

const CHAR_PX = 7.3;

/** Widths from the header and the first rows, fixed once those rows arrive. */
function useColumnWidths(columns: Column[], cache: RowCache, rowCount: number): number[] {
  const [widths, setWidths] = useState<number[]>(() => columns.map((c) => headerWidth(c)));
  const settled = useRef(false);
  useEffect(() => {
    settled.current = false;
    setWidths(columns.map((c) => headerWidth(c)));
  }, [columns]);
  useEffect(() => {
    const check = () => {
      if (settled.current || cache.get(0) === undefined) return;
      settled.current = true;
      const sample = Math.min(rowCount, 100);
      setWidths(
        columns.map((c, i) => {
          let chars = 0;
          for (let r = 0; r < sample; r++) {
            const v = cache.get(r)?.[i];
            chars = Math.max(chars, v == null ? 4 : Math.min(v.length, 60));
          }
          return Math.max(headerWidth(c), Math.min(420, Math.ceil(chars * CHAR_PX) + 26));
        }),
      );
    };
    check();
    return cache.onChange(check);
  }, [cache, columns, rowCount]);
  return widths;
}

function headerWidth(c: Column): number {
  return Math.max(80, Math.ceil((c.name.length + c.type.length + 1) * CHAR_PX) + 42);
}
