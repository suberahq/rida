import { Clipboard } from "@wailsio/runtime";
import { useEffect, useState } from "react";
import { api, engineInfo, RowChangeKind, type DbObject, type RowsPlanData, type SessionInfo } from "./api";
import { envLabel } from "./ConnectForm";
import { fieldCount, kindLabel, listWords, plural, type PendingChange } from "./edits";
import { SqlText } from "./SavedView";
import { MOD } from "./TabView";

interface Props {
  session: SessionInfo;
  table: DbObject;
  environment: string;
  pending: PendingChange[];
  busyElsewhere: boolean;
  /** Drops changes from the pending ones. */
  onRevert: (ids: string[]) => void;
  onDiscardAll: () => void;
  /** Opens a change in the row editor. */
  onEdit: (p: PendingChange) => void;
  /** The connection's name, typed to commit on production. */
  connectionName: string;
  /** Commits these changes; resolves with an error, or "" when committed. */
  onCommit: (ids: string[], saveUndo: boolean, confirm: string) => Promise<string>;
  onClose: () => void;
  onToast: (text: string) => void;
}

const message = (err: unknown) => (err instanceof Error ? err.message : String(err));
const isBusy = (err: unknown) => message(err).includes("already running");

/**
 * PendingChanges is the design's review of the row changes a table tab
 * holds: each as the SQL it runs, to keep or leave out, with what they set
 * off together, committed in one transaction.
 */
