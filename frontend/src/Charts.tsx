import { useLayoutEffect, useRef, useState } from "react";

/**
 * Charts for board tiles and Ask Rida. One series is drawn in the accent
 * color; several take the categorical slots in a fixed order, with a
 * legend, and lines are labeled at their end when there are four or fewer.
 * Grid and axes are hairlines; hover shows every series at a point.
 */

export type Point = { label: string; value: number };

/** Rows read as labels and one or more series of values, null where a row has none. */
export type Series = { name: string; values: (number | null)[] };
export type ChartData = { labels: string[]; series: Series[] };

/** Series drawn at most; the categorical palette has eight slots. */
export const MAX_SERIES = 8;

const numberFormat = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 });
const wholeFormat = new Intl.NumberFormat(undefined, { maximumFractionDigits: 0 });
const compactFormat = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });

/** A value as shown: in full under a million, compact above, without cents from 10,000. */
export function formatNumber(v: number, prefix = "", suffix = ""): string {
  const a = Math.abs(v);
  const s = a >= 1e6 ? compactFormat.format(v) : a >= 1e4 ? wholeFormat.format(v) : numberFormat.format(v);
  return v < 0 && prefix ? `−${prefix}${s.slice(1)}${suffix}` : `${prefix}${s}${suffix}`;
}

/** Axis ticks: in full under 10,000, compact on an axis that reaches it. */
function formatTick(v: number, max: number): string {
  return Math.abs(max) >= 10000 ? compactFormat.format(v) : numberFormat.format(v);
}

/** A value read from a cell, or null when it is not a number. */
export function toNumber(v: string | null | undefined): number | null {
  if (v == null) return null;
  const t = v.trim();
  if (t === "" || !/^[-+]?(\d+\.?\d*|\.\d+)([eE][-+]?\d+)?$/.test(t)) return null;
  const n = Number(t);
  return Number.isFinite(n) ? n : null;
}

const isoDate = /^(\d{4})-(\d{2})-(\d{2})(?:[ T](\d{2}):(\d{2}))?/;

/** Whether a cell looks like a date or a timestamp. */
export function looksLikeDate(v: string | null | undefined): boolean {
  return v != null && isoDate.test(v);
}

/** A date label shortened for an axis: "9 Nov", or "9 Nov 14:00" with a time. */
export function shortDate(v: string): string {
  const m = isoDate.exec(v);
  if (!m) return v;
  const d = new Date(Number(m[1]), Number(m[2]) - 1, Number(m[3]));
  const day = d.toLocaleDateString(undefined, { day: "numeric", month: "short" });
  return m[4] && (m[4] !== "00" || m[5] !== "00") ? `${day} ${m[4]}:${m[5]}` : day;
}

/** How rows are best shown. */
export type Shape = "number" | "line" | "bars" | "list" | "table";

/**
 * shapeOf picks how to show rows from their shape: one value as a number
 * (with a second column as the value before), series over dates as lines,
 * series over a few labels as bars (one series with long labels as a
 * ranked list), and anything else as a table.
 */
export function shapeOf(columns: string[], rows: (string | null)[][]): Shape {
  if (rows.length === 0) return "table";
  if (rows.length === 1 && columns.length <= 2 && toNumber(rows[0][0]) !== null) return "number";
  const d = chartData(columns, rows);
  if (!d) return "table";
  if (d.labels.length >= 2 && rows.every((r) => looksLikeDate(r[0]))) return "line";
  if (d.labels.length <= 12) {
    if (d.series.length > 1) return "bars";
    return d.labels.every((l) => l.length <= 14) ? "bars" : "list";
  }
  return "table";
}

/** Whether every value in a column is a number or NULL, and one at least is a number. */
function numericColumn(rows: (string | null)[][], c: number): boolean {
  let any = false;
  for (const r of rows) {
    const v = r[c];
    if (v == null) continue;
    if (toNumber(v) === null) return false;
    any = true;
  }
  return any;
}

const axisLabel = (v: string | null) => (v == null ? "NULL" : looksLikeDate(v) ? shortDate(v) : v);

/**
 * chartData reads rows as a chart, or returns null when they are not one.
 * Two layouts are understood: a label then one or more number columns, a
 * series each (day, started, completed); or a label, a category and a
 * number (day, status, count), a series for each category. Past eight
 * categories the smallest are summed as Other.
 */
