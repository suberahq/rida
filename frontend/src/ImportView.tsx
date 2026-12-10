import { useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  onImportDropped,
  type DbObject,
  type ImportCheckData,
  type ImportFileData,
  type ImportOptions,
  type ImportPreviewData,
  type ImportResultData,
  type SessionInfo,
  type TableColumn,
  type TextOptions,
} from "./api";
import { ImportOnMatch } from "../bindings/github.com/suberahq/rida/internal/driver/models";
import { fmtBytes } from "./SchemaView";
import { fmtMs } from "./TabView";

interface Props {
  session: SessionInfo;
  table: DbObject;
  active: boolean;
  /** "production" refuses the import. */
  environment: string;
  /** Another tab's query holds the connection. */
  busyElsewhere: boolean;
  onClose: () => void;
  /** Opens the table's rows, read again. */
  onOpenTable: () => void;
  onToast: (text: string) => void;
}

type Step = 1 | 2 | 3;

interface Target {
  name: string;
  type: string;
  required: boolean;
}

const DEFAULT_OPTIONS: ImportOptions = { sheet: 0, headerRow: 0, range: "", skipHidden: true };

/**
 * ImportView imports rows from a file into a table, in the design's three
 * steps: the file and how to read it, which column goes where with checks
 * on every row, and what happened.
 */
