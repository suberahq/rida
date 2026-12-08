import { useLayoutEffect, useRef, useState } from "react";

/**
 * Charts for board tiles. Each draws one series in the accent color: a
 * 2px line over a faint wash, columns with rounded caps, or a ranked list
 * with bars. Grid and axes are hairlines; values are labeled only at the
 * end of a line or the tip of a bar, and hover shows the rest.
 */

export type Point = { label: string; value: number };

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
 * (with a second column as the value before), dates and values as a line,
 * a few short labels and values as bars, a few long ones as a ranked list,
 * and anything else as a table.
 */
export function shapeOf(columnCount: number, rows: (string | null)[][]): Shape {
  if (rows.length === 0) return "table";
  if (rows.length === 1 && columnCount <= 2 && toNumber(rows[0][0]) !== null) return "number";
  if (columnCount === 2 && rows.every((r) => toNumber(r[1]) !== null)) {
    if (rows.length >= 2 && looksLikeDate(rows[0][0])) return "line";
    if (rows.length <= 12) return rows.every((r) => (r[0] ?? "").length <= 14) ? "bars" : "list";
  }
  return "table";
}

/** The first column as labels and the second as values; rows without a number are left out. */
export function pointsFrom(rows: (string | null)[][]): Point[] {
  const out: Point[] = [];
  for (const r of rows) {
    const v = toNumber(r[1]);
    if (v === null) continue;
    const label = r[0] ?? "NULL";
    out.push({ label: looksLikeDate(label) ? shortDate(label) : label, value: v });
  }
  return out;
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

type Tip = { x: number; y: number; value: string; label: string } | null;

function Tooltip({ tip }: { tip: Tip }) {
  if (!tip) return null;
  return (
    <div className="chart-tip" style={{ left: tip.x, top: tip.y }} role="status">
      <span className="chart-tip-value">{tip.value}</span>
      <span className="chart-tip-label">{tip.label}</span>
    </div>
  );
}

const PAD = { top: 14, right: 56, bottom: 26, left: 44 };

/** A line over the points, in order, with a crosshair that snaps to the nearest. */
export function LineChart({
  points,
  label,
  prefix,
  suffix,
  height = 220,
}: {
  points: Point[];
  label: string;
  prefix?: string;
  suffix?: string;
  height?: number;
}) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const [hover, setHover] = useState<number | null>(null);
  const values = points.map((p) => p.value);
  const ticks = niceTicks(Math.min(...values), Math.max(...values));
  const lo = ticks[0];
  const hi = ticks[ticks.length - 1];
  const plotW = Math.max(1, width - PAD.left - PAD.right);
  const plotH = height - PAD.top - PAD.bottom;
  const x = (i: number) => PAD.left + (points.length === 1 ? plotW / 2 : (i / (points.length - 1)) * plotW);
  const y = (v: number) => PAD.top + plotH - ((v - lo) / (hi - lo)) * plotH;
  const line = points.map((p, i) => `${x(i).toFixed(1)},${y(p.value).toFixed(1)}`).join(" ");
  const area = `M${x(0).toFixed(1)},${y(Math.max(lo, 0)).toFixed(1)} L${line.replaceAll(" ", " L")} L${x(points.length - 1).toFixed(1)},${y(Math.max(lo, 0)).toFixed(1)} Z`;
  // About one x label per 110px, always the first and the last.
  const every = Math.max(1, Math.ceil(points.length / Math.max(2, Math.floor(plotW / 110))));
  const xLabels = points
    .map((p, i) => ({ i, text: p.label }))
    .filter(({ i }) => i % every === 0 && points.length - 1 - i >= every / 2);
  if (points.length > 1) xLabels.push({ i: points.length - 1, text: points[points.length - 1].label });
  const last = points[points.length - 1];
  const fmt = (v: number) => formatNumber(v, prefix, suffix);

  function move(e: React.PointerEvent<SVGRectElement>) {
    const box = e.currentTarget.getBoundingClientRect();
    const fx = (e.clientX - box.left) / box.width;
    setHover(Math.max(0, Math.min(points.length - 1, Math.round(fx * (points.length - 1)))));
  }

  const tip: Tip =
    hover == null
      ? null
      : {
          x: Math.min(Math.max(x(hover), 70), width - 70),
          y: y(points[hover].value) - 12,
          value: fmt(points[hover].value),
          label: points[hover].label,
        };

  return (
    <div className="chart" ref={ref}>
      {width > 0 && (
        <svg
          width={width}
          height={height}
          role="img"
          aria-label={`${label}: ${points.length} points, ending at ${fmt(last.value)}`}
        >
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
              textAnchor={
                i === 0 && points.length > 1 ? "start" : i === points.length - 1 && points.length > 1 ? "end" : "middle"
              }
            >
              {text}
            </text>
          ))}
          <path className="chart-area" d={area} />
          <polyline className="chart-line" points={line} />
          {hover != null && (
            <line className="chart-cross" x1={x(hover)} x2={x(hover)} y1={PAD.top} y2={PAD.top + plotH} />
          )}
          <circle
            className="chart-dot"
            cx={x(hover ?? points.length - 1)}
            cy={y(points[hover ?? points.length - 1].value)}
            r={4}
          />
          <text className="chart-end" x={x(points.length - 1) + 8} y={y(last.value) + 4}>
            {formatTick(last.value, hi)}
          </text>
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

/** A column per point from one baseline, its value on the cap. */
export function ColumnChart({
  points,
  label,
  prefix,
  suffix,
  height = 220,
}: {
  points: Point[];
  label: string;
  prefix?: string;
  suffix?: string;
  height?: number;
}) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const [hover, setHover] = useState<number | null>(null);
  const pad = { top: 22, right: 8, bottom: 24, left: 8 };
  const max = Math.max(0, ...points.map((p) => p.value));
  const min = Math.min(0, ...points.map((p) => p.value));
  const plotW = Math.max(1, width - pad.left - pad.right);
  const plotH = height - pad.top - pad.bottom;
  const band = plotW / points.length;
  const barW = Math.min(24, Math.max(4, band - 2));
  const span = max - min || 1;
  const y = (v: number) => pad.top + ((max - v) / span) * plotH;
  const base = y(0);
  const fmt = (v: number) => formatNumber(v, prefix, suffix);
  const maxLabel = Math.max(4, Math.floor(band / 7));
  const cut = (s: string) => (s.length > maxLabel ? s.slice(0, maxLabel - 1) + "…" : s);

  return (
    <div className="chart" ref={ref}>
      {width > 0 && (
        <svg
          width={width}
          height={height}
          role="img"
          aria-label={`${label}: ${points.map((p) => `${p.label} ${fmt(p.value)}`).join(", ")}`}
        >
          <line className="chart-baseline" x1={pad.left} x2={pad.left + plotW} y1={base} y2={base} />
          {points.map((p, i) => {
            const cx = pad.left + band * i + band / 2;
            const top = y(Math.max(p.value, 0));
            const h = Math.abs(y(p.value) - base);
            const r = Math.min(4, h, barW / 2);
            const left = cx - barW / 2;
            const up = p.value >= 0;
            // Square at the baseline, rounded at the data end.
            const d = up
              ? `M${left} ${base} V${top + r} Q${left} ${top} ${left + r} ${top} H${left + barW - r} Q${left + barW} ${top} ${left + barW} ${top + r} V${base} Z`
              : `M${left} ${base} V${base + h - r} Q${left} ${base + h} ${left + r} ${base + h} H${left + barW - r} Q${left + barW} ${base + h} ${left + barW} ${base + h - r} V${base} Z`;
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
                {h > 0 && <path d={d} />}
                <text className="chart-cap" x={cx} y={up ? top - 6 : base + h + 14} textAnchor="middle">
                  {formatTick(p.value, max)}
                </text>
                <text className="chart-axis" x={cx} y={height - 6} textAnchor="middle">
                  {cut(p.label)}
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
                x: Math.min(Math.max(pad.left + band * hover + band / 2, 70), width - 70),
                y: y(Math.max(points[hover].value, 0)) - 24,
                value: fmt(points[hover].value),
                label: points[hover].label,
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
