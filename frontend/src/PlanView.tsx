import { useState } from "react";
import type { PlanFinding, QueryPlan, QueryPlanNode } from "./api";

export type PlanState =
  | { state: "running" }
  | { state: "done"; plan: QueryPlan }
  | { state: "error"; error: string }
  | { state: "cancelled" };

const fmtMs = (ms: number) =>
  ms >= 1000 ? `${(ms / 1000).toFixed(2)} s` : `${ms < 10 ? ms.toFixed(1) : Math.round(ms)} ms`;
const fmtNum = (n: number) => Math.round(n).toLocaleString("en-US");
const pct = (share: number) => (share >= 0.995 ? "100%" : share < 0.005 ? "<1%" : `${Math.round(share * 100)}%`);

/**
 * PlanView is a query's plan, as in the design: each step with its share
 * of the time, nested under the step that reads it, and beside them a
 * check of what stands out, with fixes to review in a query tab.
 */
export function PlanView({
  plan,
  onCancel,
  onRetry,
  onOpenSql,
  onReview,
}: {
  plan: PlanState;
  onCancel: () => void;
  onRetry: () => void;
  onOpenSql: (sql: string) => void;
  /** Reviews a suggested index before it is built. */
  onReview?: (sql: string) => void;
}) {
  const [raw, setRaw] = useState(false);
  if (plan.state === "running")
    return (
      <div className="plan-view plan-waiting" role="status">
        <span className="spinner" aria-hidden="true" />
        <span className="strong">Explaining…</span>
        <span className="muted">
          A statement that only reads runs, read-only, to time each step; one that writes is planned only.
        </span>
        <button className="btn" onClick={onCancel}>
          Cancel
        </button>
      </div>
    );
  if (plan.state === "error" || plan.state === "cancelled")
    return (
      <div className="plan-view plan-waiting">
        {plan.state === "error" ? (
          <div className="alert" role="alert">
            {plan.error.replace(/^Error: /, "")}
          </div>
        ) : (
          <span className="muted">Cancelled. Nothing was changed.</span>
        )}
        <button className="btn" onClick={onRetry}>
          Explain again
        </button>
      </div>
    );

  const p = plan.plan;
  const slowest = maxShare(p.root);
  return (
    <div className="plan-view">
      <div className="plan-main">
        <span className="muted">
          {p.analyzed
            ? `Each step's share of the time. It ran in ${fmtMs(p.executionMs)}, after ${fmtMs(p.planningMs)} of planning.`
            : `Each step's share of the estimated cost, ${fmtNum(p.totalCost)}. Nothing ran.`}
        </span>
        {p.notRun && <div className="plan-note">{p.notRun}</div>}
        <div className="plan-tree" role="tree" aria-label="Plan steps">
          <Step node={p.root} slowest={slowest} analyzed={p.analyzed} />
        </div>
        <button className="link-btn" onClick={() => setRaw((r) => !r)} aria-expanded={raw}>
          {raw ? "Hide the plan as the server wrote it" : "Show the plan as the server wrote it"}
        </button>
        {raw && <pre className="plan-raw m">{p.raw}</pre>}
      </div>
      <aside className="plan-check" aria-label="Plan check">
        <h2>Plan check</h2>
        <div className="plan-facts">
          {p.analyzed && (
            <>
              <span className="muted">Total time</span>
              <span className="m">{fmtMs(p.executionMs + p.planningMs)}</span>
            </>
          )}
          <span className="muted">Estimated cost</span>
          <span className="m">{fmtNum(p.totalCost)}</span>
          {p.analyzed && (
            <>
              <span className="muted">Rows scanned</span>
              <span className="m">{fmtNum(p.rowsRead)}</span>
            </>
          )}
          <span className="muted">{p.analyzed ? "Slowest step" : "Costliest step"}</span>
          <span className="m plan-slowest" title={p.slowest}>
            {p.slowest}
          </span>
        </div>
        {p.findings.map((f, i) => (
          <Finding key={i} finding={f} onOpenSql={onOpenSql} onReview={onReview} />
        ))}
        {p.analyzed && p.findings.length === 0 && (
          <div className="plan-finding ok-card">
            <span className="strong">Nothing stands out</span>
            <span>No full scans that discard most rows, no badly estimated steps, nothing spilled to disk.</span>
          </div>
        )}
        {!p.analyzed && (
          <span className="muted">
            Checks need the statement to run, so they are shown only for statements that read.
          </span>
        )}
        {p.findings.some((f) => f.sql) && (
          <span className="muted">Fixes never run from here. They open in a query tab for you to review and run.</span>
        )}
      </aside>
    </div>
  );
}

function maxShare(n: QueryPlanNode): number {
  return Math.max(n.share, ...n.children.map(maxShare));
}

function Step({ node, slowest, analyzed }: { node: QueryPlanNode; slowest: number; analyzed: boolean }) {
  const hot = node.share === slowest && node.share >= 0.3;
  return (
    <div className="plan-step" role="treeitem" aria-expanded={node.children.length > 0 ? true : undefined}>
      <div className="plan-row" title={node.cond || undefined}>
        <span className="plan-label">
          <span className="strong">{node.label}</span> <span className="muted">{node.detail}</span>
          {node.notes.map((n) => (
            <span key={n} className="plan-tag">
              {n}
            </span>
          ))}
        </span>
        <span className="m plan-share">
          {pct(node.share)}
          {analyzed && <span className="muted"> · {fmtMs(node.selfMs)}</span>}
        </span>
        <span className="plan-bar" aria-hidden="true">
          <span className={hot ? "hot" : undefined} style={{ width: `${Math.max(node.share * 100, 0.5)}%` }} />
        </span>
      </div>
      {node.children.length > 0 && (
        <div className="plan-children" role="group">
          {node.children.map((c, i) => (
            <Step key={i} node={c} slowest={slowest} analyzed={analyzed} />
          ))}
        </div>
      )}
    </div>
  );
}

function Finding({
  finding,
  onOpenSql,
  onReview,
}: {
  finding: PlanFinding;
  onOpenSql: (sql: string) => void;
  onReview?: (sql: string) => void;
}) {
  return (
    <div className={`plan-finding ${finding.severity === "warn" ? "warn-card" : "info-card"}`}>
      <span className="strong">{finding.title}</span>
      <span>{finding.detail}</span>
      {finding.sql && (
        <>
          <pre className="m">{finding.sql}</pre>
          <div className="plan-finding-actions">
            {onReview && (
              <button className="btn primary" onClick={() => onReview(finding.sql)}>
                Review and build
              </button>
            )}
            <button className="btn" onClick={() => onOpenSql(finding.sql)}>
              Open in a query tab
            </button>
          </div>
        </>
      )}
    </div>
  );
}
