import { useEffect, useRef, useState } from "react";
import {
  api,
  AskStepState,
  ChatItemKind,
  onAskChat,
  type ChatItemData,
  type ChatStateData,
  type SentRequestData,
} from "./api";
import { StatePanel } from "./States";

interface Props {
  sessionId: string;
  /** The table open in Rida, as schema.name, or "". */
  focus: string;
  onClose: () => void;
  /** Opens SQL in a new query tab, for the user to review and run. */
  onOpenSql: (sql: string) => void;
  onOpenSettings: () => void;
  onToast: (msg: string) => void;
}

/**
 * AskPanel is Ask Rida, as in the design: a chat beside the data, where
 * the model reads the schema and runs read-only queries, each shown as a
 * step, and proposes changes for the user to review and run.
 */
export function AskPanel({ sessionId, focus, onClose, onOpenSql, onOpenSettings, onToast }: Props) {
  const [chat, setChat] = useState<ChatStateData | null>(null);
  const [error, setError] = useState("");
  const [text, setText] = useState("");
  const [dismissed, setDismissed] = useState<Set<number>>(new Set());
  const [sent, setSent] = useState<SentRequestData | null | undefined>(undefined);
  const chatId = useRef("");
  const end = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLTextAreaElement>(null);

  async function start() {
    if (chatId.current) api.ask.end(chatId.current).catch(() => {});
    chatId.current = "";
    setChat(null);
    setError("");
    setDismissed(new Set());
    try {
      const c = await api.ask.start(sessionId);
      chatId.current = c.id;
      setChat(c);
      input.current?.focus();
    } catch (e) {
      setError(String(e));
    }
  }

  useEffect(() => {
    const off = onAskChat((c) => c.id === chatId.current && setChat(c));
    start();
    return () => {
      off();
      if (chatId.current) api.ask.end(chatId.current).catch(() => {});
    };
  }, [sessionId]);

  useEffect(() => end.current?.scrollIntoView({ block: "end" }), [chat?.items.length, chat?.busy]);

  async function send(message = text) {
    if (!chat || chat.busy || !message.trim()) return;
    try {
      await api.ask.send(chat.id, message, focus);
      setText("");
    } catch (e) {
      onToast(String(e));
    }
  }

  const items = chat?.items ?? [];
  return (
    <aside className="ask-panel" aria-label="Ask Rida">
      <div className="ask-head">
        <h1>Ask Rida</h1>
        {chat && (
          <span className="ask-model" title={chat.local ? "Runs on this computer" : "A provider off this computer"}>
            {chat.provider}
            {chat.model && ` · ${chat.model}`}
          </span>
        )}
        <div className="spacer" />
        <button className="btn" onClick={start} disabled={!chat && !error}>
          New chat
        </button>
        <button className="icon-btn" aria-label="Close Ask Rida" title="Close" onClick={onClose}>
          ✕
        </button>
      </div>

      <div className="ask-body" aria-live="polite">
        {error && (
          <StatePanel
            icon="shield"
            title="Ask Rida is not set up for this connection"
            actions={
              <>
                <button className="btn primary" onClick={onOpenSettings}>
                  Open AI settings
                </button>
                <button className="btn" onClick={start}>
                  Try again
                </button>
              </>
            }
          >
            {error.replace(/^Error: /, "")}
          </StatePanel>
        )}
        {chat && items.length === 0 && (
          <div className="ask-intro">
            <p>
              Ask about your data, or describe a change. Rida reads the schema and runs read-only queries to answer;
              changes come back as SQL for you to review and run.
            </p>
            <div className="ask-suggest">
              {suggestions(focus).map((s) => (
                <button key={s} className="btn small" onClick={() => send(s)}>
                  {s}
                </button>
              ))}
            </div>
          </div>
        )}
        {items.map((it, i) =>
          dismissed.has(i) ? null : (
            <Item
              key={i}
              item={it}
              onOpenSql={onOpenSql}
              onCopy={(sql) =>
                navigator.clipboard.writeText(sql).then(
                  () => onToast("SQL copied"),
                  () => onToast("Could not copy"),
                )
              }
              onDismiss={() => setDismissed((d) => new Set(d).add(i))}
            />
          ),
        )}
        {chat?.busy && (
          <div className="ask-working muted" role="status">
            <span className="spinner" aria-hidden="true" /> Working…
          </div>
        )}
        <div ref={end} />
      </div>

      <div className="ask-foot">
        <label className="ask-compose">
          <textarea
            ref={input}
            rows={2}
            placeholder="Ask about your data, or describe a change"
            aria-label="Message Ask Rida"
            value={text}
            disabled={!chat}
            onChange={(e) => setText(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
                e.preventDefault();
                e.stopPropagation();
                send();
              }
            }}
          />
          {chat?.busy ? (
            <button className="btn" onClick={() => api.ask.stop(chat.id)}>
              Stop
            </button>
          ) : (
            <button className="btn primary" onClick={() => send()} disabled={!chat || !text.trim()}>
              Send
            </button>
          )}
        </label>
        <div className="ask-context muted">
          <span>Context: {chat ? chat.context : "none yet"}</span>
          <span className="spacer" />
          <button
            className="link-btn"
            onClick={() =>
              api.ask
                .lastSent()
                .then(setSent)
                .catch(() => setSent(null))
            }
          >
            What was sent
          </button>
        </div>
      </div>
      {sent !== undefined && <SentDialog sent={sent} onClose={() => setSent(undefined)} />}
    </aside>
  );
}

