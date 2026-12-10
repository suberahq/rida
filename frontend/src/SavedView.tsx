import { useEffect, useMemo, useRef, useState } from "react";
import { api, type SavedParamData, type SavedQueries, type SavedQueryData } from "./api";
import {
  describeSaved,
  facetLabel,
  fmtLastRun,
  folderLabel,
  highlightSql,
  inFacet,
  initialValues,
  matchesSearch,
  paramNames,
  sameFacet,
  sortSaved,
  type SavedFacet,
  type SavedSort,
} from "./saved";
import { fmtMs, MOD } from "./TabView";
import { StatePanel } from "./States";
import { AddToBoard } from "./BoardsView";
import { UnassignedNotice } from "./Unassigned";

const message = (err: unknown) => (err instanceof Error ? err.message : String(err));

interface Props {
  active: boolean;
  /** Every saved query, or null while the first read is under way. */
  saved: SavedQueries | null;
  loadError: string;
  /** Reads the folder again. */
  onReload: () => Promise<void>;
  /** The connection queries run on. */
  connection: string;
  /** A query is running; Run waits for it. */
  busy: boolean;
  onRun: (q: SavedQueryData, values: Record<string, string>) => void;
  /** Absent when the engine does not explain statements. */
  onExplain?: (q: SavedQueryData, values: Record<string, string>) => void;
  onOpenInEditor: (q: SavedQueryData, values: Record<string, string>) => void;
  /** Selects a query by path; a new n selects again. */
  select: { path: string; n: number } | null;
  /** A new value focuses the search box. */
  focusSearch: number;
  onToast: (msg: string) => void;
}

/**
 * SavedView is the design's saved queries: plain .sql files in a folder,
 * listed by folder, tag, favorite and last run, each with its parameters
 * filled in and run from here.
 */
