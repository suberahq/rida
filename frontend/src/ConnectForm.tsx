import { useEffect, useRef, useState } from "react";
import { api, Environment, type Connection, type ConnectForm as Form, type ConnectResult } from "./api";
import { Brand } from "./Brand";
import { connectionLabel, type Prefill } from "./Welcome";

/** What the screen opens on: a new connection, filled in or not, or a saved one. */
export type Start = { kind: "new"; prefill?: Prefill; note?: string } | { kind: "saved"; id?: string };

interface Props {
  /** label names the connection in the workspace header. */
  onConnected: (r: ConnectResult, label: string, environment: Environment) => void;
  start?: Start;
  /** Goes back to the welcome screen. */
  onBack?: () => void;
}

/** Environments in the order the design lists them, with their labels. */
export const ENVIRONMENTS: { env: Environment; label: string }[] = [
  { env: Environment.EnvLocal, label: "Local" },
  { env: Environment.EnvStaging, label: "Staging" },
  { env: Environment.EnvProduction, label: "Production" },
];

export function envLabel(env: Environment | string): string {
  return ENVIRONMENTS.find((e) => e.env === env)?.label ?? "Environment not set";
}

const empty = {
  name: "",
  environment: "" as Environment | "",
  host: "localhost",
  port: "5432",
  database: "",
  user: "",
  password: "",
};

type Busy = "connect" | "save" | "test" | "duplicate" | "delete";

/** Matches a saved connection by name, host, database or user, ignoring case. */
export function matches(c: Connection, query: string): boolean {
  const q = query.trim().toLowerCase();
  if (!q) return true;
  return [c.name, c.host, c.database, c.user].some((v) => v.toLowerCase().includes(q));
}

/**
 * The Connections screen, as in the design: saved connections grouped by
 * environment on the left, the selected one's settings on the right.
 */
