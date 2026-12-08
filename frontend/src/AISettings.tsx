import { useEffect, useState } from "react";
import {
  AIKind,
  api,
  MaskMode,
  type AIProvider,
  type AIProviderView,
  type AISettingsData,
  type MaskSample,
  type MaskSuggestion,
  type SentRequestData,
} from "./api";
import { SentParts } from "./AskPanel";

const KINDS: { kind: AIKind; label: string; url: string; model: string; key: "required" | "optional" | "none" }[] = [
  {
    kind: AIKind.AIAnthropic,
    label: "Anthropic",
    url: "https://api.anthropic.com",
    model: "claude-opus-5-5",
    key: "required",
  },
  { kind: AIKind.AIOpenAI, label: "OpenAI", url: "https://api.openai.com/v1", model: "", key: "required" },
  { kind: AIKind.AIOllama, label: "Ollama", url: "http://localhost:11434/v1", model: "", key: "none" },
  { kind: AIKind.AICompatible, label: "OpenAI-compatible endpoint", url: "", model: "", key: "optional" },
];

const kindInfo = (k: AIKind) => KINDS.find((x) => x.kind === k) ?? KINDS[0];

/** Where a provider is, for its card: its host, or the usual one. */
function where(p: AIProviderView): string {
  const url = p.baseUrl || kindInfo(p.kind).url;
  try {
    const u = new URL(url);
    return u.host + (u.pathname === "/" ? "" : u.pathname);
  } catch {
    return url;
  }
}

/**
 * AISettings is the AI page of settings, as in the design: the providers
 * Rida may send requests to, which one Ask Rida uses, what goes into a
 * request, the columns that are masked, and the last request sent.
 */
/** The AI settings, read when a page shows, and saving a change to them. */
function useAISettings(active: boolean) {
  const [s, setS] = useState<AISettingsData | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    if (!active) return;
    api.ai
      .get()
      .then(setS)
      .catch((e) => setError(String(e)));
  }, [active]);

  async function save(patch: Partial<AISettingsData>) {
    if (!s) return;
    const next = { ...s, ...patch };
    setS(next);
    try {
      setS(await api.ai.save({ ...next, providers: [] }));
      setError("");
    } catch (e) {
      setError(String(e));
    }
  }
  return { s, setS, error, setError, save };
}