export function ImportView({
  session,
  table,
  active,
  environment,
  busyElsewhere,
  onClose,
  onOpenTable,
  onToast,
}: Props) {
  const [step, setStep] = useState<Step>(1);
  const [file, setFile] = useState<ImportFileData | null>(null);
  const [fileError, setFileError] = useState("");
  const [reading, setReading] = useState(false);
  const [opts, setOpts] = useState<ImportOptions>(DEFAULT_OPTIONS);
  const [rangeDraft, setRangeDraft] = useState("");
  const [preview, setPreview] = useState<ImportPreviewData | null>(null);
  const [previewError, setPreviewError] = useState("");
  const [dates, setDates] = useState("");
  const [decimal, setDecimal] = useState("");
  const [emptyNull, setEmptyNull] = useState(true);
  const [targets, setTargets] = useState<Target[] | null>(null);
  const [mapping, setMapping] = useState<string[]>([]);
  const [onMatch, setOnMatch] = useState<ImportOnMatch>(ImportOnMatch.ImportSkip);
  const [oneTx, setOneTx] = useState(true);
  const [check, setCheck] = useState<ImportCheckData | null>(null);
  const [checking, setChecking] = useState(false);
  const [checkError, setCheckError] = useState("");
  const [allProblems, setAllProblems] = useState(false);
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<ImportResultData | null>(null);
  const fileRef = useRef<ImportFileData | null>(null);
  fileRef.current = file;

  const production = environment === "production";
  const effDates = dates || preview?.dates || "dmy";
  const effDecimal = decimal || preview?.decimal || ".";

  // The file is let go when the page closes.
  useEffect(() => () => void (fileRef.current && api.imports.close(fileRef.current.id).catch(() => {})), []);

  // The table's columns, and which can take a value.
  useEffect(() => {
    let live = true;
    Promise.all([api.columns(session.id, table), api.structure.read(session.id, table).catch(() => null)])
      .then(([cols, st]) => {
        if (!live) return;
        const byName = new Map((st?.columns ?? []).map((c) => [c.name, c]));
        setTargets(
          cols
            .filter((c: TableColumn) => {
              const s = byName.get(c.name);
              return !s || (s.generated === "" && s.identity !== "always");
            })
            .map((c) => {
              const s = byName.get(c.name);
              return { name: c.name, type: c.type, required: c.notNull && !s?.default && !s?.identity };
            }),
        );
      })
      .catch((err) => live && setCheckError(errText(err)));
    return () => {
      live = false;
    };
  }, [session.id, table]);

  // A file dropped on the drop area.
  useEffect(
    () =>
      onImportDropped((f, err) => {
        if (!active) return;
        if (err) setFileError(err);
        else if (f) takeFile(f);
      }),
    [active],
  );

  function takeFile(f: ImportFileData) {
    if (fileRef.current && fileRef.current.id !== f.id) api.imports.close(fileRef.current.id).catch(() => {});
    setFile(f);
    setFileError("");
    setOpts(DEFAULT_OPTIONS);
    setRangeDraft("");
    setDates("");
    setDecimal("");
    setMapping([]);
    setCheck(null);
    setResult(null);
    setStep(1);
  }

  async function read(how: () => Promise<ImportFileData | null>) {
    setReading(true);
    try {
      const f = await how();
      if (f) takeFile(f);
    } catch (err) {
      setFileError(errText(err));
    } finally {
      setReading(false);
    }
  }

  // Where the data is, again whenever the file or the options change.
  useEffect(() => {
    if (!file) return;
    let live = true;
    api.imports
      .preview(file.id, opts)
      .then((p) => {
        if (!live) return;
        setPreview(p);
        setPreviewError("");
        setRangeDraft((r) => (opts.range ? r : ""));
      })
      .catch((err) => live && setPreviewError(errText(err)));
    return () => {
      live = false;
    };
  }, [file, opts]);

  // Columns are matched to the table's by name once they are known, and
  // again when they change.
  const headersKey = preview?.headers.join("\u0000") ?? "";
  useEffect(() => {
    if (!preview || !targets) return;
    setMapping(autoMap(preview.headers, targets));
  }, [headersKey, targets]);

  const request = useMemo(
    () => ({
      options: opts,
      values: { dates: effDates, decimal: effDecimal, emptyNull },
      mapping,
      onMatch,
      oneTransaction: oneTx,
    }),
    [opts, effDates, effDecimal, emptyNull, mapping, onMatch, oneTx],
  );

  // The checks, a moment after the last change on the map columns step.
  useEffect(() => {
    if (step !== 2 || !file || !preview || mapping.length !== preview.headers.length) return;
    if (!mapping.some(Boolean)) {
      setCheck(null);
      setCheckError("Map at least one column of the file to the table.");
      return;
    }
    if (busyElsewhere) return;
    let live = true;
    setChecking(true);
    const t = setTimeout(() => {
      api.imports
        .check(session.id, file.id, table, request)
        .then((c) => {
          if (!live) return;
          setCheck(c);
          setCheckError("");
        })
        .catch((err) => live && setCheckError(errText(err)))
        .finally(() => live && setChecking(false));
    }, 350);
    return () => {
      live = false;
      clearTimeout(t);
      setChecking(false);
    };
  }, [step, file, preview, request, busyElsewhere]);

  async function run() {
    if (!file) return;
    setRunning(true);
    try {
      setResult(await api.imports.run(session.id, file.id, table, request));
      setStep(3);
    } catch (err) {
      setCheckError(errText(err));
    } finally {
      setRunning(false);
    }
  }

  async function save(what: "undo" | "skipped") {
    if (!file) return;
    try {
      const path = what === "undo" ? await api.imports.saveUndo(file.id) : await api.imports.saveSkipped(file.id);
      if (path) onToast(`Saved ${path}`);
    } catch (err) {
      onToast(`Not saved: ${errText(err)}`);
    }
  }

  const tableName = table.schema ? `${table.schema}.${table.name}` : table.name;

  return (
    <div
      className={`import-view${active ? "" : " inactive"}`}
      inert={!active}
      onPaste={(e) => {
        if (step !== 1 || (e.target as HTMLElement).closest("input, textarea, select")) return;
        const text = e.clipboardData.getData("text/plain");
        if (text.trim()) {
          e.preventDefault();
          read(() => api.imports.paste(text));
        }
      }}
    >
      <header className="import-head">
        <h1>
          Import into <span className="m">{table.name}</span>
        </h1>
        <div className="spacer" />
        <ol className="steps" aria-label="Steps">
          {(["File", "Map columns", "Review"] as const).map((label, i) => {
            const n = (i + 1) as Step;
            const state = n < step ? "done" : n === step ? "current" : "";
            return (
              <li key={label} className={state} aria-current={n === step ? "step" : undefined}>
                <span className="step-n">{n < step ? "✓" : n}</span>
                {label}
              </li>
            );
          })}
        </ol>
      </header>

      {step === 1 && (
        <>
          <div className="import-body">
            <main className="import-main">
              <div id="import-drop" data-file-drop-target className={`drop-zone${file ? " has-file" : ""}`}>
                {file ? (
                  <>
                    <FileIcon excel={file.format === "xlsx"} />
                    <span className="drop-file">
                      <strong>{file.name}</strong>
                      <span className="muted">
                        {file.format === "xlsx"
                          ? "Excel workbook"
                          : file.name === "Pasted rows"
                            ? "Pasted text"
                            : "Text file"}{" "}
                        · {fmtBytes(file.size)}
                        {file.format === "xlsx" && ` · ${plural(file.sheets.length, "sheet")}`} · read on this computer
                      </span>
                    </span>
                    <div className="spacer" />
                    <button className="btn" onClick={() => read(api.imports.choose)} disabled={reading}>
                      Choose another file
                    </button>
                  </>
                ) : (
                  <>
                    <FileIcon excel={false} />
                    <span className="drop-file">
                      <strong>Drop a file here, or choose one</strong>
                      <span className="muted">Or paste rows copied from a spreadsheet with ⌘V.</span>
                    </span>
                    <div className="spacer" />
                    <button className="btn primary" onClick={() => read(api.imports.choose)} disabled={reading}>
                      {reading ? "Reading…" : "Choose a file…"}
                    </button>
                  </>
                )}
                <span className="muted drop-note">
                  Accepts .csv, .tsv, .txt and .xlsx. Save .xls and .ods files as .xlsx first.
                </span>
              </div>
              {fileError && <div className="re-card bad">{fileError}</div>}

              {file && file.sheets.length > 1 && (
                <div className="row-gap">
                  <strong>Sheet</strong>
                  {file.sheets.map((s, i) => (
                    <button
                      key={s.name}
                      className={`btn${opts.sheet === i ? " on" : ""}`}
                      onClick={() => {
                        setOpts({ ...DEFAULT_OPTIONS, skipHidden: opts.skipHidden, sheet: i });
                        setRangeDraft("");
                      }}
                    >
                      {s.name} <span className="muted">{plural(s.rows, "row")}</span>
                    </button>
                  ))}
                  <div className="spacer" />
                  <span className="muted">One sheet per import</span>
                </div>
              )}

              {file && preview && (
                <>
                  <div className="row-gap">
                    <span className="section-label">{file.format === "xlsx" ? "Sheet" : "File"} as it is</span>
                    <span className="muted">Click a row to make it the header</span>
                  </div>
                  <div className="raw-sheet m" role="table" aria-label="The first rows of the file">
                    <div className="raw-row raw-head" role="row" style={{ gridTemplateColumns: rawColumns(preview) }}>
                      <span />
                      {preview.rawColumns.map((c) => (
                        <span key={c} role="columnheader">
                          {c}
                        </span>
                      ))}
                    </div>
                    {preview.raw.map((r) => (
                      <button
                        key={r.line}
                        role="row"
                        className={`raw-row${r.line === preview.headerRow ? " header" : ""}${
                          preview.headerRow > 0 && r.line < preview.headerRow ? " above" : ""
                        }${r.hidden ? " hidden-row" : ""}`}
                        style={{ gridTemplateColumns: rawColumns(preview) }}
                        onClick={() => setOpts({ ...opts, headerRow: r.line })}
                        title={r.hidden ? "A hidden row" : `Use row ${r.line} as the header`}
                      >
                        <span className="raw-line">{r.line}</span>
                        {r.cells.map((c, j) => (
                          <span key={j}>{c}</span>
                        ))}
                      </button>
                    ))}
                  </div>
                  <span className="muted">
                    {preview.detected ? `${preview.detected} ` : ""}
                    Showing {preview.raw.length} of {preview.sheetRows.toLocaleString("en-US")} rows.
                  </span>
                </>
              )}
              {previewError && <div className="re-card bad">{previewError}</div>}
              {!file && (
                <div className="import-empty muted">
                  <p>
                    Rows are added to <span className="m">{tableName}</span>. The next step matches the file's columns
                    to the table's and checks every row before anything is written.
                  </p>
                </div>
              )}
            </main>

            {file && preview && (
              <aside className="import-side" aria-label="File options">
                <h2>Options for this {file.format === "xlsx" ? "Excel sheet" : "file"}</h2>
                <label className="field">
                  Header row
                  <span className="row-gap">
                    <input
                      className="re-input m narrow"
                      inputMode="numeric"
                      value={preview.headerRow > 0 ? String(preview.headerRow) : ""}
                      placeholder="none"
                      onChange={(e) => {
                        const n = parseInt(e.target.value, 10);
                        setOpts({ ...opts, headerRow: e.target.value.trim() === "" ? -1 : n > 0 ? n : opts.headerRow });
                      }}
                    />
                    {opts.headerRow !== 0 && (
                      <button className="btn small" onClick={() => setOpts({ ...opts, headerRow: 0 })}>
                        Detect
                      </button>
                    )}
                  </span>
                  <span className="muted">
                    {preview.headerRow > 0
                      ? `${opts.headerRow === 0 ? "Detected. " : ""}Data starts at row ${preview.headerRow + 1}.`
                      : "No header: columns are named by letter."}
                  </span>
                </label>
                <label className="field">
                  Cell range
                  <input
                    className="re-input m"
                    value={rangeDraft}
                    placeholder={preview.range || "A1:Z100"}
                    onChange={(e) => setRangeDraft(e.target.value)}
                    onBlur={() => rangeDraft !== opts.range && setOpts({ ...opts, range: rangeDraft.trim() })}
                    onKeyDown={(e) => e.key === "Enter" && setOpts({ ...opts, range: rangeDraft.trim() })}
                    spellCheck={false}
                  />
                  <span className="muted">
                    {opts.range ? `Reading ${preview.range}.` : "Leave empty to use the whole sheet"}
                  </span>
                </label>
                <label className="field">
                  Dates
                  <select className="re-input" value={effDates} onChange={(e) => setDates(e.target.value)}>
                    <option value="dmy">Read as dates ({dateLabel("dmy", preview.dateExample)})</option>
                    <option value="mdy">Read as dates ({dateLabel("mdy", preview.dateExample)})</option>
                    <option value="text">Keep as text</option>
                  </select>
                  <span className="muted">
                    {preview.dateExample
                      ? `Seen in values such as ${preview.dateExample}${
                          preview.datesSure ? "." : "; they could be read either way, so check the preview."
                        }`
                      : "Dates such as 2026-12-01 are read as they are."}
                  </span>
                </label>
                <label className="field">
                  Numbers
                  <select className="re-input" value={effDecimal} onChange={(e) => setDecimal(e.target.value)}>
                    <option value=".">1,204.10 means 1204.10</option>
                    <option value=",">1.204,10 means 1204.10</option>
                  </select>
                </label>
                <label className="check-row">
                  <input type="checkbox" checked={emptyNull} onChange={(e) => setEmptyNull(e.target.checked)} />
                  Empty cells become NULL
                </label>
                {file.format === "xlsx" && (
                  <label className="check-row">
                    <input
                      type="checkbox"
                      checked={opts.skipHidden}
                      onChange={(e) => setOpts({ ...opts, skipHidden: e.target.checked })}
                    />
                    Skip hidden rows and columns
                  </label>
                )}
                {file.format === "xlsx" ? (
                  <span className="muted">Formulas are read as the values Excel last worked out.</span>
                ) : (
                  <TextFields
                    file={file}
                    onChange={(t) => read(() => api.imports.reread(file.id, t))}
                    disabled={reading}
                  />
                )}
                <h2>Import into</h2>
                <label className="check-row">
                  <input type="radio" checked readOnly /> Existing table <span className="m">{table.name}</span>
                </label>
              </aside>
            )}
          </div>
          <footer className="import-foot">
            <span className="muted">
              {preview && file
                ? `${plural(preview.dataRows, "data row")} · ${plural(preview.headers.length, "column")}`
                : ""}
            </span>
            <div className="spacer" />
            <button className="btn" onClick={onClose}>
              Cancel
            </button>
            <button
              className="btn primary"
              disabled={!preview || preview.dataRows === 0 || !!previewError}
              onClick={() => setStep(2)}
            >
              Next: map columns
            </button>
          </footer>
        </>
      )}

      {step === 2 && file && preview && (
        <MapStep
          file={file}
          sheetName={file.sheets[opts.sheet]?.name ?? ""}
          preview={preview}
          targets={targets ?? []}
          mapping={mapping}
          onMapping={setMapping}
          dates={effDates}
          check={check}
          checking={checking || busyElsewhere}
          checkError={checkError}
          onMatch={onMatch}
          onOnMatch={setOnMatch}
          oneTx={oneTx}
          onOneTx={setOneTx}
          transactions={session.capabilities.Transactions}
          allProblems={allProblems}
          onAllProblems={setAllProblems}
          production={production}
          busyElsewhere={busyElsewhere}
          running={running}
          onBack={() => setStep(1)}
          onCancel={onClose}
          onRun={run}
        />
      )}

      {step === 3 && file && result && (
        <ResultStep
          file={file}
          sheet={file.sheets[opts.sheet]?.name ?? ""}
          table={table}
          result={result}
          oneTx={oneTx}
          transactions={session.capabilities.Transactions}
          onSaveUndo={() => save("undo")}
          onSaveSkipped={() => save("skipped")}
          onAnother={() => {
            if (file) api.imports.close(file.id).catch(() => {});
            setFile(null);
            setPreview(null);
            setResult(null);
            setCheck(null);
            setStep(1);
          }}
          onOpenTable={onOpenTable}
        />
      )}
    </div>
  );
}

