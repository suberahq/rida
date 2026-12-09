import { useEffect, useMemo, useRef, useState } from "react";
import { UnassignedNotice } from "./Unassigned";
import {
  api,
  onSavedChanged,
  TileShow,
  TileSize,
  type BoardData,
  type BoardInfo,
  type BoardTile,
  type SavedQueries,
  type SavedQueryData,
  type TileParamData,
  type TileResultData,
} from "./api";
import {
  BarList,
  chartData,
  ColumnChart,
  firstLabels,
  formatNumber,
  LineChart,
  pointsOf,
  shapeOf,
  toNumber,
  type Shape,
} from "./Charts";

type Props = {
  active: boolean;
  sessionId: string;
  /** The connection, as shown in the top bar. */
  connection: string;
  saved: SavedQueries | null;
  /** Opens a saved query in a query tab with these values, without running it. */
  onOpen: (q: SavedQueryData, values: Record<string, string>) => void;
  /** Opens Ask Rida with a question started. */
  onAsk: (text: string) => void;
  onToast: (text: string) => void;
  /** A board to show, by path, each time n changes. */
  show?: { path: string; n: number } | null;
};

type Run = { data?: TileResultData; running: boolean };

/**
 * AddToBoard puts a saved query on a board as a new tile, from a pick of
 * the boards there are; nothing shows when there are none.
 */
export function AddToBoard({ query, onToast }: { query: string; onToast: (msg: string) => void }) {
  const [boards, setBoards] = useState<BoardInfo[] | null>(null);
  useEffect(() => {
    api.boards
      .list()
      .then((l) => setBoards(l.boards.filter((b) => !b.error)))
      .catch(() => setBoards([]));
  }, []);
  if (!boards || boards.length === 0) return null;
  return (
    <select
      className="input ask-board-pick"
      aria-label="Add to board"
      value=""
      onChange={async (e) => {
        const path = e.target.value;
        try {
          const b = await api.boards.get(path);
          if (b.tiles.some((t) => t.query === query)) {
            onToast(`It is on ${b.name} already`);
            return;
          }
          await api.boards.save({ ...b, tiles: [...b.tiles, newTile(query)] });
          onToast(`Added to ${b.name}`);
        } catch (err) {
          onToast(`Not added: ${String(err).replace(/^Error: /, "")}`);
        }
      }}
    >
      <option value="" disabled>
        Add to board…
      </option>
      {boards.map((b) => (
        <option key={b.path} value={b.path}>
          {b.name}
        </option>
      ))}
    </select>
  );
}

/**
 * BoardsView shows a board, as in the design: saved queries as tiles that
 * run read-only, parameters with the same name filled once above them, and
 * a refresh every few minutes while the board is shown.
 */
