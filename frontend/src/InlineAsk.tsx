import { forwardRef, useEffect, useId, useImperativeHandle, useRef, useState } from "react";
import { api, type Correction, type InlineAnswer } from "./api";
import { MOD } from "./TabView";
import { SqlCode } from "./SqlCode";

/** What the query tab asks of the bar. */
export interface InlineAskHandle {
  /** Puts the cursor in the bar. */
  focus: () => void;
  /** Asks Ask Rida to fix the statement that failed with error. */
  fix: (sql: string, error: string) => void;
}

interface Props {
  sessionId: string;
  /** The editor's text, which explain reads and write may change. */
  sql: string;
  /**
   * Puts a suggestion in the editor, and runs it when run is true. A fix
   * names the statement it corrects, which it replaces.
   */
  onAccept: (sql: string, run: boolean, replaces?: string) => void;
  /** Opens Settings › AI, when no model is set up. */
  onOpenSettings?: () => void;
}

type Asked = { mode: "write" | "fix" | "explain"; prompt: string };

const errText = (err: unknown) => (err instanceof Error ? err.message : String(err)).replace(/^Error: /, "");

/** A sentence naming the tables: "orders and customers". */
function listed(names: string[]): string {
  if (names.length <= 1) return names.join("");
  return `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
}

/**
 * InlineAsk is the query editor's Ask Rida bar, as in the design: describe a
 * query and Rida suggests one, which you accept into the editor or reject.
 * It also explains the editor's statement, and fixes one that failed. The
 * model reads the schema only, never rows, and nothing runs until you do.
 */
export const InlineAsk = forwardRef<InlineAskHandle, Props>(function InlineAsk(
  { sessionId, sql, onAccept, onOpenSettings },
  handle,
) {
  const [prompt, setPrompt] = useState("");
  const [busy, setBusy] = useState<Asked | null>(null);
  const [answer, setAnswer] = useState<(InlineAnswer & Asked & { fixed: string }) | null>(null);
  const [error, setError] = useState("");
  const call = useRef<{ cancel: () => void } | null>(null);
  const input = useRef<HTMLInputElement>(null);
  const card = useRef<HTMLDivElement>(null);
  // Every query tab has a bar, so each has its own id.
  const inputId = useId();

  useEffect(() => () => call.current?.cancel(), []);

  function ask(a: Asked, editorSql: string, failure = "") {
    call.current?.cancel();
    setError("");
    setAnswer(null);
    setBusy(a);
    const p = api.ask.inline(sessionId, { mode: a.mode, prompt: a.prompt, sql: editorSql, error: failure });
    call.current = p;
    p.then(
      (res) => {
        if (call.current !== p) return;
        // fixed is the statement asked about, which a fix replaces.
        setAnswer({ ...res, ...a, fixed: editorSql });
        // Tab accepts from the card, as from the bar.
        window.setTimeout(() => card.current?.focus(), 0);
      },
      (err) => {
        if (call.current !== p) return;
        const msg = errText(err);
        if (!/cancel/i.test(msg)) setError(msg);
      },
    ).finally(() => {
      if (call.current === p) {
        call.current = null;
        setBusy(null);
      }
    });
  }

  function stop() {
    call.current?.cancel();
    call.current = null;
    setBusy(null);
  }

  function accept(run: boolean) {
    if (!answer?.sql) return;
    onAccept(answer.sql, run, answer.mode === "fix" ? answer.fixed : undefined);
    setAnswer(null);
    setPrompt("");
  }

  function reject() {
    setAnswer(null);
    input.current?.focus();
  }

  useImperativeHandle(handle, () => ({
    focus: () => input.current?.focus(),
    fix: (text, failure) => ask({ mode: "fix", prompt: "" }, text, failure),
  }));

  const keys = (e: React.KeyboardEvent) => {
    if (answer?.sql && e.key === "Tab" && !e.shiftKey) {
      e.preventDefault();
      accept(false);
    } else if (e.key === "Escape" && (answer || busy)) {
      // Esc stops Ask Rida here, not the running query.
      e.preventDefault();
      e.stopPropagation();
      if (busy) stop();
      else reject();
    }
  };

  const noModel = /Settings → AI/.test(error);
  const what =
    busy?.mode === "fix"
      ? "Fixing the statement…"
      : busy?.mode === "explain"
        ? "Reading the statement…"
        : "Writing a query…";

  return (
    <div className="inline-ask" onKeyDown={keys}>
      <form
        className="inline-ask-bar"
        onSubmit={(e) => {
          e.preventDefault();
          if (prompt.trim() && !busy) ask({ mode: "write", prompt: prompt.trim() }, sql);
        }}
      >
        <label htmlFor={inputId} className="inline-ask-label">
          Ask Rida
        </label>
        <input
          id={inputId}
          ref={input}
          type="text"
          value={prompt}
          onChange={(e) => setPrompt(e.target.value)}
          placeholder="Describe the query you want, such as top 10 customers by revenue this month"
          aria-label="Describe the query you want"
          autoComplete="off"
          spellCheck={false}
        />
        {sql.trim() && !busy && (
          <button
            type="button"
            className="btn small"
            title="Say in words what the statement in the editor does"
            onClick={() => ask({ mode: "explain", prompt: prompt.trim() }, sql)}
          >
            Explain it
          </button>
        )}
        <span className="kbd">{MOD} I</span>
      </form>
      {busy && (
        <div className="inline-ask-status" role="status">
          <span className="spinner" aria-hidden="true" />
          <span>{what}</span>
          <span className="muted">It reads the schema, not your rows.</span>
          <div className="spacer" />
          <button className="btn small" onClick={stop}>
            Stop <span className="kbd">Esc</span>
          </button>
        </div>
      )}
      {error && (
        <div className="inline-ask-error" role="alert">
          <span>{error}</span>
          <div className="spacer" />
          {noModel && onOpenSettings && (
            <button className="btn small" onClick={onOpenSettings}>
              Open Settings › AI
            </button>
          )}
          <button className="btn small" onClick={() => setError("")}>
            Dismiss
          </button>
        </div>
      )}
      {answer && answer.sql && (
        <div className={`inline-suggestion${answer.readOnly ? "" : " writes"}`} ref={card} tabIndex={-1}>
          <div className="inline-suggestion-head">
            <b>{answer.mode === "fix" ? "Suggested fix" : "Suggested query"}</b>
            <span className="inline-suggestion-about">
              {answer.readOnly ? "Read-only." : "Changes data or schema; it runs under the connection's policy."}
              {(answer.tables ?? []).length > 0 && ` Uses ${listed(answer.tables ?? [])}.`} {sent(answer)}
            </span>
            <div className="inline-suggestion-actions">
              <button className="btn small" onClick={reject}>
                Reject
              </button>
              {answer.mode === "fix" && (
                <button className="btn small" onClick={() => accept(true)}>
                  Accept and run
                </button>
              )}
              <button className="btn small accept" onClick={() => accept(false)}>
                Accept <span className="kbd">Tab</span>
              </button>
            </div>
          </div>
          {answer.note && <div className="inline-suggestion-note">{answer.note}</div>}
          <SqlCode sql={answer.sql} />
        </div>
      )}
      {answer && !answer.sql && (
        <div className="inline-explanation" ref={card} tabIndex={-1}>
          <div className="inline-suggestion-head">
            <b>What it does</b>
            <span className="inline-suggestion-about muted">{sent(answer)}</span>
            <button className="btn small" onClick={() => setAnswer(null)}>
              Close
            </button>
          </div>
          <p>{answer.note}</p>
        </div>
      )}
    </div>
  );
});

/** What was sent to the model, as in the design: never rows. */
function sent(a: InlineAnswer): string {
  const to = a.local ? "the model on this computer" : a.provider;
  return a.notes ? `Only the schema and your notes were sent to ${to}.` : `Only the schema was sent to ${to}.`;
}

/**
 * FixPanel goes under a statement that failed: the name it most likely
 * meant when a column or table is misspelt, found in the schema, or else
 * asking Ask Rida to fix it.
 */
export function FixPanel({
  sessionId,
  sql,
  error,
  code,
  onApply,
  onAskFix,
}: {
  sessionId: string;
  sql: string;
  error: string;
  code: string;
  onApply: (sql: string, run: boolean) => void;
  onAskFix: () => void;
}) {
  const [fix, setFix] = useState<Correction | null>(null);
  useEffect(() => {
    setFix(null);
    if (code !== "42703" && code !== "42P01") return;
    const p = api.didYouMean(sessionId, sql, error, code);
    p.then(setFix, () => setFix(null));
    return () => void p.cancel();
  }, [sessionId, sql, error, code]);

  if (fix) {
    return (
      <div className="fix-card">
        <b>Did you mean {fix.right}?</b>
        <span>
          {fix.kind === "column" ? (
            <>
              {fix.table} has a column named <span className="m">{fix.right}</span>.
            </>
          ) : (
            <>
              There is a table named <span className="m">{fix.right}</span>.
            </>
          )}
        </span>
        <div className="fix-actions">
          <button className="btn primary small" onClick={() => onApply(fix.sql, true)}>
            Fix and run
          </button>
          <button className="btn small" onClick={() => onApply(fix.sql, false)}>
            Fix only
          </button>
        </div>
      </div>
    );
  }
  return (
    <div className="fix-actions">
      <button className="btn small" onClick={onAskFix} title="Ask Rida reads the schema and the error, not your rows">
        Fix with Ask Rida
      </button>
    </div>
  );
}
