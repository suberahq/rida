import { useEffect, useState } from "react";
import { api, onAgents, type RowChange, type WriteRequestData } from "./api";
import { envLabel } from "./ConnectForm";
import { SqlCode } from "./SqlCode";

interface Props {
  id: string;
  active: boolean;
  /** The request to review; "" shows nothing. */
  requestId: string;
  /** The connection the window is on, by saved ID: Edit SQL and Review change work only there. */
  connectionId: string;
  onOpenSql: (sql: string) => void;
  /** Opens a schema change in Review change, here. */
  onReviewChange: (sql: string, requestId: string) => void;
  onBack: () => void;
  /** Names the page onBack goes to. */
  backLabel: string;
  onToast: (text: string) => void;
}

const errText = (err: unknown) => (err instanceof Error ? err.message : String(err));
const count = (n: number) => n.toLocaleString();
const plural = (n: number, one: string, many = one + "s") => `${count(n)} ${n === 1 ? one : many}`;

function cell(v: string | null | undefined): React.ReactNode {
  if (v === undefined) return "";
  if (v === null) return <span className="muted">NULL</span>;
  return v;
}

function keyText(ch: RowChange, key: string[]): string {
  return key.map((k) => ch.key?.[k] ?? "").join(", ");
}

/**
 * WriteReview is a write or schema change an agent proposed: what it
 * would change, row by row from its dry run, and the checks it passed,
 * for you to approve or reject.
 */
