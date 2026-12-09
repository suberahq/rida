import { useEffect, useRef, useState } from "react";
import {
  api,
  baseName,
  engineLabel,
  Environment,
  isFileDriver,
  engineInfo,
  engines,
  exampleURLs,
  onTestProgress,
  StepState,
  TLSMode,
  type Connection,
  type ConnectForm as Form,
  type ConnectResult,
  type ConnTestData,
  type SSHTunnel,
  type TestStep,
} from "./api";
import { Brand } from "./Brand";
import { connectionLabel, notAURL, parseURL, type Prefill } from "./Welcome";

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

/** TLS modes in the order the form lists them, with what each does. */
export const TLS_MODES: { mode: TLSMode; label: string; hint: string }[] = [
  { mode: TLSMode.TLSPrefer, label: "If offered", hint: "Encrypts when the server offers it" },
  { mode: TLSMode.TLSRequire, label: "Require", hint: "Always encrypts, without checking the certificate" },
  {
    mode: TLSMode.TLSVerify,
    label: "Verify certificate",
    hint: "Always encrypts, and checks the certificate names the host",
  },
  { mode: TLSMode.TLSOff, label: "Off", hint: "Sends everything unencrypted, password included" },
];

const empty = {
  name: "",
  environment: "" as Environment | "",
  /** The engine; for a file one, database is the file's path. */
  driver: "",
  host: "localhost",
  port: "5432",
  database: "",
  user: "",
  password: "",
  tls: TLSMode.TLSPrefer as TLSMode,
  /** The CA certificate that signs the server's, and a client certificate and key. */
  tlsCa: "",
  tlsCert: "",
  tlsKey: "",
  /** The SSH server as user@host:port; empty connects directly. */
  ssh: "",
  sshKey: "",
  sshSecret: "",
};

/** The settings a test depends on, to tell whether a result still applies. */
/** A new connection's form, for the first engine listed, with its port. */
function blank(): typeof empty {
  const first = engines().find((e) => !e.capabilities.File) ?? engines()[0];
  return first ? { ...empty, driver: first.driver, port: String(first.defaultPort || "") } : empty;
}

const testKey = (f: typeof empty, savedId: string) =>
  JSON.stringify([
    savedId,
    f.driver,
    f.host,
    f.port,
    f.database,
    f.user,
    f.password,
    f.tls,
    f.tlsCa,
    f.tlsCert,
    f.tlsKey,
    f.ssh,
    f.sshKey,
    f.sshSecret,
  ]);

/** Reads "user@host:port" as a tunnel; null when empty. The user and port are optional. */
export function parseSSH(text: string, keyFile = ""): SSHTunnel | null {
  const t = text.trim();
  if (!t) return null;
  const at = t.lastIndexOf("@");
  const user = at > 0 ? t.slice(0, at) : "";
  const rest = at > 0 ? t.slice(at + 1) : t;
  const m = /^\[(.+)\]:(\d+)$/.exec(rest) ?? /^([^:]+):(\d+)$/.exec(rest);
  return {
    host: m ? m[1] : rest.replace(/^\[(.*)\]$/, "$1"),
    port: m ? Number(m[2]) : 0,
    user,
    keyFile: keyFile.trim(),
  };
}

/** A tunnel as the form shows it: user@host:port. */
export function sshText(t: SSHTunnel | null | undefined): string {
  if (!t?.host) return "";
  const host = t.host.includes(":") ? `[${t.host}]` : t.host;
  return `${t.user ? `${t.user}@` : ""}${host}:${t.port || 22}`;
}

/** The steps a test will take, before it runs. */
function plannedSteps(f: typeof empty): TestStep[] {
  if (isFileDriver(f.driver))
    return ["Find the file", "Open the database"].map((name) => ({
      name,
      state: StepState.StepWaiting,
      detail: "",
      ms: 0,
    }));
  const ssh = parseSSH(f.ssh);
  const info = engineInfo(f.driver);
  return [
    ...(ssh
      ? [`Open SSH tunnel through ${ssh.host.includes(":") ? `[${ssh.host}]` : ssh.host}:${ssh.port || 22}`]
      : []),
    "Look up host name",
    `Open port ${Number(f.port) || info?.defaultPort || ""}`,
    "TLS handshake",
    info?.noUser ? `Log in with the ${info.passwordLabel || "password"}` : `Log in as ${f.user || "the default user"}`,
  ].map((name) => ({ name, state: StepState.StepWaiting, detail: "", ms: 0 }));
}