export function chartData(columns: string[], rows: (string | null)[][]): ChartData | null {
  if (columns.length < 2 || rows.length === 0) return null;
  const valueCols = columns.map((_, i) => i).slice(1);
  if (valueCols.every((c) => numericColumn(rows, c))) {
    if (valueCols.length > MAX_SERIES) return null;
    return {
      labels: rows.map((r) => axisLabel(r[0])),
      series: valueCols.map((c) => ({ name: columns[c], values: rows.map((r) => toNumber(r[c])) })),
    };
  }
  // Long form: label, category, value, with labels repeating.
  if (columns.length !== 3 || numericColumn(rows, 1) || !numericColumn(rows, 2)) return null;
  const labels: string[] = [];
  const at = new Map<string, number>();
  for (const r of rows) {
    const l = r[0] ?? "NULL";
    if (!at.has(l)) {
      at.set(l, labels.length);
      labels.push(l);
    }
  }
  if (labels.length === rows.length) return null;
  const byCat = new Map<string, (number | null)[]>();
  for (const r of rows) {
    const cat = r[1] ?? "NULL";
    let vals = byCat.get(cat);
    if (!vals) byCat.set(cat, (vals = labels.map(() => null)));
    const v = toNumber(r[2]);
    const i = at.get(r[0] ?? "NULL")!;
    if (v !== null) vals[i] = (vals[i] ?? 0) + v;
  }
  let series = [...byCat].map(([name, values]) => ({ name, values }));
  if (series.length > MAX_SERIES) {
    const total = (s: Series) => s.values.reduce<number>((n, v) => n + Math.abs(v ?? 0), 0);
    const ranked = [...series].sort((a, b) => total(b) - total(a));
    const kept = new Set(ranked.slice(0, MAX_SERIES - 1));
    const other: Series = { name: "Other", values: labels.map(() => null) };
    for (const s of series) {
      if (kept.has(s)) continue;
      s.values.forEach((v, i) => {
        if (v !== null) other.values[i] = (other.values[i] ?? 0) + v;
      });
    }
    // Kept series stay in the order they first appeared; Other goes last.
    series = [...series.filter((s) => kept.has(s)), other];
  }
  return { labels: labels.map((l) => axisLabel(l)), series };
}

/** The first n labels of a chart, with their values. */
export function firstLabels(d: ChartData, n: number): ChartData {
  if (d.labels.length <= n) return d;
  return { labels: d.labels.slice(0, n), series: d.series.map((s) => ({ ...s, values: s.values.slice(0, n) })) };
}

/** One series as points, leaving out labels without a value. */
export function pointsOf(d: ChartData, s = 0): Point[] {
  const out: Point[] = [];
  d.series[s]?.values.forEach((v, i) => v !== null && out.push({ label: d.labels[i], value: v }));
  return out;
}

/** A series' color: the accent alone, else its categorical slot. */
export function seriesColor(d: ChartData, i: number): string {
  return d.series.length === 1 ? "var(--accent)" : `var(--series-${(i % MAX_SERIES) + 1})`;
}

/** Above a chart of several series: a swatch and name for each. */
function Legend({ data, line }: { data: ChartData; line?: boolean }) {
  if (data.series.length < 2) return null;
  return (
    <ul className="chart-legend" aria-label="Series">
      {data.series.map((s, i) => (
        <li key={i}>
          <span
            className={line ? "chart-swatch line" : "chart-swatch"}
            style={{ background: seriesColor(data, i) }}
            aria-hidden="true"
          />
          {s.name}
        </li>
      ))}
    </ul>
  );
}

/** Round ticks from 0 (or below, for negatives) to at least max. */
function niceTicks(min: number, max: number, count = 4): number[] {
  const lo = Math.min(0, min);
  const hi = max <= lo ? lo + 1 : max;
  const raw = (hi - lo) / count;
  const mag = 10 ** Math.floor(Math.log10(raw));
  const step = [1, 2, 2.5, 5, 10].map((f) => f * mag).find((s) => s >= raw) ?? raw;
  const start = Math.floor(lo / step) * step;
  const ticks: number[] = [];
  for (let t = start; t < hi + step * 0.999; t += step) ticks.push(Number(t.toPrecision(12)));
  return ticks;
}

/** The element's width, followed as it changes. */
function useWidth<T extends HTMLElement>(): [React.RefObject<T | null>, number] {
  const ref = useRef<T>(null);
  const [width, setWidth] = useState(0);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setWidth(el.clientWidth));
    ro.observe(el);
    setWidth(el.clientWidth);
    return () => ro.disconnect();
  }, []);
  return [ref, width];
}

/** What hover shows: the label, then each series' value at it. */
type Tip = { x: number; y: number; label: string; rows: { name: string; color: string; value: string }[] } | null;

