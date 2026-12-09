import { useEffect, useRef, useState } from "react";
import {
  api,
  Actor,
  type Policy,
  type PoliciesData,
  type PolicyData,
  type PolicyTestData,
  type SessionInfo,
} from "./api";

interface Props {
  id: string;
  active: boolean;
  /** The open session, which plans test statements for their cost and rows. */
  session: SessionInfo;
  /** The session's connection, as shown. */
  connection: string;
  onToast: (text: string) => void;
}

/** A policy as the form edits it: numbers as typed. */
interface Form {
  name: string;
  for: string;
  connections: string[];
  you: string;
  ai: string;
  schema: string;
  maxRows: string;
  requireWhere: boolean;
  timeout: string;
  maxCost: string;
  blocked: string[];
  saveUndo: boolean;
}

/** Statements the blocked list offers. */
const commonBlocked = ["DROP DATABASE", "DROP SCHEMA", "DROP TABLE", "TRUNCATE", "ALTER SYSTEM", "VACUUM FULL"];

const errText = (err: unknown) => (err instanceof Error ? err.message : String(err));

function formOf(p: Policy): Form {
  return {
    name: p.name,
    for: p.for,
    connections: [...(p.connections ?? [])],
    you: p.you,
    ai: p.ai,
    schema: p.schema,
    maxRows: p.maxRows > 0 ? String(p.maxRows) : "",
    requireWhere: p.requireWhere,
    timeout: p.timeout ? p.timeout.replace(/^(\d+(?:\.\d+)?)([a-z]+)$/, "$1 $2") : "",
    maxCost: p.maxCost > 0 ? String(p.maxCost) : "",
    blocked: [...(p.blocked ?? [])],
    saveUndo: p.saveUndo,
  };
}

/** Reads a whole number from a field; "" is no limit. */
function number(s: string): number | null {
  const t = s.replace(/[,_\s]/g, "");
  if (t === "") return 0;
  const n = Number(t);
  return Number.isFinite(n) && n >= 0 ? n : null;
}

/** The form as a policy, or why it cannot be one. */
function policyOf(f: Form): Policy | string {
  const rows = number(f.maxRows);
  if (rows === null || !Number.isInteger(rows)) return "Rows changed per statement must be a whole number.";
  const cost = number(f.maxCost);
  if (cost === null) return "The plan cost budget must be a number.";
  if (!f.name.trim()) return "A policy needs a name.";
  return {
    name: f.name.trim(),
    for: f.for,
    connections: f.connections,
    you: f.you,
    ai: f.ai,
    schema: f.schema,
    maxRows: rows,
    requireWhere: f.requireWhere,
    timeout: f.timeout.trim(),
    maxCost: cost,
    blocked: f.blocked,
    saveUndo: f.saveUndo,
  };
}

const same = (a: Form, b: Form) => JSON.stringify(a) === JSON.stringify(b);

const envNames: Record<string, string> = { production: "production", staging: "staging", local: "local" };

/** A copy's name: "x-copy", then "x-copy-2". */
function copyName(name: string, taken: string[]): string {
  const base = `${name}-copy`;
  if (!taken.includes(base)) return base;
  for (let i = 2; ; i++) if (!taken.includes(`${base}-${i}`)) return `${base}-${i}`;
}

