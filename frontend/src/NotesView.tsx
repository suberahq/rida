import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  api,
  ObjectKind,
  TermKind,
  type DbObject,
  type NotesData,
  type SessionInfo,
  type TableNotes,
  type Term,
  type TermTryData,
} from "./api";
import { SqlCode } from "./SqlCode";

interface Props {
  id: string;
  active: boolean;
  session: SessionInfo;
  /** The connection's name as shown. */
  connection: string;
  /** The database's tables, from the object list. */
  objects: DbObject[];
  /** Another tab's query is running; catalog reads wait for it. */
  busyElsewhere: boolean;
  onOpenSQL: (sql: string) => void;
  onToast: (text: string) => void;
}

type Selection = { kind: "term"; name: string } | { kind: "new" } | { kind: "table"; key: string } | null;

interface TermForm {
  name: string;
  kind: TermKind;
  meaning: string;
  sql: string;
  aliases: string;
  timeColumn: string;
}

interface Col {
  name: string;
  type: string;
}

const errText = (err: unknown) => (err instanceof Error ? err.message : String(err));
const lower = (s: string) => s.toLowerCase();
const tableKey = (o: { schema: string; name: string }) => (o.schema ? `${o.schema}.${o.name}` : o.name);
const shortName = (key: string) => key.replace(/^public\./, "");

function formOf(t?: Term): TermForm {
  return {
    name: t?.name ?? "",
    kind: t?.kind === TermKind.TermFilter ? TermKind.TermFilter : TermKind.TermMetric,
    meaning: t?.meaning ?? "",
    sql: t?.sql ?? "",
    aliases: (t?.aliases ?? []).join(", "),
    timeColumn: t?.timeColumn ?? "",
  };
}

function termOf(f: TermForm): Term {
  return {
    name: f.name.trim(),
    kind: f.kind,
    meaning: f.meaning,
    sql: f.sql,
    aliases: f.aliases
      .split(",")
      .map((a) => a.trim())
      .filter(Boolean),
    timeColumn: f.timeColumn,
    draft: false,
  };
}

const sameForm = (a: TermForm, b: TermForm) => JSON.stringify(a) === JSON.stringify(b);

/** Columns named table.column or schema.table.column in a term's SQL. */
function columnRefs(sql: string): { table: string; column: string }[] {
  const out: { table: string; column: string }[] = [];
  for (const m of sql.matchAll(/\b([A-Za-z_]\w*)\.([A-Za-z_]\w*)(?:\.([A-Za-z_]\w*))?\b/g)) {
    const ref = m[3] ? { table: `${m[1]}.${m[2]}`, column: m[3] } : { table: m[1], column: m[2] };
    if (!out.some((r) => r.table === ref.table && r.column === ref.column)) out.push(ref);
  }
  return out;
}

/** The question "Try it" starts with, from the term's first word. */
function sampleQuestion(f: TermForm): string {
  const word = f.aliases.split(",")[0]?.trim() || f.name.trim().toLowerCase();
  if (!word) return "";
  if (f.kind === TermKind.TermFilter) return `${word} by week, last 8 weeks`;
  return f.timeColumn ? `${word} by month this year` : `${word} in total`;
}

/**
 * NotesView is the design's semantic notes page: the terms a team uses
 * about its data, with how to compute each, and notes on its columns.
 * They are kept per connection in a YAML file, and Ask Rida reads the
 * reviewed ones; what Rida drafts waits for someone to review it.
 */