export function AISettings({ active, onOpenMasking }: { active: boolean; onOpenMasking: () => void }) {
  const { s, setS, error, save } = useAISettings(active);
  const [editing, setEditing] = useState<AIProviderView | "new" | null>(null);
  const [sent, setSent] = useState<SentRequestData | null>(null);
  const [showText, setShowText] = useState(false);

  useEffect(() => {
    if (!active) return;
    api.ask
      .lastSent()
      .then(setSent)
      .catch(() => {});
  }, [active]);

  if (!s)
    return (
      <div className="ai-settings">
        {error ? (
          <div className="alert" role="alert">
            {error}
          </div>
        ) : (
          <p className="muted">Loading…</p>
        )}
      </div>
    );

  const ask = s.providers.find((p) => p.id === s.askProvider) ?? s.providers[0];
  return (
    <div className="ai-settings">
      <main className="ai-main">
        {error && (
          <div className="alert" role="alert">
            {error}
          </div>
        )}
        <div className="ai-title">
          <span className="ai-h">Providers</span>
          <span className="muted">Rida hosts no models. You choose where requests go.</span>
          <div className="spacer" />
          <button className="btn primary" onClick={() => setEditing("new")}>
            Add provider
          </button>
        </div>
        {s.providers.length === 0 && (
          <div className="ai-card empty-card">
            <span>
              <span className="strong">No providers yet</span>
              <br />
              <span className="muted">
                Add Ollama to keep everything on this computer, or Anthropic, OpenAI or a company gateway.
              </span>
            </span>
          </div>
        )}
        {s.providers.map((p) => (
          <div key={p.id} className="ai-card">
            <span className="ai-card-name">
              <span className="strong">{p.name}</span>
              <br />
              <span className="m muted">
                {[p.model, where(p)].filter(Boolean).join(" · ")}
                {kindInfo(p.kind).key !== "none" && (p.hasKey ? " · key in system keychain" : " · no key")}
              </span>
            </span>
            <span className="muted ai-card-role">
              {p.local ? "Nothing leaves this computer" : "Requests leave this computer"}
            </span>
            {p.id === ask?.id ? <span className="ok">Ask Rida</span> : <span />}
            <button className="btn" onClick={() => setEditing(p)}>
              Edit
            </button>
          </div>
        ))}

        <span className="ai-h">Which model does what</span>
        <div>
          <div className="ai-rule">
            <span>
              <span className="strong">Ask Rida</span>
              <br />
              <span className="muted">Questions and tasks that read the schema and run read-only queries</span>
            </span>
            <select
              className="input"
              value={ask?.id ?? ""}
              disabled={s.providers.length === 0}
              onChange={(e) => save({ askProvider: e.target.value })}
              aria-label="Provider for Ask Rida"
            >
              {s.providers.length === 0 && <option value="">No providers</option>}
              {s.providers.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name}
                </option>
              ))}
            </select>
          </div>
          <div className="ai-rule">
            <span>
              <span className="strong">Production connections</span>
              <br />
              <span className="muted">Overrides the choice above</span>
            </span>
            <select
              className="input"
              value={s.productionAnyProvider ? "any" : "local"}
              onChange={(e) => save({ productionAnyProvider: e.target.value === "any" })}
              aria-label="Providers for production connections"
            >
              <option value="local">Local models only</option>
              <option value="any">Any provider</option>
            </select>
          </div>
        </div>

        <span className="ai-h">What goes into a request</span>
        <div className="ai-checks">
          <label>
            <input type="checkbox" checked disabled />
            <span>
              Table and column names, types <span className="muted">always</span>
            </span>
          </label>
          <label>
            <input
              type="checkbox"
              checked={s.context.keys}
              onChange={(e) => save({ context: { ...s.context, keys: e.target.checked } })}
            />
            <span>Keys, indexes and constraints</span>
          </label>
          <label>
            <input
              type="checkbox"
              checked={s.context.recentQueries}
              onChange={(e) => save({ context: { ...s.context, recentQueries: e.target.checked } })}
            />
            <span>
              Your recent queries <span className="muted">SQL text only</span>
            </span>
          </label>
          <label>
            <input
              type="checkbox"
              checked={s.context.rowsToCloud}
              onChange={(e) => save({ context: { ...s.context, rowsToCloud: e.target.checked } })}
            />
            <span>
              Rows it reads, to cloud providers <span className="muted">masked</span>
            </span>
          </label>
        </div>
        <p className="muted ai-note">
          Local models always see the rows Ask Rida reads, with masked columns replaced. Cloud providers see only the
          schema and row counts unless rows are turned on above.
        </p>
      </main>

      <aside className="ai-aside" aria-label="Last request sent">
        <div className="sent-head">
          <span className="strong">Last request sent</span>
          {sent && (
            <span className="muted">
              {new Date(sent.at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })} · {sent.provider}
            </span>
          )}
        </div>
        {sent ? (
          <>
            <SentParts sent={sent} />
            <button className="btn" onClick={() => setShowText((x) => !x)}>
              {showText ? "Hide the text" : "View the exact text sent"}
            </button>
            {showText && <pre className="sent-text m">{sent.text}</pre>}
          </>
        ) : (
          <span className="muted">Nothing has been sent to a model since Rida started.</span>
        )}
        <div className="ai-card mask-card">
          <span className="strong">Masked columns</span>
          <span className="muted">
            {s.masked.length === 0
              ? "None yet. Masked values are replaced on this computer before anything is sent."
              : `${s.masked.length} ${s.masked.length === 1 ? "column is" : "columns are"} replaced on this computer before anything is sent.`}
          </span>
          <button className="btn" onClick={onOpenMasking}>
            Column masking…
          </button>
        </div>
      </aside>

      {editing && (
        <ProviderDialog
          provider={editing === "new" ? null : editing}
          onClose={() => setEditing(null)}
          onSaved={(next) => {
            setS(next);
            setEditing(null);
          }}
        />
      )}
    </div>
  );
}