export function BoardsView({ active, sessionId, connection, saved, onOpen, onAsk, onToast, show }: Props) {
  const [list, setList] = useState<BoardInfo[] | null>(null);
  const [dir, setDir] = useState("");
  const [path, setPath] = useState("");
  const [board, setBoard] = useState<BoardData | null>(null);
  const [error, setError] = useState("");
  const [params, setParams] = useState<TileParamData[]>([]);
  const [runs, setRuns] = useState<Record<string, Run>>({});
  const [refreshedAt, setRefreshedAt] = useState<number | null>(null);
  const [editing, setEditing] = useState(false);
  const [adding, setAdding] = useState(false);
  const [naming, setNaming] = useState(false);
  const [tileMenu, setTileMenu] = useState<number | null>(null);
  const [, setNow] = useState(0);
  const runId = useRef(0);
  const boardRef = useRef(board);
  boardRef.current = board;
  const activeRef = useRef(active);
  activeRef.current = active;

  async function reloadList(select?: string) {
    try {
      const l = await api.boards.list();
      setList(l.boards);
      setDir(l.dir);
      const next =
        select ?? (l.boards.some((b) => b.path === path) ? path : (l.boards.find((b) => !b.error)?.path ?? ""));
      if (next !== path) setPath(next);
    } catch (e) {
      setError(String(e));
    }
  }

  useEffect(() => {
    if (active && list === null) reloadList();
  }, [active]);

  useEffect(() => {
    if (show) void reloadList(show.path);
  }, [show?.n]);

  // An agent may make a board, or add tiles to the one shown. The board
  // shown loads again unless you are editing it, which would lose your edits.
  const [agentSaved, setAgentSaved] = useState(0);
  const editingRef = useRef(editing);
  editingRef.current = editing;
  useEffect(
    () =>
      onSavedChanged(() => {
        if (activeRef.current) void reloadList();
        else setList(null);
        if (!editingRef.current) setAgentSaved((n) => n + 1);
      }),
    [],
  );

  useEffect(() => {
    runId.current++;
    setRuns({});
    setRefreshedAt(null);
    setEditing(false);
    if (!path) {
      setBoard(null);
      return;
    }
    api.boards
      .get(path)
      .then((b) => {
        setBoard(b);
        setError("");
        runAll(b, false);
      })
      .catch((e) => {
        setBoard(null);
        setError(String(e).replace(/^Error: /, ""));
      });
  }, [path, agentSaved]);

  const queries = useMemo(() => [...new Set((board?.tiles ?? []).map((t) => t.query))], [board?.tiles]);
  useEffect(() => {
    api.boards
      .params(queries)
      .then(setParams)
      .catch(() => setParams([]));
  }, [queries.join("\n"), saved]);

  // Runs again every few minutes while shown, and on coming back when stale.
  useEffect(() => {
    if (!active || !board || board.refreshMinutes <= 0) return;
    const every = board.refreshMinutes * 60_000;
    if (refreshedAt !== null && Date.now() - refreshedAt > every) runAll(board, true);
    const t = setInterval(() => boardRef.current && runAll(boardRef.current, true), every);
    return () => clearInterval(t);
  }, [active, board?.path, board?.refreshMinutes]);

  // Keeps "Refreshed 2 min ago" current.
  useEffect(() => {
    if (!active) return;
    const t = setInterval(() => setNow((n) => n + 1), 30_000);
    return () => clearInterval(t);
  }, [active]);

  /** Runs each saved query on the board once, one after another on the connection. */
  async function runAll(b: BoardData, byTimer: boolean, only?: string[]) {
    const id = ++runId.current;
    const todo = only ?? [...new Set(b.tiles.map((t) => t.query))];
    setRuns((r) => {
      const next = { ...r };
      for (const q of todo) next[q] = { ...next[q], running: true };
      return next;
    });
    for (const q of todo) {
      if (runId.current !== id) return;
      let res = await api.boards.runTile(sessionId, q, b.params, byTimer).catch((e): TileResultData => ({
        query: q,
        name: "",
        params: [],
        columns: [],
        rows: [],
        truncated: false,
        ms: 0,
        error: String(e).replace(/^Error: /, ""),
        busy: false,
        missing: false,
      }));
      // Another query has the connection: wait for it, then try again.
      while (res.busy && runId.current === id) {
        setRuns((r) => ({ ...r, [q]: { data: r[q]?.data ?? res, running: true } }));
        await new Promise((ok) => setTimeout(ok, 3000));
        if (runId.current !== id || !activeRef.current) break;
        res = await api.boards.runTile(sessionId, q, b.params, byTimer);
      }
      if (runId.current !== id) return;
      setRuns((r) => ({ ...r, [q]: { data: res, running: false } }));
    }
    if (!only) setRefreshedAt(Date.now());
  }

  async function save(next: BoardData, rerun?: "all" | string[]) {
    setBoard(next);
    try {
      const b = await api.boards.save(next);
      setBoard(b);
      setError("");
      if (rerun) runAll(b, false, rerun === "all" ? undefined : rerun);
      if (b.name !== list?.find((x) => x.path === b.path)?.name) reloadList(b.path);
      return b;
    } catch (e) {
      setError(String(e).replace(/^Error: /, ""));
    }
  }

  function setParam(name: string, value: string) {
    if (!board || board.params[name] === value) return;
    const affected = board.tiles
      .map((t) => t.query)
      .filter((q) => runs[q]?.data?.params.some((p) => p.name === name) ?? true);
    save({ ...board, params: { ...board.params, [name]: value } }, [...new Set(affected)]);
  }

  function addTile(q: SavedQueryData) {
    if (!board) return;
    setAdding(false);
    save({ ...board, tiles: [...board.tiles, newTile(q.path)] }, runs[q.path] ? undefined : [q.path]);
  }

  function updateTile(i: number, tile: BoardTile | null) {
    if (!board) return;
    const tiles = [...board.tiles];
    if (tile) tiles[i] = tile;
    else tiles.splice(i, 1);
    save({ ...board, tiles });
  }

  function moveTile(i: number, by: number) {
    if (!board || i + by < 0 || i + by >= board.tiles.length) return;
    const tiles = [...board.tiles];
    [tiles[i], tiles[i + by]] = [tiles[i + by], tiles[i]];
    save({ ...board, tiles });
  }

  function openTile(tile: BoardTile) {
    const q = saved?.queries.find((x) => x.path === tile.query);
    if (!q) {
      onToast(`${tile.query} is not in the saved queries any more.`);
      return;
    }
    const values: Record<string, string> = {};
    for (const p of q.params) if (board?.params[p.name] != null) values[p.name] = board.params[p.name];
    onOpen(q, values);
  }

  async function remove() {
    if (!board) return;
    try {
      await api.boards.delete(board.path);
      onToast(`Deleted ${dir}/${board.path}`);
      setPath("");
      reloadList("");
    } catch (e) {
      setError(String(e).replace(/^Error: /, ""));
    }
  }

  const running = Object.values(runs).some((r) => r.running);
  const titleOf = (t: BoardTile) =>
    t.title || runs[t.query]?.data?.name || saved?.queries.find((q) => q.path === t.query)?.name || t.query;

  return (
    <section className={`tab-view page boards-view${active ? "" : " inactive"}`} aria-label="Boards" inert={!active}>
      <header className="boards-head">
        {list && list.length > 0 && (
          <select
            className="input boards-pick"
            aria-label="Board"
            value={path}
            onChange={(e) => (e.target.value === "\u0000new" ? setNaming(true) : setPath(e.target.value))}
          >
            {list.map((b) => (
              <option key={b.path} value={b.path}>
                {b.name}
                {b.error ? " (cannot be read)" : ""}
              </option>
            ))}
            <option value={"\u0000new"}>New board…</option>
          </select>
        )}
        {board && <span className="boards-conn">{connection}</span>}
        <span className="spacer" />
        {board && !editing && (
          <>
            <span className="muted boards-fresh">
              {running && !refreshedAt ? "Running…" : refreshedAt ? `Refreshed ${ago(refreshedAt)}` : ""}
              {board.refreshMinutes > 0 ? ` · every ${minutes(board.refreshMinutes)}` : ""}
            </span>
            <button className="btn" onClick={() => runAll(board, false)} disabled={board.tiles.length === 0}>
              Refresh all
            </button>
            <button className="btn" onClick={() => setEditing(true)}>
              Edit layout
            </button>
            <button className="btn primary" onClick={() => setAdding(true)}>
              Add saved query
            </button>
          </>
        )}
        {board && editing && (
          <>
            <label className="boards-edit-field">
              <span className="muted">Name</span>
              <input
                className="input"
                defaultValue={board.name}
                key={board.path + board.name}
                onBlur={(e) =>
                  e.target.value.trim() &&
                  e.target.value.trim() !== board.name &&
                  save({ ...board, name: e.target.value.trim() })
                }
              />
            </label>
            <label className="boards-edit-field">
              <span className="muted">Refresh</span>
              <select
                className="input"
                value={board.refreshMinutes}
                onChange={(e) => save({ ...board, refreshMinutes: Number(e.target.value) })}
              >
                {[0, 1, 5, 15, 30, 60].map((m) => (
                  <option key={m} value={m}>
                    {m === 0 ? "Never" : `Every ${minutes(m)}`}
                  </option>
                ))}
              </select>
            </label>
            <DeleteBoard onDelete={remove} />
            <button className="btn primary" onClick={() => setEditing(false)}>
              Done
            </button>
          </>
        )}
      </header>
      {active && <UnassignedNotice connection={connection} onMoved={() => reloadList()} onToast={onToast} />}

      {error && (
        <div className="alert boards-alert" role="alert">
          {error}
        </div>
      )}

      {list && list.length === 0 && (
        <div className="boards-empty">
          <span className="strong">Boards show saved queries side by side</span>
          <span className="muted">
            Each tile is a saved query, run in a read-only transaction and shown as a number, a chart or a table. A
            board is a plain file in {dir}, so it can be shared and reviewed like the queries.
          </span>
          <button className="btn primary" onClick={() => setNaming(true)}>
            New board
          </button>
        </div>
      )}

      {board && params.length > 0 && (
        <div className="boards-params" aria-label="Shared parameters">
          <span className="strong">Shared parameters</span>
          {params.map((p) => (
            <ParamControl
              key={p.name}
              param={p}
              value={board.params[p.name] ?? (p.default || p.choices[0] || "")}
              onChange={(v) => setParam(p.name, v)}
            />
          ))}
          <span className="spacer" />
          <span className="muted">Each tile is a saved query. Parameters with the same name are filled once here.</span>
        </div>
      )}

      {board && (
        <main className="boards-grid">
          {board.tiles.length === 0 && (
            <div className="boards-empty">
              <span className="strong">{board.name} has no tiles yet</span>
              <span className="muted">Add a saved query. It shows as a number, a chart or a table, from its rows.</span>
              <button className="btn primary" onClick={() => setAdding(true)}>
                Add saved query
              </button>
            </div>
          )}
          {board.tiles.map((t, i) => (
            <Tile
              key={`${i}:${t.query}`}
              tile={t}
              title={titleOf(t)}
              run={runs[t.query]}
              editing={editing}
              first={i === 0}
              last={i === board.tiles.length - 1}
              onMenu={() => setTileMenu(i)}
              onOpen={() => openTile(t)}
              onMove={(by) => moveTile(i, by)}
              onSize={(size) => updateTile(i, { ...t, size })}
              onRemove={() => updateTile(i, null)}
            />
          ))}
        </main>
      )}

      {board && (
        <footer className="boards-foot">
          <span className="muted">
            Tiles run in read-only transactions. The board is a plain file, {dir}/{board.path}.
          </span>
          <span className="spacer" />
          <button
            className="btn"
            disabled={board.tiles.length === 0}
            onClick={() =>
              onAsk(
                `About my board "${board.name}", with tiles ${board.tiles.map((t) => `"${titleOf(t)}"`).join(", ")}: `,
              )
            }
          >
            Ask Rida about this board
          </button>
        </footer>
      )}

      {adding && board && (
        <AddTileDialog saved={saved} onBoard={queries} onAdd={addTile} onClose={() => setAdding(false)} />
      )}
      {naming && (
        <NewBoardDialog
          onClose={() => setNaming(false)}
          onCreate={async (name) => {
            setNaming(false);
            try {
              const b = await api.boards.save({ path: "", name, refreshMinutes: 5, params: {}, tiles: [] });
              await reloadList(b.path);
              onToast(`Created ${dir}/${b.path}`);
            } catch (e) {
              setError(String(e).replace(/^Error: /, ""));
            }
          }}
        />
      )}
      {tileMenu !== null && board?.tiles[tileMenu] && (
        <TileDialog
          tile={board.tiles[tileMenu]}
          title={titleOf(board.tiles[tileMenu])}
          onClose={() => setTileMenu(null)}
          onSave={(t) => {
            updateTile(tileMenu, t);
            setTileMenu(null);
          }}
          onRemove={() => {
            updateTile(tileMenu, null);
            setTileMenu(null);
          }}
          onOpen={() => {
            openTile(board.tiles[tileMenu]);
            setTileMenu(null);
          }}
        />
      )}
    </section>
  );
}