function TextFields({
  file,
  onChange,
  disabled,
}: {
  file: ImportFileData;
  onChange: (t: TextOptions) => void;
  disabled: boolean;
}) {
  const t = file.text;
  return (
    <div className="text-fields">
      <label className="field">
        Delimiter
        <select
          className="re-input"
          value={t.delimiter}
          disabled={disabled}
          onChange={(e) => onChange({ ...t, delimiter: e.target.value })}
        >
          <option value=",">Comma ,</option>
          <option value=";">Semicolon ;</option>
          <option value={"\t"}>Tab</option>
          <option value="|">Pipe |</option>
        </select>
      </label>
      <label className="field">
        Quote
        <select
          className="re-input"
          value={t.quote}
          disabled={disabled}
          onChange={(e) => onChange({ ...t, quote: e.target.value })}
        >
          <option value={'"'}>Double "</option>
          <option value="'">Single '</option>
        </select>
      </label>
      <label className="field">
        Encoding
        <select
          className="re-input"
          value={t.encoding}
          disabled={disabled}
          onChange={(e) => onChange({ ...t, encoding: e.target.value })}
        >
          <option value="utf-8">UTF-8</option>
          <option value="utf-16le">UTF-16 LE</option>
          <option value="utf-16be">UTF-16 BE</option>
          <option value="windows-1252">Windows-1252 (Western)</option>
        </select>
      </label>
      <span className="muted">
        Detected from the file; lines end in {file.lineEndings}. Change any that read the file wrongly.
      </span>
    </div>
  );
}