export function SavedView(props: Props) {
  const { active, saved, onReload } = props;
  const [facet, setFacet] = useState<SavedFacet>({ kind: "all" });
  const [search, setSearch] = useState("");
  const [sort, setSort] = useState<SavedSort>("lastRun");
  const [selected, setSelected] = useState<string | null>(null);
  // The query being edited: a path, "" for a new one, null when not editing.
  const [editing, setEditing] = useState<string | null>(null);
  const [newFolder, setNewFolder] = useState<string | null>(null);
  const [error, setError] = useState("");
  const [now, setNow] = useState(() => new Date());
  const searchRef = useRef<HTMLInputElement>(null);
  const fileRef = useRef<HTMLInputElement>(null);

  // Read the folder again on coming back: files may have changed, by git or
  // an editor.
  useEffect(() => {
    if (!active) return;
    setNow(new Date());
    onReload().catch(() => {});
  }, [active]);

  useEffect(() => {
    if (props.focusSearch) searchRef.current?.focus();
  }, [props.focusSearch]);

  useEffect(() => {
    if (!props.select) return;
    setSelected(props.select.path);
    setEditing(null);
    setFacet({ kind: "all" });
    setSearch("");
  }, [props.select?.n]);

  const queries = saved?.queries ?? [];
  const nowMs = now.getTime();
  const shown = useMemo(
    () =>
      sortSaved(
        queries.filter((q) => inFacet(q, facet, nowMs) && matchesSearch(q, search)),
        sort,
      ),
    [queries, facet, search, sort, nowMs],
  );
  const tags = useMemo(() => {
    const counts = new Map<string, number>();
    for (const q of queries) for (const t of q.tags) counts.set(t, (counts.get(t) ?? 0) + 1);
    return [...counts].sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]));
  }, [queries]);
  const folders = saved?.folders ?? [];
  const current = queries.find((q) => q.path === selected) ?? shown[0] ?? null;

  const count = (f: SavedFacet) => queries.filter((q) => inFacet(q, f, nowMs)).length;

  async function act(f: () => Promise<unknown>) {
    setError("");
    try {
      await f();
    } catch (err) {
      setError(message(err));
    }
  }

  function navItem(f: SavedFacet, label = facetLabel(f)) {
    const on = sameFacet(f, facet);
    return (
      <button
        key={label}
        className={`objects-item${on ? " selected" : ""}`}
        aria-current={on}
        onClick={() => {
          setFacet(f);
          setEditing(null);
        }}
      >
        <span className="objects-name">{label}</span>
        <span className="m muted">{count(f)}</span>
      </button>
    );
  }

  async function importFile(file: File) {
    await act(async () => {
      const text = await file.text();
      const folder = facet.kind === "folder" ? facet.folder : "";
      const q = await api.savedQueries.import(file.name, text, folder);
      await onReload();
      setSelected(q.path);
    });
  }

  let list: React.ReactNode;
  if (props.loadError) list = <div className="message failed">{props.loadError}</div>;
  else if (!saved) list = <div className="empty">Reading saved queries…</div>;
  else if (queries.length === 0)
    list = (
      <StatePanel
        icon="saved"
        title="Save a query to reuse it"
        actions={
          <>
            <button className="btn primary" onClick={() => setEditing("")}>
              New saved query
            </button>
            <button className="btn" onClick={() => fileRef.current?.click()}>
              Import .sql files
            </button>
          </>
        }
      >
        Saved queries can take parameters, and are plain .sql files in a folder that works with git. Or save one from a
        query tab with its Save query button.
      </StatePanel>
    );
  else if (shown.length === 0) list = <div className="empty">No saved query matches.</div>;
  else
    list = (
      <ul className="saved-list" aria-label="Saved queries">
        {shown.map((q) => (
          <li key={q.path}>
            <button
              className={`saved-row${current?.path === q.path ? " selected" : ""}`}
              aria-current={current?.path === q.path}
              onClick={() => {
                setSelected(q.path);
                setEditing(null);
              }}
              onDoubleClick={() => props.onOpenInEditor(q, initialValues(q.params))}
            >
              <span className="saved-name">
                {q.favorite && (
                  <span className="saved-star" aria-label="Favorite">
                    ★
                  </span>
                )}
                {q.name}
              </span>
              <span className="muted saved-desc">{describeSaved(q)}</span>
              <span className="muted saved-when">{fmtLastRun(q.lastRun?.at, now)}</span>
            </button>
          </li>
        ))}
      </ul>
    );

  return (
    <section className={`tab-view page${active ? "" : " inactive"}`} aria-label="Saved queries" inert={!active}>
      <div className="page-col">
        <header className="page-head">
          <h1>Saved queries</h1>
          <label className="search-box">
            <SearchIcon />
            <input
              ref={searchRef}
              type="search"
              placeholder="Search by name, tag, table or SQL text"
              aria-label="Search saved queries"
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              spellCheck={false}
            />
            <span className="m muted">{MOD} P</span>
          </label>
          <button className="btn" onClick={() => fileRef.current?.click()}>
            Import .sql
          </button>
          <input
            ref={fileRef}
            type="file"
            accept=".sql,text/plain"
            hidden
            onChange={(e) => {
              const f = e.target.files?.[0];
              e.target.value = "";
              if (f) importFile(f);
            }}
          />
          <button
            className="btn"
            onClick={() => {
              setEditing("");
              setError("");
            }}
          >
            New saved query
          </button>
        </header>
        {props.active && (
          <UnassignedNotice connection={props.connection} onMoved={() => props.onReload()} onToast={props.onToast} />
        )}
        {error && <div className="notice">{error}</div>}
        <div className="page-body">
          <nav className="objects saved-nav" aria-label="Folders and tags">
            <div className="objects-group">
              {navItem({ kind: "all" })}
              {navItem({ kind: "favorites" })}
              {navItem({ kind: "recent" })}
            </div>
            <section className="objects-group" aria-label="Folders">
              <div className="group-label">Folders</div>
              {folders.map((f) => navItem({ kind: "folder", folder: f }, folderLabel(f)))}
              {newFolder === null ? (
                <button className="objects-item muted" onClick={() => setNewFolder("")}>
                  <span>New folder</span>
                  <span aria-hidden="true">+</span>
                </button>
              ) : (
                <form
                  className="new-folder"
                  onSubmit={(e) => {
                    e.preventDefault();
                    const name = newFolder.trim();
                    if (!name) return setNewFolder(null);
                    act(async () => {
                      const f = await api.savedQueries.newFolder(name);
                      await onReload();
                      setNewFolder(null);
                      setFacet({ kind: "folder", folder: f });
                    });
                  }}
                >
                  <input
                    autoFocus
                    aria-label="Folder name"
                    placeholder="Folder name"
                    value={newFolder}
                    onChange={(e) => setNewFolder(e.target.value)}
                    onKeyDown={(e) => e.key === "Escape" && setNewFolder(null)}
                  />
                </form>
              )}
            </section>
            {tags.length > 0 && (
              <section className="objects-group" aria-label="Tags">
                <div className="group-label">Tags</div>
                {tags.map(([t]) => navItem({ kind: "tag", tag: t }))}
              </section>
            )}
            <div className="spacer" />
            <p className="muted saved-where">
              Each query is a plain .sql file in <span className="m">{saved?.dir ?? "~/rida/queries"}</span>, so the
              folder works with git.
            </p>
          </nav>
          <main className="saved-main">
            <div className="results-bar">
              <span className="results-title">{facetLabel(facet)}</span>
              <span className="results-meta">{shown.length} saved</span>
              <div className="spacer" />
              <button className="btn small" onClick={() => setSort((s) => (s === "lastRun" ? "name" : "lastRun"))}>
                Sort: {sort === "lastRun" ? "last run" : "name"}
              </button>
            </div>
            <div className="saved-scroll">{list}</div>
          </main>
          {editing !== null ? (
            <SavedEditor
              key={editing || "new"}
              query={editing ? (queries.find((q) => q.path === editing) ?? null) : null}
              folders={folders}
              defaultFolder={facet.kind === "folder" ? facet.folder : ""}
              onCancel={() => setEditing(null)}
              onSaved={async (q) => {
                await onReload();
                setSelected(q.path);
                setEditing(null);
              }}
              onDeleted={async () => {
                await onReload();
                setSelected(null);
                setEditing(null);
              }}
            />
          ) : current ? (
            <SavedDetails
              key={current.path}
              q={current}
              now={now}
              connection={props.connection}
              busy={props.busy}
              onEdit={() => setEditing(current.path)}
              onFavorite={() =>
                act(async () => {
                  await api.savedQueries.setFavorite(current.path, !current.favorite);
                  await onReload();
                })
              }
              onRun={(v) => props.onRun(current, v)}
              onExplain={props.onExplain && ((v) => props.onExplain?.(current, v))}
              onOpenInEditor={(v) => props.onOpenInEditor(current, v)}
              onToast={props.onToast}
            />
          ) : (
            <aside className="row-details saved-details" aria-label="Selected saved query">
              <div className="muted">Pick a saved query to see its SQL and run it.</div>
            </aside>
          )}
        </div>
      </div>
    </section>
  );
}

