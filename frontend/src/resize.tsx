import { useCallback, useRef, useState } from "react";

const PREFIX = "rida.layout.";
/** Sizes kept for this run only, such as a query tab's column widths. */
const memory = new Map<string, unknown>();

/** Reads a layout value, from this run or, when persist, from earlier runs. */
export function loadLayout<T>(key: string, persist: boolean): T | undefined {
  if (memory.has(key)) return memory.get(key) as T;
  if (!persist) return undefined;
  try {
    const raw = localStorage.getItem(PREFIX + key);
    return raw === null ? undefined : (JSON.parse(raw) as T);
  } catch {
    return undefined;
  }
}

/** Keeps a layout value; undefined forgets it. */
export function saveLayout(key: string, value: unknown, persist: boolean) {
  if (value === undefined) memory.delete(key);
  else memory.set(key, value);
  if (!persist) return;
  try {
    if (value === undefined) localStorage.removeItem(PREFIX + key);
    else localStorage.setItem(PREFIX + key, JSON.stringify(value));
  } catch {
    // Storage full or unavailable: the size lasts for this run.
  }
}

const clamp = (n: number, min: number, max: number) => Math.round(Math.min(max, Math.max(min, n)));

/**
 * useStoredSize is a size the user can drag, kept across launches. Reset
 * forgets it, so the default applies again.
 */
export function useStoredSize(
  key: string,
  initial: number,
  min: number,
  max: number,
): [number, (n: number) => void, () => void] {
  const [size, setSize] = useState(() => {
    const v = loadLayout<number>(key, true);
    return typeof v === "number" ? clamp(v, min, max) : initial;
  });
  const set = useCallback(
    (n: number) => {
      const v = clamp(n, min, max);
      setSize(v);
      saveLayout(key, v, true);
    },
    [key, min, max],
  );
  const reset = useCallback(() => {
    setSize(initial);
    saveLayout(key, undefined, true);
  }, [key, initial]);
  return [size, set, reset];
}

/** A dragged size handed down to where its handle is. */
export interface StoredSize {
  size: number;
  min: number;
  set: (n: number) => void;
  reset: () => void;
}

/** useStoredSize as a StoredSize. */
export function useSize(key: string, initial: number, min: number, max: number): StoredSize {
  const [size, set, reset] = useStoredSize(key, initial, min, max);
  return { size, min, set, reset };
}

interface HandleProps {
  /** The edge of the box the handle sits on: the edge that moves. */
  edge: "left" | "right" | "bottom";
  size: number;
  min: number;
  /** The largest size, or a function read when a drag starts. */
  max: number | (() => number);
  onSize: (n: number) => void;
  /** Double-click: back to the default, or a size that fits. */
  onReset: () => void;
  label: string;
  className?: string;
  /** Out of the tab order, for handles repeated on every column. */
  noTab?: boolean;
}

/**
 * ResizeHandle is a drag handle on a box's edge. Dragging or the arrow keys
 * change the size, and a double-click resets it.
 */
export function ResizeHandle({ edge, size, min, max, onSize, onReset, label, className, noTab }: HandleProps) {
  const drag = useRef<{ from: number; size: number; max: number } | null>(null);
  const [dragging, setDragging] = useState(false);
  const vertical = edge === "bottom";
  const top = () => (typeof max === "function" ? max() : max);
  const sign = edge === "left" ? -1 : 1;

  function end(e: React.PointerEvent) {
    if (!drag.current) return;
    drag.current = null;
    setDragging(false);
    document.documentElement.classList.remove("resizing", "resizing-row");
    try {
      (e.currentTarget as HTMLElement).releasePointerCapture(e.pointerId);
    } catch {
      // Not captured.
    }
  }

  return (
    <div
      className={`resize-handle ${edge}${dragging ? " dragging" : ""}${className ? ` ${className}` : ""}`}
      role="separator"
      aria-orientation={vertical ? "horizontal" : "vertical"}
      aria-label={label}
      aria-valuenow={size}
      aria-valuemin={min}
      aria-valuemax={typeof max === "number" ? max : undefined}
      tabIndex={noTab ? -1 : 0}
      title={`${label}: drag to resize, double-click to reset`}
      onPointerDown={(e) => {
        if (e.button !== 0) return;
        e.preventDefault();
        e.stopPropagation();
        try {
          e.currentTarget.setPointerCapture(e.pointerId);
        } catch {
          // A pointer that is already gone: the drag still follows moves over the handle.
        }
        drag.current = { from: vertical ? e.clientY : e.clientX, size, max: top() };
        setDragging(true);
        document.documentElement.classList.add(vertical ? "resizing-row" : "resizing");
      }}
      onPointerMove={(e) => {
        const d = drag.current;
        if (!d) return;
        const moved = (vertical ? e.clientY : e.clientX) - d.from;
        onSize(clamp(d.size + sign * moved, min, Math.max(min, d.max)));
      }}
      onPointerUp={end}
      onPointerCancel={end}
      onClick={(e) => e.stopPropagation()}
      onDoubleClick={(e) => {
        e.stopPropagation();
        onReset();
      }}
      onKeyDown={(e) => {
        const step = e.shiftKey ? 64 : 16;
        const grow = vertical ? "ArrowDown" : edge === "left" ? "ArrowLeft" : "ArrowRight";
        const shrink = vertical ? "ArrowUp" : edge === "left" ? "ArrowRight" : "ArrowLeft";
        if (e.key !== grow && e.key !== shrink) return;
        e.preventDefault();
        e.stopPropagation();
        onSize(clamp(size + (e.key === grow ? step : -step), min, Math.max(min, top())));
      }}
    />
  );
}