export function newTile(query: string): BoardTile {
  return {
    query,
    title: "",
    show: TileShow.ShowAuto,
    size: TileSize.SizeAuto,
    prefix: "",
    suffix: "",
    alertAbove: null,
    alertBelow: null,
    lowerIsBetter: false,
  };
}

function ago(at: number): string {
  const m = Math.floor((Date.now() - at) / 60_000);
  if (m < 1) return "just now";
  if (m < 60) return `${m} min ago`;
  return `${Math.floor(m / 60)} h ago`;
}

function minutes(m: number): string {
  return m % 60 === 0 ? `${m / 60} h` : `${m} min`;
}

function DeleteBoard({ onDelete }: { onDelete: () => void }) {
  const [sure, setSure] = useState(false);
  return sure ? (
    <>
      <span className="muted">Delete the file? Its saved queries stay.</span>
      <button className="btn danger" onClick={onDelete}>
        Delete
      </button>
      <button className="btn" onClick={() => setSure(false)}>
        Keep
      </button>
    </>
  ) : (
    <button className="btn" onClick={() => setSure(true)}>
      Delete board…
    </button>
  );
}

/** A shared parameter: buttons for a few short choices, a list for more, else a field. */
function ParamControl({
  param,
  value,
  onChange,
}: {
  param: TileParamData;
  value: string;
  onChange: (v: string) => void;
}) {
  const [draft, setDraft] = useState(value);
  useEffect(() => setDraft(value), [value]);
  const label = <span className="m">:{param.name}</span>;
  if (param.choices.length >= 2 && param.choices.length <= 4 && param.choices.every((c) => c.length <= 14)) {
    return (
      <span className="boards-param">
        {label}
        <span className="segmented" role="group" aria-label={param.name}>
          {param.choices.map((c) => (
            <button key={c} aria-pressed={c === value} onClick={() => onChange(c)}>
              {c}
            </button>
          ))}
        </span>
      </span>
    );
  }
  if (param.choices.length > 0) {
    return (
      <label className="boards-param">
        {label}
        <select className="input" value={value} onChange={(e) => onChange(e.target.value)}>
          {param.choices.map((c) => (
            <option key={c} value={c}>
              {c}
            </option>
          ))}
        </select>
      </label>
    );
  }
  return (
    <label className="boards-param">
      {label}
      <input
        className="input m"
        value={draft}
        size={Math.max(6, Math.min(24, draft.length + 1))}
        placeholder={param.type || "value"}
        onChange={(e) => setDraft(e.target.value)}
        onBlur={() => draft !== value && onChange(draft)}
        onKeyDown={(e) => e.key === "Enter" && (e.target as HTMLInputElement).blur()}
      />
    </label>
  );
}