function SearchIcon() {
  return (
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
  );
}

/** SQL with keywords, parameters and strings coloured, as in the design. */
export function SqlText({ sql }: { sql: string }) {
  return (
    <pre className="m sql-text">
      {highlightSql(sql).map((p, i) =>
        p.kind ? (
          <span key={i} className={`sql-${p.kind}`}>
            {p.text}
          </span>
        ) : (
          p.text
        ),
      )}
    </pre>
  );
}

/** Inputs for a query's parameters. An empty value is sent as NULL. */
export function ParamFields({
  params,
  values,
  onChange,
}: {
  params: SavedParamData[];
  values: Record<string, string>;
  onChange: (name: string, value: string) => void;
}) {
  return (
    <>
      {params.map((p) => (
        <label key={p.name} className="param-field">
          <span className="m">
            :{p.name} {p.type && <span className="muted">{p.type}</span>}
          </span>
          {p.choices.length > 1 ? (
            <select className="m" value={values[p.name] ?? ""} onChange={(e) => onChange(p.name, e.target.value)}>
              {p.choices.map((c) => (
                <option key={c}>{c}</option>
              ))}
            </select>
          ) : (
            <input
              className="m"
              value={values[p.name] ?? ""}
              placeholder="NULL"
              spellCheck={false}
              onChange={(e) => onChange(p.name, e.target.value)}
            />
          )}
        </label>
      ))}
    </>
  );
}

