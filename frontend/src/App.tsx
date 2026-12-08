import { useEffect, useRef, useState } from "react";
import { api, type ConnectResult, type Environment, type SessionInfo } from "./api";
import { runBench } from "./bench";
import { ConnectForm, type Start } from "./ConnectForm";
import { Welcome } from "./Welcome";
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

  function connected(r: ConnectResult, l: string, env: Environment) {
    setLabel(l);
    setEnvironment(env);
    setConnectionId(r.connectionId);
    setSession(r.session);
    setNotice(r.keychainError ? `Connected, but the password was not saved: ${r.keychainError}` : "");
  }
  const benchStarted = useRef(false);

  // Benchmark mode (RIDA_BENCH=1): connect to the compose database and measure.
  useEffect(() => {
    api.bench
      .Enabled()
      .then(async (on) => {
        if (!on || benchStarted.current) return;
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

  if (!session) {
    return bench ? (
      <div className="empty muted">Connecting to the benchmark database…</div>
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
      <ConnectForm onConnected={connected} start={screen.start} onBack={() => setScreen({ kind: "welcome" })} />
    );
  }

  return (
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