/** Adds or edits a provider; the key goes to the keychain and never back. */
function ProviderDialog({
  provider,
  onClose,
  onSaved,
}: {
  provider: AIProviderView | null;
  onClose: () => void;
  onSaved: (s: AISettingsData) => void;
}) {
  const [kind, setKind] = useState<AIKind>(provider?.kind ?? AIKind.AIOllama);
  const [name, setName] = useState(provider?.name ?? kindInfo(AIKind.AIOllama).label);
  const [baseUrl, setBaseUrl] = useState(provider?.baseUrl ?? "");
  const [model, setModel] = useState(provider?.model ?? "");
  const [key, setKey] = useState("");
  const [models, setModels] = useState<string[]>([]);
  const [test, setTest] = useState<{ state: "running" | "ok" | "failed"; text: string; detail?: string } | null>(null);
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const info = kindInfo(kind);

  useEffect(() => {
    const k = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", k);
    return () => window.removeEventListener("keydown", k);
  }, []);

  const draft = (): AIProvider => ({
    id: provider?.id ?? "",
    name: name.trim(),
    kind,
    baseUrl: baseUrl.trim(),
    model: model.trim(),
  });

  async function runTest() {
    setTest({ state: "running", text: "Reaching the provider…" });
    const started = performance.now();
    try {
      const list = (await api.ai.test(draft(), key)).sort();
      const ms = Math.round(performance.now() - started);
      setModels(list);
      if (!model && list.length > 0) setModel(list.includes(info.model) ? info.model : list[0]);
      setTest({
        state: "ok",
        text: `Test passed · ${ms} ms`,
        detail:
          (list.length === 0
            ? "It answered and lists no models."
            : `It answered and lists ${list.length} ${list.length === 1 ? "model" : "models"}.`) +
          " No schema was sent.",
      });
    } catch (e) {
      setTest({ state: "failed", text: String(e).replace(/^Error: /, "") });
    }
  }

  async function save() {
    setSaving(true);
    setError("");
    try {
      onSaved(await api.ai.saveProvider(draft(), key));
    } catch (e) {
      setError(String(e).replace(/^Error: /, ""));
    } finally {
      setSaving(false);
    }
  }

  async function remove() {
    if (!provider) return;
    try {
      onSaved(await api.ai.deleteProvider(provider.id));
    } catch (e) {
      setError(String(e));
    }
  }

  const keyHint =
    info.key === "none"
      ? ""
      : provider?.hasKey
        ? "Kept in the system keychain. Leave empty to keep it."
        : info.key === "required"
          ? "Kept in the system keychain, never in Rida's files."
          : "If the endpoint needs one. Kept in the system keychain.";
  const needsModel = kind !== AIKind.AIAnthropic;
  const canSave =
    name.trim() !== "" &&
    (!needsModel || model.trim() !== "") &&
    (kind !== AIKind.AICompatible || baseUrl.trim() !== "") &&
    (info.key !== "required" || key.trim() !== "" || provider?.hasKey === true);

  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div
        className="modal provider-dialog"
        role="dialog"
        aria-modal="true"
        aria-label={provider ? `Edit ${provider.name}` : "Add an AI provider"}
      >
        <span className="ai-h">{provider ? `Edit ${provider.name}` : "Add an AI provider"}</span>
        <label className="field">
          <span>Kind</span>
          <select
            className="input"
            value={kind}
            disabled={provider !== null}
            onChange={(e) => {
              const k = e.target.value as AIKind;
              if (name === info.label || name === "") setName(kindInfo(k).label);
              setKind(k);
              setModel(kindInfo(k).model);
              setModels([]);
              setTest(null);
            }}
          >
            {KINDS.map((k) => (
              <option key={k.kind} value={k.kind}>
                {k.label}
              </option>
            ))}
          </select>
        </label>
        <label className="field">
          <span>Name</span>
          <input className="input" value={name} onChange={(e) => setName(e.target.value)} />
        </label>
        <label className="field">
          <span>
            URL{" "}
            <span className="muted">
              {kind === AIKind.AICompatible ? "the endpoint's /v1 address" : "empty for the usual"}
            </span>
          </span>
          <input
            className="input m"
            value={baseUrl}
            placeholder={info.url || "https://llm.example.com/v1"}
            onChange={(e) => setBaseUrl(e.target.value)}
          />
        </label>
        {info.key !== "none" && (
          <label className="field">
            <span>
              API key <span className="muted">{keyHint}</span>
            </span>
            <input
              className="input m"
              type="password"
              autoComplete="off"
              value={key}
              placeholder={provider?.hasKey ? "••••••••" : ""}
              onChange={(e) => setKey(e.target.value)}
            />
          </label>
        )}
        <label className="field">
          <span>
            Model{" "}
            <span className="muted">
              {kind === AIKind.AIAnthropic ? `empty for ${info.model}` : "Test lists the models it has"}
            </span>
          </span>
          <input
            className="input m"
            list="provider-models"
            value={model}
            placeholder={info.model}
            onChange={(e) => setModel(e.target.value)}
          />
          <datalist id="provider-models">
            {models.map((m) => (
              <option key={m} value={m} />
            ))}
          </datalist>
        </label>
        {test && (
          <div className="test-card" role="status">
            <span className={test.state === "ok" ? "ok" : test.state === "failed" ? "bad" : "muted"}>
              {test.state === "failed" ? "Test failed" : test.text}
            </span>
            {test.state === "failed" && <span className="muted">{test.text}</span>}
            {test.detail && <span className="muted">{test.detail}</span>}
          </div>
        )}
        {error && (
          <div className="alert" role="alert">
            {error}
          </div>
        )}
        <div className="provider-actions">
          {provider &&
            (confirmDelete ? (
              <>
                <span className="muted">Remove it and its key?</span>
                <button className="btn danger" onClick={remove}>
                  Remove
                </button>
              </>
            ) : (
              <button className="btn" onClick={() => setConfirmDelete(true)}>
                Remove…
              </button>
            ))}
          <div className="spacer" />
          <button className="btn" onClick={onClose}>
            Cancel
          </button>
          <button className="btn" onClick={runTest} disabled={test?.state === "running"}>
            Test
          </button>
          <button className="btn primary" onClick={save} disabled={!canSave || saving}>
            {provider ? "Save" : "Add provider"}
          </button>
        </div>
      </div>
    </div>
  );
}

