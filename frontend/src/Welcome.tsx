import { Browser } from "@wailsio/runtime";
import { useEffect, useState } from "react";
import {
  api,
  baseName,
  Environment,
  isFileDriver,
  engineForScheme,
  exampleURLs,
  savedForm,
  TLSMode,
  type Connection,
  type ConnectResult,
} from "./api";
import { fmtLastRun } from "./saved";
import { MOD } from "./TabView";

/** What the connection form starts with when the welcome screen opens it. */
export interface Prefill {
  /** The engine the URL's scheme names. */
  driver?: string;
  host: string;
  port: string;
  database: string;
  user: string;
  password: string;
  name: string;
  /** From sslmode in a URL; the default when absent. */
  tls?: TLSMode;
  /** From sslrootcert, sslcert and sslkey in a URL. */
  tlsCa?: string;
  tlsCert?: string;
  tlsKey?: string;
}

/**
 * TLS modes by the names URLs give them: libpq's sslmode, and MySQL's
 * ssl-mode, read without case or the difference between - and _.
 */
const SSLMODES: Record<string, TLSMode> = {
  disable: TLSMode.TLSOff,
  disabled: TLSMode.TLSOff,
  allow: TLSMode.TLSPrefer,
  prefer: TLSMode.TLSPrefer,
  preferred: TLSMode.TLSPrefer,
  require: TLSMode.TLSRequire,
  required: TLSMode.TLSRequire,
  "verify-ca": TLSMode.TLSVerify,
  "verify-full": TLSMode.TLSVerify,
  "verify-identity": TLSMode.TLSVerify,
};

/** The TLS mode a URL asks for, or undefined when it does not say. */
function urlTLS(params: URLSearchParams): TLSMode | undefined {
  const mode = params.get("sslmode") ?? params.get("ssl-mode") ?? params.get("ssl_mode");
  return mode ? SSLMODES[mode.toLowerCase().replace(/_/g, "-")] : undefined;
}

/** The message for text that is not a connection URL. */
export const notAURL = () => `That is not a connection URL. It looks like ${exampleURLs().join(" or ")}.`;

interface Props {
  onConnected: (r: ConnectResult, label: string, environment: Environment) => void;
  /** Opens the connection form for a new connection, filled in when given. */
  onNewConnection: (prefill?: Prefill, note?: string) => void;
  /** Opens the saved connections, on one of them when given. */
  onManage: (id?: string) => void;
}

/** The website of Subera OÜ, which makes Rida. */
const WEBSITE = "https://suberahq.com";

/** How many saved connections Recent lists. */
const RECENT = 6;

const LOCAL_HOSTS = new Set(["localhost", "127.0.0.1", "::1", "[::1]"]);

/** The label the workspace header shows for a connection. */
export const connectionLabel = (c: { name: string; user: string; host: string; driver?: string; database?: string }) =>
  isFileDriver(c.driver) ? `${c.name} · ${baseName(c.database ?? "")}` : `${c.name} · ${c.user}@${c.host}`;

/**
 * parseURL reads a connection URL of any engine that reads them, such as
 * "postgres://user:password@host:5432/database". It returns null for
 * anything else.
 */
