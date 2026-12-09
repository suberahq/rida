import { useEffect, useRef, useState } from "react";
import { api, Notify, onAgents, type InboxData, type WriteRequestData } from "./api";
import { envLabel } from "./ConnectForm";
import { useSettings, useUpdateSettings } from "./settings";
import { SqlCode } from "./SqlCode";

interface Props {
  id: string;
  active: boolean;
  /** Opens a request's full review. */
  onReview: (requestId: string) => void;
  /** Shows the policies, which say what needs approval. */
  onRules: () => void;
  /** Shows the audit log. */
  onAudit: () => void;
  onToast: (text: string) => void;
}

type Filter = "waiting" | "approved" | "rejected" | "expired";

const errText = (err: unknown) => (err instanceof Error ? err.message : String(err));
const plural = (n: number, one: string, many = one + "s") => `${n.toLocaleString()} ${n === 1 ? one : many}`;
const clock = (at: string) =>
  new Date(at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });

/** Which filter a request is listed under. */
function filterOf(r: WriteRequestData): Filter {
  switch (r.status) {
    case "waiting":
    case "approved":
    case "expired":
      return r.status;
  }
  return "rejected";
}

/** A request's title: the reason the agent gave, or its statement's first line. */
const title = (r: WriteRequestData) => r.reason.trim() || r.sql.trim().split("\n")[0];

/** The line under a request's title. */
function detail(r: WriteRequestData): string {
  if (r.status !== "waiting") return r.outcome;
  if (r.question && !r.answer) return "You asked why · waiting for the agent's answer";
  if (r.answer) return "The agent answered your question";
  if (r.kind === "schema") return "Waiting for you in Review change";
  return r.gate.dryRun ? "Dry run passed" : "Checked against the policy";
}

function expiresIn(r: WriteRequestData, now: number): string {
  const mins = Math.ceil((Date.parse(r.expires) - now) / 60_000);
  return mins <= 0 ? "Expiring" : `Expires in ${mins} min`;
}

const FILTERS: { key: Filter; label: string; count: (d: InboxData) => number }[] = [
  { key: "waiting", label: "Waiting", count: (d) => d.waiting },
  { key: "approved", label: "Approved today", count: (d) => d.approved },
  { key: "rejected", label: "Rejected", count: (d) => d.rejected },
  { key: "expired", label: "Expired", count: (d) => d.expired },
];

const EMPTY: Record<Filter, string> = {
  waiting: "Nothing is waiting. When an agent proposes a write or a schema change, it appears here.",
  approved: "Nothing approved today.",
  rejected: "Nothing rejected today.",
  expired: "No request expired today.",
};

const TOLD: Partial<Record<Notify, string>> = {
  [Notify.NotifyBannerSound]:
    "A badge on Agents in the rail, a banner inside Rida with a short sound, and a system notification if the window is in the background.",
  [Notify.NotifyBanner]:
    "A badge on Agents in the rail, a banner inside Rida, and a silent system notification if the window is in the background.",
  [Notify.NotifyBadge]: "Only the count on Agents in the rail; nothing interrupts you.",
};

/**
 * The Approvals page: what agents asked to change, waiting for you, and
 * what was decided today. Each request is approved in its full review.
 */