function Tooltip({ tip }: { tip: Tip }) {
  const ref = useRef<HTMLDivElement>(null);
  const [left, setLeft] = useState<number | null>(null);
  // Kept inside the chart: centred on the point unless that would cross an edge.
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el || !tip) return;
    const w = el.offsetWidth;
    const room = el.parentElement?.clientWidth ?? w;
    setLeft(Math.min(Math.max(tip.x, w / 2 + 4), Math.max(w / 2 + 4, room - w / 2 - 4)));
  });
  if (!tip) return null;
  const one = tip.rows.length === 1;
  return (
    <div className="chart-tip" ref={ref} style={{ left: left ?? tip.x, top: tip.y }} role="status">
      {!one && <span className="chart-tip-label head">{tip.label}</span>}
      {one ? (
        <span className="chart-tip-value">{tip.rows[0].value}</span>
      ) : (
        tip.rows.map((r, i) => (
          <span key={i} className="chart-tip-row">
            <span className="chart-swatch" style={{ background: r.color }} aria-hidden="true" />
            <span className="chart-tip-name">{r.name}</span>
            <span className="chart-tip-value">{r.value}</span>
          </span>
        ))
      )}
      {one && <span className="chart-tip-label">{tip.label}</span>}
    </div>
  );
}

/** The values at one label, as the tooltip lists them. */
function tipRows(d: ChartData, i: number, fmt: (v: number) => string) {
  return d.series
    .map((s, k) => ({ name: s.name, color: seriesColor(d, k), v: s.values[i] }))
    .filter((r) => r.v !== null)
    .map((r) => ({ name: r.name, color: r.color, value: fmt(r.v!) }));
}

const PAD = { top: 14, right: 56, bottom: 26, left: 44 };
/** End labels nearer than this are pushed apart. */
const END_GAP = 14;

