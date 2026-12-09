import { useEffect, useRef, useState } from "react";
import { api, onAgents, type AgentData, type AgentsData, type AgentTools, type WriteRequestData } from "./api";
import { envLabel } from "./ConnectForm";

interface Props {
  id: string;
  active: boolean;
  /** Opens a request's review. */
  onReview: (requestId: string) => void;
  /** Shows the Approvals page. */
  onApprovals: () => void;
  /** Shows the audit log. */
  onAudit: () => void;
  onToast: (text: string) => void;
}

const errText = (err: unknown) => (err instanceof Error ? err.message : String(err));

/** The tools an agent may be given, in the design's order. */
const TOOLS: { key: keyof AgentTools; label: React.ReactNode; title: string }[] = [
  {
    key: "schema",
    label: (
      <>
        <span className="m">list_tables</span>, <span className="m">describe</span>
      </>
    ),
    title: "Read the tables, their columns and keys, and the team's notes",
  },
  {
    key: "sample",
    label: (
      <>
        <span className="m">sample</span> <span className="muted">up to 20 rows, masked</span>
      </>
    ),
    title:
      "Read a few rows of a table; columns that look personal, and those masked under Settings › AI, come back masked",
  },
  {
    key: "read",
    label: (
      <>
        <span className="m">explain</span>, <span className="m">run_readonly</span>
      </>
    ),
    title: "Plan statements, and run statements that only read, in a read-only transaction",
  },
  {
    key: "write",
    label: (
      <>
        <span className="m">propose_write</span> <span className="muted">never runs without approval</span>
      </>
    ),
    title: "Dry-run a write and wait for your approval here",
  },
  {
    key: "saved",
    label: (
      <>
        Saved queries tagged <span className="m">agent</span>
      </>
    ),
    title: "Each saved query tagged agent that only reads becomes a tool of its own",
  },
  {
    key: "schemaChange",
    label: <span className="m">propose_schema_change</span>,
    title: "Ask you to review a schema change in Review change",
  },
  {
    key: "organize",
    label: (
      <>
        <span className="m">save_query</span>, <span className="m">create_board</span>{" "}
        <span className="muted">queries that only read</span>
      </>
    ),
    title:
      "Save queries that only read, tagged with the agent's ID, and make boards of them. Nothing runs; existing queries are never replaced",
  },
];

/** "2 min ago", "Today 02:00", "8 Dec". */
function lastActive(at: string, now: number): string {
  const t = Date.parse(at);
  if (!at || Number.isNaN(t) || t <= 0) return "Never";
  const mins = Math.round((now - t) / 60_000);
  if (mins < 1) return "Just now";
  if (mins < 60) return `${mins} min ago`;
  const d = new Date(t);
  const time = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  if (new Date(now).toDateString() === d.toDateString()) return `Today ${time}`;
  return d.toLocaleDateString([], { day: "numeric", month: "short" });
}

function expiresIn(at: string, now: number): string {
  const days = Math.ceil((Date.parse(at) - now) / 86_400_000);
  if (days <= 0) return "Expired";
  return days === 1 ? "In 1 day" : `In ${days} days`;
}

function status(a: AgentData): { text: string; cls: string } {
  if (a.paused) return { text: "Paused", cls: "" };
  if (a.expired) return { text: "Expired", cls: "bad" };
  if (a.connected) return { text: "Active", cls: "ok" };
  return { text: "Idle", cls: "" };
}

const plural = (n: number, one: string, many = one + "s") => `${n.toLocaleString()} ${n === 1 ? one : many}`;