function SavedDetails({
  q,
  now,
  connection,
  busy,
  onEdit,
  onFavorite,
  onRun,
  onExplain,
  onOpenInEditor,
  onToast,
}: {
  q: SavedQueryData;
  now: Date;
  connection: string;
  busy: boolean;
  onEdit: () => void;
  onFavorite: () => void;
  onRun: (values: Record<string, string>) => void;
  onExplain?: (values: Record<string, string>) => void;
  onOpenInEditor: (values: Record<string, string>) => void;
  onToast: (msg: string) => void;
}) {
  const [values, setValues] = useState(() => initialValues(q.params));
  const run = q.lastRun;
  return (
    <aside
      className="row-details saved-details"
      aria-label="Selected saved query"
      onKeyDown={(e) => {
        if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && !busy) {
          e.preventDefault();
          e.stopPropagation();
          onRun(values);
        }
      }}
    >
      <div className="saved-title">
        <h2>{q.name}</h2>
        <div className="spacer" />
        <button className={`btn small${q.favorite ? " on" : ""}`} aria-pressed={q.favorite} onClick={onFavorite}>
          {q.favorite ? "★ Favorite" : "Favorite"}
        </button>
        <button className="btn small" onClick={onEdit}>
          Edit
        </button>
      </div>
      {q.tags.length > 0 && (
        <div className="saved-tags">
          {q.tags.map((t) => (
            <span key={t} className="tag">
              {t}
            </span>
          ))}
        </div>
      )}
      {q.description && <p className="muted saved-description">{q.description}</p>}
      <SqlText sql={q.sql} />
      <section className="saved-params" aria-label="Parameters">
        {q.params.length > 0 && (
          <>
            <h3>Parameters</h3>
            <p className="muted">
              Filled in each time the query runs. Sent as bound values, never pasted into the SQL.
            </p>
            <div className="param-grid">
              <ParamFields
                params={q.params}
                values={values}
                onChange={(n, v) => setValues((x) => ({ ...x, [n]: v }))}
              />
            </div>
          </>
        )}
        <div className="saved-actions">
          <button
            className="btn primary"
            disabled={busy}
            onClick={() => onRun(values)}
            title={busy ? "A query is running" : undefined}
          >
            Run <span className="kbd">{MOD} Enter</span>
          </button>
          <button className="btn" onClick={() => onOpenInEditor(values)}>
            Open in editor
          </button>
          {onExplain && (
            <button className="btn" disabled={busy} onClick={() => onExplain(values)}>
              Explain
            </button>
          )}
          <AddToBoard query={q.path} onToast={onToast} />
        </div>
        <div className="muted">
          Runs on {connection}
          {run && (
            <>
              {" · "}last run {fmtLastRun(run.at, now).replace(/^(Today|Yesterday|Last)/, (w) => w.toLowerCase())} ·{" "}
              {run.state === "done"
                ? `${fmtMs(run.elapsedMs)} · ${run.rows.toLocaleString("en-US")} ${run.rows === 1 ? "row" : "rows"}`
                : run.state}
              {run.connection && run.connection !== connection && ` on ${run.connection}`}
            </>
          )}
        </div>
      </section>
      <section className="row-refs">
        <h3>File</h3>
        <dl className="history-facts">
          <dt>Path</dt>
          <dd className="m">{q.path}</dd>
          <dt>For</dt>
          <dd>{q.connection || "Any connection"}</dd>
          <dt>Changed</dt>
          <dd>{fmtLastRun(q.changed, now).replace("Never run", "")}</dd>
        </dl>
      </section>
    </aside>
  );
}

/** Writes "a | b" for a parameter's choices, or its default. */
const choicesText = (p: SavedParamData) => (p.choices.length > 1 ? p.choices.join(" | ") : p.default);