interface MapProps {
  file: ImportFileData;
  sheetName: string;
  preview: ImportPreviewData;
  targets: Target[];
  mapping: string[];
  onMapping: (m: string[]) => void;
  dates: string;
  check: ImportCheckData | null;
  checking: boolean;
  checkError: string;
  onMatch: ImportOnMatch;
  onOnMatch: (m: ImportOnMatch) => void;
  oneTx: boolean;
  onOneTx: (v: boolean) => void;
  /** Whether the engine has transactions; without, each batch is written alone. */
  transactions: boolean;
  allProblems: boolean;
  onAllProblems: (v: boolean) => void;
  production: boolean;
  busyElsewhere: boolean;
  running: boolean;
  onBack: () => void;
  onCancel: () => void;
  onRun: () => void;
}

function MapStep(p: MapProps) {
  const { preview, targets, mapping, check } = p;
  const auto = useMemo(() => autoMap(preview.headers, targets), [preview.headers, targets]);
  const sheet = p.file.sheets.length > 1 ? `Sheet ${p.sheetName} · ` : "";
  const typeOf = (name: string) => targets.find((t) => t.name === name)?.type ?? "";
  const matchName = check?.match.join(", ") ?? "";
  const writes = check ? check.willAdd + check.willUpdate : 0;
  const stopBlocked = p.onMatch === ImportOnMatch.ImportStop && (check?.existing ?? 0) > 0;
  const blocked =
    !check || p.checking || check.missing.length > 0 || writes === 0 || p.production || p.running || stopBlocked;
  const problems = check ? (p.allProblems ? check.problems : check.problems.slice(0, 5)) : [];
  const problemTotal = check ? check.problemRows : 0;

  return (
    <>
      <div className="import-body">
        <main className="import-main">
          <div className="row-gap">
            <span className="chip-file m">{p.file.name}</span>
            <span className="muted">
              {sheet}range {preview.range} · {plural(preview.dataRows, "row")} ·{" "}
              {plural(preview.headers.length, "column")}
              {preview.headerRow > 0 ? ` · header in row ${preview.headerRow}` : " · no header"}
            </span>
            <div className="spacer" />
            <button className="btn small" onClick={p.onBack}>
              File options
            </button>
          </div>
          <div className="map-table" role="table" aria-label="Columns">
            <div className="map-row map-head" role="row">
              <span>Column in file</span>
              <span />
              <span>Column in table</span>
              <span>Check</span>
            </div>
            {preview.headers.map((h, j) => {
              const target = mapping[j] ?? "";
              const twice = target && mapping.findIndex((m) => m === target) !== j;
              const type = typeOf(target);
              return (
                <div className="map-row" role="row" key={j}>
                  <span className="map-from">
                    <span className="m">{h}</span>
                    {preview.samples[j]?.[0] && <span className="m muted map-sample">{preview.samples[j][0]}</span>}
                  </span>
                  <span className="muted" aria-hidden="true">
                    →
                  </span>
                  <select
                    className="re-input m"
                    aria-label={`Column in table for ${h}`}
                    value={target}
                    onChange={(e) => p.onMapping(mapping.map((m, k) => (k === j ? e.target.value : m)))}
                  >
                    <option value="">(skip)</option>
                    {targets.map((t) => (
                      <option key={t.name} value={t.name}>
                        {t.name}
                      </option>
                    ))}
                  </select>
                  <span>
                    {twice ? (
                      <span className="bad">also mapped from {preview.headers[mapping.indexOf(target)]}</span>
                    ) : !target ? (
                      auto[j] === "" ? (
                        <span className="bad">no matching column</span>
                      ) : (
                        <span className="muted">not imported</span>
                      )
                    ) : (
                      <span className="ok">
                        {type}
                        {isDate(type) && p.dates !== "text" && ` · parsed as ${dateLabel(p.dates, "")}`}
                      </span>
                    )}
                  </span>
                </div>
              );
            })}
          </div>
          {check && check.missing.length > 0 && (
            <div className="re-card bad">
              <strong>
                {check.missing.join(", ")} {check.missing.length === 1 ? "needs" : "need"} a value and{" "}
                {check.missing.length === 1 ? "has" : "have"} no default
              </strong>
              <span>
                Map a column of the file to {check.missing.length === 1 ? "it" : "them"}, or nothing can be added.
              </span>
            </div>
          )}
          {check && check.preview.length > 0 && (
            <>
              <span className="section-label">Preview of the first rows as they will be stored</span>
              <div className="stored-preview m">
                <div
                  className="stored-row stored-head"
                  style={{ gridTemplateColumns: storedColumns(check.columns, check.preview) }}
                >
                  {check.columns.map((c) => (
                    <span key={c}>{c}</span>
                  ))}
                </div>
                {check.preview.map((r, i) => (
                  <div
                    key={i}
                    className="stored-row"
                    style={{ gridTemplateColumns: storedColumns(check.columns, check.preview) }}
                  >
                    {r.map((v, j) => (
                      <span key={j} className={v === null ? "null" : undefined}>
                        {v ?? "NULL"}
                      </span>
                    ))}
                  </div>
                ))}
              </div>
            </>
          )}
          {problems.length > 0 && (
            <>
              <span className="section-label">Rows that will not import</span>
              <ul className="problem-list">
                {problems.map((pr, i) => (
                  <li key={i}>
                    <span className="m">row {pr.line}</span>
                    {pr.column && <span className="m muted"> {pr.column}</span>} {pr.message}
                  </li>
                ))}
              </ul>
              {check && check.problems.length > 5 && (
                <button className="link-btn" onClick={() => p.onAllProblems(!p.allProblems)}>
                  {p.allProblems
                    ? "Show fewer"
                    : `Show ${check.problems.length < problemTotal ? `the first ${check.problems.length}` : "all"}`}
                </button>
              )}
            </>
          )}
        </main>
        <aside className="import-side" aria-label="Import checks">
          <h2>
            {check ? `Checks on all ${check.rows.toLocaleString("en-US")} rows` : "Checks"}
            {p.checking && <span className="muted"> · checking…</span>}
          </h2>
          {p.checkError && <div className="re-card bad">{p.checkError}</div>}
          {p.busyElsewhere && <span className="muted">Waiting for the running query to finish.</span>}
          {check && (
            <dl className="kv-list import-kv">
              <div>
                <dt>Types fit</dt>
                <dd className={check.typeProblems ? "bad" : "ok"}>
                  {(check.rows - check.typeProblems).toLocaleString("en-US")}
                </dd>
              </div>
              {check.match.length > 0 && (
                <>
                  <div>
                    <dt>Duplicate {plural2(matchName)} in file</dt>
                    <dd className={check.duplicates ? "warn" : "ok"}>{check.duplicates.toLocaleString("en-US")}</dd>
                  </div>
                  <div>
                    <dt>{capitalize(plural2(matchName))} already in table</dt>
                    <dd className={check.existing ? "warn" : "ok"}>{check.existing.toLocaleString("en-US")}</dd>
                  </div>
                </>
              )}
              <div>
                <dt>Empty required values</dt>
                <dd className={check.requiredProblems ? "bad" : "ok"}>
                  {check.requiredProblems.toLocaleString("en-US")}
                </dd>
              </div>
              {check.otherProblems > 0 && (
                <div>
                  <dt>Break a check or foreign key</dt>
                  <dd className="bad">{check.otherProblems.toLocaleString("en-US")}</dd>
                </div>
              )}
              {check.dates > 0 && (
                <div>
                  <dt>Dates read</dt>
                  <dd className={check.datesRead < check.dates ? "warn" : "ok"}>
                    {check.datesRead.toLocaleString("en-US")} of {check.dates.toLocaleString("en-US")}
                  </dd>
                </div>
              )}
            </dl>
          )}
          {check && check.match.length === 0 && (
            <span className="muted">
              No primary key or unique column is imported, so every row is added as a new one.
            </span>
          )}
          {check && check.match.length > 0 && (
            <label className="field">
              When {a(matchName)} already exists
              <select
                className="re-input"
                value={p.onMatch}
                onChange={(e) => p.onOnMatch(e.target.value as ImportOnMatch)}
              >
                <option value={ImportOnMatch.ImportSkip}>Skip the row</option>
                <option value={ImportOnMatch.ImportUpdate}>Update the existing row</option>
                <option value={ImportOnMatch.ImportStop}>Stop the import</option>
              </select>
              {stopBlocked && (
                <span className="bad">
                  {plural(check.existing, "row")} {check.existing === 1 ? "is" : "are"} already there, so nothing would
                  be imported.
                </span>
              )}
            </label>
          )}
          {p.transactions ? (
            <>
              <label className="check-row">
                <input type="checkbox" checked={p.oneTx} onChange={(e) => p.onOneTx(e.target.checked)} />
                Import in one transaction
              </label>
              <span className="muted">
                {p.oneTx
                  ? "All rows are added, or none."
                  : "Each batch of rows commits alone; a failure keeps the batches before it."}
              </span>
            </>
          ) : (
            <span className="muted">
              The database has no transactions: each batch of rows is written alone, and a failure keeps the batches
              before it.
            </span>
          )}
          {check && check.triggers.length > 0 && (
            <div className="re-card warn">
              <strong>Triggers fire for each row</strong>
              {check.triggers.map((t) => (
                <span key={t} className="m">
                  {t}
                </span>
              ))}
            </div>
          )}
          <div className="spacer-v" />
          {p.production ? (
            <div className="re-card bad">
              Imports are not run on production from Rida yet. Import into a staging or development database.
            </div>
          ) : (
            <span className="muted">
              {check?.noUndo ||
                "An undo script is kept for the rows the import adds or changes; save it from the last step."}
            </span>
          )}
        </aside>
      </div>
      <footer className="import-foot">
        <span className="muted">
          {check
            ? [
                `${plural(check.willAdd, "row")} will be added`,
                check.willUpdate > 0 ? `${check.willUpdate.toLocaleString("en-US")} updated` : "",
                `${check.willSkip.toLocaleString("en-US")} skipped`,
              ]
                .filter(Boolean)
                .join(" · ")
            : p.checking
              ? "Checking…"
              : ""}
        </span>
        <div className="spacer" />
        <button className="btn" onClick={p.onBack}>
          Back
        </button>
        <button className="btn" onClick={p.onCancel}>
          Cancel
        </button>
        <button className="btn primary" disabled={blocked} onClick={p.onRun}>
          {p.running ? "Importing…" : writes > 0 ? `Import ${plural(writes, "row")}` : "Import"}
        </button>
      </footer>
    </>
  );
}