const SHOWS: { show: TileShow; label: string }[] = [
  { show: TileShow.ShowAuto, label: "From the rows" },
  { show: TileShow.ShowNumber, label: "Number" },
  { show: TileShow.ShowLine, label: "Line" },
  { show: TileShow.ShowBars, label: "Bars" },
  { show: TileShow.ShowList, label: "Ranked list" },
  { show: TileShow.ShowTable, label: "Table" },
];

const SIZES: { size: TileSize; label: string }[] = [
  { size: TileSize.SizeAuto, label: "From what it shows" },
  { size: TileSize.SizeSmall, label: "Small" },
  { size: TileSize.SizeMedium, label: "Medium" },
  { size: TileSize.SizeLarge, label: "Large" },
];

/** How rows show when the tile does not say: from their shape. */
function autoShow(d: TileResultData): TileShow {
  return SHAPE_SHOW[
    shapeOf(
      d.columns.map((c) => c.name),
      d.rows,
    )
  ];
}

const SHAPE_SHOW: Record<Shape, TileShow> = {
  number: TileShow.ShowNumber,
  line: TileShow.ShowLine,
  bars: TileShow.ShowBars,
  list: TileShow.ShowList,
  table: TileShow.ShowTable,
};

const AUTO_SIZE: Record<string, TileSize> = {
  [TileShow.ShowNumber]: TileSize.SizeSmall,
  [TileShow.ShowLine]: TileSize.SizeLarge,
  [TileShow.ShowTable]: TileSize.SizeLarge,
  [TileShow.ShowBars]: TileSize.SizeMedium,
  [TileShow.ShowList]: TileSize.SizeMedium,
};