interface TestRun {
  id: string;
  key: string;
  steps: TestStep[];
  result: ConnTestData | null;
}

type Busy = "connect" | "save" | "test" | "duplicate" | "delete";

/** Matches a saved connection by name, host, database or user, ignoring case. */
export function matches(c: Connection, query: string): boolean {
  const q = query.trim().toLowerCase();
  if (!q) return true;
  return [c.name, c.host, c.database, c.user, engineLabel(c.driver)].some((v) => v.toLowerCase().includes(q));
}

/**
 * The Connections screen, as in the design: saved connections grouped by
 * environment on the left, the selected one's settings on the right.
 */
export function ConnectForm({ onConnected, start, onBack }: Props) {
  const [saved, setSaved] = useState<Connection[]>([]);
  const [savedId, setSavedId] = useState("");
  const [form, setForm] = useState(blank);
  const [query, setQuery] = useState("");
  const [busy, setBusy] = useState<Busy | null>(null);
  const [error, setError] = useState("");
  /** Confirms an action, such as a save or a test; cleared by the next edit. */
  const [status, setStatus] = useState("");
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [run, setRun] = useState<TestRun | null>(null);
  const [pasting, setPasting] = useState(false);
  const [pasteError, setPasteError] = useState("");
  const formRef = useRef<HTMLFormElement>(null);
  const runId = useRef("");

  useEffect(
    () =>
      onTestProgress((id, steps) => {
        if (id === runId.current) setRun((r) => (r && r.id === id && !r.result ? { ...r, steps } : r));
      }),
    [],
  );

  useEffect(() => {
    api
      .saved()
      .then((list) => {
        setSaved(list);
        if (start?.kind === "new") {
          setForm({ ...blank(), ...start.prefill });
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
    setRun(null);
    runId.current = "";
    if (!c) {
      setSavedId("");
      setForm(blank());
      return;
    }
    setSavedId(c.id);
    setForm({
      name: c.name,
      environment: c.environment,
      driver: c.driver,
      host: c.host,
      port: String(c.port || ""),
      database: c.database,
      user: c.user,
      password: "",
      tls: (c.tls ?? "") as TLSMode,
      tlsCa: c.tlsCa ?? "",
      tlsCert: c.tlsCert ?? "",
      tlsKey: c.tlsKey ?? "",
      ssh: sshText(c.ssh),
      sshKey: c.ssh?.keyFile ?? "",
      sshSecret: "",
    });
  }

  const payload = (): Form => ({
    connectionId: savedId,
    name: form.name.trim(),
    driver: form.driver,
    environment: form.environment as Environment,
    host: form.host,
    port: Number(form.port) || 0,
    database: form.database,
    user: form.user,
    password: form.password,
    tls: form.tls,
    tlsCa: form.tls === TLSMode.TLSOff ? "" : form.tlsCa.trim(),
    tlsCert: form.tls === TLSMode.TLSOff ? "" : form.tlsCert.trim(),
    tlsKey: form.tls === TLSMode.TLSOff ? "" : form.tlsKey.trim(),
    ssh: parseSSH(form.ssh, form.sshKey),
    sshSecret: form.ssh.trim() ? form.sshSecret : "",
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
    const ok = await act("connect", async () => {
      const r = await api.connect(payload());
      onConnected(
        r,
        connectionLabel({
          name: form.name.trim(),
          user: form.user,
          host: form.host,
          driver: form.driver,
          database: form.database,
        }),
        form.environment as Environment,
      );
    });
    // Explain a failed connect step by step, unless a test already has.
    if (!ok && run?.key !== testKey(form, savedId)) void test();
  }

  /** Saves the form without connecting, for example after a rename. */
  async function save() {
    if (!formRef.current?.reportValidity()) return;
    await act("save", async () => {
      const r = await api.save(payload());
      const c = r.connection;
      upsert(c);
      setSavedId(c.id);
      setForm((f) => ({ ...f, name: c.name, password: "", sshSecret: "" }));
      if (r.keychainError) setError(`Saved, but the password was not saved to the keychain: ${r.keychainError}`);
      else setStatus("Saved");
    });
  }

  /** Tests the settings one step at a time, saving nothing. */
  async function test(f = form) {
    const id = `${Date.now()}-${Math.random().toString(36).slice(2)}`;
    runId.current = id;
    const key = testKey(f, savedId);
    setRun({ id, key, steps: plannedSteps(f), result: null });
    setBusy("test");
    try {
      const files =
        f.tls === TLSMode.TLSOff ? { ca: "", cert: "", key: "" } : { ca: f.tlsCa, cert: f.tlsCert, key: f.tlsKey };
      const result = await api.test(
        {
          ...payload(),
          driver: f.driver,
          database: f.database,
          host: f.host,
          port: Number(f.port) || 0,
          tls: f.tls,
          tlsCa: files.ca.trim(),
          tlsCert: files.cert.trim(),
          tlsKey: files.key.trim(),
        },
        id,
      );
      if (runId.current === id) setRun({ id, key, steps: result.steps, result });
    } catch (err) {
      if (runId.current === id) {
        setRun(null);
        setError(err instanceof Error ? err.message : String(err));
      }
    } finally {
      setBusy(null);
    }
  }

  /** Trusts the SSH server's key the test showed, then tests again. */
  async function trust(fingerprint: string) {
    const t = parseSSH(form.ssh, form.sshKey);
    if (!t) return;
    if (await act("test", () => api.trustHost(t, fingerprint))) void test();
  }

  /** Asks for a certificate file and puts it in its field; returns the form with it, or null. */
  async function chooseCert(kind: "ca" | "cert" | "key"): Promise<typeof form | null> {
    try {
      const path = await api.chooseCertFile(kind);
      if (!path) return null;
      const key = kind === "ca" ? "tlsCa" : kind === "cert" ? "tlsCert" : "tlsKey";
      const next = { ...form, [key]: path };
      setForm(next);
      setStatus("");
      return next;
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      return null;
    }
  }

  /** Asks for the database file and tests it; returns the form with it, or null. */
  async function chooseDatabase(): Promise<typeof form | null> {
    try {
      const path = await api.chooseDatabaseFile();
      if (!path) return null;
      const next = { ...form, database: path };
      // Name a new connection after its file.
      if (!savedId && !form.name.trim()) next.name = baseName(path).replace(/\.(db|sqlite3?|db3)$/i, "");
      setForm(next);
      setStatus("");
      return next;
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      return null;
    }
  }

  async function chooseKey() {
    try {
      const path = await api.chooseKeyFile();
      if (path) {
        setForm((f) => ({ ...f, sshKey: path }));
        setStatus("");
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    }
  }

  /** Fills the form from a connection URL, keeping the name and environment when set. */
  function paste(text: string): boolean {
    const p = parseURL(text);
    if (!p) {
      setPasteError(notAURL());
      return false;
    }
    setForm((f) => ({
      ...f,
      driver: p.driver ?? f.driver,
      name: f.name.trim() ? f.name : p.name,
      host: p.host,
      port: p.port,
      database: p.database,
      user: p.user,
      password: p.password,
      tls: p.tls ?? TLSMode.TLSPrefer,
      tlsCa: p.tlsCa || f.tlsCa,
      tlsCert: p.tlsCert || f.tlsCert,
      tlsKey: p.tlsKey || f.tlsKey,
    }));
    setPasting(false);
    setPasteError("");
    setStatus("Filled in from the URL");
    return true;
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
    hintClass = "hint",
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
      {hint && <span className={hintClass}>{hint}</span>}
    </label>
  );

  const current = run && run.key === testKey(form, savedId) ? run : null;
  const failed = current?.result && !current.result.ok ? current.result : null;
  // The host is what failed when the name or the port did; the SSH
  // server, when the tunnel did, which is the first step.
  const file = isFileDriver(form.driver);
  const fileFailed = file && !!failed;
  const tunnel = !file && parseSSH(form.ssh) !== null;
  const first = tunnel ? 1 : 0;
  const hostFailed = failed?.steps.find((st, i) => i >= first && i <= first + 1 && st.state === StepState.StepFailed);
  const sshFailed = tunnel && failed?.steps[0]?.state === StepState.StepFailed;
  const tlsHint =
    form.tls === TLSMode.TLSRequire && form.tlsCa.trim()
      ? "Always encrypts, and checks the certificate is signed by the CA below"
      : (TLS_MODES.find((m) => m.mode === form.tls)?.hint ?? "");
  // A file field with Choose…, for the TLS certificates.
  const fileField = (
    key: "tlsCa" | "tlsCert" | "tlsKey",
    kind: "ca" | "cert" | "key",
    label: string,
    placeholder: string,
    hint: string,
  ) => (
    <label className="field">
      {label}
      <span className="input-with-button">
        <input
          className="m"
          value={form[key]}
          spellCheck={false}
          placeholder={placeholder}
          onChange={(e) => {
            setForm({ ...form, [key]: e.target.value });
            setStatus("");
          }}
        />
        <button type="button" className="btn" onClick={() => void chooseCert(kind)}>
          Choose…
        </button>
      </span>
      <span className="hint">{hint}</span>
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
                    {isFileDriver(c.driver) ? baseName(c.database) : c.host}
                    {c.port ? `:${c.port}` : ""}
                  </span>{" "}
                  · {c.ssh ? "via SSH" : engineLabel(c.driver)}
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
          Passwords and SSH passphrases are stored in your system keychain, never in Rida's files.
        </div>
      </nav>

      <form ref={formRef} onSubmit={submit} className="conn-page">
        <header className="conn-head">
          <h1>{title}</h1>
          {form.environment && <span className={`env-badge ${form.environment}`}>{envLabel(form.environment)}</span>}
          <div className="spacer" />
          {!file && (
            <button
              type="button"
              className="btn"
              aria-expanded={pasting}
              onClick={() => {
                setPasting(!pasting);
                setPasteError("");
              }}
            >
              Paste a URL
            </button>
          )}
        </header>
        {pasting && !file && (
          <div className="conn-paste">
            <input
              className="m"
              autoFocus
              spellCheck={false}
              aria-label="Connection URL"
              placeholder={exampleURLs().join(" or ")}
              onPaste={(e) => {
                if (paste(e.clipboardData.getData("text"))) e.preventDefault();
              }}
              onKeyDown={(e) => {
                if (e.key === "Enter") {
                  e.preventDefault();
                  paste(e.currentTarget.value);
                }
                if (e.key === "Escape") setPasting(false);
              }}
            />
            {pasteError ? (
              <span className="hint bad-text">{pasteError}</span>
            ) : (
              <span className="hint">Fills in the fields below. The password goes to the keychain when you save.</span>
            )}
          </div>
        )}
        <div className="conn-body">
          <main className="conn-main">
            <div className="form-grid">
              {field("name", "Name", {
                required: true,
                autoFocus: !pasting,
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
              {engines().length > 1 && (
                <div className="field engine-field">
                  <span id="engine-label">Engine</span>
                  <div className="segmented" role="group" aria-labelledby="engine-label">
                    {engines().map((e) => (
                      <button
                        key={e.driver}
                        type="button"
                        aria-pressed={form.driver === e.driver}
                        onClick={() => {
                          if (form.driver === e.driver) return;
                          // The database field means a file for one, a name for the
                          // other; a port left at one engine's default moves to the next's.
                          const was = engineInfo(form.driver);
                          const port =
                            !form.port || form.port === String(was?.defaultPort ?? "")
                              ? String(e.defaultPort || "")
                              : form.port;
                          setForm({ ...form, driver: e.driver, database: "", port });
                          setStatus("");
                        }}
                      >
                        {e.label}
                      </button>
                    ))}
                  </div>
                </div>
              )}
              {file && (
                <label className="field engine-file">
                  Database file
                  <span className="input-with-button">
                    <input
                      className={fileFailed ? "m invalid" : "m"}
                      required
                      value={form.database}
                      spellCheck={false}
                      placeholder="e.g. ~/data/shop.db"
                      aria-invalid={fileFailed}
                      onChange={(e) => {
                        setForm({ ...form, database: e.target.value });
                        setStatus("");
                      }}
                    />
                    <button type="button" className="btn" onClick={() => void chooseDatabase()}>
                      Choose…
                    </button>
                  </span>
                  <span className="hint">
                    An SQLite file on this computer. Rida opens it where it is; there is no host, login or password
                  </span>
                </label>
              )}
              {!file && (
                <>
                  {field(
                    "host",
                    "Host",
                    {
                      required: true,
                      className: hostFailed ? "m invalid" : "m",
                      spellCheck: false,
                      "aria-invalid": !!hostFailed,
                    },
                    hostFailed ? "Could not reach this host" : undefined,
                    "hint bad-text",
                  )}
                  {field("port", "Port", { inputMode: "numeric", className: "m" })}
                  {!engineInfo(form.driver)?.noDatabase &&
                    field("database", "Database", {
                      className: "m",
                      spellCheck: false,
                    })}
                  {!engineInfo(form.driver)?.noUser && field("user", "User", { className: "m", spellCheck: false })}
                  {field(
                    "password",
                    engineInfo(form.driver)?.passwordLabel || "Password",
                    { type: "password", autoComplete: "off" },
                    savedId
                      ? "Leave empty to use the one saved in the system keychain"
                      : "Saved in the system keychain",
                  )}
                  <label className="field">
                    TLS
                    <select
                      value={form.tls}
                      onChange={(e) => {
                        setForm({ ...form, tls: e.target.value as TLSMode });
                        setStatus("");
                      }}
                    >
                      {TLS_MODES.map((m) => (
                        <option key={m.label} value={m.mode}>
                          {m.label}
                        </option>
                      ))}
                    </select>
                    <span className={form.tls === TLSMode.TLSOff ? "hint warn-text" : "hint"}>{tlsHint}</span>
                  </label>
                  {(form.tls === TLSMode.TLSRequire || form.tls === TLSMode.TLSVerify) &&
                    fileField(
                      "tlsCa",
                      "ca",
                      "CA certificate",
                      "None · e.g. ~/.postgresql/root.crt",
                      form.tls === TLSMode.TLSVerify
                        ? "The authority that signs the server's certificate, such as your cloud provider's bundle. Empty trusts this computer's authorities"
                        : "With one, Require also checks the server's certificate is signed by it",
                    )}
                  {form.tls !== TLSMode.TLSOff && (
                    <>
                      {fileField(
                        "tlsCert",
                        "cert",
                        "Client certificate",
                        "None",
                        "For servers that ask who connects by certificate",
                      )}
                      {(form.tlsCert.trim() || form.tlsKey.trim()) &&
                        fileField(
                          "tlsKey",
                          "key",
                          "Client key",
                          "e.g. ~/.postgresql/postgresql.key",
                          "The client certificate's private key, without a passphrase",
                        )}
                    </>
                  )}
                  {field(
                    "ssh",
                    "SSH tunnel",
                    {
                      className: sshFailed ? "m invalid" : "m",
                      spellCheck: false,
                      placeholder: "None · e.g. deploy@bastion.example.com:22",
                      "aria-invalid": !!sshFailed,
                    },
                    tunnel
                      ? "The host above is as the SSH server sees it"
                      : "Connect through an SSH server, such as a bastion",
                  )}
                  {tunnel && (
                    <>
                      <label className="field">
                        SSH key
                        <span className="input-with-button">
                          <input
                            className="m"
                            value={form.sshKey}
                            spellCheck={false}
                            placeholder="~/.ssh/id_ed25519"
                            onChange={(e) => {
                              setForm({ ...form, sshKey: e.target.value });
                              setStatus("");
                            }}
                          />
                          <button type="button" className="btn" onClick={() => void chooseKey()}>
                            Choose…
                          </button>
                        </span>
                        <span className="hint">Empty tries the SSH agent, then the usual keys in ~/.ssh</span>
                      </label>
                      {field(
                        "sshSecret",
                        "SSH passphrase or password",
                        { type: "password", autoComplete: "off" },
                        savedId
                          ? "Leave empty to use the one in the keychain, if any"
                          : "For an encrypted key, or a server that asks for a password",
                      )}
                    </>
                  )}
                </>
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
          </main>
          <TestPanel
            steps={current?.steps ?? run?.steps ?? plannedSteps(form)}
            result={current?.result ?? null}
            stale={!!run && !current && busy !== "test"}
            running={busy === "test"}
            onFix={(tls) => {
              const next = { ...form, tls };
              setForm(next);
              void test(next);
            }}
            onTrust={(fingerprint) => void trust(fingerprint)}
            onChooseCA={async () => {
              const next = await chooseCert("ca");
              if (next) void test(next);
            }}
            onChooseFile={async () => {
              const next = await chooseDatabase();
              if (next) void test(next);
            }}
          />
        </div>
        <footer className="conn-foot">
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
          <span className="muted" role="status">
            {status || (savedId ? "" : "Not saved yet")}
          </span>
          <div className="spacer" />
          <button type="button" className="btn" onClick={() => void test()} disabled={busy !== null}>
            {busy === "test" ? "Testing…" : current?.result ? "Test again" : "Test connection"}
          </button>
          <button type="button" className="btn" onClick={save} disabled={busy !== null}>
            {busy === "save" ? "Saving…" : failed ? "Save anyway" : "Save"}
          </button>
          <button
            type="submit"
            className="btn primary"
            disabled={busy !== null || !!failed}
            title={failed ? "The test failed with these settings; change them and test again" : undefined}
          >
            {busy === "connect" ? "Connecting…" : "Connect"}
          </button>
        </footer>
      </form>
    </div>
  );
}

const STEP_TEXT: Partial<Record<StepState, string>> = {
  [StepState.StepWaiting]: "Waiting",
  [StepState.StepRunning]: "Testing…",
  [StepState.StepNotReached]: "Not reached",
};

const STEP_CLASS: Partial<Record<StepState, string>> = {
  [StepState.StepDone]: "ok",
  [StepState.StepWarn]: "warn",
  [StepState.StepFailed]: "bad",
};

/** The connection test beside the form: each step, and what to do when one fails. */
function TestPanel({
  steps,
  result,
  stale,
  running,
  onFix,
  onTrust,
  onChooseCA,
  onChooseFile,
}: {
  steps: TestStep[];
  result: ConnTestData | null;
  stale: boolean;
  running: boolean;
  onFix: (tls: TLSMode) => void;
  onTrust: (fingerprint: string) => void;
  onChooseCA: () => void;
  onChooseFile: () => void;
}) {
  const advice = result?.advice ?? null;
  const fix =
    advice?.fix === "tlsRequire"
      ? { tls: TLSMode.TLSRequire, label: "Use TLS: Require" }
      : advice?.fix === "tlsPrefer"
        ? { tls: TLSMode.TLSPrefer, label: "Use TLS: If offered" }
        : null;
  const details = () =>
    [
      ...steps.map((st) => `${st.name}: ${st.detail || STEP_TEXT[st.state] || st.state}`),
      ...(advice ? ["", advice.title, advice.detail] : []),
    ].join("\n");
  return (
    <aside className="conn-test" aria-label="Connection test" aria-busy={running}>
      <div className="conn-test-title">Connection test</div>
      <div>
        {steps.map((st) => {
          const quiet = !STEP_CLASS[st.state] && st.state !== StepState.StepRunning;
          return (
            <div key={st.name} className="kv-row">
              <span className={quiet ? "muted" : undefined}>{st.name}</span>
              <span
                className={STEP_CLASS[st.state] ?? (st.state === StepState.StepRunning ? "" : "muted")}
                title={st.ms > 0 ? `${st.ms.toFixed(st.ms < 10 ? 1 : 0)} ms` : undefined}
              >
                {st.detail || STEP_TEXT[st.state] || ""}
              </span>
            </div>
          );
        })}
      </div>
      {stale && <p className="muted">The settings changed since the last test.</p>}
      {result?.ok && !stale && (
        <div className="re-card ok-card">
          <span className="ok">Every step passed</span>
          <span>Connect opens the connection the same way.</span>
        </div>
      )}
      {advice && !stale && (
        <div className="re-card bad-card" role="alert">
          <span className="bad">{advice.title}</span>
          <span className="advice-detail">{advice.detail}</span>
          <div className="row-gap">
            {fix && (
              <button type="button" className="btn" onClick={() => onFix(fix.tls)}>
                {fix.label}
              </button>
            )}
            {advice.fix === "chooseFile" && (
              <button type="button" className="btn" onClick={onChooseFile}>
                Choose the file…
              </button>
            )}
            {advice.fix === "chooseCA" && (
              <button type="button" className="btn" onClick={onChooseCA}>
                Choose CA certificate…
              </button>
            )}
            {advice.fix === "trustHost" && advice.fingerprint && (
              <button type="button" className="btn" onClick={() => onTrust(advice.fingerprint!)}>
                Trust this host key
              </button>
            )}
            <button type="button" className="btn" onClick={() => void navigator.clipboard.writeText(details())}>
              Copy details
            </button>
          </div>
        </div>
      )}
      <div className="spacer" />
      <p className="muted conn-test-note">
        Each step is tested separately, so the message says which part failed instead of “connection refused”.
      </p>
    </aside>
  );
}