export function parseURL(text: string): Prefill | null {
  const t = text.trim();
  const scheme = /^([a-z][a-z0-9+.-]*):\/\//i.exec(t)?.[1];
  const engine = scheme ? engineForScheme(scheme) : undefined;
  if (!engine) return null;
  let u: URL;
  try {
    u = new URL(t);
  } catch {
    return null;
  }
  let host = decodeURIComponent(u.hostname);
  if (!host) return null;
  let database = decodeURIComponent(u.pathname.replace(/^\//, ""));
  // Engines whose path names a server instance take the database from a
  // parameter.
  if (engine.urlDatabaseParam) {
    if (database && engine.urlInstanceSep) host += engine.urlInstanceSep + database;
    database = u.searchParams.get(engine.urlDatabaseParam) ?? "";
  }
  const user = decodeURIComponent(u.username);
  return {
    driver: engine.driver,
    host,
    port: u.port || String(engine.defaultPort),
    database,
    user,
    password: decodeURIComponent(u.password),
    name: database ? `${database} on ${host}` : host,
    tls: urlTLS(u.searchParams) ?? TLSMode.TLSPrefer,
    tlsCa: u.searchParams.get("sslrootcert") ?? "",
    tlsCert: u.searchParams.get("sslcert") ?? "",
    tlsKey: u.searchParams.get("sslkey") ?? "",
  };
}

function sameTarget(c: Connection, p: Prefill): boolean {
  return (
    c.host.toLowerCase() === p.host.toLowerCase() &&
    String(c.port || 5432) === p.port &&
    c.database === p.database &&
    c.user === p.user
  );
}

/** A name for a new connection that no saved one uses yet. */
function freeName(name: string, saved: Connection[]): string {
  const taken = new Set(saved.map((c) => c.name.toLowerCase()));
  if (!taken.has(name.toLowerCase())) return name;
  for (let n = 2; ; n++) if (!taken.has(`${name} ${n}`.toLowerCase())) return `${name} ${n}`;
}

/**
 * Welcome is the design's first screen: what Rida is on the left, and on the
 * right the ways in: a connection URL, the connections used lately, or the
 * full connection form.
 */
export function Welcome({ onConnected, onNewConnection, onManage }: Props) {
  const [saved, setSaved] = useState<Connection[] | null>(null);
  const [url, setUrl] = useState("");
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<{ text: string; id?: string } | null>(null);
  const now = new Date();

  useEffect(() => {
    api.saved().then(setSaved, (e) => setError({ text: String(e) }));
  }, []);

  const lastUsed = (c: Connection) => (c.lastUsed ? Date.parse(c.lastUsed) : 0);
  const recent = [...(saved ?? [])]
    .sort((a, b) => lastUsed(b) - lastUsed(a) || a.name.localeCompare(b.name))
    .slice(0, RECENT);

  async function connectSaved(c: Connection, password = "") {
    if (!c.environment) {
      onManage(c.id);
      return;
    }
    setBusy(c.id);
    setError(null);
    try {
      const r = await api.connect({ ...savedForm(c), password });
      onConnected(r, connectionLabel(c), c.environment);
    } catch (err) {
      setError({
        text: err instanceof Error ? err.message : String(err),
        id: c.id,
      });
    } finally {
      setBusy(null);
    }
  }

  async function connectURL(e: React.FormEvent) {
    e.preventDefault();
    const p = parseURL(url);
    if (!p) {
      setError({ text: notAURL() });
      return;
    }
    const known = saved?.find((c) => sameTarget(c, p));
    if (known) return connectSaved(known, p.password);
    // A new database needs its environment chosen, since what Rida allows
    // follows from it; only one on this computer is plainly local.
    if (!LOCAL_HOSTS.has(p.host.toLowerCase())) {
      onNewConnection(
        { ...p, name: freeName(p.name, saved ?? []) },
        "Choose the environment, then connect. What Rida allows on a database follows from it.",
      );
      return;
    }
    setBusy("url");
    setError(null);
    const name = freeName(p.name, saved ?? []);
    try {
      const r = await api.connect({
        connectionId: "",
        name,
        driver: p.driver ?? "",
        environment: Environment.EnvLocal,
        tls: p.tls ?? TLSMode.TLSPrefer,
        tlsCa: p.tlsCa ?? "",
        tlsCert: p.tlsCert ?? "",
        tlsKey: p.tlsKey ?? "",
        host: p.host,
        port: Number(p.port) || 0,
        database: p.database,
        user: p.user,
        password: p.password,
        ssh: null,
        sshSecret: "",
      });
      onConnected(r, connectionLabel({ name, user: p.user, host: p.host }), Environment.EnvLocal);
    } catch (err) {
      setError({ text: err instanceof Error ? err.message : String(err) });
    } finally {
      setBusy(null);
    }
  }

  return (
    <div className="welcome">
      <section className="welcome-about" aria-label="About Rida">
        <svg className="welcome-watermark" viewBox="0 0 64 64" aria-hidden="true">
          <path
            d="M14 7 L27 20 L32 17.5 L37 20 L50 7 L53.5 30 L45 43 L36 54 L32 57 L28 54 L19 43 L10.5 30 Z"
            fill="#fff"
          />
        </svg>
        <div className="welcome-brand">
          <WolfMark size={88} />
          <span>Rida</span>
        </div>
        <p className="welcome-tagline">The database client that is safe to hand to an agent.</p>
        <ul className="welcome-points">
          <Point title="Fast and keyboard-first" text="Browse and query without waiting; large results stream in." />
          <Point title="Passwords stay in your keychain" text="Never in Rida's files, its logs or its query history." />
          <Point
            title="Queries you keep are plain files"
            text="Saved queries are .sql files in a folder that works with git."
          />
        </ul>
        <div className="spacer" />
        <div className="welcome-foot">
          <span>© Subera OÜ · Open source, Apache-2.0</span>
          <button className="welcome-link" onClick={() => Browser.OpenURL(WEBSITE)}>
            suberahq.com
          </button>
        </div>
      </section>

      <main className="welcome-main">
        <div className="welcome-head">
          <h1>Connect to a database</h1>
          <p className="muted">Paste a connection URL, or pick up where you left off.</p>
        </div>
        <form className="welcome-url" onSubmit={connectURL}>
          <input
            className="m"
            type="text"
            placeholder={exampleURLs().join(" or ")}
            aria-label="Connection URL"
            value={url}
            onChange={(e) => {
              setUrl(e.target.value);
              setError(null);
            }}
            spellCheck={false}
            autoCapitalize="off"
            autoCorrect="off"
            autoFocus
          />
          <button className="btn primary big" type="submit" disabled={!url.trim() || busy !== null}>
            {busy === "url" ? "Connecting…" : "Connect"}
          </button>
          <div className="muted welcome-hint">Passwords are saved in your system keychain, never in Rida's files.</div>
        </form>

        {error && (
          <div className="alert welcome-error" role="alert">
            {error.text}
            {error.id && (
              <>
                {" "}
                <button className="link" onClick={() => onManage(error.id)}>
                  Edit this connection
                </button>
              </>
            )}
          </div>
        )}

        {recent.length > 0 && (
          <section className="welcome-section" aria-label="Recent connections">
            <div className="group-label">Recent</div>
            {recent.map((c) => (
              <button key={c.id} className="welcome-recent" onClick={() => connectSaved(c)} disabled={busy !== null}>
                <span className={`dot big ${c.environment}`} aria-hidden="true" />
                <span className="welcome-recent-name">
                  <span style={{ fontWeight: 600 }}>{c.name}</span>
                  <span className="m muted">
                    {isFileDriver(c.driver) ? (
                      <>{c.database} · SQLite</>
                    ) : (
                      <>
                        {c.host}
                        {c.port && c.port !== 5432 ? `:${c.port}` : ""} · {c.database || "default database"}
                        {c.ssh && " · via SSH"}
                      </>
                    )}
                    {c.environment === "production" && " · production"}
                  </span>
                </span>
                <span className="muted">
                  {busy === c.id
                    ? "Connecting…"
                    : c.lastUsed
                      ? fmtLastRun(c.lastUsed, now).replace(/ \d\d:\d\d$/, "")
                      : "Not used yet"}
                </span>
              </button>
            ))}
          </section>
        )}

        <section className="welcome-section" aria-label="Start another way">
          <div className="group-label">{recent.length > 0 ? "Start another way" : "Start"}</div>
          <div className="welcome-options">
            <button className="welcome-option" onClick={() => onNewConnection()}>
              <OptionIcon d="M12 5v14M5 12h14" />
              <span>
                <span style={{ fontWeight: 600 }}>New connection</span>
                <span className="muted">Fill in host, port, database and user.</span>
              </span>
            </button>
            {(saved?.length ?? 0) > 0 && (
              <button className="welcome-option" onClick={() => onManage()}>
                <OptionIcon d="M4 6h16M4 12h16M4 18h10" />
                <span>
                  <span style={{ fontWeight: 600 }}>Saved connections</span>
                  <span className="muted">Edit, test, copy or delete them.</span>
                </span>
              </button>
            )}
          </div>
        </section>

        <div className="spacer" />
        <div className="muted">
          Press <span className="kbd-box m">{MOD} K</span> once connected to jump to any table, saved query or page.
        </div>
      </main>
    </div>
  );
}

function Point({ title, text }: { title: string; text: string }) {
  return (
    <li>
      <svg
        width="20"
        height="20"
        viewBox="0 0 24 24"
        fill="none"
        stroke="#BBD9EC"
        strokeWidth="2"
        strokeLinecap="round"
        strokeLinejoin="round"
        aria-hidden="true"
      >
        <path d="M5 12l4 4 10-10" />
      </svg>
      <span>
        <strong>{title}</strong>
        <span>{text}</span>
      </span>
    </li>
  );
}

function OptionIcon({ d }: { d: string }) {
  return (
    <svg
      width="22"
      height="22"
      viewBox="0 0 24 24"
      fill="none"
      stroke="var(--accent)"
      strokeWidth="1.8"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d={d} />
    </svg>
  );
}

/** The full Rida mark, as on the welcome screen and the rail. */
export function WolfMark({ size }: { size: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 64 64" role="img" aria-label="Rida wolf mark">
      <rect width="64" height="64" rx="14" fill="#1670AE" />
      <path d="M14 7 L27 20 L32 17.5 L37 20 L50 7 L53.5 30 L45 43 L36 54 L32 57 L28 54 L19 43 L10.5 30 Z" fill="#fff" />
      <path d="M14 7 L27 20 L32 17.5 L37 20 L50 7 L53.5 30 L42 31.5 L32 25.5 L22 31.5 L10.5 30 Z" fill="#BBD9EC" />
      <path d="M17 13.5 L23.5 20.5 L16.5 24 Z" fill="#1670AE" />
      <path d="M47 13.5 L40.5 20.5 L47.5 24 Z" fill="#1670AE" />
      <path d="M32 25.5 L34.5 39 L32 50 L29.5 39 Z" fill="#E4EFF7" />
      <path d="M17.5 30.8 L27 33 L25 36 L20 34.6 Z" fill="#0A3F63" />
      <path d="M46.5 30.8 L37 33 L39 36 L44 34.6 Z" fill="#0A3F63" />
      <path d="M28.5 50 L35.5 50 L32 54 Z" fill="#0A3F63" />
    </svg>
  );
}