function Tile({
  tile,
  title,
  run,
  editing,
  first,
  last,
  onMenu,
  onOpen,
  onMove,
  onSize,
  onRemove,
}: {
  tile: BoardTile;
  title: string;
  run: Run | undefined;
  editing: boolean;
  first: boolean;
  last: boolean;
  onMenu: () => void;
  onOpen: () => void;
  onMove: (by: number) => void;
  onSize: (s: TileSize) => void;
  onRemove: () => void;
}) {
  const d = run?.data;
  let show = tile.show || (d ? autoShow(d) : TileShow.ShowNumber);
  const data =
    d && show !== TileShow.ShowNumber && show !== TileShow.ShowTable
      ? chartData(
          d.columns.map((c) => c.name),
          d.rows,
        )
      : null;
  if (d && !data && (show === TileShow.ShowLine || show === TileShow.ShowBars || show === TileShow.ShowList))
    show = TileShow.ShowTable;
  const size = tile.size || AUTO_SIZE[show] || TileSize.SizeMedium;
  const number = show === TileShow.ShowNumber;
  const file = (
    <button className="link-btn m tile-file" onClick={onOpen} title="Open in a query tab">
      {tile.query}
    </button>
  );
  const meta =
    d && !d.error
      ? `${d.rows.length.toLocaleString()}${d.truncated ? "+" : ""} ${d.rows.length === 1 ? "row" : "rows"} · ${formatMs(d.ms)}`
      : "";

  let body: React.ReactNode;
  if (!d) body = <span className="muted">Running…</span>;
  else if (d.error)
    body = (
      <div className="tile-error">
        <span className={d.busy ? "muted" : "bad"}>{d.error}</span>
        {!d.busy && !d.missing && (
          <button className="btn small" onClick={onOpen}>
            Open in a query tab
          </button>
        )}
        {d.missing && (
          <button className="btn small" onClick={onRemove}>
            Remove the tile
          </button>
        )}
      </div>
    );
  else if (number) body = <NumberBody tile={tile} d={d} />;
  else if (data && show === TileShow.ShowLine)
    body = <LineChart data={data} label={title} prefix={tile.prefix} suffix={tile.suffix} />;
  else if (data && (show === TileShow.ShowBars || (show === TileShow.ShowList && data.series.length > 1)))
    // A ranked list has room for one series; several show as grouped bars.
    body = <ColumnChart data={firstLabels(data, 24)} label={title} prefix={tile.prefix} suffix={tile.suffix} />;
  else if (data && show === TileShow.ShowList)
    body = <BarList points={pointsOf(data).slice(0, 10)} prefix={tile.prefix} suffix={tile.suffix} />;
  else body = <TableBody d={d} onOpen={onOpen} />;

  return (
    <section
      className={`tile tile-${size}${run?.running && d ? " stale" : ""}${editing ? " editing" : ""}`}
      aria-label={title}
      aria-busy={run?.running}
    >
      <div className="tile-head">
        <span className="tile-title">{title}</span>
        {!number && file}
        <span className="spacer" />
        {!number && meta && <span className="muted tile-meta">{meta}</span>}
        {!editing && (
          <button className="tile-menu" aria-label={`Tile menu for ${title}`} title="Tile settings" onClick={onMenu}>
            ⋯
          </button>
        )}
      </div>
      {body}
      {number && file}
      {editing && (
        <div className="tile-edit">
          <button
            className="btn small"
            disabled={first}
            onClick={() => onMove(-1)}
            aria-label={`Move ${title} earlier`}
          >
            ←
          </button>
          <button className="btn small" disabled={last} onClick={() => onMove(1)} aria-label={`Move ${title} later`}>
            →
          </button>
          <select
            className="input small"
            aria-label={`Size of ${title}`}
            value={tile.size}
            onChange={(e) => onSize(e.target.value as TileSize)}
          >
            {SIZES.map((s) => (
              <option key={s.size} value={s.size}>
                {s.size ? s.label : "Size: auto"}
              </option>
            ))}
          </select>
          <span className="spacer" />
          <button className="btn small" onClick={onRemove}>
            Remove
          </button>
        </div>
      )}
    </section>
  );
}