export function WriteReview({
  id,
  active,
  requestId,
  connectionId,
  onOpenSql,
  onReviewChange,
  onBack,
  backLabel,
  onToast,
}: Props) {
  const [req, setReq] = useState<WriteRequestData | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState<"" | "approve" | "reject">("");
  const [rejecting, setRejecting] = useState<string | null>(null);
  const [shown, setShown] = useState(50);

  useEffect(() => {
    if (!active || !requestId) return;
    let live = true;
    const load = () =>
      api.agents.request(requestId).then(
        (r) => live && (setReq(r), setError("")),
        (e) => live && setError(errText(e)),
      );
    setShown(50);
    setRejecting(null);
    load();
    // A request expires, or is decided elsewhere.
    const off = onAgents(() => load());
    return () => {
      live = false;
      off();
    };
  }, [active, requestId]);

  async function approve() {
    if (!req) return;
    setBusy("approve");
    try {
      const r = await api.agents.approve(req.id);
      setReq(r);
      onToast(`${req.agentName}'s write ran on ${req.connection}: ${r.outcome}`);
    } catch (e) {
      onToast(errText(e));
      api.agents.request(req.id).then(setReq, () => {});
    } finally {
      setBusy("");
    }
  }

  async function reject() {
    if (!req) return;
    setBusy("reject");
    try {
      setReq(await api.agents.reject(req.id, rejecting ?? ""));
      setRejecting(null);
    } catch (e) {
      onToast(errText(e));
    } finally {
      setBusy("");
    }
  }

  const shell = (body: React.ReactNode) => (
    <div
      className={`tab-view review-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Review an agent's change"
      inert={!active}
    >
      {body}
    </div>
  );

  if (!req) {
    return shell(
      <div className="review-empty">
        {error ? <div className="message failed">{error}</div> : <span className="muted">Loading the request…</span>}
        <button className="btn" onClick={onBack}>
          {backLabel}
        </button>
      </div>,
    );
  }

  const g = req.gate;
  const prod = req.environment === "production";
  const waiting = req.status === "waiting";
  const here = req.connectionId === connectionId;
  const diff = req.diff;
  const time = new Date(req.created).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  const expires = Math.max(0, Math.round((Date.parse(req.expires) - Date.now()) / 60_000));
  const isSchema = req.kind === "schema";
  const columns = diff?.columns ?? [];
  const rows = diff?.changes ?? [];
  const verb = diff?.verb ?? "";

  const steps: { title: string; detail: string; state: "done" | "now" | "next" | "bad" }[] = isSchema
    ? [
        { title: "Checked against the policy", detail: g.policy ? `Policy ${g.policy}` : "No policy", state: "done" },
        {
          title: "Review change",
          detail: waiting ? "Locks, time and effect, before it runs" : "",
          state: waiting ? "now" : "done",
        },
        { title: "Your approval", detail: waiting ? "Waiting for you" : req.outcome, state: waiting ? "next" : "done" },
      ]
    : [
        {
          title: "Checked against the policy",
          detail: g.policy ? `Policy ${g.policy} · passed` : "Passed",
          state: "done",
        },
        {
          title: "Dry run in a transaction",
          detail: g.dryRun ? `Ran and rolled back · ${Math.round(g.dryRunMs)} ms` : g.noDryRun || "Not run",
          state: "done",
        },
        {
          title: "Your approval",
          detail: waiting ? "Waiting for you" : req.status === "approved" ? "Approved" : req.status,
          state: waiting ? "now" : req.status === "approved" ? "done" : "bad",
        },
        {
          title: "Run and commit",
          detail:
            req.status === "approved"
              ? req.outcome
              : diff
                ? "Only on the rows reviewed; undo script kept"
                : "In a transaction, within the policy's limits",
          state: req.status === "approved" ? "done" : "next",
        },
      ];

  const checks: { label: string; value: string; cls: string }[] = isSchema
    ? []
    : [
        {
          label: "Has a WHERE clause",
          value: req.where || verb === "INSERT" ? "Pass" : "None",
          cls: req.where || verb === "INSERT" ? "ok" : "warn",
        },
        {
          label: g.maxRows > 0 ? `Rows affected under limit of ${count(g.maxRows)}` : "Rows affected",
          value: count(g.rows),
          cls: "ok",
        },
        {
          label: "Plan cost within budget",
          value: g.cost < 0 ? "Not planned" : g.maxCost > 0 ? "Pass" : count(Math.round(g.cost)),
          cls: g.cost < 0 ? "" : "ok",
        },
        { label: "No schema change", value: "Pass", cls: "ok" },
        {
          label: "Undo script",
          value: diff ? (req.undoFile ? "Saved" : "Kept on commit") : "Not possible",
          cls: diff ? "ok" : "warn",
        },
        {
          label: "Triggers that will fire",
          value: req.triggers.length === 0 ? "None" : `${req.triggers.length} to review`,
          cls: req.triggers.length === 0 ? "ok" : "warn",
        },
      ];

  const head = (
    <header className="review-head">
      <span className={`review-env ${req.environment || "none"}`}>
        <span className="review-env-dot" aria-hidden="true" />
        <b>{req.connection}</b>
        <span>
          {req.environment ? envLabel(req.environment) : "No environment"}
          {isSchema ? " · schema changes need review" : " · writes need approval"}
        </span>
      </span>
      <div className="spacer" />
      <span className="muted">
        {req.agent === "cli" ? "Handed over from the command line" : `Requested by ${req.agentName} over MCP`} · {time}
      </span>
    </header>
  );

  const decided =
    req.status === "waiting" ? null : (
      <div className={`review-outcome ${req.status === "approved" ? "ok" : "bad"}`} role="status">
        {req.status === "approved" && <b>Approved and run. </b>}
        {req.status === "rejected" && <b>Rejected. </b>}
        {req.status === "expired" && <b>Expired. </b>}
        {req.outcome}
        {req.undoFile && (
          <>
            {" "}
            Undo script: <span className="m">{req.undoFile}</span>
          </>
        )}
      </div>
    );

  return shell(
    <>
      {head}
      <div className="review-body">
        <nav className="review-plan" aria-label="Plan steps">
          <div className="review-block">
            <span className="g">Request</span>
            <p>{req.reason || <span className="muted">No reason given.</span>}</p>
          </div>
          <div className="review-block">
            <span className="g">Plan</span>
            <ol className="review-steps">
              {steps.map((s, i) => (
                <li key={s.title} className={`review-step ${s.state}`}>
                  <span className="review-step-dot" aria-hidden="true">
                    {i + 1}
                  </span>
                  <span className="review-step-title">{s.title}</span>
                  <span />
                  <span className="review-step-detail">{s.detail}</span>
                </li>
              ))}
            </ol>
          </div>
        </nav>

        <main className="review-main">
          <div className="review-title">
            <h1>{isSchema ? "Review this schema change" : "Review this change before it runs"}</h1>
            <span className="muted">{waiting ? `Nothing has been written yet. Expires in ${expires} min.` : ""}</span>
          </div>
          {decided}
          <SqlCode sql={req.sql} onCopied={(ok) => onToast(ok ? "SQL copied" : "Could not copy")} />

          {isSchema ? (
            <div className="review-schema">
              <p>
                Review change shows what it locks and blocks, how long it takes, the disk it needs and its effect on
                your queries, and runs it once you approve.
              </p>
              {waiting &&
                (here ? (
                  <button className="btn primary" onClick={() => onReviewChange(req.sql, req.id)}>
                    Open in Review change
                  </button>
                ) : (
                  <span className="muted">Connect to {req.connection} to review it.</span>
                ))}
            </div>
          ) : (
            <>
              <div className="review-rows-head">
                <b>Row changes from the dry run</b>
                <span className="chip">
                  {plural(g.rows, "row")}
                  {columns.length > 0 && verb === "UPDATE" ? ` · ${plural(columns.length, "column")}` : ""}
                </span>
              </div>
              {diff ? (
                <div className="review-table-wrap">
                  <table className="review-table m">
                    <thead>
                      <tr>
                        <th>{diff.key.join(", ")}</th>
                        {verb === "UPDATE"
                          ? columns.flatMap((c) => [
                              <th key={c + "b"}>{c} before</th>,
                              <th key={c + "a"}>{c} after</th>,
                            ])
                          : columns.filter((c) => !diff.key.includes(c)).map((c) => <th key={c}>{c}</th>)}
                      </tr>
                    </thead>
                    <tbody>
                      {rows.slice(0, shown).map((ch, i) => (
                        <tr key={i} className={verb.toLowerCase()}>
                          <td>{keyText(ch, diff.key)}</td>
                          {verb === "UPDATE"
                            ? columns.flatMap((c) => {
                                const changed = ch.values && c in ch.values;
                                return [
                                  <td key={c + "b"} className={changed ? "before" : ""}>
                                    {cell(ch.original?.[c])}
                                  </td>,
                                  <td key={c + "a"} className={changed ? "after" : ""}>
                                    {cell(changed ? ch.values?.[c] : ch.original?.[c])}
                                  </td>,
                                ];
                              })
                            : columns
                                .filter((c) => !diff.key.includes(c))
                                .map((c) => (
                                  <td key={c} className={verb === "DELETE" ? "before" : "after"}>
                                    {cell(verb === "DELETE" ? ch.original?.[c] : ch.values?.[c])}
                                  </td>
                                ))}
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              ) : (
                <div className="review-nodiff">
                  Rida cannot show this write's rows: {req.noDiff || "it did not return them."} The dry run's count is
                  above.
                </div>
              )}
              <div className="review-rows-foot muted">
                {diff && (
                  <>
                    Showing {count(Math.min(shown, rows.length))} of {count(g.rows)}
                    {rows.length > shown && (
                      <>
                        {" · "}
                        <button className="link" onClick={() => setShown((n) => n + 200)}>
                          Show more
                        </button>
                      </>
                    )}
                    .{" "}
                  </>
                )}
                Values are read locally and are not sent to the agent.
              </div>
            </>
          )}
        </main>

        {!isSchema && (
          <aside className="review-checks" aria-label="Safety checks">
            <b className="review-checks-title">Safety checks</b>
            {checks.map((c) => (
              <div key={c.label} className="kv-row">
                <span>{c.label}</span>
                <span className={c.cls}>{c.value}</span>
              </div>
            ))}
            {req.triggers.length > 0 && (
              <div className="review-triggers">
                {req.triggers.map((t) => (
                  <div key={t} className="m">
                    {t}
                  </div>
                ))}
                <span>
                  They fire for each row the write changes{g.rows > 1 ? `: ${count(g.rows)} times` : ""}. Check what
                  they do before you approve.
                </span>
              </div>
            )}
            <div className="spacer" />
            <p className="muted review-note">
              An approved write runs again in a new transaction, on exactly these rows; if they changed since, nothing
              is written and the review shows the new dry run. It is kept in History under {req.agentName}, with an
              undo.
            </p>
          </aside>
        )}
      </div>

      <footer className="review-foot">
        <span className="muted">Policy: {g.policy || "none"}</span>
        <div className="spacer" />
        {waiting && rejecting !== null ? (
          <>
            <input
              className="input review-why"
              autoFocus
              placeholder="Why, for the agent (optional)"
              value={rejecting}
              onChange={(e) => setRejecting(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") reject();
                if (e.key === "Escape") setRejecting(null);
              }}
            />
            <button className="btn" onClick={() => setRejecting(null)}>
              Cancel
            </button>
            <button className="btn danger" disabled={busy !== ""} onClick={reject}>
              Reject
            </button>
          </>
        ) : waiting ? (
          <>
            <button className="btn" disabled={busy !== ""} onClick={() => setRejecting("")}>
              Reject
            </button>
            <button
              className="btn"
              disabled={!here}
              title={here ? "Open it in a new query tab; the request stays" : `Connect to ${req.connection} to edit it`}
              onClick={() => onOpenSql(req.sql)}
            >
              Edit SQL
            </button>
            {!isSchema && (
              <button className={`btn ${prod ? "prod" : "primary"}`} disabled={busy !== ""} onClick={approve}>
                {busy === "approve" ? "Running…" : `Approve and run on ${req.connection}`}
              </button>
            )}
          </>
        ) : (
          <button className="btn" onClick={onBack}>
            {backLabel}
          </button>
        )}
      </footer>
    </>,
  );
}