export function PendingChanges(props: Props) {
  const { session, table, environment, pending } = props;
  const [left, setLeft] = useState<Set<string>>(new Set());
  const [plan, setPlan] = useState<RowsPlanData | null>(null);
  const [planError, setPlanError] = useState("");
  const [checking, setChecking] = useState(false);
  const [committing, setCommitting] = useState(false);
  const [commitError, setCommitError] = useState("");
  const [saveUndo, setSaveUndo] = useState(true);
  const [retry, setRetry] = useState(0);
  // Groups whose statements are all shown.
  const [expanded, setExpanded] = useState<Set<string>>(new Set());

  const included = pending.filter((p) => !left.has(p.id));
  const includedKey = JSON.stringify(included.map((p) => p.change));
  const production = environment === "production";
  // On production the connection's name, typed, unlocks the commit.
  const [typed, setTyped] = useState("");
  const confirmed = !production || typed.trim() === props.connectionName.trim();

  useEffect(() => {
    setCommitError("");
    if (included.length === 0) {
      setPlan(null);
      setPlanError("");
      return;
    }
    if (props.busyElsewhere) return;
    let live = true;
    setChecking(true);
    api.edits
      .check(
        session.id,
        table,
        included.map((p) => p.change),
      )
      .then((p) => {
        if (!live) return;
        setPlan(p);
        setPlanError("");
      })
      .catch((err) => {
        if (!live) return;
        setPlan(null);
        if (isBusy(err)) setTimeout(() => live && setRetry((n) => n + 1), 200);
        else setPlanError(message(err));
      })
      .finally(() => live && setChecking(false));
    return () => {
      live = false;
    };
  }, [includedKey, session.id, table.ref, props.busyElsewhere, retry]);

  const fresh = plan && !checking ? plan : null;
  const problemsOf = (p: PendingChange) => {
    const i = included.indexOf(p);
    return i < 0 ? [] : (fresh?.problems ?? []).filter((x) => x.change === i);
  };
  const problemCount = fresh?.problems.length ?? 0;
  const tables = new Set([table.name]);
  const canCommit =
    confirmed && included.length > 0 && !!fresh && problemCount === 0 && !committing && !props.busyElsewhere;

  async function commit() {
    if (!canCommit) return;
    setCommitting(true);
    setCommitError("");
    const err = await props.onCommit(
      included.map((p) => p.id),
      saveUndo,
      typed,
    );
    setCommitting(false);
    if (err) setCommitError(err);
  }

  async function copySql() {
    if (!fresh) return;
    try {
      await Clipboard.SetText(`BEGIN;\n\n${fresh.statements.join("\n\n")}\n\nCOMMIT;\n`);
      props.onToast(`Copied ${plural(fresh.statements.length, "statement")}`);
    } catch (err) {
      props.onToast(`Not copied: ${message(err)}`);
    }
  }

  function onKeyDown(e: React.KeyboardEvent) {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "s") {
      e.preventDefault();
      commit();
    } else if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      props.onClose();
    }
  }

  const touched = included.length;
  const cascades = fresh?.effects ?? [];
  return (
    <div className="row-editor pending-review" role="region" aria-label="Pending changes" onKeyDown={onKeyDown}>
      <header className="re-head">
        <h1>Pending changes</h1>
        <div className="spacer" />
        <span className="muted">
          {plural(pending.length, "change")} in {plural(tables.size, "table")} · not sent to the database yet
        </span>
        <button className="btn icon" onClick={props.onClose} aria-label="Close the review" title="Close (Esc)">
          ×
        </button>
      </header>
      <div className="re-body">
        <main className="pending-list">
          {pending.length === 0 && <div className="empty">Nothing is waiting.</div>}
          {cards(pending).map((items) => {
            const first = items[0];
            const group = items.length > 1 || first.group ? first.group : undefined;
            const on = items.some((p) => !left.has(p.id));
            const statements = items
              .map((p) => included.indexOf(p))
              .filter((i) => i >= 0)
              .map((i) => fresh?.statements[i] ?? "");
            const probs = items.flatMap((p) => problemsOf(p).map((x) => ({ ...x, label: p.label })));
            const n = fieldCount(first.change);
            const open = expanded.has(group?.id ?? first.id);
            const shown = open ? statements : statements.slice(0, 3);
            const title = group ? plural(items.length, "row") : first.label;
            return (
              <section
                key={group?.id ?? first.id}
                className={`pending-card${on ? "" : " left-out"}`}
                aria-label={`${kindLabel(first.change.kind)} ${title}`}
              >
                <div className="pending-card-head">
                  <input
                    type="checkbox"
                    checked={on}
                    aria-label={`Include ${table.name} · ${title}`}
                    onChange={(e) =>
                      setLeft((s) => {
                        const next = new Set(s);
                        for (const p of items) {
                          if (e.target.checked) next.delete(p.id);
                          else next.add(p.id);
                        }
                        return next;
                      })
                    }
                  />
                  <span className={`pill kind-${first.change.kind}`}>{kindLabel(first.change.kind)}</span>
                  <span className="strong">
                    {table.name} · {title}
                  </span>
                  <div className="spacer" />
                  <span className="muted">
                    {group
                      ? group.label
                      : first.change.kind === RowChangeKind.RowDelete
                        ? "whole row"
                        : first.change.kind === RowChangeKind.RowInsert && n === 0
                          ? "all defaults"
                          : plural(n, "field")}
                  </span>
                  {!group && (
                    <button className="btn small" onClick={() => props.onEdit(first)}>
                      Edit
                    </button>
                  )}
                  <button className="btn small" onClick={() => props.onRevert(items.map((p) => p.id))}>
                    Revert
                  </button>
                </div>
                {on && fresh && statements.length > 0 ? (
                  <>
                    <SqlText sql={shown.join("\n")} />
                    {statements.length > 3 && (
                      <p className="muted pending-more">
                        {open ? "" : `… and ${plural(statements.length - 3, "more statement")}. `}
                        <button
                          className="link"
                          onClick={() =>
                            setExpanded((s) => {
                              const next = new Set(s);
                              const id = group?.id ?? first.id;
                              if (next.has(id)) next.delete(id);
                              else next.add(id);
                              return next;
                            })
                          }
                        >
                          {open ? "Show fewer" : "Show all"}
                        </button>
                      </p>
                    )}
                  </>
                ) : on ? (
                  <p className="muted">{checking ? "Checking…" : ""}</p>
                ) : (
                  <p className="muted">
                    Left out of this commit; {items.length > 1 ? "they stay" : "it stays"} pending.
                  </p>
                )}
                {probs.length > 0 && (
                  <ul className="pending-problems">
                    {probs.slice(0, 8).map((x, j) => (
                      <li key={j}>
                        {group && <span className="m">{x.label}: </span>}
                        {x.column && !x.message.startsWith(x.column) && <span className="m">{x.column}: </span>}
                        {x.message}
                      </li>
                    ))}
                    {probs.length > 8 && <li>and {probs.length - 8} more</li>}
                  </ul>
                )}
              </section>
            );
          })}
        </main>
        <aside className="re-plan" aria-label="Commit summary">
          <h2>Before you commit</h2>
          {planError ? (
            <div className="message failed">{planError}</div>
          ) : (
            <dl className="kv-list">
              <div>
                <dt>Runs as one transaction</dt>
                {session.capabilities.Transactions ? (
                  <dd className="ok">Yes</dd>
                ) : (
                  <dd className="warn">No: one by one, keeping those before a failure</dd>
                )}
              </div>
              <div>
                <dt>Constraint checks</dt>
                <dd className={!fresh ? "" : problemCount ? "bad" : "ok"}>
                  {!fresh
                    ? checking
                      ? "Checking…"
                      : "—"
                    : problemCount
                      ? plural(problemCount, "problem")
                      : "All pass"}
                </dd>
              </div>
              <div>
                <dt>Rows touched</dt>
                <dd>
                  {touched}
                  {cascades.length > 0 ? ", and more by cascade" : ""}
                </dd>
              </div>
              <div>
                <dt>Triggers that fire</dt>
                <dd className={fresh?.triggers.length ? "warn" : ""}>
                  {!fresh
                    ? "—"
                    : fresh.triggers.length === 0
                      ? "None"
                      : fresh.triggers.map((t) => t.split(" (")[0]).join(", ")}
                </dd>
              </div>
            </dl>
          )}
          {fresh && (fresh.triggers.length > 0 || cascades.length > 0) && (
            <div className="re-card warn">
              <strong>Also happens</strong>
              {fresh.triggers.length > 0 && (
                <span>
                  {fresh.triggers.length === 1 ? "Trigger " : "Triggers "}
                  <span className="m">{listWords(fresh.triggers)}</span> {fresh.triggers.length === 1 ? "runs" : "run"}{" "}
                  and may change other data or call out.
                </span>
              )}
              {cascades.map((e) => (
                <span key={e}>{e}</span>
              ))}
            </div>
          )}
          <label className="check-row">
            <input type="checkbox" checked={saveUndo} onChange={(e) => setSaveUndo(e.target.checked)} />
            <span>Save an undo script</span>
          </label>
          <div className="spacer" />
          {commitError && <div className="message failed">{commitError}</div>}
          {production && (
            <label className="field prod-confirm">
              <span>
                This is a production connection. Type <span className="m strong">{props.connectionName}</span> to
                commit.
              </span>
              <input
                className="input m"
                value={typed}
                onChange={(e) => setTyped(e.target.value)}
                placeholder={props.connectionName}
                aria-invalid={typed !== "" && !confirmed}
                spellCheck={false}
                autoComplete="off"
              />
            </label>
          )}
          <p className="muted re-note">If any statement fails, nothing is saved and your edits stay here.</p>
        </aside>
      </div>
      <footer className="re-foot">
        <span className="muted">{environment ? envLabel(environment) : "This connection"} · writes need a commit</span>
        <div className="spacer" />
        <button className="btn" onClick={props.onDiscardAll} disabled={pending.length === 0 || committing}>
          Discard all
        </button>
        <button className="btn" onClick={copySql} disabled={!fresh}>
          Copy {engineInfo(session.driver)?.editLanguage || engineInfo(session.driver)?.queryLanguage || "SQL"}
        </button>
        <button
          className={`btn ${production ? "prod" : "primary"}`}
          onClick={commit}
          disabled={!canCommit}
          title={production && !confirmed ? `Type ${props.connectionName} to commit on production` : undefined}
        >
          {committing
            ? "Committing…"
            : `Commit ${plural(included.length, "change")}${production ? " to production" : ""}`}{" "}
          <span className="kbd">{MOD} S</span>
        </button>
      </footer>
    </div>
  );
}

/** The pending changes as cards: one per change, and one per group made together. */
function cards(pending: PendingChange[]): PendingChange[][] {
  const out: PendingChange[][] = [];
  const byGroup = new Map<string, PendingChange[]>();
  for (const p of pending) {
    if (!p.group) {
      out.push([p]);
      continue;
    }
    const g = byGroup.get(p.group.id);
    if (g) g.push(p);
    else {
      const items = [p];
      byGroup.set(p.group.id, items);
      out.push(items);
    }
  }
  return out;
}