function formatMs(ms: number): string {
  return ms >= 1000 ? `${(ms / 1000).toFixed(1)} s` : `${Math.round(ms)} ms`;
}

/** The first value, large; a second column is the value before, to compare with. */
function NumberBody({ tile, d }: { tile: BoardTile; d: TileResultData }) {
  const row = d.rows[0];
  const v = row ? toNumber(row[0]) : null;
  if (!row || v === null) return <span className="tile-number muted">{row ? (row[0] ?? "NULL") : "No rows"}</span>;
  const prev = row.length > 1 ? toNumber(row[1]) : null;
  const fmt = (n: number) => formatNumber(n, tile.prefix, tile.suffix);
  let note: React.ReactNode = null;
  if (tile.alertAbove != null && v > tile.alertAbove)
    note = <span className="tile-note bad">Alert: above your limit of {fmt(tile.alertAbove)}</span>;
  else if (tile.alertBelow != null && v < tile.alertBelow)
    note = <span className="tile-note bad">Alert: below your limit of {fmt(tile.alertBelow)}</span>;
  else if (prev !== null) {
    if (v === prev) note = <span className="tile-note muted">Same as before</span>;
    else {
      const up = v > prev;
      const good = up !== !!tile.lowerIsBetter;
      const change = prev !== 0 ? Math.abs(((v - prev) / Math.abs(prev)) * 100) : null;
      const pct = change === null ? "" : change < 0.1 ? " <0.1%" : ` ${change.toFixed(1)}%`;
      note = (
        <span className={`tile-note ${good ? "ok" : "bad"}`}>
          {up ? "↑ Up" : "↓ Down"}
          {pct} from {fmt(prev)}
        </span>
      );
    }
  }
  return (
    <>
      <span className="tile-number">{fmt(v)}</span>
      {note}
    </>
  );
}