export function NotesView({ id, active, session, connection, objects, busyElsewhere, onOpenSQL, onToast }: Props) {
  const [data, setData] = useState<NotesData | null>(null);
  const [error, setError] = useState("");
  const [sel, setSel] = useState<Selection>(null);
  const [pending, setPending] = useState<Selection | undefined>(undefined);
  const [filter, setFilter] = useState("");
  const [form, setForm] = useState<TermForm>(formOf());
  const [table, setTable] = useState<TableNotes>({ note: "", columns: {} });
  const [saving, setSaving] = useState(false);
  const [drafting, setDrafting] = useState("");
  const [columns, setColumns] = useState<Record<string, Col[]>>({});
  const [focusColumn, setFocusColumn] = useState<{ name: string; n: number } | null>(null);
  const loaded = useRef("");
  const meaningRef = useRef<HTMLTextAreaElement>(null);

  const tables = useMemo(
    () => objects.filter((o) => o.kind === ObjectKind.KindTable).sort((a, b) => tableKey(a).localeCompare(tableKey(b))),
    [objects],
  );

  async function load() {
    try {
      const d = await api.notes.get(session.id);
      setData(d);
      setError("");
      return d;
    } catch (err) {
      setError(errText(err));
      return null;
    }
  }

  useEffect(() => {
    if (!active || loaded.current === session.id) return;
    loaded.current = session.id;
    setData(null);
    setSel(null);
    setColumns({});
    load().then((d) => {
      if (!d) return;
      if (d.terms.length > 0) pick({ kind: "term", name: d.terms[0].name }, d);
    });
  }, [active, session.id]);

  // Columns come from the schema, read once per schema while the page is
  // shown; a running query delays it.
  useEffect(() => {
    if (!active || busyElsewhere) return;
    const schemas = [...new Set(tables.map((t) => t.schema))].filter((s) => !(s in columns));
    if (schemas.length === 0) return;
    let stale = false;
    (async () => {
      const next: Record<string, Col[]> = {};
      for (const schema of schemas.slice(0, 8)) {
        try {
          const info = await api.schema(session.id, schema);
          for (const t of info.tables)
            next[tableKey(t.object)] = t.columns.map((c) => ({ name: c.name, type: c.type }));
          next[schema] = [];
        } catch {
          return;
        }
      }
      if (!stale) setColumns((c) => ({ ...c, ...next }));
    })();
    return () => {
      stale = true;
    };
  }, [active, busyElsewhere, tables, session.id]);

  const savedTerm = sel?.kind === "term" ? data?.terms.find((t) => lower(t.name) === lower(sel.name)) : undefined;
  const savedTable: TableNotes = (sel?.kind === "table" && data?.tables[sel.key]) || { note: "", columns: {} };
  const termDirty = (sel?.kind === "term" || sel?.kind === "new") && !sameForm(form, formOf(savedTerm));
  const tableDirty =
    sel?.kind === "table" && JSON.stringify(tidyTable(table)) !== JSON.stringify(tidyTable(savedTable));
  const dirty = termDirty || tableDirty;

  function pick(next: Selection, d = data) {
    setSel(next);
    setPending(undefined);
    if (next?.kind === "term") setForm(formOf(d?.terms.find((t) => lower(t.name) === lower(next.name))));
    if (next?.kind === "new") setForm(formOf());
    if (next?.kind === "table") {
      const t = d?.tables[next.key];
      setTable({ note: t?.note ?? "", columns: { ...(t?.columns ?? {}) } });
    }
  }

  /** Moves to another item, asking first when this one has changes. */
  function go(next: Selection) {
    if (dirty) setPending(next);
    else pick(next);
  }

  async function saveTerm(): Promise<boolean> {
    setSaving(true);
    try {
      const t = termOf(form);
      const d = await api.notes.saveTerm(session.id, sel?.kind === "term" ? sel.name : "", t);
      setData(d);
      pick({ kind: "term", name: t.name }, d);
      onToast(savedTerm?.draft ? `Reviewed ${t.name}; Ask Rida uses it now` : `Saved ${t.name}`);
      return true;
    } catch (err) {
      onToast(errText(err));
      return false;
    } finally {
      setSaving(false);
    }
  }

  async function saveTable(t = table): Promise<boolean> {
    if (sel?.kind !== "table") return false;
    setSaving(true);
    try {
      const d = await api.notes.saveTable(session.id, sel.key, t);
      setData(d);
      pick(sel, d);
      onToast(`Saved the notes on ${shortName(sel.key)}`);
      return true;
    } catch (err) {
      onToast(errText(err));
      return false;
    } finally {
      setSaving(false);
    }
  }

  async function deleteTerm() {
    if (sel?.kind !== "term") return;
    try {
      const d = await api.notes.deleteTerm(session.id, sel.name);
      setData(d);
      onToast(`Deleted ${sel.name}`);
      pick(d.terms[0] ? { kind: "term", name: d.terms[0].name } : null, d);
    } catch (err) {
      onToast(errText(err));
    }
  }

  async function draft(forTables: string[]) {
    setDrafting(forTables.length === 1 ? shortName(forTables[0]) : "all");
    try {
      const r = await api.notes.draft(session.id, forTables);
      setData(r.notes);
      if (sel) pick(sel, r.notes);
      const what = [
        r.columns > 0 && `${r.columns} column ${r.columns === 1 ? "note" : "notes"}`,
        r.terms > 0 && `${r.terms} ${r.terms === 1 ? "term" : "terms"}`,
      ].filter(Boolean);
      onToast(what.length ? `Rida drafted ${what.join(" and ")} to review` : "Rida found nothing new to note");
      if (!sel && r.terms > 0) {
        const t = r.notes.terms.find((x) => x.draft);
        if (t) pick({ kind: "term", name: t.name }, r.notes);
      }
    } catch (err) {
      onToast(errText(err));
    } finally {
      setDrafting("");
    }
  }

  async function settle(save: boolean) {
    const next = pending;
    if (next === undefined) return;
    if (save && !(termDirty ? await saveTerm() : await saveTable())) return;
    pick(next);
  }

  const head = (
    <header className="page-head">
      <h1>Semantic notes</h1>
      <span className="notes-conn">{connection.split(" · ")[0]}</span>
      <div className="spacer" />
      {data && (
        <span className="muted">
          {plural(data.terms.length, "term")} · {plural(countNotes(data), "column note")}
        </span>
      )}
      <button
        className="btn"
        disabled={!data || drafting !== ""}
        onClick={() => draft([])}
        title="Rida reads the tables' structure, never rows, and drafts notes for you to review"
      >
        {drafting === "all" ? "Drafting…" : "Draft notes with Rida"}
      </button>
      <button className="btn primary" disabled={!data} onClick={() => go({ kind: "new" })}>
        New term
      </button>
    </header>
  );

  const shell = (body: React.ReactNode) => (
    <div
      className={`tab-view notes-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Semantic notes"
      inert={!active}
    >
      {head}
      {body}
    </div>
  );

  if (error && !data) return shell(<div className="message failed notes-empty">{error}</div>);
  if (!data) return shell(<p className="muted notes-empty">Reading the notes…</p>);

  const f = lower(filter.trim());
  const terms = data.terms.filter(
    (t) => !f || lower(t.name).includes(f) || t.aliases.some((a) => lower(a).includes(f)),
  );
  const noted = new Set(Object.keys(data.tables));
  const tableKeys = [...new Set([...tables.map(tableKey), ...noted])]
    .filter((k) => !f || lower(k).includes(f))
    .sort((a, b) => Number(noted.has(b)) - Number(noted.has(a)) || a.localeCompare(b));

  return shell(
    <div className="notes-body">
      <nav className="notes-nav" aria-label="Terms and tables">
        <input
          type="search"
          className="input"
          placeholder="Filter terms and tables"
          aria-label="Filter terms and tables"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
        <div className="notes-group">
          <div className="g">Terms</div>
          {terms.length === 0 && <p className="muted">{f ? "No term matches." : "No terms yet."}</p>}
          {terms.map((t) => {
            const on = sel?.kind === "term" && lower(sel.name) === lower(t.name);
            return (
              <button
                key={t.name}
                className={`notes-item${on ? " on" : ""}`}
                aria-current={on ? "true" : undefined}
                onClick={() => go({ kind: "term", name: t.name })}
              >
                <span>{t.name}</span>
                <span className="muted">{t.draft ? "draft" : t.kind}</span>
              </button>
            );
          })}
        </div>
        <div className="notes-group">
          <div className="g">Table notes</div>
          {tableKeys.length === 0 && <p className="muted">No tables.</p>}
          {tableKeys.slice(0, 200).map((k) => {
            const on = sel?.kind === "table" && sel.key === k;
            const t = data.tables[k];
            const n = Object.keys(t?.columns ?? {}).length;
            const cols = columns[k];
            const drafts = Object.values(t?.columns ?? {}).filter((c) => c.draft).length;
            return (
              <button
                key={k}
                className={`notes-item m${on ? " on" : ""}`}
                aria-current={on ? "true" : undefined}
                onClick={() => go({ kind: "table", key: k })}
                title={k}
              >
                <span className="notes-item-name">{shortName(k)}</span>
                <span className="muted">
                  {drafts > 0
                    ? `${drafts} to review`
                    : n === 0 && !t?.note
                      ? "none yet"
                      : cols
                        ? `${n} of ${cols.length}`
                        : `${n}`}
                </span>
              </button>
            );
          })}
        </div>
        <div className="spacer" />
        <p className="muted notes-file">
          Saved as <span className="m">{data.file}</span>, so the team can review changes in git.
        </p>
      </nav>
      {pending !== undefined && (
        <div className="notes-pending" role="alertdialog" aria-label="Unsaved changes">
          <span>
            {sel?.kind === "table"
              ? `The notes on ${shortName(sel.key)} have`
              : `${form.name.trim() || "The new term"} has`}{" "}
            unsaved changes.
          </span>
          <button className="btn primary" disabled={saving} onClick={() => settle(true)}>
            Save
          </button>
          <button className="btn" onClick={() => settle(false)}>
            Discard
          </button>
          <button className="btn" onClick={() => setPending(undefined)}>
            Keep editing
          </button>
        </div>
      )}
      {sel === null && (
        <main className="notes-main">
          <div className="notes-intro">
            <h2>Teach Rida your team's words</h2>
            <p className="muted">
              A term is a word your team uses about its data, such as revenue or active customer, with the SQL that
              computes it. When a question to Ask Rida uses a term, Rida uses its SQL instead of guessing. Column notes
              say what a column holds that its name does not: units, what each status means, traps to avoid.
            </p>
            <div className="notes-intro-actions">
              <button className="btn primary" onClick={() => go({ kind: "new" })}>
                New term
              </button>
              <button className="btn" disabled={drafting !== ""} onClick={() => draft([])}>
                {drafting === "all" ? "Drafting…" : "Draft notes with Rida"}
              </button>
            </div>
          </div>
        </main>
      )}
      {(sel?.kind === "term" || sel?.kind === "new") && (
        <TermEditor
          key={sel.kind === "term" ? `t:${sel.name}` : "new"}
          session={session}
          isNew={sel.kind === "new"}
          saved={savedTerm}
          form={form}
          setForm={setForm}
          dirty={termDirty}
          saving={saving}
          data={data}
          meaningRef={meaningRef}
          onSave={saveTerm}
          onDelete={deleteTerm}
          onOpenSQL={onOpenSQL}
          onEditColumn={(t, c) => {
            const found = tables.find((o) => tableKey(o) === t) ?? tables.find((o) => o.name === t);
            go({ kind: "table", key: found ? tableKey(found) : t });
            setFocusColumn({ name: c, n: Date.now() });
          }}
        />
      )}
      {sel?.kind === "table" && (
        <TableEditor
          key={sel.key}
          tableName={sel.key}
          cols={columns[sel.key]}
          notes={table}
          setNotes={setTable}
          dirty={tableDirty}
          saving={saving}
          drafting={drafting === shortName(sel.key)}
          busy={drafting !== ""}
          focus={focusColumn}
          onSave={() => saveTable()}
          onKeepDrafts={() => {
            const cols = Object.fromEntries(Object.entries(table.columns).map(([k, v]) => [k, { ...v, draft: false }]));
            const next = { ...table, columns: cols };
            setTable(next);
            saveTable(next);
          }}
          onDraft={() => draft([sel.key])}
        />
      )}
    </div>,
  );
}

function tidyTable(t: TableNotes) {
  const cols = Object.entries(t.columns)
    .filter(([, v]) => v.note.trim() !== "")
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => [k, v.note.trim(), v.draft]);
  return { note: t.note.trim(), cols };
}

function countNotes(d: NotesData): number {
  return Object.values(d.tables).reduce((n, t) => n + Object.keys(t.columns).length, 0);
}

function plural(n: number, word: string) {
  return `${n} ${word}${n === 1 ? "" : "s"}`;
}

interface TermEditorProps {
  session: SessionInfo;
  isNew: boolean;
  saved?: Term;
  form: TermForm;
  setForm: (f: TermForm) => void;
  dirty: boolean;
  saving: boolean;
  data: NotesData;
  meaningRef: React.RefObject<HTMLTextAreaElement | null>;
  onSave: () => void;
  onDelete: () => void;
  onOpenSQL: (sql: string) => void;
  onEditColumn: (table: string, column: string) => void;
}

function TermEditor(p: TermEditorProps) {
  const { form, setForm, saved, data } = p;
  const set = (k: keyof TermForm) => (e: { target: { value: string } }) => setForm({ ...form, [k]: e.target.value });
  const refs = columnRefs(`${form.sql} ${form.timeColumn}`);
  const noteFor = (table: string, column: string) => {
    const t = data.tables[table] ?? data.tables[`public.${table}`];
    return t?.columns[column];
  };
  const asked = saved ? (data.asked[lower(saved.name)] ?? 0) : 0;
  const inSaved = saved ? (data.saved[lower(saved.name)] ?? 0) : 0;
  const status = p.isNew ? null : saved?.draft ? (
    <span className="notes-badge draft">Draft from Rida: review, then save</span>
  ) : (
    <span className="notes-badge ok">Verified by you</span>
  );

  return (
    <>
      <main className="notes-main">
        <div className="notes-title">
          <input
            className="notes-name"
            aria-label="Term name"
            placeholder="Name, as people say it"
            value={form.name}
            onChange={set("name")}
            autoFocus={p.isNew}
            style={{ width: `${Math.max(10, form.name.length + 2)}ch` }}
          />
          {status}
          <div className="spacer" />
          {!p.isNew && (
            <button className="btn" onClick={p.onDelete}>
              Delete
            </button>
          )}
          <button
            className={`btn${p.dirty || saved?.draft ? " primary" : ""}`}
            disabled={p.saving || !form.name.trim() || (!p.dirty && !saved?.draft)}
            onClick={p.onSave}
          >
            {p.saving ? "Saving…" : saved?.draft && !p.dirty ? "Keep this term" : "Save"}
          </button>
        </div>
        <div className="segmented notes-kind" role="group" aria-label="Kind">
          {[
            [TermKind.TermMetric, "Metric", "A number to compute, such as revenue"],
            [TermKind.TermFilter, "Filter", "Rows to pick, such as active customers"],
          ].map(([k, label, title]) => (
            <button
              key={k}
              aria-pressed={form.kind === k}
              title={title}
              onClick={() => setForm({ ...form, kind: k as TermKind })}
            >
              {label}
            </button>
          ))}
        </div>
        <label className="notes-field">
          What it means
          <textarea
            ref={p.meaningRef}
            className="input"
            rows={3}
            value={form.meaning}
            onChange={set("meaning")}
            placeholder="What counts and what does not, in plain words"
          />
        </label>
        <label className="notes-field">
          How to calculate it
          <textarea
            className="input m notes-sql"
            rows={3}
            spellCheck={false}
            value={form.sql}
            onChange={set("sql")}
            placeholder={
              form.kind === TermKind.TermMetric
                ? "sum(orders.total) FILTER (WHERE orders.status = 'paid')"
                : "orders.status = 'pending' AND orders.created_at < now() - interval '1 day'"
            }
          />
          <span className="muted notes-hint">
            {form.kind === TermKind.TermMetric ? "An aggregate expression" : "A condition"}; name columns as
            table.column.
          </span>
        </label>
        <div className="notes-pair">
          <label className="notes-field">
            Also called
            <input className="input" value={form.aliases} onChange={set("aliases")} placeholder="revenue, sales" />
          </label>
          <label className="notes-field">
            Time column
            <input
              className="input m"
              value={form.timeColumn}
              onChange={set("timeColumn")}
              placeholder="orders.created_at"
              spellCheck={false}
            />
          </label>
        </div>
        {refs.length > 0 && (
          <div className="notes-used">
            <div className="notes-used-head">Column notes used by this term</div>
            {refs.map((r) => {
              const n = noteFor(r.table, r.column);
              return (
                <div className="notes-kv" key={`${r.table}.${r.column}`}>
                  <span>
                    <span className="m">
                      {r.table}.{r.column}
                    </span>{" "}
                    <span className="muted">
                      {n ? n.note : "No note yet"}
                      {n?.draft && " (draft)"}
                    </span>
                  </span>
                  <button className="link-btn" onClick={() => p.onEditColumn(r.table, r.column)}>
                    {n ? "Edit" : "Add"}
                  </button>
                </div>
              );
            })}
          </div>
        )}
      </main>
      <aside className="notes-side" aria-label="How Rida uses this term">
        <TryIt
          session={p.session}
          previous={p.isNew ? "" : (saved?.name ?? "")}
          form={form}
          onOpenSQL={p.onOpenSQL}
          onAddNote={(note) => setForm({ ...form, meaning: `${form.meaning.trim()} ${note}`.trim() })}
          onWriteNote={() => p.meaningRef.current?.focus()}
        />
        {saved && !saved.draft && (
          <div className="card notes-card">
            <b>Used in</b>
            <span className="muted">
              {plural(inSaved, "saved query")} and {plural(asked, "Ask Rida question")} in the last 30 days.
            </span>
          </div>
        )}
        {saved?.draft && (
          <div className="card notes-card">
            <b>Not used yet</b>
            <span className="muted">
              Rida wrote this from the tables' structure. Ask Rida uses it once you check the SQL and save it.
            </span>
          </div>
        )}
      </aside>
    </>
  );
}

function TryIt(p: {
  session: SessionInfo;
  previous: string;
  form: TermForm;
  onOpenSQL: (sql: string) => void;
  onAddNote: (note: string) => void;
  onWriteNote: () => void;
}) {
  const [question, setQuestion] = useState(() => sampleQuestion(p.form));
  const [touched, setTouched] = useState(false);
  const [result, setResult] = useState<TermTryData | null>(null);
  const [error, setError] = useState("");
  const [running, setRunning] = useState(false);
  const [added, setAdded] = useState<string[]>([]);

  // Until the question is typed, it follows the term's words.
  useEffect(() => {
    if (!touched) setQuestion(sampleQuestion(p.form));
  }, [p.form.name, p.form.aliases, p.form.kind, p.form.timeColumn]);

  async function run() {
    setRunning(true);
    setError("");
    try {
      setResult(await api.notes.try(p.session.id, p.previous, termOf(p.form), question));
      setAdded([]);
    } catch (err) {
      setError(errText(err));
      setResult(null);
    } finally {
      setRunning(false);
    }
  }

  return (
    <>
      <div className="notes-side-title">Try it</div>
      <form
        className="notes-try"
        onSubmit={(e) => {
          e.preventDefault();
          run();
        }}
      >
        <label className="notes-field">
          Question
          <input
            className="input"
            value={question}
            onChange={(e) => {
              setTouched(true);
              setQuestion(e.target.value);
            }}
            placeholder="revenue by month this year"
          />
        </label>
        <button
          className="btn"
          type="submit"
          disabled={running || !question.trim() || !p.form.name.trim() || !p.form.sql.trim()}
          title="Ask Rida writes the SQL with this term as it is now, saved or not. It is planned, not run."
        >
          {running ? "Writing the SQL…" : "Show the SQL"}
        </button>
      </form>
      {!p.form.sql.trim() && !result && <p className="muted">Write how to calculate the term to try it.</p>}
      {error && <div className="message failed">{error}</div>}
      {result && (
        <>
          <div className={`notes-try-sql${result.checked ? " ok" : " bad"}`}>
            <SqlCode sql={result.sql} />
          </div>
          <div className="notes-try-meta">
            <span className={result.checked ? "ok" : "bad-text"}>
              {result.checked ? "The database planned it without errors." : `Not planned: ${result.checkDetail}`}
            </span>
            <button className="link-btn" onClick={() => p.onOpenSQL(result.sql)}>
              Open in a query tab
            </button>
          </div>
          {result.explanation && <p className="muted notes-try-why">{result.explanation}</p>}
          {result.decision && (
            <div className="card notes-decide">
              <b>One thing to decide</b>
              <span>{result.decision}</span>
              <div className="notes-decide-actions">
                {result.options.map((o) => (
                  <button
                    key={o.label}
                    className="btn"
                    disabled={added.includes(o.label)}
                    title={`Adds to the meaning: ${o.note}`}
                    onClick={() => {
                      p.onAddNote(o.note);
                      setAdded([...added, o.label]);
                    }}
                  >
                    {added.includes(o.label) ? "Added to the meaning" : o.label}
                  </button>
                ))}
                <button className="btn" onClick={p.onWriteNote}>
                  Add a note
                </button>
              </div>
            </div>
          )}
        </>
      )}
    </>
  );
}

interface TableEditorProps {
  tableName: string;
  cols?: Col[];
  notes: TableNotes;
  setNotes: (t: TableNotes) => void;
  dirty: boolean;
  saving: boolean;
  drafting: boolean;
  busy: boolean;
  focus: { name: string; n: number } | null;
  onSave: () => void;
  onKeepDrafts: () => void;
  onDraft: () => void;
}

function TableEditor(p: TableEditorProps) {
  const { notes, setNotes } = p;
  const inputs = useRef<Record<string, HTMLTextAreaElement | null>>({});
  // Columns from the schema, then any noted column the schema no longer has.
  const cols: Col[] = [...(p.cols ?? [])];
  for (const c of Object.keys(notes.columns)) if (!cols.some((x) => x.name === c)) cols.push({ name: c, type: "" });
  const drafts = Object.values(notes.columns).filter((c) => c.draft).length;
  const n = Object.values(notes.columns).filter((c) => c.note.trim()).length;

  useEffect(() => {
    if (p.focus) inputs.current[p.focus.name]?.focus();
  }, [p.focus, p.cols]);

  // Each note's box is as tall as its text, so a long note shows whole.
  useLayoutEffect(() => {
    for (const el of Object.values(inputs.current)) {
      if (!el) continue;
      el.style.height = "auto";
      el.style.height = `${el.scrollHeight + 2}px`;
    }
  });

  function setColumn(name: string, note: string | null) {
    const next = { ...notes.columns };
    if (note === null) delete next[name];
    else next[name] = { note, draft: false };
    setNotes({ ...notes, columns: next });
  }

  return (
    <>
      <main className="notes-main">
        <div className="notes-title">
          <span className="notes-table-name m">{shortName(p.tableName)}</span>
          {drafts > 0 && <span className="notes-badge draft">{plural(drafts, "draft")} from Rida to review</span>}
          <div className="spacer" />
          {drafts > 0 && (
            <button className="btn" disabled={p.saving} onClick={p.onKeepDrafts}>
              Keep all drafts
            </button>
          )}
          <button className={`btn${p.dirty ? " primary" : ""}`} disabled={p.saving || !p.dirty} onClick={p.onSave}>
            {p.saving ? "Saving…" : "Save"}
          </button>
        </div>
        <label className="notes-field">
          About this table
          <textarea
            className="input"
            rows={2}
            value={notes.note}
            onChange={(e) => setNotes({ ...notes, note: e.target.value })}
            placeholder="What a row is, and anything to know before querying it"
          />
        </label>
        <div className="notes-used">
          <div className="notes-used-head">
            Columns <span className="muted">{p.cols ? `${n} of ${p.cols.length} noted` : `${n} noted`}</span>
          </div>
          {!p.cols && cols.length === 0 && <p className="muted">Reading the columns…</p>}
          {cols.map((c) => {
            const note = notes.columns[c.name];
            return (
              <div className={`notes-col${note?.draft ? " draft" : ""}`} key={c.name}>
                <span className="m notes-col-name" title={c.type}>
                  {c.name} <span className="muted">{c.type || "not in the table now"}</span>
                </span>
                <textarea
                  ref={(el) => {
                    inputs.current[c.name] = el;
                  }}
                  className="input notes-col-note"
                  rows={1}
                  aria-label={`Note on ${c.name}`}
                  value={note?.note ?? ""}
                  placeholder="What the name and type leave out"
                  onChange={(e) => setColumn(c.name, e.target.value)}
                />
                {note?.draft && (
                  <span className="notes-col-draft">
                    <span className="muted">Draft</span>
                    <button className="link-btn" onClick={() => setColumn(c.name, note.note)}>
                      Keep
                    </button>
                    <button className="link-btn" onClick={() => setColumn(c.name, null)}>
                      Discard
                    </button>
                  </span>
                )}
              </div>
            );
          })}
        </div>
      </main>
      <aside className="notes-side" aria-label="How Rida uses these notes">
        <div className="notes-side-title">How Rida uses these notes</div>
        <p className="muted">
          When Ask Rida reads this table, each column's note goes with its name and type. Notes are words, not data: no
          rows are sent for them. Drafts are left out until someone keeps them.
        </p>
        <button className="btn" disabled={p.busy} onClick={p.onDraft}>
          {p.drafting ? "Drafting…" : "Draft notes for this table"}
        </button>
        <p className="muted">
          Rida reads the columns' names, types and allowed values, never rows, and fills empty notes only.
        </p>
      </aside>
    </>
  );
}