export function PoliciesView({ id, active, session, connection, onToast }: Props) {
  const [data, setData] = useState<PoliciesData | null>(null);
  const [error, setError] = useState("");
  // The policy shown, by its saved name; "" for one not saved yet.
  const [sel, setSel] = useState<string | null>(null);
  const [form, setForm] = useState<Form | null>(null);
  const [saved, setSaved] = useState<Form | null>(null);
  const [saving, setSaving] = useState(false);
  const [fieldError, setFieldError] = useState("");
  const [addBlocked, setAddBlocked] = useState("");

  const [testSql, setTestSql] = useState("DELETE FROM orders;");
  const [actor, setActor] = useState<"agent" | "ask" | "you">("agent");
  const [test, setTest] = useState<PolicyTestData | null>(null);
  const [testError, setTestError] = useState("");
  const testSeq = useRef(0);

  // The policy of this session's connection, to open first.
  const sessionPolicy = useRef("");
  const dirty = !!form && !!saved && !same(form, saved);

  // Read the policies each time the page is shown, unless one is being
  // edited: connections may have been added or renamed since.
  useEffect(() => {
    if (!active || dirty) return;
    Promise.all([api.policies.list(), api.policies.forSession(session.id).catch(() => null)])
      .then(([d, p]) => {
        sessionPolicy.current = p?.name ?? "";
        setData(d);
        const first =
          d.policies.find((x) => x.name === sel) ?? d.policies.find((x) => x.name === p?.name) ?? d.policies[0];
        if (first) show(first);
      })
      .catch((err) => setError(errText(err)));
  }, [active]); // on each showing

  function show(p: PolicyData) {
    const f = formOf(p);
    setSel(p.name);
    setForm(f);
    setSaved(f);
    setFieldError("");
    setAddBlocked("");
  }

  const current = data?.policies.find((p) => p.name === sel) ?? null;

  function pick(p: PolicyData) {
    if (dirty && !window.confirm(`${form?.name || "This policy"} has unsaved changes. Discard them?`)) return;
    show(p);
  }

  function edit(change: Partial<Form>) {
    setForm((f) => (f ? { ...f, ...change } : f));
    setFieldError("");
  }

  async function save() {
    if (!form || !data) return;
    const p = policyOf(form);
    if (typeof p === "string") {
      setFieldError(p);
      return;
    }
    setSaving(true);
    try {
      const next = await api.policies.save(p, sel ?? "");
      setData(next);
      const kept = next.policies.find((x) => x.name === p.name);
      if (kept) show(kept);
      onToast(`Saved ${p.name} to ${next.file}`);
    } catch (err) {
      setFieldError(errText(err));
    } finally {
      setSaving(false);
    }
  }

  function startNew(from?: Form) {
    if (!data) return;
    if (dirty && !window.confirm(`${form?.name || "This policy"} has unsaved changes. Discard them?`)) return;
    const taken = data.policies.map((p) => p.name);
    const base = from ?? formOf(data.policies.find((p) => p.name === "agents-read-only") ?? data.policies[0]);
    const f: Form = {
      ...base,
      name: from ? copyName(from.name, taken) : copyName("new-policy", taken).replace(/-copy$/, ""),
      for: "",
      connections: [],
    };
    setSel("");
    setForm(f);
    setSaved({ ...f, name: "" });
    setFieldError("");
  }

  async function remove() {
    if (!current || !window.confirm(`Delete ${current.name}? Its connections go back to their environment's policy.`))
      return;
    try {
      const next = await api.policies.remove(current.name);
      setData(next);
      if (next.policies[0]) show(next.policies[0]);
      onToast(`Deleted ${current.name}`);
    } catch (err) {
      setFieldError(errText(err));
    }
  }

  async function importFile() {
    try {
      const next = await api.policies.import();
      if (!next) return;
      setData(next);
      const p = next.policies.find((x) => x.name === sel) ?? next.policies[0];
      if (p) show(p);
      onToast(`Imported policies into ${next.file}`);
    } catch (err) {
      setError(errText(err));
    }
  }

  // Test the policy as edited, shortly after each change.
  useEffect(() => {
    if (!form || !active) return;
    const p = policyOf(form);
    if (typeof p === "string" || !testSql.trim()) {
      setTest(null);
      return;
    }
    const seq = ++testSeq.current;
    const t = window.setTimeout(() => {
      api.policies
        .test(p, testSql, actor === "you" ? Actor.ActorYou : Actor.ActorAI, session.id)
        .then((r) => {
          if (seq !== testSeq.current) return;
          setTest(r);
          setTestError("");
        })
        .catch((err) => {
          if (seq !== testSeq.current) return;
          setTest(null);
          setTestError(errText(err));
        });
    }, 350);
    return () => window.clearTimeout(t);
  }, [form, testSql, actor, active, session.id]);

  const head = (
    <header className="page-head">
      <h1>Policies and limits</h1>
      <div className="spacer" />
      {data && (
        <span className="muted" title={data.saved ? undefined : "Rida's defaults apply until you save"}>
          {data.saved ? (
            <>
              Saved as <span className="m">{data.file}</span>
            </>
          ) : (
            <>
              Rida's defaults · saved as <span className="m">{data.file}</span> when you change one
            </>
          )}
        </span>
      )}
      <button className="btn" disabled={!data} onClick={importFile}>
        Import
      </button>
      <button className="btn primary" disabled={!data} onClick={() => startNew()}>
        New policy
      </button>
    </header>
  );

  const shell = (body: React.ReactNode) => (
    <div
      className={`tab-view policies-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Policies and limits"
      inert={!active}
    >
      {head}
      {body}
    </div>
  );

  if (error && !data) return shell(<div className="message failed policies-empty">{error}</div>);
  if (!data || !form) return shell(<p className="muted policies-empty">Reading the policies…</p>);

  const env = form.for;
  const uses = current?.uses ?? [];
  const named = new Set(form.connections);
  // Connections this policy could name: any saved one it does not.
  const others = data.connections.filter((c) => !named.has(c.name));
  // When the form names a connection, it uses this policy, wherever it was.
  const shown = [
    ...uses.filter((u) => !u.named || named.has(u.name)),
    ...data.connections.filter((c) => named.has(c.name) && !uses.some((u) => u.name === c.name)),
  ];
  const isNew = sel === "";

  return shell(
    <div className="policies-body">
      <nav className="policies-nav" aria-label="Policies">
        <div className="policies-group">
          <div className="g">Policies</div>
          {data.policies.map((p) => {
            const on = p.name === sel;
            return (
              <button
                key={p.name}
                className={`policies-item${on ? " on" : ""}`}
                aria-current={on ? "true" : undefined}
                onClick={() => pick(p)}
                title={p.for ? `Used by ${p.for} connections no other policy names` : undefined}
              >
                <span className="policies-item-name">{p.name}</span>
                <span className="m muted" aria-label={`${p.uses.length} connections`}>
                  {p.uses.length}
                </span>
              </button>
            );
          })}
          {isNew && (
            <button className="policies-item on" aria-current="true">
              <span className="policies-item-name">{form.name || "New policy"}</span>
              <span className="muted">new</span>
            </button>
          )}
        </div>
        <div className="spacer" />
        <p className="muted policies-note">
          Policies are enforced in Rida's core. Models and agents cannot read or change them.
        </p>
      </nav>

      <main className="policies-main">
        <div className="policies-title">
          {env ? (
            <h2 className="policies-name">{form.name}</h2>
          ) : (
            <input
              className="policies-name input"
              aria-label="Policy name"
              value={form.name}
              onChange={(e) => edit({ name: e.target.value })}
            />
          )}
          {shown.map((c) => (
            <span
              key={c.id}
              className="chip policies-chip"
              title={c.named ? undefined : `A ${c.environment} connection`}
            >
              {c.name}
              {named.has(c.name) && (
                <button
                  className="policies-chip-x"
                  aria-label={`Stop naming ${c.name}`}
                  title={env ? `${c.name} goes back to this policy only if no other names it` : `Stop naming ${c.name}`}
                  onClick={() => edit({ connections: form.connections.filter((n) => n !== c.name) })}
                >
                  ×
                </button>
              )}
            </span>
          ))}
          {others.length > 0 && (
            <select
              className="input policies-add"
              aria-label="Add a connection"
              value=""
              onChange={(e) => e.target.value && edit({ connections: [...form.connections, e.target.value] })}
            >
              <option value="">Add a connection…</option>
              {others.map((c) => (
                <option key={c.id} value={c.name}>
                  {c.name}
                  {c.policy ? ` (now ${c.policy})` : ""}
                </option>
              ))}
            </select>
          )}
          <div className="spacer" />
          {!isNew && (
            <button className="btn" onClick={() => startNew(form)}>
              Duplicate
            </button>
          )}
          {!isNew && !env && (
            <button className="btn" onClick={remove}>
              Delete
            </button>
          )}
          {isNew && (
            <button
              className="btn"
              onClick={() => {
                const p = data.policies.find((x) => x.name === sessionPolicy.current) ?? data.policies[0];
                if (p) show(p);
              }}
            >
              Cancel
            </button>
          )}
          <button className={`btn${dirty ? " primary" : ""}`} disabled={!dirty || saving} onClick={save}>
            {saving ? "Saving…" : "Save"}
          </button>
        </div>
        {env && (
          <p className="muted policies-env">
            Used by every {envNames[env] ?? env} connection that no other policy names.
          </p>
        )}
        {fieldError && (
          <div className="message failed" role="alert">
            {fieldError}
          </div>
        )}

        <section className="policies-section" aria-label="Who can write">
          <div className="g">Who can write</div>
          <Rule title="Writes from you" detail="Edits in the grid and statements you run">
            <select className="input" value={form.you} onChange={(e) => edit({ you: e.target.value })}>
              <option value="preview">Dry run, then you commit</option>
              <option value="commit">Commit immediately</option>
              <option value="read-only">Read-only</option>
            </select>
          </Rule>
          <Rule title="Writes from AI and agents" detail="Anything proposed by Ask Rida or an agent">
            <select className="input" value={form.ai} onChange={(e) => edit({ ai: e.target.value })}>
              <option value="approve">Dry run, then your approval</option>
              <option value="read-only">Read-only</option>
            </select>
          </Rule>
          <Rule title="Schema changes" detail="CREATE, ALTER and DROP statements">
            <select className="input" value={form.schema} onChange={(e) => edit({ schema: e.target.value })}>
              <option value="direct">Run like any statement</option>
              <option value="approval">Review, then your approval</option>
              <option value="staging">Approval, after a staging run</option>
              <option value="blocked">Blocked</option>
            </select>
          </Rule>
        </section>

        <section className="policies-section" aria-label="Limits on every write">
          <div className="g">Limits on every write</div>
          <Rule title="Rows changed per statement" detail="Larger changes are rolled back, not cut short">
            <input
              className="input m"
              inputMode="numeric"
              placeholder="No limit"
              aria-label="Rows changed per statement"
              value={form.maxRows}
              onChange={(e) => edit({ maxRows: e.target.value })}
            />
          </Rule>
          <Rule title="Require a WHERE clause" detail="On UPDATE and DELETE">
            <label className="policies-check">
              <input
                type="checkbox"
                checked={form.requireWhere}
                onChange={(e) => edit({ requireWhere: e.target.checked })}
              />
              <span>Required</span>
            </label>
          </Rule>
          <Rule title="Statement timeout" detail="Cancels the write on the server">
            <input
              className="input m"
              placeholder="None"
              aria-label="Statement timeout"
              value={form.timeout}
              onChange={(e) => edit({ timeout: e.target.value })}
            />
          </Rule>
          <Rule title="Plan cost budget" detail="Checked with EXPLAIN before running">
            <input
              className="input m"
              inputMode="numeric"
              placeholder="No budget"
              aria-label="Plan cost budget"
              value={form.maxCost}
              onChange={(e) => edit({ maxCost: e.target.value })}
            />
          </Rule>
          <Rule title="Always blocked" detail="No approval can override these">
            <span className="policies-blocked">
              {form.blocked.map((b) => (
                <span key={b} className="chip m">
                  {b}
                  <button
                    className="policies-chip-x"
                    aria-label={`Allow ${b}`}
                    onClick={() => edit({ blocked: form.blocked.filter((x) => x !== b) })}
                  >
                    ×
                  </button>
                </span>
              ))}
              <input
                className="input m policies-block-add"
                list={`${id}-blocked`}
                placeholder="Add…"
                aria-label="Block a statement"
                value={addBlocked}
                onChange={(e) => setAddBlocked(e.target.value)}
                onKeyDown={(e) => {
                  const b = addBlocked.trim().toUpperCase().replace(/\s+/g, " ");
                  if (e.key === "Enter" && b) {
                    if (!form.blocked.includes(b)) edit({ blocked: [...form.blocked, b] });
                    setAddBlocked("");
                  }
                }}
              />
              <datalist id={`${id}-blocked`}>
                {commonBlocked
                  .filter((b) => !form.blocked.includes(b))
                  .map((b) => (
                    <option key={b} value={b} />
                  ))}
              </datalist>
            </span>
          </Rule>
          <Rule title="Undo script" detail="Kept for each commit from the grid, in the connection's undo folder">
            <label className="policies-check">
              <input type="checkbox" checked={form.saveUndo} onChange={(e) => edit({ saveUndo: e.target.checked })} />
              <span>Always save</span>
            </label>
          </Rule>
        </section>
      </main>

      <aside className="policies-side" aria-label="Test this policy">
        <div className="policies-side-title">Test this policy</div>
        <label className="policies-field">
          Statement
          <textarea
            className="input m"
            rows={3}
            spellCheck={false}
            value={testSql}
            onChange={(e) => setTestSql(e.target.value)}
          />
        </label>
        <label className="policies-field">
          Run as
          <select className="input" value={actor} onChange={(e) => setActor(e.target.value as typeof actor)}>
            <option value="agent">An agent over MCP</option>
            <option value="ask">Ask Rida</option>
            <option value="you">You</option>
          </select>
        </label>
        {testError && <div className="message failed">{testError}</div>}
        {test && (
          <div
            className={`policies-card ${
              test.outcome === "blocked" ? "tone-bad" : test.outcome === "runs" ? "tone-good" : "tone-info"
            }`}
            role="status"
          >
            <span className="policies-card-title">{test.title}</span>
            {test.detail && <span>{test.detail}</span>}
            {test.plannedOn && <span className="muted">Planned on {test.plannedOn}, without running it.</span>}
          </div>
        )}
        <div className="policies-card tone-plain">
          <span className="policies-card-title">Order of checks</span>
          <ol className="policies-steps">
            {(test?.steps ?? []).length > 0
              ? test!.steps.map((s) => (
                  <li key={s.check} className={`policies-step ${s.state}`} title={s.detail || undefined}>
                    <span>{s.check}</span>
                    <span className="policies-step-state">{stateWords[s.state] ?? s.state}</span>
                  </li>
                ))
              : [
                  "Statement type",
                  "Blocked list",
                  "WHERE clause",
                  "Plan cost",
                  "Dry run and row count",
                  "Approval",
                ].map((c) => (
                  <li key={c} className="policies-step">
                    <span>{c}</span>
                  </li>
                ))}
          </ol>
        </div>
        <p className="muted policies-side-note">
          {connection ? `Writes on ${connection.split(" · ")[0]} follow ` : "Writes follow "}
          {sessionPolicy.current || "no policy"}. Testing plans the statement on it, without running it.
        </p>
      </aside>
    </div>,
  );
}

const stateWords: Record<string, string> = {
  passed: "Passed",
  failed: "Stops here",
  skipped: "—",
  later: "When it runs",
};

function Rule({ title, detail, children }: { title: string; detail: string; children: React.ReactNode }) {
  return (
    <div className="policies-rule">
      <span>
        <span className="policies-rule-title">{title}</span>
        <br />
        <span className="muted">{detail}</span>
      </span>
      {children}
    </div>
  );
}
