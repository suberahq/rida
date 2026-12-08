import { useEffect, useState } from "react";
import { api, RowChangeKind, UndoState, type UndoReviewData, type UndoRowData } from "./api";
import { envLabel } from "./ConnectForm";
import { SqlCode } from "./SqlCode";

const STATE_LABEL: Record<string, string> = {
  [UndoState.UndoRestore]: "Will restore",
  [UndoState.UndoEdited]: "Skipped · edited since",
  [UndoState.UndoGone]: "Skipped · deleted since",
  [UndoState.UndoTaken]: "Skipped · its key is in use again",
};

interface Props {
  sessionId: string;
  commitId: string;
  onClose: () => void;
  /** Called after the undo commits, with what it did in words. */
  onDone: (message: string) => void;
}

/**
 * UndoDialog reviews undoing a commit of row changes from History: each row
 * as it is now and what it goes back to. Rows changed again since are left
 * alone; the rest go back in one transaction, through the same production
 * check as any commit.
 */
export function UndoDialog({ sessionId, commitId, onClose, onDone }: Props) {
  const [review, setReview] = useState<UndoReviewData | null>(null);
  const [error, setError] = useState("");
  const [script, setScript] = useState(false);
  const [typed, setTyped] = useState("");
  const [running, setRunning] = useState(false);

  function load() {
    setReview(null);
    setError("");
    api.edits
      .undoReview(sessionId, commitId)
      .then(setReview)
      .catch((e) => setError(String(e).replace(/^Error: /, "")));
  }
  useEffect(() => {
    load();
    const k = (e: KeyboardEvent) => e.key === "Escape" && !running && onClose();
    window.addEventListener("keydown", k);
    return () => window.removeEventListener("keydown", k);
  }, [commitId]);

  const production = review?.environment === "production";
  const confirmed = !production || typed.trim() === review?.connection.trim();
  const canUndo = !!review && review.restore > 0 && review.problems.length === 0 && confirmed && !running;

  async function undo() {
    if (!review) return;
    setRunning(true);
    setError("");
    try {
      const r = await api.edits.undo(sessionId, commitId, typed);
      onDone(
        `Restored ${plural(r.restored, "row")} of ${review.table}` + (r.skipped > 0 ? `; left ${r.skipped} alone` : ""),
      );
    } catch (e) {
      setError(String(e).replace(/^Error: /, ""));
      setRunning(false);
    }
  }

  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && !running && onClose()}>
      <div className="modal undo-dialog" role="dialog" aria-modal="true" aria-label="Undo a commit">
        <div className="undo-head">
          <span className="strong">
            Undo the change to {review?.table ?? "rows"}
            {review && ` from ${fmtAt(review.at)}`}
          </span>
          {review && (
            <span className="undo-conn">
              {review.connection}
              {review.environment && (
                <span className={`env-badge ${review.environment}`}>{envLabel(review.environment)}</span>
              )}
            </span>
          )}
        </div>
        {!review && !error && <p className="muted">Reading the rows as they are now…</p>}
        {review && (
          <>
            <div className="undo-table-wrap">
              <table className="undo-table m">
                <thead>
                  <tr>
                    <th>Row</th>
                    <th>Column</th>
                    <th>Now</th>
                    <th>Goes back to</th>
                    <th>Result</th>
                  </tr>
                </thead>
                <tbody>{review.rows.map((r, i) => rowLines(r, i))}</tbody>
              </table>
            </div>
            <p className="muted">
              {review.restore > 0 ? `${plural(review.restore, "row")} will be put back.` : "No row will be put back."}{" "}
              {review.skipped > 0 &&
                `${review.skipped} ${review.skipped === 1 ? "was" : "were"} changed again since and ${review.skipped === 1 ? "is" : "are"} left alone.`}
              {review.rows.length < review.restore + review.skipped &&
                ` Showing the first ${review.rows.length} of ${review.restore + review.skipped}.`}
            </p>
            {review.problems.length > 0 && (
              <div className="alert" role="alert">
                The database would refuse this undo:
                <ul>
                  {review.problems.slice(0, 5).map((p, i) => (
                    <li key={i}>{p.message}</li>
                  ))}
                </ul>
              </div>
            )}
            {script && review.statements.length > 0 && <SqlCode sql={review.statements.join("\n")} />}
            {production && review.restore > 0 && (
              <label className="field prod-confirm">
                <span>
                  This is a production connection. Type <span className="m strong">{review.connection}</span> to undo.
                </span>
                <input
                  className="input m"
                  value={typed}
                  onChange={(e) => setTyped(e.target.value)}
                  placeholder={review.connection}
                  aria-invalid={typed !== "" && !confirmed}
                  spellCheck={false}
                  autoComplete="off"
                />
              </label>
            )}
          </>
        )}
        {error && (
          <div className="alert" role="alert">
            {error}
          </div>
        )}
        <div className="undo-actions">
          <span className="muted">Runs in one transaction, as a commit you can undo too.</span>
          <span className="spacer" />
          {review && review.statements.length > 0 && (
            <button className="btn" onClick={() => setScript((s) => !s)}>
              {script ? "Hide script" : "View script"}
            </button>
          )}
          {error && !review && (
            <button className="btn" onClick={load}>
              Try again
            </button>
          )}
          <button className="btn" onClick={onClose} disabled={running}>
            Cancel
          </button>
          <button
            className={`btn ${production ? "danger" : "primary"}`}
            onClick={undo}
            disabled={!canUndo}
            title={production && !confirmed ? `Type ${review?.connection} to undo on production` : undefined}
          >
            {running ? "Undoing…" : production ? "Undo on production" : "Undo"}
          </button>
        </div>
      </div>
    </div>
  );
}