function suggestions(focus: string): string[] {
  const table = focus.split(".").pop();
  if (table)
    return [
      `What is in ${table}, and how much of it?`,
      `Which columns of ${table} are mostly empty?`,
      `What points at ${table}?`,
    ];
  return ["Which tables are largest?", "How do the main tables relate?", "Are there tables without a primary key?"];
}

function Item({
  item,
  onOpenSql,
  onCopy,
  onDismiss,
}: {
  item: ChatItemData;
  onOpenSql: (sql: string) => void;
  onCopy: (sql: string) => void;
  onDismiss: () => void;
}) {
  const [showSql, setShowSql] = useState(false);
  switch (item.kind) {
    case ChatItemKind.ItemUser:
      return <div className="ask-user">{item.text}</div>;
    case ChatItemKind.ItemAssistant:
      return <div className="ask-answer">{renderText(item.text)}</div>;
    case ChatItemKind.ItemError:
      return (
        <div className="ask-error" role="alert">
          {item.text}
        </div>
      );
    case ChatItemKind.ItemStep:
      return <Step item={item} />;
    case ChatItemKind.ItemProposal:
      return (
        <div className="ask-proposal">
          <span className="ask-proposal-title">Proposed change · needs your review</span>
          {item.text && <span>{item.text}</span>}
          <div className="ask-proposal-facts">
            <span>
              <span className="muted">Check</span>
              <br />
              {item.checked ? (
                <span className="ok">Planned without errors</span>
              ) : item.unchecked ? (
                <span className="warn" title={item.checkDetail}>
                  Not checked
                </span>
              ) : (
                <span className="bad" title={item.checkDetail}>
                  Failed
                </span>
              )}
            </span>
            <span>
              <span className="muted">Runs</span>
              <br />
              <b>Only when you run it</b>
            </span>
          </div>
          {!item.checked && item.checkDetail && (
            <span className={item.unchecked ? "muted" : "ask-check-error m"}>{item.checkDetail}</span>
          )}
          {showSql && <pre className="ask-sql m">{item.sql}</pre>}
          <div className="ask-actions">
            <button className="btn primary" onClick={() => onOpenSql(item.sql)}>
              Open in a query tab
            </button>
            <button className="btn" onClick={() => setShowSql((x) => !x)} aria-expanded={showSql}>
              {showSql ? "Hide SQL" : "Show SQL"}
            </button>
            <button className="btn" onClick={() => onCopy(item.sql)}>
              Copy
            </button>
            <button className="btn" onClick={onDismiss}>
              Dismiss
            </button>
          </div>
        </div>
      );
  }
  return null;
}