export function ApprovalsView({ id, active, onReview, onRules, onAudit, onToast }: Props) {
  const settings = useSettings();
  const updateSettings = useUpdateSettings();
  const [data, setData] = useState<InboxData | null>(null);
  const [error, setError] = useState("");
  const [filter, setFilter] = useState<Filter>("waiting");
  const [selected, setSelected] = useState("");
  const [now, setNow] = useState(() => Date.now());
  // The form open under the request: a reason to reject, or a question.
  const [form, setForm] = useState<{ kind: "reject" | "ask"; text: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const formInput = useRef<HTMLInputElement>(null);

  async function load() {
    try {
      setData(await api.agents.inbox());
      setError("");
      setNow(Date.now());
    } catch (e) {
      setError(errText(e));
    }
  }

  useEffect(() => {
    if (!active) return;
    load();
    const off = onAgents(() => load());
    // Requests expire on their own; the list follows.
    const t = window.setInterval(load, 30_000);
    return () => {
      off();
      window.clearInterval(t);
    };
  }, [active]);

  const shown = data?.requests.filter((r) => filterOf(r) === filter) ?? [];
  const picked = shown.find((r) => r.id === selected) ?? shown[0];

  useEffect(() => setForm(null), [picked?.id]);
  useEffect(() => {
    if (form) formInput.current?.focus();
  }, [form?.kind]);

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    if (!picked || !form) return;
    setBusy(true);
    try {
      if (form.kind === "reject") {
        await api.agents.reject(picked.id, form.text);
        onToast(`Rejected; ${picked.agentName} is told nothing ran`);
      } else {
        await api.agents.ask(picked.id, form.text);
        onToast(`Asked ${picked.agentName}; its answer shows here`);
      }
      setForm(null);
      await load();
    } catch (err) {
      onToast(errText(err));
    } finally {
      setBusy(false);
    }
  }

  function setNotify(notify: Notify) {
    updateSettings({ ...settings, notify }).catch((err) => onToast(errText(err)));
  }

  return (
    <div
      className={`tab-view approvals-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Approvals"
      inert={!active}
    >
      <header className="page-head">
        <h1>Approvals</h1>
        <div className="spacer" />
        <label className="muted" htmlFor="approvals-notify">
          Notify me
        </label>
        <select
          id="approvals-notify"
          className="input approvals-notify"
          value={settings.notify}
          onChange={(e) => setNotify(e.target.value as Notify)}
        >
          <option value={Notify.NotifyBannerSound}>Banner and sound</option>
          <option value={Notify.NotifyBanner}>Banner only</option>
          <option value={Notify.NotifyBadge}>Badge only</option>
        </select>
        <button className="btn" onClick={onAudit} title="Every request and what ran, on any day">
          Audit log
        </button>
        <button className="btn" onClick={onRules} title="Policies say which writes need your approval">
          Approval rules
        </button>
      </header>
      <div className="approvals-filters" role="tablist" aria-label="Requests">
        {FILTERS.map((f) => (
          <button
            key={f.key}
            role="tab"
            aria-selected={filter === f.key}
            className={`btn${filter === f.key ? " on" : ""}`}
            onClick={() => setFilter(f.key)}
          >
            {f.label} · {data ? f.count(data) : "…"}
          </button>
        ))}
        <div className="spacer" />
        <span className="muted">Requests expire after 30 minutes and nothing runs.</span>
      </div>
      {error && <div className="message failed">{error}</div>}
      <div className="approvals-body">
        <main className="approvals-main">
          {data && shown.length === 0 ? (
            <div className="approvals-empty muted">{EMPTY[filter]}</div>
          ) : (
            <div className="approvals-table" role="listbox" aria-label={`${filter} requests`}>
              <div className="approvals-row approvals-head" aria-hidden="true">
                <span>Time</span>
                <span>From</span>
                <span>Connection</span>
                <span>Request</span>
                <span>Size</span>
              </div>
              {shown.map((r) => (
                <button
                  key={r.id}
                  role="option"
                  aria-selected={r.id === picked?.id}
                  className={`approvals-row${r.id === picked?.id ? " on" : ""}`}
                  onClick={() => setSelected(r.id)}
                  onDoubleClick={() => r.status === "waiting" && !r.kept && onReview(r.id)}
                >
                  <span className="m muted">{clock(r.created)}</span>
                  <span className="approvals-from">{r.agentName}</span>
                  <span>{r.connection}</span>
                  <span className="approvals-request">
                    <b>{title(r)}</b>
                    <span className="muted">{detail(r)}</span>
                  </span>
                  <span>{r.kind === "schema" ? "Schema change" : plural(r.gate.rows, "row")}</span>
                </button>
              ))}
            </div>
          )}
        </main>
        <aside className="approvals-side" aria-label="Selected request">
          {picked ? (
            <>
              <div className="approvals-side-head">
                <span className="approvals-side-title">{title(picked)}</span>
                <span className="muted">
                  {picked.status === "waiting"
                    ? expiresIn(picked, now)
                    : `${statusWord(picked)} ${clock(picked.decided)}`}
                </span>
              </div>
              <div>
                <div className="kv-row">
                  <span className="muted">From</span>
                  {picked.agent === "cli" ? (
                    <span>You, from the command line</span>
                  ) : (
                    <span>
                      {picked.agentName} · <span className="m">agent:{picked.agent}</span>
                    </span>
                  )}
                </div>
                <div className="kv-row">
                  <span className="muted">Connection</span>
                  <span className={picked.environment === "production" ? "approvals-prod" : ""}>
                    {picked.connection} · {envLabel(picked.environment).toLowerCase()}
                  </span>
                </div>
                <div className="kv-row">
                  <span className="muted">{picked.kind === "schema" ? "Review" : "Dry run"}</span>
                  {picked.kind === "schema" ? (
                    <span>In Review change</span>
                  ) : (
                    <span className="approvals-ok">
                      {picked.gate.dryRun ? "Passed" : "Checked"} · {plural(picked.gate.rows, "row")}
                    </span>
                  )}
                </div>
                <div className="kv-row">
                  <span className="muted">Policy</span>
                  <span>{picked.gate.policy || "None"}</span>
                </div>
                <div className="kv-row">
                  <span className="muted">Reason given</span>
                  <span>{picked.reason || "None"}</span>
                </div>
              </div>
              <SqlCode sql={picked.sql} />
              {picked.question && (
                <div className="approvals-qa">
                  <span>
                    <b>You asked</b> {picked.question}
                  </span>
                  {picked.answer ? (
                    <span>
                      <b>{picked.agentName}</b> {picked.answer}
                    </span>
                  ) : (
                    <span className="muted">
                      Waiting for the answer; the agent reads your question the next time it checks the request.
                    </span>
                  )}
                </div>
              )}
              {picked.status === "waiting" ? (
                <>
                  <div className="approvals-actions">
                    <button className="btn primary" onClick={() => onReview(picked.id)}>
                      Open full review
                    </button>
                    <button
                      className="btn"
                      aria-expanded={form?.kind === "reject"}
                      onClick={() => setForm(form?.kind === "reject" ? null : { kind: "reject", text: "" })}
                    >
                      Reject
                    </button>
                    {picked.agent !== "cli" && (
                      <button
                        className="btn"
                        aria-expanded={form?.kind === "ask"}
                        onClick={() =>
                          setForm(form?.kind === "ask" ? null : { kind: "ask", text: "Why is this change needed?" })
                        }
                      >
                        Ask the agent why
                      </button>
                    )}
                  </div>
                  {form && (
                    <form className="approvals-form" onSubmit={submit}>
                      <input
                        ref={formInput}
                        className="input"
                        aria-label={form.kind === "reject" ? "Why, for the agent" : "Your question for the agent"}
                        placeholder={form.kind === "reject" ? "Why, for the agent (optional)" : "Your question"}
                        value={form.text}
                        maxLength={2000}
                        onChange={(e) => setForm({ ...form, text: e.target.value })}
                        onKeyDown={(e) => e.key === "Escape" && setForm(null)}
                      />
                      <button
                        className="btn primary"
                        type="submit"
                        disabled={busy || (form.kind === "ask" && !form.text.trim())}
                      >
                        {form.kind === "reject" ? "Reject" : "Ask"}
                      </button>
                    </form>
                  )}
                </>
              ) : (
                <div className={`approvals-outcome ${picked.status === "approved" ? "ok" : "bad"}`}>
                  {picked.outcome}
                  {picked.undoFile && (
                    <span className="muted">
                      Undo script: <span className="m">{picked.undoFile}</span>
                    </span>
                  )}
                  {picked.kept && <span className="muted">Decided before Rida last started.</span>}
                </div>
              )}
            </>
          ) : (
            <div className="muted">{data ? "Pick a request to see it here." : ""}</div>
          )}
          <div className="spacer" />
          <div className="approvals-told">
            <b>How you are told</b>
            <span className="muted">{TOLD[settings.notify] ?? TOLD[Notify.NotifyBannerSound]}</span>
          </div>
        </aside>
      </div>
    </div>
  );
}

function statusWord(r: WriteRequestData): string {
  switch (r.status) {
    case "approved":
      return "Approved";
    case "expired":
      return "Expired";
  }
  return "Rejected";
}