/** Lines over the labels, in order, with a crosshair that snaps to the nearest. */
export function LineChart({
  data,
  label,
  prefix,
  suffix,
  height = 220,
}: {
  data: ChartData;
  label: string;
  prefix?: string;
  suffix?: string;
  height?: number;
}) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const [hover, setHover] = useState<number | null>(null);
  const n = data.labels.length;
  const single = data.series.length === 1;
  // Four lines or fewer are named at their end; more rely on the legend.
  const named = !single && data.series.length <= 4;
  const values = data.series.flatMap((s) => s.values.filter((v): v is number => v !== null));
  const ticks = niceTicks(Math.min(...values), Math.max(...values));
  const lo = ticks[0];
  const hi = ticks[ticks.length - 1];
  const longest = named ? Math.max(...data.series.map((s) => Math.min(16, s.name.length))) : 0;
  const right = named ? Math.min(140, 14 + longest * 6.6) : PAD.right;
  const plotW = Math.max(1, width - PAD.left - right);
  const plotH = height - PAD.top - PAD.bottom;
  const x = (i: number) => PAD.left + (n === 1 ? plotW / 2 : (i / (n - 1)) * plotW);
  const y = (v: number) => PAD.top + plotH - ((v - lo) / (hi - lo)) * plotH;
  const fmt = (v: number) => formatNumber(v, prefix, suffix);

  // Each series as a path, broken where a label has no value.
  const paths = data.series.map((s) => {
    let d = "";
    let pen = false;
    s.values.forEach((v, i) => {
      if (v === null) {
        pen = false;
        return;
      }
      d += `${pen ? "L" : "M"}${x(i).toFixed(1)},${y(v).toFixed(1)} `;
      pen = true;
    });
    return d.trim();
  });
  const lastAt = (s: Series) => {
    for (let i = s.values.length - 1; i >= 0; i--) if (s.values[i] !== null) return i;
    return -1;
  };
  const first = data.series[0];
  const area = (() => {
    if (!single) return "";
    const pts = first.values.map((v, i) => (v === null ? null : `${x(i).toFixed(1)},${y(v).toFixed(1)}`));
    if (pts.some((p) => p === null)) return "";
    const base = y(Math.max(lo, 0)).toFixed(1);
    return `M${x(0).toFixed(1)},${base} L${pts.join(" L")} L${x(n - 1).toFixed(1)},${base} Z`;
  })();

  // End labels: the value for one line, the name for a few, kept apart.
  const ends = data.series
    .map((s, k) => {
      const i = lastAt(s);
      return i < 0 ? null : { k, i, y: y(s.values[i]!) + 4 };
    })
    .filter((e): e is { k: number; i: number; y: number } => e !== null)
    .sort((a, b) => a.y - b.y);
  for (let j = 1; j < ends.length; j++) ends[j].y = Math.max(ends[j].y, ends[j - 1].y + END_GAP);

  // About one x label per 110px, always the first and the last.
  const every = Math.max(1, Math.ceil(n / Math.max(2, Math.floor(plotW / 110))));
  const xLabels = data.labels
    .map((text, i) => ({ i, text }))
    .filter(({ i }) => i % every === 0 && n - 1 - i >= every / 2);
  if (n > 1) xLabels.push({ i: n - 1, text: data.labels[n - 1] });

  function move(e: React.PointerEvent<SVGRectElement>) {
    const box = e.currentTarget.getBoundingClientRect();
    const fx = (e.clientX - box.left) / box.width;
    setHover(Math.max(0, Math.min(n - 1, Math.round(fx * (n - 1)))));
  }

  const hoverTop =
    hover == null ? 0 : Math.min(...data.series.map((s) => (s.values[hover] == null ? Infinity : y(s.values[hover]!))));
  const tip: Tip =
    hover == null || !Number.isFinite(hoverTop)
      ? null
      : {
          x: Math.min(Math.max(x(hover), 80), width - 80),
          y: hoverTop - 12,
          label: data.labels[hover],
          rows: tipRows(data, hover, fmt),
        };
  const summary = data.series
    .map((s) => {
      const i = lastAt(s);
      return i < 0 ? `${s.name}: no values` : `${s.name} ending at ${fmt(s.values[i]!)}`;
    })
    .join("; ");

  return (
    <div className="chart" ref={ref}>
      <Legend data={data} line />
      {width > 0 && values.length > 0 && (
        <svg width={width} height={height} role="img" aria-label={`${label}: ${n} points; ${summary}`}>
          {ticks.map((t) => (
            <g key={t}>
              <line className="chart-grid" x1={PAD.left} x2={PAD.left + plotW} y1={y(t)} y2={y(t)} />
              <text className="chart-axis" x={PAD.left - 8} y={y(t) + 4} textAnchor="end">
                {formatTick(t, hi)}
              </text>
            </g>
          ))}
          {xLabels.map(({ i, text }) => (
            <text
              key={i}
              className="chart-axis"
              x={x(i)}
              y={height - 6}
              textAnchor={i === 0 && n > 1 ? "start" : i === n - 1 && n > 1 ? "end" : "middle"}
            >
              {text}
            </text>
          ))}
          {area && <path className="chart-area" d={area} />}
          {paths.map((d, k) => (
            <path key={k} className="chart-line" d={d} style={{ stroke: seriesColor(data, k) }} />
          ))}
          {hover != null && (
            <line className="chart-cross" x1={x(hover)} x2={x(hover)} y1={PAD.top} y2={PAD.top + plotH} />
          )}
          {data.series.map((s, k) => {
            const i = hover ?? (single ? lastAt(s) : -1);
            const v = i >= 0 ? s.values[i] : null;
            return v == null ? null : (
              <circle key={k} className="chart-dot" cx={x(i)} cy={y(v)} r={4} style={{ fill: seriesColor(data, k) }} />
            );
          })}
          {(single || named) &&
            ends.map((e) => (
              <text key={e.k} className="chart-end" x={x(e.i) + 8} y={e.y}>
                {single
                  ? formatTick(data.series[0].values[e.i]!, hi)
                  : data.series[e.k].name.length > 16
                    ? data.series[e.k].name.slice(0, 15) + "…"
                    : data.series[e.k].name}
              </text>
            ))}
          <rect
            className="chart-hit"
            x={PAD.left}
            y={PAD.top}
            width={plotW}
            height={plotH}
            onPointerMove={move}
            onPointerLeave={() => setHover(null)}
          />
        </svg>
      )}
      <Tooltip tip={tip} />
    </div>
  );
}