/** A tool step; one that ran SQL opens to show it and the rows it read. */
function Step({ item }: { item: ChatItemData }) {
  const [open, setOpen] = useState(false);
  const canOpen = item.sql !== "" || item.state === AskStepState.AskStepFailed;
  const head = (
    <>
      <StepIcon state={item.state} />
      <span className="m ask-step-what">
        <span className="ask-tool">{item.tool}</span> <span className="muted">{item.summary}</span>
      </span>
      <span className={`ask-step-detail${item.state === AskStepState.AskStepFailed ? " bad" : " muted"}`}>
        {item.state === AskStepState.AskStepFailed ? "Failed" : item.detail}
      </span>
    </>
  );
  return (
    <div className={`ask-step${open ? " open" : ""}`}>
      {canOpen ? (
        <button className="ask-step-head" aria-expanded={open} onClick={() => setOpen((o) => !o)}>
          {head}
        </button>
      ) : (
        <div className="ask-step-head">{head}</div>
      )}
      {open && (
        <div className="ask-step-more">
          {item.sql && <pre className="ask-sql m">{item.sql}</pre>}
          {item.state === AskStepState.AskStepFailed && <span className="bad">{item.detail}</span>}
          {item.columns.length > 0 && (
            <div className="ask-rows">
              <table className="m">
                <thead>
                  <tr>
                    {item.columns.map((c, i) => (
                      <th key={i}>{c}</th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {item.rows.map((r, i) => (
                    <tr key={i}>
                      {r.map((v, j) => (
                        <td key={j} className={v === null ? "muted" : undefined}>
                          {v === null ? "NULL" : v.length > 80 ? v.slice(0, 80) + "…" : v}
                        </td>
                      ))}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

function StepIcon({ state }: { state: AskStepState }) {
  if (state === AskStepState.AskStepRunning) return <span className="spinner" aria-label="Running" />;
  const failed = state === AskStepState.AskStepFailed;
  return (
    <svg
      width="14"
      height="14"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      className={failed ? "bad" : "ok"}
      strokeWidth="2.4"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-label={failed ? "Failed" : "Done"}
    >
      {failed ? <path d="M6 6l12 12M18 6L6 18" /> : <path d="M5 12l4 4 10-10" />}
    </svg>
  );
}

/**
 * renderText shows a model's answer: paragraphs, lists, code blocks, and
 * **bold** and `code` inside lines. It builds elements, never HTML.
 */
export function renderText(text: string): React.ReactNode[] {
  const out: React.ReactNode[] = [];
  const blocks = text.split(/```[a-zA-Z]*\n?/);
  blocks.forEach((block, bi) => {
    if (bi % 2 === 1) {
      out.push(
        <pre key={`c${bi}`} className="ask-sql m">
          {block.replace(/\n$/, "")}
        </pre>,
      );
      return;
    }
    block
      .split(/\n{2,}/)
      .map((p) => p.trim())
      .filter(Boolean)
      .forEach((para, pi) => {
        const lines = para.split("\n");
        const key = `p${bi}-${pi}`;
        if (lines.every((l) => /^\s*([-*]|\d+\.)\s+/.test(l))) {
          const ordered = /^\s*\d+\./.test(lines[0]);
          const items = lines.map((l, li) => <li key={li}>{inline(l.replace(/^\s*([-*]|\d+\.)\s+/, ""))}</li>);
          out.push(ordered ? <ol key={key}>{items}</ol> : <ul key={key}>{items}</ul>);
          return;
        }
        out.push(
          <p key={key}>
            {lines.map((l, li) => (
              <span key={li}>
                {li > 0 && <br />}
                {inline(l.replace(/^#+\s+/, ""))}
              </span>
            ))}
          </p>,
        );
      });
  });
  return out;
}

function inline(line: string): React.ReactNode[] {
  return line
    .split(/(\*\*[^*]+\*\*|`[^`]+`)/)
    .filter(Boolean)
    .map((part, i) =>
      part.startsWith("**") && part.endsWith("**") && part.length > 4 ? (
        <b key={i}>{part.slice(2, -2)}</b>
      ) : part.startsWith("`") && part.endsWith("`") && part.length > 2 ? (
        <code key={i} className="m">
          {part.slice(1, -1)}
        </code>
      ) : (
        part
      ),
    );
}

/** What the last request to a model contained, and its exact text. */
export function SentDialog({ sent, onClose }: { sent: SentRequestData | null; onClose: () => void }) {
  const [full, setFull] = useState(false);
  useEffect(() => {
    const k = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", k);
    return () => window.removeEventListener("keydown", k);
  }, []);
  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div className="modal sent-dialog" role="dialog" aria-modal="true" aria-label="Last request sent">
        <div className="sent-head">
          <span className="strong">Last request sent</span>
          {sent && (
            <span className="muted">
              {new Date(sent.at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })} · {sent.provider}
            </span>
          )}
        </div>
        {sent ? <SentParts sent={sent} /> : <p className="muted">Nothing has been sent to a model yet.</p>}
        {sent && full && <pre className="sent-text m">{sent.text}</pre>}
        <div className="sent-actions">
          {sent && (
            <button className="btn" onClick={() => setFull((f) => !f)}>
              {full ? "Hide the text" : "View the exact text sent"}
            </button>
          )}
          <div className="spacer" />
          <button className="btn primary" onClick={onClose}>
            Close
          </button>
        </div>
      </div>
    </div>
  );
}

export function SentParts({ sent }: { sent: SentRequestData }) {
  return (
    <div className="sent-parts">
      {sent.parts.map((p) => (
        <div key={p.label} className="kv-row">
          <span>{p.label}</span>
          <span className="m">{p.tokens.toLocaleString("en-US")} tokens</span>
        </div>
      ))}
      <div className="kv-row">
        <span className="strong">Row values</span>
        <span className={sent.rowValues === "None sent" ? "ok" : "warn"}>{sent.rowValues}</span>
      </div>
    </div>
  );
}