function ResultStep({
  file,
  sheet,
  table,
  result,
  oneTx,
  transactions,
  onSaveUndo,
  onSaveSkipped,
  onAnother,
  onOpenTable,
}: {
  file: ImportFileData;
  sheet: string;
  table: DbObject;
  result: ImportResultData;
  oneTx: boolean;
  transactions: boolean;
  onSaveUndo: () => void;
  onSaveSkipped: () => void;
  onAnother: () => void;
  onOpenTable: () => void;
}) {
  const r = result;
  const match = r.check.match.join(", ");
  const written = r.added + r.updated;
  const status = r.error ? (written > 0 ? "Partly written" : "Nothing saved") : transactions ? "Committed" : "Written";
  return (
    <>
      <div className="import-body">
        <main className="import-main">
          <div className="row-gap">
            <span className="result-title">{r.error ? "Import stopped" : "Import finished"}</span>
            <span className={`pill ${r.error ? (written > 0 ? "warn" : "bad") : "ok"}`}>{status}</span>
            <span className="muted">
              {file.name} → {table.name} · {fmtMs(r.elapsedMs)} ·{" "}
              {!transactions ? "written in batches" : oneTx ? "one transaction" : "a transaction per batch"}
            </span>
          </div>
          {r.error && <div className="re-card bad">{r.error}</div>}
          <div className="stat-cards">
            <Stat label="Rows added" value={r.added} tone="ok" />
            {r.updated > 0 && <Stat label="Rows updated" value={r.updated} tone="ok" />}
            {match && <Stat label={`Skipped · ${match} exists`} value={r.skippedExisting} />}
            {match && <Stat label="Skipped · duplicate in file" value={r.skippedDuplicate} />}
            <Stat label="Failed" value={r.failed + r.notWritten} tone={r.failed + r.notWritten > 0 ? "bad" : "ok"} />
          </div>
          {r.skippedTotal > 0 && (
            <>
              <div className="row-gap">
                <span className="section-label">Skipped rows</span>
                <span className="muted">{plural(r.skippedTotal, "row")}, with the reason for each</span>
                <div className="spacer" />
                <button className="btn small" onClick={onSaveSkipped}>
                  Download skipped rows as CSV
                </button>
              </div>
              <div className="stored-preview m">
                <div className="stored-row stored-head" style={{ gridTemplateColumns: skippedColumns(r) }}>
                  <span>Row</span>
                  {r.skippedHeaders.map((h) => (
                    <span key={h}>{h}</span>
                  ))}
                  <span>Reason</span>
                </div>
                {r.skipped.map((s, i) => (
                  <div key={i} className="stored-row" style={{ gridTemplateColumns: skippedColumns(r) }}>
                    <span>{s.line}</span>
                    {(s.cells ?? []).map((c, j) => (
                      <span key={j}>{c}</span>
                    ))}
                    <span className="reason" title={s.reason}>
                      {s.reason}
                    </span>
                  </div>
                ))}
              </div>
              <span className="muted">
                Row numbers are the row numbers in the {file.format === "xlsx" ? "sheet" : "file"}, so they are easy to
                find.
                {r.skipped.length < r.skippedTotal && ` The first ${r.skipped.length} are shown; the CSV has all.`}
              </span>
            </>
          )}
        </main>
        <aside className="import-side" aria-label="After the import">
          <h2>What happened</h2>
          <dl className="kv-list import-kv">
            {file.format === "xlsx" && (
              <div>
                <dt>Sheet</dt>
                <dd>
                  {sheet}, range {r.range}
                </dd>
              </div>
            )}
            {r.check.dates > 0 && (
              <div>
                <dt>Dates read</dt>
                <dd className={r.check.datesRead < r.check.dates ? "warn" : "ok"}>
                  {r.check.datesRead.toLocaleString("en-US")} of {r.check.dates.toLocaleString("en-US")}
                </dd>
              </div>
            )}
            <div>
              <dt>{r.check.unmapped.length === 1 ? "Column not imported" : "Columns not imported"}</dt>
              <dd>{r.check.unmapped.length > 0 ? r.check.unmapped.join(", ") : "None"}</dd>
            </div>
            <div>
              <dt>Triggers fired</dt>
              <dd>{r.check.triggers.length > 0 ? r.check.triggers.join(", ") : `None on ${table.name}`}</dd>
            </div>
          </dl>
          {r.undoRows > 0 && (
            <div className="re-card info">
              <strong>Undo is available</strong>
              <span>
                The undo script{r.added > 0 && ` deletes the ${plural(r.added, "row")} this import added`}
                {r.added > 0 && r.updated > 0 && " and"}
                {r.updated > 0 && ` puts the ${plural(r.updated, "updated row")} back as they were`}, and nothing else.
              </span>
              <button className="btn small" onClick={onSaveUndo}>
                Save undo script…
              </button>
            </div>
          )}
          {r.check.noUndo && r.added > 0 && <span className="muted">{r.check.noUndo}</span>}
          <div className="spacer-v" />
          <span className="muted">Recorded in query history as one write.</span>
        </aside>
      </div>
      <footer className="import-foot">
        <span className="muted">
          {written > 0 ? `${plural(written, "row")} written to ${table.name}` : "Nothing was written"}
        </span>
        <div className="spacer" />
        <button className="btn" onClick={onAnother}>
          Import another file
        </button>
        <button className="btn primary" onClick={onOpenTable}>
          Open {table.name}
        </button>
      </footer>
    </>
  );
}

