import { useEffect, useRef, useState } from "react";
import {
  api,
  OnLaunch,
  onCloseBlocked,
  TLSMode,
  type ConnectResult,
  type Environment,
  type SessionInfo,
  type Settings,
} from "./api";
import { runBench } from "./bench";
import { ConnectForm, type Start } from "./ConnectForm";
import { plural } from "./edits";
import { applySettings, DEFAULT_SETTINGS, SettingsContext, UpdateSettingsContext } from "./settings";
import { connectionLabel, Welcome } from "./Welcome";
import { Workspace, type WorkspaceHandle } from "./Workspace";

export default function App() {
  const [session, setSession] = useState<SessionInfo | null>(null);
  const [label, setLabel] = useState("");
  const [environment, setEnvironment] = useState<Environment | "">("");
  const [connectionId, setConnectionId] = useState("");
  const [notice, setNotice] = useState("");
  const [bench, setBench] = useState<string[] | null>(null);
  const ws = useRef<WorkspaceHandle>(null);
  // Before connecting: the welcome screen, or the full connection form.
  const [screen, setScreen] = useState<{ kind: "welcome" } | { kind: "connections"; start: Start }>({
    kind: "welcome",
  });
  const [settings, setSettings] = useState<Settings>(DEFAULT_SETTINGS);
  /** Set while the launch setting connects to the last connection. */
  const [launching, setLaunching] = useState("");
  /** Set while closing waits to confirm: how many changes are not committed. */
  const [closing, setClosing] = useState(0);

  useEffect(() => onCloseBlocked(setClosing), []);

  async function updateSettings(next: Settings) {
    const saved = await api.settings.set(next);
    setSettings(saved);
    applySettings(saved);
  }

  /** Opens what the settings say opens first. */
  async function launch(s: Settings) {
    if (s.onLaunch === OnLaunch.LaunchConnections) {
      setScreen({ kind: "connections", start: { kind: "saved" } });
      return;
    }
    if (s.onLaunch !== OnLaunch.LaunchLast) return;
    const list = await api.saved();
    const last = list
      .filter((c) => c.environment && c.lastUsed)
      .sort((a, b) => Date.parse(b.lastUsed!) - Date.parse(a.lastUsed!))[0];
    if (!last) return;
    setLaunching(last.name);
    try {
      const r = await api.connect({
        connectionId: last.id,
        name: last.name,
        driver: last.driver || "postgres",
        environment: last.environment,
        tls: (last.tls ?? "") as TLSMode,
        host: last.host,
        port: last.port,
        database: last.database,
        user: last.user,
        password: "",
      });
      connected(r, connectionLabel(last), last.environment as Environment);
    } catch (err) {
      setScreen({
        kind: "connections",
        start: {
          kind: "saved",
          id: last.id,
        },
      });
      setNotice(`Could not connect to ${last.name}: ${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setLaunching("");
    }
  }

  function connected(r: ConnectResult, l: string, env: Environment) {
    setLabel(l);
    setEnvironment(env);
    setConnectionId(r.connectionId);
    setSession(r.session);
    setNotice(r.keychainError ? `Connected, but the password was not saved: ${r.keychainError}` : "");
  }
  const benchStarted = useRef(false);

  // Benchmark mode (RIDA_BENCH=1): connect to the compose database and
  // measure, with default settings. Otherwise apply the settings and open
  // what they say.
  useEffect(() => {
    api.bench
      .Enabled()
      .then(async (on) => {
        if (!on) {
          const s = await api.settings.get();
          setSettings(s);
          applySettings(s);
          await launch(s);
          return;
        }
        if (benchStarted.current) return;
        benchStarted.current = true;
        setBench(["benchmark mode"]);
        setLabel("benchmark · compose database");
        setSession(await api.bench.Connect());
      })
      .catch((e) => setNotice(String(e)));
  }, []);

  useEffect(() => {
    if (!bench || !session || !ws.current || bench.length > 1) return;
    const log = (line: string) => setBench((b) => [...(b ?? []), line]);
    log(`connected: ${session.serverVersion}`);
    runBench(ws.current, session, log);
    // Start once, when the workspace is mounted.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [session, bench !== null]);

  let content: React.ReactNode;
  if (!session) {
    content = (
      <>
        {/* Before connecting there is no header: on macOS this strip is the title bar. */}
        <div className="titlebar titlebar-strip" aria-hidden="true" />
        {bench ? (
          <div className="empty muted">Connecting to the benchmark database…</div>
        ) : launching ? (
          <div className="empty muted">Connecting to {launching}…</div>
        ) : screen.kind === "welcome" ? (
          <Welcome
            onConnected={connected}
            onNewConnection={(prefill, note) =>
              setScreen({
                kind: "connections",
                start: { kind: "new", prefill, note },
              })
            }
            onManage={(id) => setScreen({ kind: "connections", start: { kind: "saved", id } })}
          />
        ) : (
          <>
            {notice && <div className="notice">{notice}</div>}
            <ConnectForm onConnected={connected} start={screen.start} onBack={() => setScreen({ kind: "welcome" })} />
          </>
        )}
      </>
    );
  } else {
    content = (
      <>
        {notice && <div className="notice">{notice}</div>}
        <Workspace
          ref={ws}
          session={session}
          label={label}
          environment={environment}
          connectionId={connectionId}
          showObjects={!bench}
          onDisconnect={() => {
            api.disconnect(session.id).finally(() => {
              setSession(null);
              setScreen({ kind: "welcome" });
            });
          }}
        />
        {bench && (
          <div className="bench-log">
            {bench.map((l, i) => (
              <div key={i}>{l}</div>
            ))}
          </div>
        )}
      </>
    );
  }

  return (
    <SettingsContext.Provider value={settings}>
      <UpdateSettingsContext.Provider value={updateSettings}>
        {content}
        {closing > 0 && (
          <div className="modal-backdrop">
            <div className="modal close-confirm" role="alertdialog" aria-modal="true" aria-label="Close Rida">
              <div className="close-confirm-body">
                <strong>Close Rida with {plural(closing, "change")} not committed?</strong>
                <span className="muted">
                  The {closing === 1 ? "change is" : "changes are"} lost when Rida closes. Keep working to review and
                  commit {closing === 1 ? "it" : "them"}, or discard by closing.
                </span>
                <div className="row-gap close-confirm-actions">
                  <button className="btn" autoFocus onClick={() => setClosing(0)}>
                    Keep working
                  </button>
                  <button
                    className="btn danger"
                    onClick={() => {
                      setClosing(0);
                      api.settings.closeNow().catch(() => {});
                    }}
                  >
                    Close without committing
                  </button>
                </div>
              </div>
            </div>
          </div>
        )}
      </UpdateSettingsContext.Provider>
    </SettingsContext.Provider>
  );
}