/** The Agents page: agents that use Rida over MCP, what each may do, and their settings. */
export function AgentsView({ id, active, onReview, onApprovals, onAudit, onToast }: Props) {
  const [data, setData] = useState<AgentsData | null>(null);
  const [error, setError] = useState("");
  const [selected, setSelected] = useState("");
  const [adding, setAdding] = useState<string | null>(null);
  const [requests, setRequests] = useState<WriteRequestData[]>([]);
  const [now, setNow] = useState(() => Date.now());
  const [copied, setCopied] = useState(false);
  const [confirmRemove, setConfirmRemove] = useState(false);
  const addInput = useRef<HTMLInputElement>(null);

  async function load() {
    try {
      const [d, r] = await Promise.all([api.agents.overview(), api.agents.requests()]);
      setData(d);
      setRequests(r);
      setError("");
      setNow(Date.now());
      setSelected((s) => (d.agents.some((a) => a.id === s) ? s : (d.agents[0]?.id ?? "")));
    } catch (e) {
      setError(errText(e));
    }
  }

  useEffect(() => {
    if (!active) return;
    load();
    const off = onAgents(() => load());
    const t = window.setInterval(() => setNow(Date.now()), 30_000);
    return () => {
      off();
      window.clearInterval(t);
    };
  }, [active]);

  useEffect(() => {
    if (adding !== null) addInput.current?.focus();
  }, [adding]);

  useEffect(() => {
    setConfirmRemove(false);
    setCopied(false);
  }, [selected]);

  const agent = data?.agents.find((a) => a.id === selected) ?? null;
  const waiting = requests.filter((r) => r.status === "waiting");

  async function add() {
    const name = (adding ?? "").trim();
    if (!name) return;
    try {
      const a = await api.agents.add(name);
      setAdding(null);
      await load();
      setSelected(a.id);
      onToast(`${a.name} added: paste its settings into the agent`);
    } catch (e) {
      onToast(errText(e));
    }
  }

  async function save(a: AgentData, change: Partial<AgentData>) {
    const next = { ...a, ...change };
    // Shown at once; the saved agent replaces it.
    setData((d) => (d ? { ...d, agents: d.agents.map((x) => (x.id === a.id ? next : x)) } : d));
    try {
      await api.agents.save(a.id, {
        name: next.name,
        tools: next.tools,
        connections: next.connections,
        policy: next.policy,
        paused: next.paused,
      });
      await load();
    } catch (e) {
      onToast(errText(e));
      load();
    }
  }

  async function rotate(a: AgentData) {
    try {
      await api.agents.rotate(a.id);
      await load();
      onToast(`${a.name} has a new token: paste its settings into the agent again`);
    } catch (e) {
      onToast(errText(e));
    }
  }

  async function remove(a: AgentData) {
    try {
      await api.agents.remove(a.id);
      await load();
      onToast(`${a.name} removed; its token no longer works`);
    } catch (e) {
      onToast(errText(e));
    }
  }

  async function stopAll() {
    try {
      await api.agents.stopAll();
      await load();
      onToast("Every agent is paused and disconnected");
    } catch (e) {
      onToast(errText(e));
    }
  }

  function copyConfig(a: AgentData) {
    navigator.clipboard.writeText(a.config).then(
      () => {
        setCopied(true);
        window.setTimeout(() => setCopied(false), 1500);
      },
      () => onToast("Could not copy"),
    );
  }

  const running = data?.agents.filter((a) => a.connected && !a.paused).length ?? 0;
  const today = data?.today;

  return (
    <div
      className={`tab-view agents-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Agents and MCP"
      inert={!active}
    >
      <header className="page-head">
        <h1>Agents and MCP</h1>
        <div className="spacer" />
        {data && (
          <span className={data.serving ? "muted" : "agents-problem"}>
            {data.serving ? "MCP server running · local only" : `MCP server stopped: ${data.problem || "not started"}`}
          </span>
        )}
        <button className="btn" onClick={onAudit} title="What agents and everyone else ran, and what happened">
          Audit log
        </button>
        <button className="btn" onClick={onApprovals} title="Requests waiting for you, and those decided today">
          Approvals{waiting.length > 0 ? ` · ${waiting.length}` : ""}
        </button>
        <button className="btn" disabled={!data} onClick={() => setAdding((a) => (a === null ? "" : a))}>
          Add agent
        </button>
        <button
          className="btn prod"
          disabled={!data || !data.agents.some((a) => !a.paused)}
          onClick={stopAll}
          title="Pause every agent and close its connection"
        >
          Stop all agents
        </button>
      </header>
      {error && <div className="message failed">{error}</div>}
      {data && (
        <div className="agents-body">
          <main className="agents-main">
            <div className="stat-cards">
              <div className="stat-card">
                <span className="g">Agents</span>
                <span className="stat-value">{data.agents.length}</span>
                <span className="muted">{running === 0 ? "None connected now" : `${running} active now`}</span>
              </div>
              <div className="stat-card">
                <span className="g">Reads today</span>
                <span className="stat-value">{today?.reads.toLocaleString() ?? 0}</span>
                <span className="muted">Read-only, within policy</span>
              </div>
              <div className="stat-card">
                <span className="g">Writes proposed</span>
                <span className="stat-value">{today?.proposed.toLocaleString() ?? 0}</span>
                <span className="muted">
                  {today?.approved ?? 0} approved · {waiting.length} waiting
                </span>
              </div>
              <div className="stat-card">
                <span className="g">Blocked by policy</span>
                <span className="stat-value">{today?.blocked.toLocaleString() ?? 0}</span>
                <span className="muted">Never ran on the database</span>
              </div>
            </div>

            {waiting.length > 0 && (
              <div className="agents-waiting" role="list" aria-label="Waiting for your approval">
                {waiting.map((r) => (
                  <div key={r.id} className="agents-waiting-row" role="listitem">
                    <span className="agents-dot" aria-hidden="true" />
                    <span className="agents-waiting-text">
                      <b>{r.agentName}</b> wants to {r.kind === "schema" ? "change the schema of" : "write to"}{" "}
                      <b>{r.connection}</b>
                      {r.reason && <span className="muted"> · {r.reason}</span>}
                    </span>
                    <span className="muted m">{r.kind === "write" ? plural(r.gate.rows, "row") : "Schema change"}</span>
                    <button className="btn primary" onClick={() => onReview(r.id)}>
                      Review
                    </button>
                  </div>
                ))}
              </div>
            )}

            {adding !== null && (
              <form
                className="agents-add"
                onSubmit={(e) => {
                  e.preventDefault();
                  add();
                }}
              >
                <label htmlFor="agent-name">Name the agent</label>
                <input
                  id="agent-name"
                  ref={addInput}
                  className="input"
                  list="agent-names"
                  placeholder="Claude Code"
                  value={adding}
                  onChange={(e) => setAdding(e.target.value)}
                  onKeyDown={(e) => e.key === "Escape" && setAdding(null)}
                />
                <datalist id="agent-names">
                  {["Claude Code", "Cursor", "Codex", "Windsurf", "nightly-report (CLI)"].map((n) => (
                    <option key={n} value={n} />
                  ))}
                </datalist>
                <button className="btn primary" disabled={!adding.trim()}>
                  Add
                </button>
                <button type="button" className="btn" onClick={() => setAdding(null)}>
                  Cancel
                </button>
                <span className="muted">Each agent gets its own token, so what it does is told apart.</span>
              </form>
            )}

            {data.agents.length === 0 ? (
              <div className="agents-empty">
                <b>No agents yet</b>
                <span className="muted">
                  Add one, then paste its settings into Claude Code, Cursor or any agent that speaks MCP. It reads
                  through Rida, under your policies, and its writes wait for you.
                </span>
                {adding === null && (
                  <button className="btn primary" onClick={() => setAdding("")}>
                    Add agent
                  </button>
                )}
              </div>
            ) : (
              <div className="agents-table" role="table" aria-label="Agents">
                <div className="agents-row agents-head" role="row">
                  <span role="columnheader">Agent</span>
                  <span role="columnheader">Connections</span>
                  <span role="columnheader">Policy</span>
                  <span role="columnheader">Last active</span>
                  <span role="columnheader">Status</span>
                </div>
                {data.agents.map((a) => {
                  const st = status(a);
                  return (
                    <button
                      key={a.id}
                      role="row"
                      className={`agents-row${a.id === selected ? " on" : ""}`}
                      aria-selected={a.id === selected}
                      onClick={() => setSelected(a.id)}
                    >
                      <span role="cell">
                        <b>{a.name}</b>
                        <br />
                        <span className="m muted">agent:{a.id}</span>
                      </span>
                      <span role="cell">
                        {a.connections.filter((c) => data.connections.some((x) => x.id === c)).length} of{" "}
                        {data.connections.length}
                      </span>
                      <span role="cell">{a.policy || "Per connection"}</span>
                      <span role="cell" className="muted">
                        {lastActive(a.lastActive, now)}
                      </span>
                      <span role="cell">
                        <span className={`agents-status ${st.cls}`}>{st.text}</span>
                      </span>
                    </button>
                  );
                })}
              </div>
            )}

            {agent && (
              <div className="agents-connect">
                <div className="agents-connect-head">
                  <b>Connect {agent.name}</b>
                  <div className="spacer" />
                  <button className="btn" onClick={() => copyConfig(agent)}>
                    {copied ? "Copied" : "Copy settings"}
                  </button>
                </div>
                <span className="muted">
                  Add this to the agent's MCP settings. Rida must be open while the agent works; the token is this
                  agent's own, so its actions are told apart in History.
                </span>
                <pre className="m agents-config">{agent.config}</pre>
              </div>
            )}
          </main>

          {agent && (
            <aside className="agents-side" aria-label="Selected agent">
              <div className="agents-side-head">
                <input
                  className="agents-name input"
                  aria-label="Agent name"
                  defaultValue={agent.name}
                  key={agent.id + agent.name}
                  onBlur={(e) => {
                    const v = e.target.value.trim();
                    if (v && v !== agent.name) save(agent, { name: v });
                    else e.target.value = agent.name;
                  }}
                  onKeyDown={(e) => e.key === "Enter" && e.currentTarget.blur()}
                />
                <button className="btn" onClick={() => save(agent, { paused: !agent.paused })}>
                  {agent.paused ? "Resume" : "Pause"}
                </button>
              </div>
              <div>
                <div className="kv-row">
                  <span className="muted">Identity</span>
                  <span className="m">agent:{agent.id}</span>
                </div>
                <div className="kv-row">
                  <span className="muted">Access expires</span>
                  <span>
                    <span className={agent.expired ? "bad" : undefined}>{expiresIn(agent.expires, now)}</span> ·{" "}
                    <button
                      className="link"
                      onClick={() => rotate(agent)}
                      title="A new token; the old one stops working"
                    >
                      Rotate
                    </button>
                  </span>
                </div>
                <div className="kv-row">
                  <span className="muted">Today</span>
                  <span>
                    {plural(agent.today.reads, "read")} · {plural(agent.today.proposed, "write")} proposed
                  </span>
                </div>
              </div>

              <fieldset className="agents-group">
                <legend>Tools this agent may call</legend>
                {TOOLS.map((t) => (
                  <label key={t.key} className="agents-check" title={t.title}>
                    <input
                      type="checkbox"
                      checked={agent.tools[t.key]}
                      onChange={(e) => save(agent, { tools: { ...agent.tools, [t.key]: e.target.checked } })}
                    />
                    <span>{t.label}</span>
                  </label>
                ))}
                <label className="agents-check" title="Every agent may list the connections it has">
                  <input type="checkbox" checked disabled />
                  <span>
                    <span className="m">list_connections</span> <span className="muted">always</span>
                  </span>
                </label>
              </fieldset>

              <fieldset className="agents-group">
                <legend>Connections</legend>
                {data.connections.length === 0 && <span className="muted">No saved connections yet.</span>}
                {data.connections.map((c) => (
                  <label key={c.id} className="agents-check">
                    <input
                      type="checkbox"
                      checked={agent.connections.includes(c.id)}
                      onChange={(e) =>
                        save(agent, {
                          connections: e.target.checked
                            ? [...agent.connections, c.id]
                            : agent.connections.filter((x) => x !== c.id),
                        })
                      }
                    />
                    <span>
                      {c.name}{" "}
                      <span className="muted">
                        {c.environment ? envLabel(c.environment) : "no environment"}
                        {!agent.policy && c.policy ? ` · ${c.policy}` : ""}
                      </span>
                    </span>
                  </label>
                ))}
              </fieldset>

              <label className="agents-policy">
                <span>Policy</span>
                <select
                  className="input"
                  value={agent.policy}
                  onChange={(e) => save(agent, { policy: e.target.value })}
                >
                  <option value="">Each connection's own</option>
                  {data.policies.map((p) => (
                    <option key={p} value={p}>
                      {p}
                    </option>
                  ))}
                </select>
              </label>
              <p className="muted agents-note">
                The agent's writes follow the policy's rule for AI: read-only, or a dry run and your approval. Rida
                checks them in its core; the agent cannot change them.
              </p>

              <div className="spacer" />
              {confirmRemove ? (
                <div className="agents-remove">
                  <span>Remove {agent.name}? Its token stops working.</span>
                  <button className="btn danger" onClick={() => remove(agent)}>
                    Remove
                  </button>
                  <button className="btn" onClick={() => setConfirmRemove(false)}>
                    Keep
                  </button>
                </div>
              ) : (
                <button className="link danger-link" onClick={() => setConfirmRemove(true)}>
                  Remove this agent
                </button>
              )}
            </aside>
          )}
        </div>
      )}
    </div>
  );
}