/** Columns from one baseline: one per label, or a group of one per series, side by side. */
export function ColumnChart({
  data,
  label,
  prefix,
  suffix,
  height = 220,
}: {
  data: ChartData;
  label: string;
  prefix?: string;
  suffix?: string;
  height?: number;
}) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const [hover, setHover] = useState<number | null>(null);
  const n = data.labels.length;
  const k = data.series.length;
  const single = k === 1;
  const pad = { top: single ? 22 : 10, right: 8, bottom: 24, left: 8 };
  const all = data.series.flatMap((s) => s.values.filter((v): v is number => v !== null));
  const max = Math.max(0, ...all);
  const min = Math.min(0, ...all);
  const plotW = Math.max(1, width - pad.left - pad.right);
  const plotH = height - pad.top - pad.bottom;
  const band = plotW / Math.max(1, n);
  // Bars in a group sit 2px apart; groups keep a quarter of their band free.
  const GAP = 2;
  const barW = single
    ? Math.min(24, Math.max(4, band - 2))
    : Math.max(2, Math.min(18, (band * 0.75 - GAP * (k - 1)) / k));
  const groupW = barW * k + GAP * (k - 1);
  const span = max - min || 1;
  const y = (v: number) => pad.top + ((max - v) / span) * plotH;
  const base = y(0);
  const fmt = (v: number) => formatNumber(v, prefix, suffix);
  const maxLabel = Math.max(4, Math.floor(band / 7));
  const cut = (s: string) => (s.length > maxLabel ? s.slice(0, maxLabel - 1) + "…" : s);

  function bar(v: number, left: number) {
    const top = y(Math.max(v, 0));
    const h = Math.abs(y(v) - base);
    const r = Math.min(4, h, barW / 2);
    // Square at the baseline, rounded at the data end.
    return v >= 0
      ? `M${left} ${base} V${top + r} Q${left} ${top} ${left + r} ${top} H${left + barW - r} Q${left + barW} ${top} ${left + barW} ${top + r} V${base} Z`
      : `M${left} ${base} V${base + h - r} Q${left} ${base + h} ${left + r} ${base + h} H${left + barW - r} Q${left + barW} ${base + h} ${left + barW} ${base + h - r} V${base} Z`;
  }

  const groupTop = (i: number) =>
    Math.min(...data.series.map((s) => (s.values[i] == null ? base : y(Math.max(s.values[i]!, 0)))));

  return (
    <div className="chart" ref={ref}>
      <Legend data={data} />
      {width > 0 && (
        <svg
          width={width}
          height={height}
          role="img"
          aria-label={`${label}: ${data.labels
            .map(
              (l, i) =>
                `${l} ${data.series
                  .map((s) => (single ? "" : `${s.name} `) + (s.values[i] == null ? "none" : fmt(s.values[i]!)))
                  .join(", ")}`,
            )
            .join("; ")}`}
        >
          <line className="chart-baseline" x1={pad.left} x2={pad.left + plotW} y1={base} y2={base} />
          {data.labels.map((l, i) => {
            const cx = pad.left + band * i + band / 2;
            const v0 = data.series[0].values[i];
            return (
              <g
                key={i}
                className={`chart-col${hover === i ? " on" : ""}`}
                tabIndex={0}
                onPointerEnter={() => setHover(i)}
                onPointerLeave={() => setHover(null)}
                onFocus={() => setHover(i)}
                onBlur={() => setHover(null)}
              >
                <rect className="chart-hit" x={pad.left + band * i} y={pad.top - 20} width={band} height={plotH + 44} />
                {data.series.map((s, j) => {
                  const v = s.values[i];
                  if (v == null || v === 0) return null;
                  return (
                    <path
                      key={j}
                      d={bar(v, cx - groupW / 2 + j * (barW + GAP))}
                      style={{ fill: seriesColor(data, j) }}
                    />
                  );
                })}
                {single && v0 != null && (
                  <text
                    className="chart-cap"
                    x={cx}
                    y={v0 >= 0 ? y(v0) - 6 : base + Math.abs(y(v0) - base) + 14}
                    textAnchor="middle"
                  >
                    {formatTick(v0, max)}
                  </text>
                )}
                <text className="chart-axis" x={cx} y={height - 6} textAnchor="middle">
                  {cut(l)}
                </text>
              </g>
            );
          })}
        </svg>
      )}
      <Tooltip
        tip={
          hover == null
            ? null
            : {
                x: Math.min(Math.max(pad.left + band * hover + band / 2, 80), width - 80),
                y: groupTop(hover) - (single ? 24 : 8),
                label: data.labels[hover],
                rows: tipRows(data, hover, fmt),
              }
        }
      />
    </div>
  );
}

/** A ranked list: each row's label and value, with a bar to the largest. */
export function BarList({ points, prefix, suffix }: { points: Point[]; prefix?: string; suffix?: string }) {
  const max = Math.max(...points.map((p) => Math.abs(p.value)), 0) || 1;
  return (
    <ul className="bar-list">
      {points.map((p, i) => (
        <li key={i} title={`${p.label}: ${formatNumber(p.value, prefix, suffix)}`}>
          <span className="bar-list-label">{p.label}</span>
          <span className="bar-list-value m">{formatNumber(p.value, prefix, suffix)}</span>
          <span className="bar-list-track">
            <span style={{ width: `${(Math.abs(p.value) / max) * 100}%` }} />
          </span>
        </li>
      ))}
    </ul>
  );
}