/** A row's lines: one per column it changed. */
function rowLines(r: UndoRowData, i: number) {
  const key = Object.entries(r.key)
    .map(([k, v]) => (Object.keys(r.key).length > 1 ? `${k}=${v}` : v))
    .join(", ");
  const skipped = r.state !== UndoState.UndoRestore;
  const result = <span className={skipped ? "warn" : undefined}>{STATE_LABEL[r.state] ?? r.state}</span>;
  if (r.kind === RowChangeKind.RowInsert) {
    return (
      <tr key={i}>
        <td>{key}</td>
        <td className="muted" colSpan={3}>
          Added by the commit; undo deletes it
        </td>
        <td>{result}</td>
      </tr>
    );
  }
  if (r.kind === RowChangeKind.RowDelete) {
    return (
      <tr key={i}>
        <td>{key}</td>
        <td className="muted" colSpan={3}>
          Deleted by the commit; undo adds it back
        </td>
        <td>{result}</td>
      </tr>
    );
  }
  return r.columns.map((c, j) => (
    <tr key={`${i}-${j}`} className={j > 0 ? "cont" : undefined}>
      <td>{j === 0 ? key : ""}</td>
      <td>{c.column}</td>
      <td className={skipped ? undefined : "was"}>{value(c.now)}</td>
      <td className={skipped ? undefined : "back"}>{value(c.restores)}</td>
      <td>{j === 0 ? result : ""}</td>
    </tr>
  ));
}

function value(v: string | null) {
  if (v === null) return <span className="muted">NULL</span>;
  return v.length > 60 ? v.slice(0, 60) + "…" : v;
}

function plural(n: number, word: string) {
  return `${n.toLocaleString("en-US")} ${word}${n === 1 ? "" : "s"}`;
}

/** "today 14:02", "yesterday 09:10" or "5 Dec 10:12". */
export function fmtAt(at: string) {
  const d = new Date(at);
  const time = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
  const day = new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
  const now = new Date();
  const today = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  if (day === today) return `today ${time}`;
  if (day === today - 86_400_000) return `yesterday ${time}`;
  return `${d.toLocaleDateString("en-GB", { day: "numeric", month: "short" })} ${time}`;
}