function Stat({ label, value, tone }: { label: string; value: number; tone?: "ok" | "bad" }) {
  return (
    <div className="stat-card">
      <span className="section-label">{label}</span>
      <span className={`stat-value${tone ? ` ${tone}` : ""}`}>{value.toLocaleString("en-US")}</span>
    </div>
  );
}

function FileIcon({ excel }: { excel: boolean }) {
  return (
    <svg
      width="26"
      height="26"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      style={{ color: excel ? "var(--ok)" : "var(--muted)" }}
      strokeWidth="1.6"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M6 3h8l4 4v14H6z" />
      <path d="M14 3v4h4" />
      {excel ? <path d="M9 12l6 6M15 12l-6 6" /> : <path d="M9 13h6M9 17h6" />}
    </svg>
  );
}

/**
 * Matches the file's columns to the table's by name: the same name once
 * spaces and case are set aside, or a header that holds the column's name
 * as a word ("Full name" → name). A table column is used once.
 */
export function autoMap(headers: string[], targets: { name: string }[]): string[] {
  const norm = (s: string) =>
    s
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "_")
      .replace(/^_+|_+$/g, "");
  const used = new Set<string>();
  const out = headers.map(() => "");
  // Exact names first, so a looser match never takes a column one of them needs.
  headers.forEach((h, j) => {
    const t = targets.find((t) => !used.has(t.name) && norm(t.name) === norm(h));
    if (t) {
      out[j] = t.name;
      used.add(t.name);
    }
  });
  headers.forEach((h, j) => {
    if (out[j]) return;
    const words = norm(h)
      .split("_")
      .map((w) => SYNONYMS[w] ?? w);
    const t = targets.find((t) => {
      if (used.has(t.name)) return false;
      const tw = norm(t.name).split("_");
      return tw.every((w) => words.includes(w));
    });
    if (t) {
      out[j] = t.name;
      used.add(t.name);
    }
  });
  return out;
}

