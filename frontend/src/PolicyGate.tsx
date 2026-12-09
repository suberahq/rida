import { Actor, type Gate } from "./api";

/** A statement the connection's policy held back, with what its gate said. */
export interface PolicyHoldState {
  gate: Gate;
  statement: string;
  values: Record<string, string | null> | null;
  types: Record<string, string> | null;
}

/** Thrown by a tab's run when the policy holds a statement back. */
export class PolicyHold extends Error {
  constructor(why: string) {
    super(why);
    this.name = "PolicyHold";
  }
}

const fmt = (n: number) => Math.round(n).toLocaleString("en-US");

/**
 * What the connection's policy says about a statement held back: why it is
 * blocked, or what its dry run changed, to commit or cancel.
 */
export function PolicyGateCard({
  hold,
  connection,
  production,
  onCommit,
  onCancel,
  onReview,
}: {
  hold: PolicyHoldState;
  connection: string;
  production: boolean;
  onCommit: () => void;
  onCancel: () => void;
  onReview?: () => void;
}) {
  const g = hold.gate;
  if (g.blocked) {
    return (
      <div className="policy-gate">
        <div className={`policy-gate-card ${g.review ? "tone-info" : "tone-bad"}`} role="alert">
          <span className="policy-gate-title">
            {g.review ? "Review this schema change first" : "Blocked before reaching the database"}
          </span>
          <span>{g.blocked}</span>
          <span className="muted">
            Policy {g.policy}
            {g.check && !g.review ? ` · stopped at the ${g.check.toLowerCase()} check` : ""}
            {g.dryRun ? " · the dry run was rolled back; nothing changed" : " · nothing ran"}
          </span>
          {g.review && onReview && (
            <div className="policy-gate-actions">
              <button className="btn primary" onClick={onReview}>
                Review change
              </button>
            </div>
          )}
        </div>
      </div>
    );
  }
  const rows = g.rows === 1 ? "1 row" : `${fmt(g.rows)} rows`;
  return (
    <div className="policy-gate">
      <div className="policy-gate-card tone-info" role="alertdialog" aria-label="Approve this write">
        <span className="policy-gate-title">
          {g.actor === Actor.ActorAI ? "Approve this change from Ask Rida" : "Commit this write?"}
        </span>
        <span>
          {g.tag ? (
            <>
              The dry run changed <b>{rows}</b> ({g.tag}) in{" "}
              {g.dryRunMs < 1 ? "under a millisecond" : `${fmt(g.dryRunMs)} ms`}, then was rolled back. Nothing has
              changed yet.
            </>
          ) : g.noDryRun ? (
            `${g.noDryRun} Nothing has changed yet.`
          ) : (
            "The dry run finished and was rolled back. Nothing has changed yet."
          )}
        </span>
        <dl className="policy-gate-facts">
          {g.maxRows > 0 && (
            <>
              <dt>Row limit</dt>
              <dd>
                {fmt(g.rows)} of {fmt(g.maxRows)}
              </dd>
            </>
          )}
          {g.cost >= 0 && (
            <>
              <dt>Plan cost</dt>
              <dd>
                {fmt(g.cost)}
                {g.maxCost > 0 ? ` of ${fmt(g.maxCost)}` : ""}
              </dd>
            </>
          )}
          <dt>Policy</dt>
          <dd>{g.policy}</dd>
        </dl>
        <span className="muted">
          Committing runs it again, the same way, and keeps it only if it stays within the limits.
        </span>
        <div className="policy-gate-actions">
          <button className={`btn ${production ? "prod" : "primary"}`} onClick={onCommit}>
            Commit on {connection}
          </button>
          <button className="btn" onClick={onCancel}>
            Cancel
          </button>
        </div>
      </div>
    </div>
  );
}