export function ConnectForm({ onConnected, start, onBack }: Props) {
  const [saved, setSaved] = useState<Connection[]>([]);
  const [drivers, setDrivers] = useState<string[]>([]);
  const [savedId, setSavedId] = useState("");
  const [form, setForm] = useState(empty);
  const [query, setQuery] = useState("");
  const [busy, setBusy] = useState<Busy | null>(null);
  const [error, setError] = useState("");
  /** Confirms an action, such as a save or a test; cleared by the next edit. */
  const [status, setStatus] = useState("");
  const [confirmDelete, setConfirmDelete] = useState(false);
  const formRef = useRef<HTMLFormElement>(null);

  useEffect(() => {
    api
      .drivers()
      .then(setDrivers)
      .catch((e) => setError(String(e)));
    api
      .saved()
      .then((list) => {
        setSaved(list);
        if (start?.kind === "new") {
          setForm({ ...empty, ...start.prefill });
          if (start.note) setStatus(start.note);
        } else if (start?.kind === "saved" && start.id)
          pick(list.find((c) => c.id === start.id) ?? list[list.length - 1]);
        else if (list.length > 0) pick(list[list.length - 1]);
      })
      .catch((e) => setError(String(e)));
  }, []);

  function pick(c: Connection | undefined) {
    setError("");
    setStatus("");
    setConfirmDelete(false);
    if (!c) {
      setSavedId("");
      setForm(empty);
      return;
    }
    setSavedId(c.id);
    setForm({
      name: c.name,
      environment: c.environment,
      host: c.host,
      port: String(c.port || ""),
      database: c.database,
      user: c.user,
      password: "",
    });
  }

  const payload = (): Form => ({
    connectionId: savedId,
    name: form.name.trim(),
    driver: drivers[0] ?? "postgres",
    environment: form.environment as Environment,
    host: form.host,
    port: Number(form.port) || 0,
    database: form.database,
    user: form.user,
    password: form.password,
  });

  /** Runs an action, showing its error; returns false if it failed. */
  async function act(kind: Busy, f: () => Promise<void>): Promise<boolean> {
    setBusy(kind);
    setError("");
    setStatus("");
    try {
      await f();
      return true;
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      return false;
    } finally {
      setBusy(null);
    }
  }

  function upsert(c: Connection) {
    setSaved((list) => (list.some((x) => x.id === c.id) ? list.map((x) => (x.id === c.id ? c : x)) : [...list, c]));
  }

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    await act("connect", async () => {
      const r = await api.connect(payload());
      onConnected(
        r,
        connectionLabel({
          name: form.name.trim(),
          user: form.user,
          host: form.host,
        }),
        form.environment as Environment,
      );
    });
  }

  /** Saves the form without connecting, for example after a rename. */
  async function save() {
    if (!formRef.current?.reportValidity()) return;
    await act("save", async () => {
      const r = await api.save(payload());
      const c = r.connection;
      upsert(c);
      setSavedId(c.id);
      setForm((f) => ({ ...f, name: c.name, password: "" }));
      if (r.keychainError) setError(`Saved, but the password was not saved to the keychain: ${r.keychainError}`);
      else setStatus("Saved");
    });
  }

  /** Connects and disconnects, without saving, to show the settings work. */
  async function test() {
    await act("test", async () => {
      const r = await api.test(payload());
      setStatus(`Connected in ${Math.max(1, Math.round(r.connectMs))} ms · PostgreSQL ${r.serverVersion}`);
    });
  }

  async function duplicate() {
    await act("duplicate", async () => {
      const r = await api.duplicate(savedId);
      upsert(r.connection);
      pick(r.connection);
      if (r.keychainError) setError(`Copied, but not its password: ${r.keychainError}`);
      else setStatus("Copied, with its password");
    });
  }

  async function remove() {
    const id = savedId;
    setBusy("delete");
    setError("");
    setStatus("");
    try {
      const r = await api.remove(id);
      const rest = saved.filter((c) => c.id !== id);
      setSaved(rest);
      pick(rest[rest.length - 1]);
      // pick clears messages, so these come after it.
      if (r.keychainError) setError(`Deleted, but its password stays in the keychain: ${r.keychainError}`);
      else setStatus("Deleted");
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(null);
      setConfirmDelete(false);
    }
  }

  const field = (
    key: Exclude<keyof typeof empty, "environment">,
    label: string,
    props: React.InputHTMLAttributes<HTMLInputElement> = {},
    hint?: string,
  ) => (
    <label className="field">
      {label}
      <input
        value={form[key]}
        onChange={(e) => {
          setForm({ ...form, [key]: e.target.value });
          setStatus("");
        }}
        {...props}
      />
      {hint && <span className="hint">{hint}</span>}
    </label>
  );

  const title = savedId ? form.name.trim() || "Unnamed connection" : "New connection";
  const shown = saved.filter((c) => matches(c, query));
  const groups = [...ENVIRONMENTS.map((e) => e.env), "" as const]
    .map((env) => ({
      env,
      items: shown.filter((c) => (c.environment || "") === env),
    }))
    .filter((g) => g.items.length > 0);

  return (
    <div className="connections">
      <nav className="conn-nav" aria-label="Saved connections">
        <div className="conn-nav-head">
          {onBack ? (
            <button className="btn small back" onClick={onBack} title="Back to the welcome screen">
              ‹ Welcome
            </button>
          ) : (
            <Brand />
          )}
          <button className="btn" onClick={() => pick(undefined)}>
            New connection
          </button>
        </div>
        {saved.length > 0 && (
          <input
            type="search"
            className="conn-search"
            placeholder="Search connections"
            aria-label="Search connections"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            spellCheck={false}
          />
        )}
        {groups.map((g) => (
          <div key={g.env} style={{ display: "flex", flexDirection: "column", gap: 2 }}>
            <div className="group-label">{envLabel(g.env)}</div>
            {g.items.map((c) => (
              <button
                key={c.id}
                className={c.id === savedId ? "conn-item selected" : "conn-item"}
                aria-current={c.id === savedId}
                onClick={() => pick(c)}
              >
                <span>{c.name}</span>
                <span className="sub">
                  <span className="m">
                    {c.host}
                    {c.port ? `:${c.port}` : ""}
                  </span>{" "}
                  · PostgreSQL
                </span>
              </button>
            ))}
          </div>
        ))}
        {saved.length > 0 && shown.length === 0 && (
          <div className="muted" style={{ padding: "0 10px" }}>
            No connection matches “{query.trim()}”.
          </div>
        )}
        <div className="spacer" />
        <div className="muted" style={{ padding: "0 10px", lineHeight: 1.45 }}>
          Passwords are stored in your system keychain, never in Rida's files.
        </div>
      </nav>

      <main className="conn-main">
        <div className="conn-title">
          <h1>{title}</h1>
          {form.environment && <span className={`env-badge ${form.environment}`}>{envLabel(form.environment)}</span>}
        </div>
        <form ref={formRef} onSubmit={submit} style={{ display: "flex", flexDirection: "column", gap: 22 }}>
          <div className="form-grid">
            {field("name", "Name", {
              required: true,
              autoFocus: true,
              spellCheck: false,
              placeholder: "e.g. shop-prod",
            })}
            <label className="field">
              Environment
              <select
                required
                value={form.environment}
                onChange={(e) => {
                  setForm({
                    ...form,
                    environment: e.target.value as Environment,
                  });
                  setStatus("");
                }}
              >
                <option value="" disabled>
                  Choose…
                </option>
                {ENVIRONMENTS.map((e) => (
                  <option key={e.env} value={e.env}>
                    {e.label}
                  </option>
                ))}
              </select>
              <span className="hint">Shown beside the connection while you work</span>
            </label>
            {field("host", "Host", {
              required: true,
              className: "m",
              spellCheck: false,
            })}
            {field("port", "Port", { inputMode: "numeric", className: "m" })}
            {field("database", "Database", {
              className: "m",
              spellCheck: false,
            })}
            {field("user", "User", { className: "m", spellCheck: false })}
            {field(
              "password",
              "Password",
              { type: "password", autoComplete: "off" },
              savedId ? "Leave empty to use the one saved in the system keychain" : "Saved in the system keychain",
            )}
          </div>
          {error && (
            <div className="alert" role="alert">
              {error}
            </div>
          )}
          {confirmDelete && (
            <div className="alert confirm" role="alertdialog" aria-label="Delete connection">
              <span>
                Delete <b>{form.name.trim()}</b> and its saved password? Nothing on the database server changes.
              </span>
              <div className="spacer" />
              <button type="button" className="btn" onClick={() => setConfirmDelete(false)} autoFocus>
                Keep
              </button>
              <button type="button" className="btn danger" onClick={remove} disabled={busy !== null}>
                {busy === "delete" ? "Deleting…" : "Delete"}
              </button>
            </div>
          )}
          <div className="form-actions">
            <button type="button" className="btn" onClick={test} disabled={busy !== null}>
              {busy === "test" ? "Testing…" : "Test connection"}
            </button>
            {savedId && (
              <>
                <button type="button" className="btn" onClick={duplicate} disabled={busy !== null}>
                  {busy === "duplicate" ? "Copying…" : "Duplicate"}
                </button>
                <button
                  type="button"
                  className="btn danger"
                  onClick={() => setConfirmDelete(true)}
                  disabled={busy !== null || confirmDelete}
                >
                  Delete
                </button>
              </>
            )}
            <div className="spacer" />
            <span className="muted" role="status">
              {status}
            </span>
            <button type="button" className="btn" onClick={save} disabled={busy !== null}>
              {busy === "save" ? "Saving…" : "Save"}
            </button>
            <button type="submit" className="btn primary" disabled={busy !== null}>
              {busy === "connect" ? "Connecting…" : "Connect"}
            </button>
          </div>
        </form>
      </main>
    </div>
  );
}