/** The form to write a saved query, or to change one. */
export function SavedEditor({
  query,
  folders,
  defaultFolder = "",
  initialSql = "",
  onCancel,
  onSaved,
  onDeleted,
}: {
  /** The query to change; null writes a new one. */
  query: SavedQueryData | null;
  folders: string[];
  defaultFolder?: string;
  initialSql?: string;
  onCancel: () => void;
  onSaved: (q: SavedQueryData) => void | Promise<void>;
  onDeleted?: () => void | Promise<void>;
}) {
  const [name, setName] = useState(query?.name ?? "");
  const [folder, setFolder] = useState(query?.folder ?? defaultFolder);
  const [tags, setTags] = useState(query?.tags.join(", ") ?? "");
  const [description, setDescription] = useState(query?.description ?? "");
  const [sql, setSql] = useState(query?.sql ?? initialSql);
  const [decl, setDecl] = useState<Record<string, { type: string; value: string }>>(() =>
    Object.fromEntries((query?.params ?? []).map((p) => [p.name, { type: p.type, value: choicesText(p) }])),
  );
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const names = paramNames(sql);
  const folderOptions = [...new Set(["", ...folders, folder])];

  async function save() {
    setSaving(true);
    setError("");
    try {
      const params: SavedParamData[] = names.map((n) => {
        const d = decl[n] ?? { type: "", value: "" };
        const parts = d.value.split("|").map((s) => s.trim());
        return {
          name: n,
          type: d.type.trim(),
          default: parts[0] ?? "",
          choices: parts.length > 1 ? parts : [],
        };
      });
      const q = await api.savedQueries.save(
        {
          path: query?.path ?? "",
          folder: folder.trim(),
          name,
          description,
          tags: tags
            .split(",")
            .map((t) => t.trim())
            .filter(Boolean),
          params,
          sql,
          changed: query?.changed ?? "",
          favorite: query?.favorite ?? false,
          lastRun: query?.lastRun ?? null,
        },
        query?.path ?? "",
      );
      await onSaved(q);
    } catch (err) {
      setError(message(err));
    } finally {
      setSaving(false);
    }
  }

  return (
    <form
      className="row-details saved-details saved-editor"
      aria-label={query ? `Edit ${query.name}` : "New saved query"}
      onSubmit={(e) => {
        e.preventDefault();
        save();
      }}
      onKeyDown={(e) => {
        if (e.key === "Escape") onCancel();
      }}
    >
      <h2>{query ? "Edit saved query" : "New saved query"}</h2>
      <label className="form-field">
        <span>Name</span>
        <input
          value={name}
          onChange={(e) => setName(e.target.value)}
          autoFocus
          placeholder="Unpaid orders older than N days"
        />
      </label>
      <div className="form-row">
        <label className="form-field">
          <span>Folder</span>
          <input
            list="saved-folders"
            value={folder}
            onChange={(e) => setFolder(e.target.value)}
            placeholder="Top level"
            spellCheck={false}
          />
          <datalist id="saved-folders">
            {folderOptions.filter(Boolean).map((f) => (
              <option key={f} value={f} />
            ))}
          </datalist>
        </label>
        <label className="form-field">
          <span>Tags</span>
          <input value={tags} onChange={(e) => setTags(e.target.value)} placeholder="orders, support" />
        </label>
      </div>
      <label className="form-field">
        <span>Description</span>
        <textarea rows={2} value={description} onChange={(e) => setDescription(e.target.value)} />
      </label>
      <label className="form-field">
        <span>
          SQL <span className="muted">· write :name for a value asked for at each run</span>
        </span>
        <textarea
          className="m"
          rows={9}
          value={sql}
          spellCheck={false}
          autoCapitalize="off"
          autoCorrect="off"
          onChange={(e) => setSql(e.target.value)}
        />
      </label>
      {names.length > 0 && (
        <fieldset className="param-decls">
          <legend>Parameters</legend>
          <div className="param-decl head muted">
            <span>Name</span>
            <span>Type</span>
            <span>Default, or choices as a | b</span>
          </div>
          {names.map((n) => {
            const d = decl[n] ?? { type: "", value: "" };
            const set = (k: "type" | "value", v: string) => setDecl((x) => ({ ...x, [n]: { ...d, [k]: v } }));
            return (
              <div key={n} className="param-decl">
                <span className="m">:{n}</span>
                <input
                  className="m"
                  aria-label={`Type of :${n}`}
                  placeholder="any"
                  value={d.type}
                  onChange={(e) => set("type", e.target.value)}
                />
                <input
                  className="m"
                  aria-label={`Default of :${n}`}
                  value={d.value}
                  onChange={(e) => set("value", e.target.value)}
                />
              </div>
            );
          })}
        </fieldset>
      )}
      {error && <div className="history-error">{error}</div>}
      <div className="saved-actions">
        <button className="btn primary" type="submit" disabled={saving || !name.trim()}>
          {saving ? "Saving…" : "Save"}
        </button>
        <button className="btn" type="button" onClick={onCancel}>
          Cancel
        </button>
        <div className="spacer" />
        {query &&
          onDeleted &&
          (confirmDelete ? (
            <>
              <span className="muted">Delete {query.path}?</span>
              <button
                className="btn danger"
                type="button"
                onClick={async () => {
                  try {
                    await api.savedQueries.remove(query.path);
                    await onDeleted();
                  } catch (err) {
                    setError(message(err));
                  }
                }}
              >
                Delete
              </button>
              <button className="btn" type="button" onClick={() => setConfirmDelete(false)}>
                Keep
              </button>
            </>
          ) : (
            <button className="btn" type="button" onClick={() => setConfirmDelete(true)}>
              Delete…
            </button>
          ))}
      </div>
    </form>
  );
}
