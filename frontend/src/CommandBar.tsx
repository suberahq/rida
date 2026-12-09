import { forwardRef, useImperativeHandle, useMemo, useRef, useState } from "react";
import type { DbObject, SavedQueryData } from "./api";
import { displayName, isRoutine } from "./objects";
import { SECTIONS, type Section } from "./Rail";
import { MOD } from "./TabView";

/** Something the command bar can jump to. */
type Target =
  | { kind: "object"; object: DbObject }
  | { kind: "saved"; query: SavedQueryData }
  | { kind: "section"; section: Section; label: string };

interface Props {
  objects: DbObject[];
  saved: SavedQueryData[];
  onObject: (o: DbObject) => void;
  onSaved: (q: SavedQueryData) => void;
  onSection: (s: Section) => void;
  /** Sections the session has no use for. */
  hidden?: Set<Section>;
}

export interface CommandBarHandle {
  focus(): void;
}

const MAX = 9;

/** How well a name matches: 0 exactly, 1 as a prefix, 2 within a word, 3 anywhere, -1 not at all. */
function rank(name: string, q: string): number {
  const n = name.toLowerCase();
  if (n === q) return 0;
  if (n.startsWith(q)) return 1;
  const i = n.indexOf(q);
  if (i < 0) return -1;
  return /[\s._-]/.test(n[i - 1] ?? "") ? 2 : 3;
}

function label(t: Target): string {
  if (t.kind === "object") return displayName(t.object);
  if (t.kind === "saved") return t.query.name;
  return t.label;
}

function hint(t: Target): string {
  if (t.kind === "object") return `${t.object.kind} · ${t.object.schema}`;
  if (t.kind === "saved") return "saved query";
  return "page";
}

/**
 * CommandBar jumps to a table, view, function, saved query or page by
 * name, as the design's command bar does. Asking Rida in words comes with
 * the AI features.
 */
export const CommandBar = forwardRef<CommandBarHandle, Props>(function CommandBar(props, handle) {
  const [text, setText] = useState("");
  const [open, setOpen] = useState(false);
  const [index, setIndex] = useState(0);
  const input = useRef<HTMLInputElement>(null);
  useImperativeHandle(handle, () => ({
    focus: () => input.current?.focus(),
  }));

  const results = useMemo(() => {
    const q = text.trim().toLowerCase();
    if (!q) return [];
    const all: Target[] = [
      ...SECTIONS.filter((s) => !props.hidden?.has(s.section)).map((s): Target => ({
        kind: "section",
        section: s.section,
        label: s.label,
      })),
      ...props.saved.map((query): Target => ({ kind: "saved", query })),
      ...props.objects.map((object): Target => ({ kind: "object", object })),
    ];
    // Pages, then tables and views, then saved queries, then routines.
    const order = (t: Target) => (t.kind === "section" ? 0 : t.kind === "saved" ? 2 : isRoutine(t.object) ? 3 : 1);
    return all
      .map((t) => ({ t, r: rank(label(t), q) }))
      .filter((x) => x.r >= 0)
      .sort((a, b) => a.r - b.r || order(a.t) - order(b.t) || label(a.t).length - label(b.t).length)
      .slice(0, MAX)
      .map((x) => x.t);
  }, [text, props.objects, props.saved, props.hidden]);

  function go(t: Target | undefined) {
    if (!t) return;
    if (t.kind === "object") props.onObject(t.object);
    else if (t.kind === "saved") props.onSaved(t.query);
    else props.onSection(t.section);
    setText("");
    setOpen(false);
    input.current?.blur();
  }

  const shown = open && text.trim() !== "";
  return (
    <div className="command-bar">
      <label className="search-box">
        <svg
          width="14"
          height="14"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth="2"
          aria-hidden="true"
        >
          <circle cx="11" cy="11" r="7" />
          <path d="M21 21l-4.3-4.3" />
        </svg>
        <input
          ref={input}
          type="text"
          role="combobox"
          aria-expanded={shown}
          aria-controls="command-results"
          aria-label="Command bar"
          placeholder="Jump to a table, saved query or page"
          value={text}
          spellCheck={false}
          onChange={(e) => {
            setText(e.target.value);
            setIndex(0);
            setOpen(true);
          }}
          onFocus={() => setOpen(true)}
          onBlur={() => setTimeout(() => setOpen(false), 120)}
          onKeyDown={(e) => {
            if (e.key === "ArrowDown") {
              e.preventDefault();
              setIndex((i) => Math.min(i + 1, results.length - 1));
            } else if (e.key === "ArrowUp") {
              e.preventDefault();
              setIndex((i) => Math.max(i - 1, 0));
            } else if (e.key === "Enter") {
              e.preventDefault();
              go(results[index]);
            } else if (e.key === "Escape") {
              setText("");
              input.current?.blur();
            }
          }}
        />
        <span className="m muted">{MOD} K</span>
      </label>
      {shown && (
        <ul className="command-results" id="command-results" role="listbox">
          {results.length === 0 && <li className="muted command-none">Nothing called “{text.trim()}”.</li>}
          {results.map((t, i) => (
            <li
              key={`${t.kind}:${t.kind === "object" ? t.object.ref : label(t)}`}
              role="option"
              aria-selected={i === index}
            >
              <button
                className={i === index ? "active" : ""}
                onMouseDown={(e) => e.preventDefault()}
                onMouseEnter={() => setIndex(i)}
                onClick={() => go(t)}
              >
                <span className={t.kind === "object" && isRoutine(t.object) ? "m" : ""}>{label(t)}</span>
                <span className="muted">{hint(t)}</span>
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
});