const TABLE_ROWS = 5;

function TableBody({ d, onOpen }: { d: TileResultData; onOpen: () => void }) {
  if (d.rows.length === 0) return <span className="muted">No rows.</span>;
  return (
    <>
      <div className="tile-table-wrap">
        <table className="tile-table">
          <thead>
            <tr>
              {d.columns.map((c, i) => (
                <th key={i}>{c.name}</th>
              ))}
            </tr>
          </thead>
          <tbody>
            {d.rows.slice(0, TABLE_ROWS).map((r, i) => (
              <tr key={i}>
                {r.map((v, j) => (
                  <td key={j} className={`m${v === null ? " null" : toNumber(v) !== null ? " num" : ""}`}>
                    {v ?? "NULL"}
                  </td>
                ))}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <div className="tile-table-foot">
        <span className="muted">
          Showing {Math.min(TABLE_ROWS, d.rows.length)} of {d.rows.length.toLocaleString()}
          {d.truncated ? "+" : ""}
        </span>
        <span className="spacer" />
        <button className="link-btn" onClick={onOpen}>
          Open in a query tab
        </button>
      </div>
    </>
  );
}

function useEscape(onClose: () => void) {
  useEffect(() => {
    const k = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", k);
    return () => window.removeEventListener("keydown", k);
  }, []);
}

function AddTileDialog({
  saved,
  onBoard,
  onAdd,
  onClose,
}: {
  saved: SavedQueries | null;
  onBoard: string[];
  onAdd: (q: SavedQueryData) => void;
  onClose: () => void;
}) {
  const [q, setQ] = useState("");
  useEscape(onClose);
  const words = q.toLowerCase().split(/\s+/).filter(Boolean);
  const shown = (saved?.queries ?? []).filter((x) =>
    words.every((w) => `${x.name} ${x.path} ${x.description} ${x.tags.join(" ")}`.toLowerCase().includes(w)),
  );
  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div className="modal board-dialog" role="dialog" aria-modal="true" aria-label="Add saved query">
        <span className="ai-h">Add saved query</span>
        <input
          className="input"
          autoFocus
          placeholder="Search saved queries"
          aria-label="Search saved queries"
          value={q}
          onChange={(e) => setQ(e.target.value)}
        />
        <ul className="board-add-list">
          {shown.map((x) => (
            <li key={x.path}>
              <button onClick={() => onAdd(x)}>
                <span className="strong">{x.name}</span>
                <span className="m muted">
                  {x.path}
                  {onBoard.includes(x.path) ? " · on the board" : ""}
                </span>
                {x.description && <span className="muted">{x.description}</span>}
              </button>
            </li>
          ))}
          {saved && shown.length === 0 && (
            <li className="muted">
              {saved.queries.length === 0
                ? "No saved queries yet. Save a query from a query tab with ⌘ S, then add it here."
                : "No saved query matches."}
            </li>
          )}
        </ul>
        <div className="provider-actions">
          <span className="spacer" />
          <button className="btn" onClick={onClose}>
            Cancel
          </button>
        </div>
      </div>
    </div>
  );
}

function NewBoardDialog({ onCreate, onClose }: { onCreate: (name: string) => void; onClose: () => void }) {
  const [name, setName] = useState("");
  useEscape(onClose);
  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <form
        className="modal board-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="New board"
        onSubmit={(e) => {
          e.preventDefault();
          if (name.trim()) onCreate(name.trim());
        }}
      >
        <span className="ai-h">New board</span>
        <label className="field">
          <span>Name</span>
          <input
            className="input"
            autoFocus
            value={name}
            placeholder="Shop overview"
            onChange={(e) => setName(e.target.value)}
          />
        </label>
        <div className="provider-actions">
          <span className="spacer" />
          <button type="button" className="btn" onClick={onClose}>
            Cancel
          </button>
          <button type="submit" className="btn primary" disabled={!name.trim()}>
            Create board
          </button>
        </div>
      </form>
    </div>
  );
}

function TileDialog({
  tile,
  title,
  onSave,
  onRemove,
  onOpen,
  onClose,
}: {
  tile: BoardTile;
  title: string;
  onSave: (t: BoardTile) => void;
  onRemove: () => void;
  onOpen: () => void;
  onClose: () => void;
}) {
  const [t, setT] = useState<BoardTile>(tile);
  const [above, setAbove] = useState(tile.alertAbove?.toString() ?? "");
  const [below, setBelow] = useState(tile.alertBelow?.toString() ?? "");
  useEscape(onClose);
  const limit = (s: string) => (s.trim() === "" ? null : toNumber(s));
  const bad = (s: string) => s.trim() !== "" && toNumber(s) === null;
  return (
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <form
        className="modal board-dialog"
        role="dialog"
        aria-modal="true"
        aria-label={`Tile settings for ${title}`}
        onSubmit={(e) => {
          e.preventDefault();
          if (bad(above) || bad(below)) return;
          onSave({ ...t, title: t.title.trim(), alertAbove: limit(above), alertBelow: limit(below) });
        }}
      >
        <span className="ai-h">{title}</span>
        <span className="m muted">{tile.query}</span>
        <label className="field">
          <span>
            Title <span className="muted">empty for the saved query's name</span>
          </span>
          <input className="input" value={t.title} onChange={(e) => setT({ ...t, title: e.target.value })} />
        </label>
        <div className="board-dialog-row">
          <label className="field">
            <span>Show as</span>
            <select className="input" value={t.show} onChange={(e) => setT({ ...t, show: e.target.value as TileShow })}>
              {SHOWS.map((s) => (
                <option key={s.show} value={s.show}>
                  {s.label}
                </option>
              ))}
            </select>
          </label>
          <label className="field">
            <span>Size</span>
            <select className="input" value={t.size} onChange={(e) => setT({ ...t, size: e.target.value as TileSize })}>
              {SIZES.map((s) => (
                <option key={s.size} value={s.size}>
                  {s.label}
                </option>
              ))}
            </select>
          </label>
        </div>
        <div className="board-dialog-row">
          <label className="field">
            <span>
              Before numbers <span className="muted">as €</span>
            </span>
            <input
              className="input"
              value={t.prefix}
              maxLength={8}
              onChange={(e) => setT({ ...t, prefix: e.target.value })}
            />
          </label>
          <label className="field">
            <span>
              After numbers <span className="muted">as %</span>
            </span>
            <input
              className="input"
              value={t.suffix}
              maxLength={8}
              onChange={(e) => setT({ ...t, suffix: e.target.value })}
            />
          </label>
        </div>
        <div className="board-dialog-row">
          <label className="field">
            <span>
              Alert above <span className="muted">number tiles</span>
            </span>
            <input
              className="input m"
              value={above}
              aria-invalid={bad(above)}
              onChange={(e) => setAbove(e.target.value)}
            />
          </label>
          <label className="field">
            <span>Alert below</span>
            <input
              className="input m"
              value={below}
              aria-invalid={bad(below)}
              onChange={(e) => setBelow(e.target.value)}
            />
          </label>
        </div>
        <label className="board-check">
          <input
            type="checkbox"
            checked={t.lowerIsBetter}
            onChange={(e) => setT({ ...t, lowerIsBetter: e.target.checked })}
          />
          <span>Lower is better, as for a refund rate: a fall shows as good news</span>
        </label>
        <div className="provider-actions">
          <button type="button" className="btn" onClick={onRemove}>
            Remove from board
          </button>
          <button type="button" className="btn" onClick={onOpen}>
            Open in a query tab
          </button>
          <span className="spacer" />
          <button type="button" className="btn" onClick={onClose}>
            Cancel
          </button>
          <button type="submit" className="btn primary" disabled={bad(above) || bad(below)}>
            Save
          </button>
        </div>
      </form>
    </div>
  );
}