/** Words a header often uses for what a column's name says otherwise: "Signup date" is created_at. */
const SYNONYMS: Record<string, string> = {
  signup: "created",
  signed: "created",
  joined: "created",
  registered: "created",
  date: "at",
  time: "at",
  mail: "email",
};

function dateLabel(order: string, example: string): string {
  const sep = /[./-]/.exec(example)?.[0] ?? (order === "mdy" ? "/" : ".");
  return order === "mdy" ? `MM${sep}DD${sep}YYYY` : `DD${sep}MM${sep}YYYY`;
}

function isDate(type: string): boolean {
  return /^(timestamp|date)/.test(type);
}

/**
 * Column widths for a table of text, the same for every row so the
 * columns line up: as wide as the longest value, within bounds.
 */
function widths(rows: (string | null)[][], min = 70, max = 320): string {
  const n = Math.max(0, ...rows.map((r) => r.length));
  const out: string[] = [];
  for (let j = 0; j < n; j++) {
    const chars = Math.max(0, ...rows.map((r) => (r[j] ?? "NULL").length));
    out.push(`${Math.min(max, Math.max(min, Math.ceil(chars * 7.4) + 26))}px`);
  }
  return out.join(" ") || "1fr";
}

function rawColumns(p: ImportPreviewData): string {
  return `44px ${widths([p.rawColumns, ...p.raw.map((r) => r.cells)], 90)}`;
}

function storedColumns(cols: string[], rows: (string | null)[][]): string {
  return widths([cols, ...rows], 90, 360);
}

function skippedColumns(r: ImportResultData): string {
  const cells = r.skipped.map((s) => [String(s.line), ...(s.cells ?? []), s.reason]);
  return widths([["Row", ...r.skippedHeaders, "Reason"], ...cells], 60, 420);
}

function plural(n: number, word: string): string {
  return `${n.toLocaleString("en-US")} ${n === 1 ? word : word.endsWith("y") ? word.slice(0, -1) + "ies" : word + "s"}`;
}

/** "email" → "emails", for a key named in a label. */
function plural2(name: string): string {
  return name.includes(",") ? `keys (${name})` : `${name}s`;
}

function a(name: string): string {
  return name.includes(",") ? `a key (${name})` : /^[aeiou]/i.test(name) ? `an ${name}` : `a ${name}`;
}

function capitalize(s: string): string {
  return s.charAt(0).toUpperCase() + s.slice(1);
}

function errText(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}
