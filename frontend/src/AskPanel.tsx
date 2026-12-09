import { Clipboard } from "@wailsio/runtime";
import { useEffect, useRef, useState } from "react";
import {
  api,
  AskStepState,
  ChatItemKind,
  onAskChat,
  type ChatInfoData,
  type ChatItemData,
  type ChatStateData,
  type SentRequestData,
} from "./api";
import { AddToBoard } from "./BoardsView";
import { BarList, chartData, ColumnChart, formatNumber, LineChart, pointsOf, shapeOf, toNumber } from "./Charts";
import { ago } from "./HealthView";
import { SqlCode } from "./SqlCode";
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
  /** A question started elsewhere, put in the box when n changes. */
  draft?: { text: string; n: number } | null;
  /** Called after a saved query is saved from the chat. */
  onSavedQuery?: () => void;
  /** Opens a board on the Boards page. */
  onOpenBoard?: (path: string) => void;
}

/**
 * AskPanel is Ask Rida, as in the design: a chat beside the data, where
 * the model reads the schema and runs read-only queries, each shown as a
 * step, and proposes changes for the user to review and run.
 */
export function AskPanel({
  sessionId,
  focus,
  onClose,
  onOpenSql,
  onOpenSettings,
  onToast,
  draft,
  onSavedQuery,
  onOpenBoard,
}: Props) {
  const [chat, setChat] = useState<ChatStateData | null>(null);
  const [error, setError] = useState("");
  const [text, setText] = useState("");
  const [dismissed, setDismissed] = useState<Set<number>>(new Set());
  const [sent, setSent] = useState<SentRequestData | null | undefined>(undefined);
  // The kept chats, while the list of them is shown in place of the chat.
  const [kept, setKept] = useState<ChatInfoData[] | null>(null);
  const chatId = useRef("");
  const end = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLTextAreaElement>(null);

  /** Starts a new chat, or carries on the kept chat id. */
  async function start(id = "") {
    if (chatId.current && chatId.current !== id) api.ask.end(chatId.current).catch(() => {});
    chatId.current = "";
    setChat(null);
    setKept(null);
    setError("");
    setDismissed(new Set());
    try {
      const c = id ? await api.ask.open(sessionId, id) : await api.ask.start(sessionId);
      chatId.current = c.id;
      setChat(c);
      input.current?.focus();
    } catch (e) {
      setError(String(e));
    }
  }

  /** Opens on the chat still held, which may have worked on while the
   * panel was closed; else carries on the latest kept chat, or starts one. */
  async function resume() {
    const held = await api.ask.current(sessionId).catch(() => null);
    if (held) {
      chatId.current = held.id;
      setChat(held);
      setKept(null);
      setError("");
      setDismissed(new Set());
      input.current?.focus();
      return;
    }
    const list = await api.ask.chats(sessionId).catch(() => []);
    await start(list[0]?.id ?? "");
  }

  async function showKept() {
    try {
      setKept(await api.ask.chats(sessionId));
    } catch (e) {
      onToast(String(e));
    }
  }

  async function forget(id: string) {
    try {
      await api.ask.deleteChat(sessionId, id);
      setKept((list) => (list ?? []).filter((c) => c.id !== id));
      if (id === chatId.current) {
        chatId.current = "";
        setChat(null);
      }
    } catch (e) {
      onToast(String(e));
    }
  }

  useEffect(() => {
    const off = onAskChat((c) => c.id === chatId.current && setChat(c));
    resume();
    // Closing the panel leaves the chat working: it is kept when done, and
    // the panel opens on it again.
    return off;
  }, [sessionId]);

  // The chat stays at its end as it grows (a chart takes its size a moment
  // after its step arrives), unless the user has scrolled up to read.
  const body = useRef<HTMLDivElement>(null);
  const pinned = useRef(true);
  useEffect(() => {
    pinned.current = true;
    end.current?.scrollIntoView({ block: "end" });
  }, [chat?.items.length, chat?.busy]);
  useEffect(() => {
    const el = body.current;
    if (!el) return;
    // Only the user unpins it, by scrolling up with the wheel or dragging the
    // scrollbar; scrolling back to the end pins it again.
    let dragging = false;
    const atEnd = () => el.scrollHeight - el.scrollTop - el.clientHeight < 40;
    const onScroll = () => {
      if (atEnd()) pinned.current = true;
      else if (dragging) pinned.current = false;
    };
    const onWheel = (e: WheelEvent) => e.deltaY < 0 && (pinned.current = false);
    const onDown = () => (dragging = true);
    const onUp = () => (dragging = false);
    const ro = new ResizeObserver(() => pinned.current && (el.scrollTop = el.scrollHeight));
    for (const child of el.children) ro.observe(child);
    const mo = new MutationObserver(() => {
      ro.disconnect();
      for (const child of el.children) ro.observe(child);
    });
    mo.observe(el, { childList: true });
    el.addEventListener("scroll", onScroll);
    el.addEventListener("wheel", onWheel, { passive: true });
    el.addEventListener("pointerdown", onDown);
    window.addEventListener("pointerup", onUp);
    return () => {
      el.removeEventListener("scroll", onScroll);
      el.removeEventListener("wheel", onWheel);
      el.removeEventListener("pointerdown", onDown);
      window.removeEventListener("pointerup", onUp);
      ro.disconnect();
      mo.disconnect();
    };
  }, []);

  useEffect(() => {
    if (!draft) return;
    setText(draft.text);
    const el = input.current;
    if (el) {
      el.focus();
      el.setSelectionRange(draft.text.length, draft.text.length);
    }
  }, [draft?.n]);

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
        <button
          className="btn"
          aria-pressed={kept !== null}
          onClick={() => (kept ? setKept(null) : showKept())}
          title="Chats kept for this connection"
        >
          Chats
        </button>
        <button className="btn" onClick={() => start()} disabled={!chat && !error && kept === null}>
          New chat
        </button>
        <button className="icon-btn" aria-label="Close Ask Rida" title="Close" onClick={onClose}>
          ✕
        </button>
      </div>

      {kept !== null && (
        <div className="ask-kept" aria-label="Kept chats">
          {kept.length === 0 ? (
            <p className="muted">
              No chats kept yet. Each chat on this connection is kept once you ask something, without the rows it read.
            </p>
          ) : (
            <ul>
              {kept.map((k) => (
                <li key={k.id} className={k.id === chat?.id ? "on" : undefined}>
                  <button className="ask-kept-open" onClick={() => (k.id === chat?.id ? setKept(null) : start(k.id))}>
                    <span className="ask-kept-title">{k.title}</span>
                    <span className="muted">
                      {ago(k.updated, Date.now())} · {k.provider}
                      {k.model && ` · ${k.model}`}
                    </span>
                  </button>
                  <button
                    className="icon-btn"
                    aria-label={`Delete the chat ${k.title}`}
                    title="Delete"
                    onClick={() => forget(k.id)}
                  >
                    ✕
                  </button>
                </li>
              ))}
            </ul>
          )}
        </div>
      )}

      <div className="ask-body" ref={body} aria-live="polite" hidden={kept !== null}>
        {error && (
          <StatePanel
            icon="shield"
            title="Ask Rida is not set up for this connection"
            actions={
              <>
                <button className="btn primary" onClick={onOpenSettings}>
                  Open AI settings
                </button>
                <button className="btn" onClick={() => start()}>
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
              index={i}
              chatId={chat?.id ?? ""}
              onOpenSql={onOpenSql}
              onToast={onToast}
              onSaved={() => onSavedQuery?.()}
              onOpenBoard={(path) => onOpenBoard?.(path)}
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
      `How has ${table} grown, by week?`,
      `Which rows of ${table} look wrong?`,
      `Write a saved query for the newest ${table}`,
    ];
  return [
    "Which tables are largest?",
    "How do the main tables relate?",
    "Are there tables without a primary key?",
    "Write a saved query I can run every week",
  ];
}

type ItemProps = {
  item: ChatItemData;
  index: number;
  chatId: string;
  onOpenSql: (sql: string) => void;
  onToast: (msg: string) => void;
  onSaved: () => void;
  onOpenBoard: (path: string) => void;
  onDismiss: () => void;
};

function Item(props: ItemProps) {
  const { item, onOpenSql, onToast, onDismiss } = props;
  const copied = (ok: boolean) => onToast(ok ? "SQL copied" : "Could not copy");
  switch (item.kind) {
    case ChatItemKind.ItemUser:
      return <div className="ask-user">{item.text}</div>;
    case ChatItemKind.ItemAssistant:
      return <div className="ask-answer">{renderText(item.text, copied)}</div>;
    case ChatItemKind.ItemError:
      return (
        <div className="ask-error" role="alert">
          {item.text}
        </div>
      );
    case ChatItemKind.ItemStep:
      return <Step {...props} />;
    case ChatItemKind.ItemSavedQuery:
      return <DraftCard {...props} />;
    case ChatItemKind.ItemBoard:
      return <BoardCard {...props} />;
    case ChatItemKind.ItemProposal:
      return (
        <div className="ask-proposal">
          <span className="ask-proposal-title">Proposed change · needs your review</span>
          {item.text && <span>{item.text}</span>}
          <SqlCode sql={item.sql} onCopied={copied} />
          <Check
            item={item}
            runs={item.policyBlocked ? "Never, as proposed" : item.policyNote || "Only when you run it"}
          />
          {item.policyBlocked && (
            <div className="ask-policy" role="note">
              {item.policyNote}
            </div>
          )}
          <div className="ask-actions">
            <button className={`btn${item.policyBlocked ? "" : " primary"}`} onClick={() => onOpenSql(item.sql)}>
              Open in a query tab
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

/** Whether a proposal's plan checked out, and when it runs. */
function Check({ item, runs }: { item: ChatItemData; runs: string }) {
  return (
    <>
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
          <b>{runs}</b>
        </span>
      </div>
      {!item.checked && item.checkDetail && (
        <span className={item.unchecked ? "muted" : "ask-check-error m"}>{item.checkDetail}</span>
      )}
    </>
  );
}

/** A saved query the model wrote: saved only when the user says so. */
function DraftCard({ item, index, chatId, onOpenSql, onToast, onSaved, onDismiss }: ItemProps) {
  const d = item.draft!;
  const [saving, setSaving] = useState(false);
  async function save() {
    setSaving(true);
    try {
      const q = await api.ask.saveDraft(chatId, index);
      onToast(`Saved to ${q.path}`);
      onSaved();
    } catch (e) {
      onToast(`Not saved: ${String(e).replace(/^Error: /, "")}`);
    } finally {
      setSaving(false);
    }
  }
  return (
    <div className="ask-proposal ask-draft">
      <span className="ask-proposal-title">
        {d.savedPath
          ? "Saved query · saved"
          : d.replacePath
            ? "Saved query · changes one you have"
            : "Saved query · ready to save"}
      </span>
      <span className="strong">{d.name}</span>
      {d.description && <span>{d.description}</span>}
      {d.params.length > 0 && (
        <span className="ask-params">
          {d.params.map((p) => (
            <span key={p.name} className="ask-param m" title={p.choices.length > 0 ? p.choices.join(" | ") : undefined}>
              :{p.name}
              {p.type && <span className="muted"> {p.type}</span>}
              {(p.default || p.choices[0]) && <span className="muted"> = {p.default || p.choices[0]}</span>}
            </span>
          ))}
        </span>
      )}
      <SqlCode sql={item.sql} onCopied={(ok) => onToast(ok ? "SQL copied" : "Could not copy")} />
      <Check item={item} runs={d.writes ? "Changes data, when you run it" : "Reads only, when you run it"} />
      <span className="muted m">
        {d.savedPath
          ? d.savedPath
          : d.replacePath
            ? `Replaces ${d.replacePath}`
            : `New file in ${d.folder ? `${d.folder}/` : "the top folder"}`}
      </span>
      <div className="ask-actions">
        {d.savedPath ? (
          <>
            <AddToBoard query={d.savedPath} onToast={onToast} />
            <button className="btn" onClick={save} disabled={saving}>
              Save again
            </button>
          </>
        ) : (
          <button className="btn primary" onClick={save} disabled={saving || (!item.checked && !item.unchecked)}>
            {d.replacePath ? "Save over it" : "Save"}
          </button>
        )}
        <button className="btn" onClick={() => onOpenSql(item.sql)}>
          Open in a query tab
        </button>
        {!d.savedPath && (
          <button className="btn" onClick={onDismiss}>
            Dismiss
          </button>
        )}
      </div>
    </div>
  );
}

const SHOWN: Record<string, string> = {
  number: "Number",
  line: "Line",
  bars: "Bars",
  list: "List",
  table: "Table",
  "": "Auto",
};

/** A small drawing of how a tile shows its rows. */
function TileGlyph({ show }: { show: string }) {
  const p = { width: 34, height: 18, viewBox: "0 0 34 18", "aria-hidden": true, className: "ask-tile-glyph" };
  switch (show) {
    case "number":
      return (
        <svg {...p}>
          <text x="17" y="15" fontSize="15" fontWeight="700" fill="currentColor" textAnchor="middle">
            42
          </text>
        </svg>
      );
    case "line":
      return (
        <svg {...p}>
          <path d="M1 15l7-5 6 3 8-9 11 4" fill="none" stroke="currentColor" strokeWidth="1.8" />
        </svg>
      );
    case "bars":
    case "list":
      return (
        <svg {...p}>
          {[30, 22, 14, 8].map((w, i) => (
            <rect key={i} x="1" y={1 + i * 4.4} width={w} height="3" rx="1.5" fill="currentColor" />
          ))}
        </svg>
      );
    default:
      return (
        <svg {...p}>
          {[2, 7, 12].map((y) => (
            <path key={y} d={`M1 ${y + 1}h32`} stroke="currentColor" strokeWidth="1.4" />
          ))}
        </svg>
      );
  }
}

/** A board the model laid out: created, with its saved queries, only when the user says so. */
function BoardCard({ item, index, chatId, onToast, onSaved, onOpenBoard, onDismiss }: ItemProps) {
  const b = item.board!;
  const [creating, setCreating] = useState(false);
  const [open, setOpen] = useState<number | null>(null);
  const failed = b.tiles.filter((t) => !t.checked).length;
  async function create() {
    setCreating(true);
    try {
      const board = await api.ask.createBoard(chatId, index);
      onSaved();
      onOpenBoard(board.path);
    } catch (e) {
      onToast(`Not created: ${String(e).replace(/^Error: /, "")}`);
    } finally {
      setCreating(false);
    }
  }
  const fresh = b.tiles.filter((t) => !t.query || b.path).length;
  return (
    <div className="ask-proposal ask-draft ask-board">
      <span className="ask-proposal-title">{b.path ? "Board · created" : "Board · ready to create"}</span>
      <span className="strong">{b.name}</span>
      {item.text && <span>{item.text}</span>}
      <div className="ask-board-tiles">
        {b.tiles.map((t, i) => (
          <button
            key={i}
            type="button"
            className={`ask-board-tile${t.size === "large" ? " wide" : ""}${open === i ? " open" : ""}${t.checked ? "" : " failed"}`}
            onClick={() => setOpen(open === i ? null : i)}
            aria-expanded={open === i}
            title={t.description || undefined}
          >
            <TileGlyph show={t.show} />
            <span className="ask-board-tile-title">{t.title}</span>
            <span className="muted">
              {SHOWN[t.show] ?? t.show}
              {t.checked ? "" : " · failed to plan"}
            </span>
          </button>
        ))}
      </div>
      {open !== null && b.tiles[open] && (
        <>
          <SqlCode sql={b.tiles[open].sql} onCopied={(ok) => onToast(ok ? "SQL copied" : "Could not copy")} />
          {b.tiles[open].checkDetail && <span className="ask-check-error m">{b.tiles[open].checkDetail}</span>}
        </>
      )}
      <span className="muted">
        {failed > 0
          ? `${failed} tile${failed === 1 ? "" : "s"} did not plan; ask Rida to fix ${failed === 1 ? "it" : "them"}.`
          : b.path
            ? `Saved as ${b.path}${b.refreshMinutes > 0 ? `, runs every ${b.refreshMinutes} min while shown` : ""}.`
            : `Every query only reads and was planned without errors. Creating it saves ${fresh} quer${fresh === 1 ? "y" : "ies"} in ${b.folder}/.`}
      </span>
      <div className="ask-actions">
        {b.path ? (
          <button className="btn primary" onClick={() => onOpenBoard(b.path)}>
            Open board
          </button>
        ) : (
          <>
            <button className="btn primary" onClick={create} disabled={creating || failed > 0}>
              Create board
            </button>
            <button className="btn" onClick={onDismiss}>
              Dismiss
            </button>
          </>
        )}
      </div>
    </div>
  );
}

/**
 * A tool step. A query it ran shows its result right away, as a chart when
 * the rows have that shape, and opens to show its SQL.
 */
function Step({ item, onOpenSql, onToast, onSaved }: ItemProps) {
  const [open, setOpen] = useState(false);
  const [saving, setSaving] = useState(false);
  const failed = item.state === AskStepState.AskStepFailed;
  const canOpen = item.sql !== "" || failed;
  const head = (
    <>
      <StepIcon state={item.state} />
      <span className="m ask-step-what">
        <span className="ask-tool">{item.tool}</span> <span className="muted">{item.summary}</span>
      </span>
      <span className={`ask-step-detail${failed ? " bad" : " muted"}`}>{failed ? "Failed" : item.detail}</span>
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
          {item.sql && <SqlCode sql={item.sql} onCopied={(ok) => onToast(ok ? "SQL copied" : "Could not copy")} />}
          {failed && <span className="bad">{item.detail}</span>}
          {item.sql && (
            <div className="ask-actions">
              <button className="btn small" onClick={() => onOpenSql(item.sql)}>
                Open in a query tab
              </button>
              <button className="btn small" onClick={() => setSaving(true)}>
                Save as a saved query…
              </button>
            </div>
          )}
        </div>
      )}
      {item.columns.length > 0 && !failed && <Result item={item} />}
      {saving && (
        <SaveAsDialog
          sql={item.sql}
          name={item.summary}
          onClose={() => setSaving(false)}
          onToast={onToast}
          onSaved={(path) => {
            setSaving(false);
            onToast(`Saved to ${path}`);
            onSaved();
          }}
        />
      )}
    </div>
  );
}

/** Rows a step read: a chart when they have that shape, else a table, with a switch. */
function Result({ item }: { item: ChatItemData }) {
  const shape = shapeOf(item.columns, item.rows);
  const [table, setTable] = useState(false);
  const data = shape !== "table" && shape !== "number" ? chartData(item.columns, item.rows) : null;
  const chartable = shape === "number" || data !== null;
  const label = item.summary || "Result";
  let chart: React.ReactNode = null;
  if (shape === "number") {
    const v = toNumber(item.rows[0][0]);
    chart = (
      <div className="ask-number">
        <span className="ask-number-value">{v === null ? item.rows[0][0] : formatNumber(v)}</span>
        <span className="muted">{item.columns[0]}</span>
      </div>
    );
  } else if (data && shape === "line") chart = <LineChart data={data} label={label} height={170} />;
  else if (data && shape === "bars") chart = <ColumnChart data={data} label={label} height={170} />;
  else if (data && shape === "list") chart = <BarList points={pointsOf(data)} />;
  return (
    <div className="ask-result">
      {chartable && shape !== "number" && (
        <div className="segmented ask-result-switch" role="group" aria-label="Show as">
          <button aria-pressed={!table} onClick={() => setTable(false)}>
            Chart
          </button>
          <button aria-pressed={table} onClick={() => setTable(true)}>
            Table
          </button>
        </div>
      )}
      {chartable && !table ? (
        chart
      ) : (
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
              {item.rows.slice(0, 50).map((r, i) => (
                <tr key={i}>
                  {r.map((v, j) => (
                    <td key={j} className={v === null ? "muted" : toNumber(v) !== null ? "num" : undefined}>
                      {v === null ? "NULL" : v.length > 80 ? v.slice(0, 80) + "…" : v}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
          {item.rows.length > 50 && (
            <span className="muted ask-rows-more">
              First 50 of {item.rows.length} rows; open it in a query tab for all of them.
            </span>
          )}
        </div>
      )}
    </div>
  );
}

/** Saves a query a step ran as a saved query, named by the user. */
function SaveAsDialog({
  sql,
  name: initial,
  onClose,
  onToast,
  onSaved,
}: {
  sql: string;
  name: string;
  onClose: () => void;
  onToast: (msg: string) => void;
  onSaved: (path: string) => void;
}) {
  const [name, setName] = useState(initial.charAt(0).toUpperCase() + initial.slice(1));
  const [folder, setFolder] = useState("");
  const [description, setDescription] = useState("");
  const [folders, setFolders] = useState<string[]>([]);
  const [error, setError] = useState("");
  const [path, setPath] = useState("");
  useEffect(() => {
    api.savedQueries
      .list()
      .then((l) => setFolders(l.folders))
      .catch(() => {});
    const k = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", k);
    return () => window.removeEventListener("keydown", k);
  }, []);
  async function save() {
    try {
      const q = await api.savedQueries.save(
        {
          path: "",
          folder: folder.trim(),
          name: name.trim(),
          description: description.trim(),
          tags: [],
          params: [],
          sql,
          changed: "",
          favorite: false,
          lastRun: null,
        },
        "",
      );
      setPath(q.path);
    } catch (e) {
      setError(String(e).replace(/^Error: /, ""));
    }
  }
  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <form
        className="modal board-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="Save as a saved query"
        onSubmit={(e) => {
          e.preventDefault();
          if (name.trim() && !path) save();
        }}
      >
        <span className="ai-h">{path ? "Saved" : "Save as a saved query"}</span>
        {path ? (
          <>
            <span className="m">{path}</span>
            <span className="muted">Run it from Saved, or show it on a board.</span>
            <div className="provider-actions">
              <AddToBoard query={path} onToast={onToast} />
              <span className="spacer" />
              <button type="button" className="btn primary" onClick={() => onSaved(path)}>
                Done
              </button>
            </div>
          </>
        ) : (
          <>
            <label className="field">
              <span>Name</span>
              <input className="input" autoFocus value={name} onChange={(e) => setName(e.target.value)} />
            </label>
            <label className="field">
              <span>
                Description <span className="muted">optional</span>
              </span>
              <input className="input" value={description} onChange={(e) => setDescription(e.target.value)} />
            </label>
            <label className="field">
              <span>
                Folder <span className="muted">empty for the top</span>
              </span>
              <input
                className="input m"
                list="ask-save-folders"
                value={folder}
                onChange={(e) => setFolder(e.target.value)}
              />
              <datalist id="ask-save-folders">
                {folders.map((f) => (
                  <option key={f} value={f} />
                ))}
              </datalist>
            </label>
            <SqlCode sql={sql} />
            {error && (
              <div className="alert" role="alert">
                {error}
              </div>
            )}
            <div className="provider-actions">
              <span className="spacer" />
              <button type="button" className="btn" onClick={onClose}>
                Cancel
              </button>
              <button type="submit" className="btn primary" disabled={!name.trim()}>
                Save
              </button>
            </div>
          </>
        )}
      </form>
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
 * renderText shows a model's answer: paragraphs, headings, lists, tables,
 * SQL blocks with a Copy button, and **bold** and `code` inside lines. It
 * builds elements, never HTML.
 */
export function renderText(text: string, onCopied?: (ok: boolean) => void): React.ReactNode[] {
  const out: React.ReactNode[] = [];
  const blocks = text.split(/```[a-zA-Z]*\n?/);
  blocks.forEach((block, bi) => {
    if (bi % 2 === 1) {
      out.push(<SqlCode key={`c${bi}`} sql={block.replace(/\n$/, "")} onCopied={onCopied} />);
      return;
    }
    block
      .split(/\n{2,}/)
      .map((p) => p.trim())
      .filter(Boolean)
      .forEach((para, pi) => {
        const lines = para.split("\n");
        const key = `p${bi}-${pi}`;
        if (lines.length >= 2 && lines.every((l) => /^\s*\|.*\|\s*$/.test(l)) && /^[\s|:-]+$/.test(lines[1])) {
          const cells = (l: string) =>
            l
              .trim()
              .replace(/^\||\|$/g, "")
              .split("|")
              .map((c) => c.trim());
          const head = cells(lines[0]);
          out.push(
            <div key={key} className="ask-rows ask-md-table">
              <table>
                <thead>
                  <tr>
                    {head.map((h, hi) => (
                      <th key={hi}>{inline(h)}</th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {lines.slice(2).map((l, li) => (
                    <tr key={li}>
                      {cells(l).map((c, ci) => (
                        <td key={ci} className={/^[-+]?[\d,.]+%?$/.test(c) ? "num" : undefined}>
                          {inline(c)}
                        </td>
                      ))}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>,
          );
          return;
        }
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
                {/^#+\s+/.test(l) ? <b>{inline(l.replace(/^#+\s+/, ""))}</b> : inline(l)}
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
  const [copied, setCopied] = useState(false);
  const total = sent ? sent.parts.reduce((n, p) => n + p.tokens, 0) : 0;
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
              {new Date(sent.at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })} · {sent.provider} ·
              about {total.toLocaleString("en-US")} tokens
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
          {sent && full && (
            <button
              className="btn"
              onClick={() =>
                Clipboard.SetText(sent.text).then(() => {
                  setCopied(true);
                  setTimeout(() => setCopied(false), 1500);
                })
              }
            >
              {copied ? "Copied" : "Copy"}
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