/**
 * MaskingSettings is the Column masking page of settings: the columns
 * whose values are replaced before anything goes to a model, how each is
 * replaced, and columns that look personal or secret.
 */
export function MaskingSettings({ active, sessionId }: { active: boolean; sessionId: string }) {
  const { s, error, save } = useAISettings(active);
  const [masking, setMasking] = useState<string | null>(null);
  const [suggestions, setSuggestions] = useState<MaskSuggestion[] | null>(null);

  useEffect(() => {
    if (!active) return;
    api.ask
      .suggestMasks(sessionId)
      .then(setSuggestions)
      .catch(() => setSuggestions([]));
  }, [active, sessionId, s?.masked.length]);

  function saveMask(column: string, mode: MaskMode) {
    if (!s) return;
    const same = s.masked.find((x) => x.toLowerCase() === column.toLowerCase()) ?? column;
    const masked = s.masked.includes(same) ? s.masked : [...s.masked, same];
    const maskModes = { ...s.maskModes };
    if (mode === MaskMode.MaskFake) delete maskModes[same];
    else maskModes[same] = mode;
    save({ masked, maskModes });
    setMasking(null);
  }

  function unmask(column: string) {
    if (!s) return;
    const maskModes = { ...s.maskModes };
    delete maskModes[column];
    save({ masked: s.masked.filter((x) => x !== column), maskModes });
  }

  if (!s)
    return (
      <main className="settings-main">
        {error ? (
          <div className="alert" role="alert">
            {error}
          </div>
        ) : (
          <p className="muted">Loading…</p>
        )}
      </main>
    );

  const unmasked = (suggestions ?? []).filter((x) => !s.masked.some((m) => m.toLowerCase() === x.column.toLowerCase()));
  return (
    <main className="settings-main masking-page">
      {error && (
        <div className="alert" role="alert">
          {error}
        </div>
      )}
      <div className="ai-title">
        <span className="ai-h">Masked columns</span>
        <span className="muted">Replaced on this computer before anything is sent to a model.</span>
        <div className="spacer" />
        <button className="btn primary" onClick={() => setMasking("")}>
          Mask a column…
        </button>
      </div>
      {s.masked.length === 0 ? (
        <p className="muted">
          No column is masked. Ask Rida sends the values it reads as they are, where rows are allowed.
        </p>
      ) : (
        <table className="masking-table">
          <thead>
            <tr>
              <th>Column</th>
              <th>Replaced with</th>
              <th aria-label="Actions" />
            </tr>
          </thead>
          <tbody>
            {s.masked.map((m) => (
              <tr key={m}>
                <td className="m">
                  {m}
                  {!m.includes(".") && <span className="muted"> · in every table</span>}
                </td>
                <td>
                  <select
                    className="input"
                    aria-label={`How ${m} is masked`}
                    value={s.maskModes[m] ?? MaskMode.MaskFake}
                    onChange={(e) => saveMask(m, e.target.value as MaskMode)}
                  >
                    {MODES.map((x) => (
                      <option key={x.mode} value={x.mode}>
                        {x.label}
                      </option>
                    ))}
                  </select>
                </td>
                <td className="masking-actions">
                  {m.includes(".") && (
                    <button className="btn small" onClick={() => setMasking(m)}>
                      Preview
                    </button>
                  )}
                  <button className="btn small" onClick={() => unmask(m)}>
                    Stop masking
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}

      <div className="ai-title masking-suggest-title">
        <span className="ai-h">Columns that look personal</span>
        <span className="muted">On this connection, by their names. Rida does not read values to find them.</span>
      </div>
      {suggestions === null ? (
        <p className="muted">Looking…</p>
      ) : unmasked.length === 0 ? (
        <p className="muted">None left unmasked.</p>
      ) : (
        <ul className="masking-suggestions">
          {unmasked.map((x) => (
            <li key={x.column}>
              <span className="m">{x.column}</span>
              <span className="muted">looks like {x.reason}</span>
              <span className="spacer" />
              <button className="btn small" onClick={() => setMasking(x.column)}>
                Preview
              </button>
              <button className="btn small" onClick={() => saveMask(x.column, MaskMode.MaskFake)}>
                Mask
              </button>
            </li>
          ))}
        </ul>
      )}
      <p className="muted ai-note">
        A fake value is the same for the same input while Rida runs, so values can still be compared and joined; it
        cannot be turned back into the value. You always see real values in the grid.
      </p>

      {masking !== null && (
        <MaskDialog
          sessionId={sessionId}
          column={masking}
          mode={s.maskModes[masking] ?? MaskMode.MaskFake}
          masked={s.masked}
          editing={s.masked.includes(masking)}
          onClose={() => setMasking(null)}
          onSave={saveMask}
        />
      )}
    </main>
  );
}

const MODES = [
  { mode: MaskMode.MaskFake, label: "A stable fake value (same input, same output)", short: "fake" },
  { mode: MaskMode.MaskStars, label: "Stars: ****", short: "stars" },
  { mode: MaskMode.MaskType, label: "The type only: <text>", short: "type" },
];

/**
 * MaskDialog picks a column to mask and how, and shows one real value
 * beside what a model would see of it.
 */
function MaskDialog({
  sessionId,
  column: initial,
  mode: initialMode,
  masked,
  editing,
  onClose,
  onSave,
}: {
  sessionId: string;
  column: string;
  mode: MaskMode;
  masked: string[];
  /** Whether column is masked already, so only how it is masked changes. */
  editing: boolean;
  onClose: () => void;
  onSave: (column: string, mode: MaskMode) => void;
}) {
  const [column, setColumn] = useState(initial);
  const [mode, setMode] = useState(initialMode);
  const [suggestions, setSuggestions] = useState<MaskSuggestion[] | null>(null);
  const [sample, setSample] = useState<{ column: string; mode: MaskMode; data?: MaskSample; error?: string } | null>(
    null,
  );

  useEffect(() => {
    const k = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", k);
    return () => window.removeEventListener("keydown", k);
  }, []);

  useEffect(() => {
    if (editing) return;
    api.ask
      .suggestMasks(sessionId)
      .then((list) => {
        setSuggestions(list);
        if (list.length > 0) setColumn((c) => c || list[0].column);
      })
      .catch(() => setSuggestions([]));
  }, [sessionId]);

  const name = column.trim();
  const bare = name !== "" && !name.includes(".");
  useEffect(() => {
    if (name === "" || bare) {
      setSample(null);
      return;
    }
    let p: ReturnType<typeof api.ask.sampleMask> | null = null;
    const t = setTimeout(() => {
      p = api.ask.sampleMask(sessionId, name, mode);
      p.then((data) => setSample({ column: name, mode, data })).catch((e) =>
        setSample({ column: name, mode, error: String(e).replace(/^Error: /, "") }),
      );
    }, 250);
    return () => {
      clearTimeout(t);
      p?.cancel();
    };
  }, [sessionId, name, mode]);

  const current = sample?.column === name ? sample : null;
  const already = !editing && masked.some((m) => m.toLowerCase() === name.toLowerCase());
  const reason = suggestions?.find((x) => x.column === name)?.reason;

  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <form
        className="modal provider-dialog mask-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="Mask a column"
        onSubmit={(e) => {
          e.preventDefault();
          if (name && !already) onSave(name, mode);
        }}
      >
        <span className="ai-h">{editing ? `Mask ${initial}` : "Mask a column"}</span>
        {!editing && (
          <label className="field">
            <span>
              Column{" "}
              <span className="muted">
                {reason ? `looks like ${reason}` : "table.column, or a bare name for every table"}
              </span>
            </span>
            <input
              className="input m"
              list="mask-suggestions"
              autoFocus
              value={column}
              placeholder="customers.email"
              onChange={(e) => setColumn(e.target.value)}
            />
            <datalist id="mask-suggestions">
              {(suggestions ?? []).map((x) => (
                <option key={x.column} value={x.column}>
                  {x.reason}
                </option>
              ))}
            </datalist>
          </label>
        )}
        <label className="field">
          <span>Replace values with</span>
          <select className="input" value={mode} onChange={(e) => setMode(e.target.value as MaskMode)}>
            {MODES.map((m) => (
              <option key={m.mode} value={m.mode}>
                {m.label}
              </option>
            ))}
          </select>
        </label>
        <div className="mask-preview">
          <span>
            <span className="muted">Real</span>
            <span className="m">
              {bare ? "—" : current?.data ? (current.data.real ?? "no values yet") : current?.error ? "—" : "…"}
            </span>
          </span>
          <span>
            <span className="muted">What a model sees</span>
            <span className="m">
              {bare ? "—" : current?.data?.real != null && current.mode === mode ? current.data.masked : "…"}
            </span>
          </span>
        </div>
        {bare && <span className="muted">A bare name masks the column in every table that has it.</span>}
        {current?.error && <span className="muted">{current.error}</span>}
        {already && <span className="muted">{name} is masked already.</span>}
        <span className="muted">
          Masking happens on this computer before anything is sent. You always see real values in the grid.
        </span>
        <div className="provider-actions">
          <div className="spacer" />
          <button type="button" className="btn" onClick={onClose}>
            Cancel
          </button>
          <button type="submit" className="btn primary" disabled={!name || already}>
            {editing ? "Save" : "Mask column"}
          </button>
        </div>
      </form>
    </div>
  );
}
