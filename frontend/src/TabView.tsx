import { isSchemaChange } from "./change";
import {
  forwardRef,
  useCallback,
  useEffect,
  useImperativeHandle,
  useMemo,
  useRef,
  useState,
} from "react";
import { createPortal } from "react-dom";
import { Clipboard } from "@wailsio/runtime";
import { PlanView, type PlanState } from "./PlanView";
import {
  api,
  engineInfo,
  forgetProgress,
  lastProgress,
  ObjectKind,
  onProgress,
  RowChangeKind,
  type ColumnRef,
  type DbObject,
  type Filter,
  type Near,
  type Progress,
  type RoutineRef,
  type Row,
  type SavedQueryData,
  type SessionInfo,
  type SortKey,
  type StructureData,
  type TableColumn,
} from "./api";
import { BulkEdit, MAX_BULK } from "./BulkEdit";
import { CellViewer } from "./CellViewer";
import { useSettings } from "./settings";
import {
  isLostError,
  LoadingRows,
  LostPanel,
  PermissionPanel,
  RunningQuery,
  StatePanel,
} from "./States";
import {
  changeId,
  duplicateOf,
  fieldInfo,
  keyLabel,
  plural,
  rowKey,
  rowMap,
  upsertAll,
  upsertPending,
  type PendingChange,
} from "./edits";
import { PendingChanges } from "./PendingChanges";
import { RowEditor, type EditTarget } from "./RowEditor";
import {
  browseColumns,
  FilterBar,
  layoutColumns,
  type ColumnLayout,
} from "./FilterBar";
import { RoutineView } from "./RoutineView";
import { PolicyGateCard, PolicyHold, type PolicyHoldState } from "./PolicyGate";
import { FixPanel, InlineAsk, type InlineAskHandle } from "./InlineAsk";
import {
  errorText,
  errorWhere,
  ExportButton,
  StatementStrip,
  stopLine,
  type StatementRun,
} from "./Statements";
import { paramNames, paramTypes } from "./saved";
import { ParamFields } from "./SavedView";
import { Grid } from "./grid/Grid";
import { ResizeHandle, useStoredSize, type StoredSize } from "./resize";
import { RowCache } from "./grid/rowCache";
import { displayName, fmtEstimate, isRoutine } from "./objects";
import { useReferencedBy, type RefLink } from "./referencedBy";
import { RowDetails, type PickedRow } from "./RowDetails";

export const MOD = navigator.userAgent.includes("Mac") ? "⌘" : "Ctrl";

/** Rows loaded when a table or view is opened, as in the design. */

/** What a tab holds: a query with its editor, or an object from the sidebar. */
export type TabSpec =
  | {
      id: string;
      kind: "query";
      title: string;
      initialSql: string;
      runOnOpen?: boolean;
      /** Show the statement's plan on opening, instead of running it. */
      explainOnOpen?: boolean;
      /** The saved query this tab came from, and its parameter values. */
      saved?: SavedTabRef;
    }
  | { id: string; kind: "object"; object: DbObject; request: OpenRequest };

/**
 * SavedTabRef ties a query tab to a saved query. Its runs are noted on the
 * query when record is set (not for an EXPLAIN of it), and Save writes the
 * editor's SQL back to its file.
 */
export interface SavedTabRef {
  query: SavedQueryData;
  values: Record<string, string>;
  record: boolean;
}

/**
 * OpenRequest asks an object tab to (re)load with these filters. A new n
 * means a new request, so following a key into an open tab reloads it.
 */
export interface OpenRequest {
  filters: Filter[];
  /** Show the first row in the details panel once it loads. */
  pickFirst: boolean;
  n: number;
}

export function tabTitle(t: TabSpec): string {
  if (t.kind === "query") return t.title;
  return displayName(t.object);
}

interface Current {
  id: string;
  cache: RowCache;
  startedAt: number;
}

/** A function's or procedure's definition, shown in place of results. */

interface Timings {
  firstRowsMs?: number;
  cancelMs?: number;
}

/** Imperative access, for the toolbar and the benchmark runner. */
export interface TabHandle {
  /**
   * Starts sql, or the editor's text. firstRows resolves when its first rows
   * are on screen, or when it ends without rows, with the ms since the start.
   */
  run(sql?: string): Promise<{ queryId: string; firstRows: Promise<number> }>;
  /** Resolves when the current query ends. */
  waitEnd(): Promise<Progress>;
  /** Cancels the current query; resolves with the ms until it reported cancelled. */
  cancel(): Promise<number>;
  scroller(): HTMLDivElement | null;
  cache(): RowCache | null;
  progress(): Progress | null;
  /** Shows how the database runs the editor's statement, in the Plan view. */
  explain(): void;
  /** The editor's text. */
  sql(): string;
}

interface Props {
  tab: TabSpec;
  /** The row details' width, shared by every tab and dragged at its left edge. */
  rowPanel?: StoredSize;
  session: SessionInfo;
  active: boolean;
  /** Another tab's query is running; this one waits rather than cancel it. */
  busyElsewhere: boolean;
  /** Bumped when the schema may have changed. */
  objectsKey: number;
  /** The status bar, which the active tab fills. */
  statusTarget: HTMLElement | null;
  onRunningChange: (running: boolean) => void;
  onEnded: (p: Progress) => void;
  /** The opened table's columns, for the sidebar; null when there are none. */
  onColumns: (columns: TableColumn[] | null) => void;
  onFollow: (ref: ColumnRef, value: string) => void;
  /** A table of the loaded schema by name, for a foreign key's lookup. */
  findTable: (schema: string, name: string) => DbObject | undefined;
  /** Hears how many changes wait to be committed in this tab. */
  onPendingCount?: (n: number) => void;
  onOpenReferencing: (link: RefLink) => void;
  /** Opens a table, view or routine a routine's dependency names. */
  onOpenRef: (r: RoutineRef) => void;
  /** Saves a query tab's SQL: back to its saved query, or as a new one. */
  onSave: (sql: string) => void;
  /** The connection's environment: production only shows what would run. */
  environment: string;
  onToast: (text: string) => void;
  /** Starts importing rows from a file into this tab's table. */
  onImport?: () => void;
  /** Opens this tab's table in the structure editor. */
  onOpenStructure?: () => void;
  /** The connection's name, for messages about it. */
  connectionName: string;
  /** Opens SQL in a new query tab, such as an index a plan suggests. */
  onOpenSql?: (sql: string) => void;
  /** Reviews a schema change before it runs; context is the query that suggested it. */
  onReviewChange?: (sql: string, context?: string) => void;
  /** Hears whether the editor holds one schema change, which can be reviewed. */
  onSchemaChange?: (yes: boolean) => void;
  /** Opens Settings › AI, for the editor's Ask Rida bar without a model. */
  onOpenAISettings?: () => void;
}

export const ended = (p: Progress | null | undefined) =>
  !!p && p.state !== "running";

const isBusy = (err: unknown) =>
  String(err instanceof Error ? err.message : err).includes("already running");

/** The most rows, from first to last selected, that Copy reads. */
const MAX_COPY_SPAN = 10_000;

/** A value as a tab-separated field, quoted when it holds a tab, newline or quote. */
function tsvField(v: string | null): string {
  if (v === null) return "";
  return /[\t\n\r"]/.test(v) ? `"${v.replace(/"/g, '""')}"` : v;
}

/** The query editor's height at first, its least, and the least left for results. */
const EDITOR_HEIGHT = 136;
const EDITOR_MIN = 66;
const RESULTS_MIN = 150;

/**
 * TabView is one tab: a query editor with its results, a table or view's
 * rows with filters, or a routine's source. It stays mounted while another
 * tab is shown, so switching back keeps rows, filters and scroll position.
 */
export const TabView = forwardRef<TabHandle, Props>(
  function TabView(props, handle) {
    const { tab, session, active, busyElsewhere, objectsKey, statusTarget } =
      props;
    const object = tab.kind === "object" ? tab.object : null;
    const routine = object && isRoutine(object) ? object : null;
    const table = object && !routine ? object : null;

    const [sql, setSql] = useState(tab.kind === "query" ? tab.initialSql : "");
    const savedRef = tab.kind === "query" ? tab.saved : undefined;
    const savedParams = savedRef?.query.params ?? [];
    const [paramValues, setParamValues] = useState<Record<string, string>>(
      savedRef?.values ?? {},
    );
    const paramValuesRef = useRef(paramValues);
    paramValuesRef.current = paramValues;
    const queryParams = tab.kind === "query" ? paramNames(sql) : [];
    const [current, setCurrent] = useState<Current | null>(null);
    const [progress, setProgress] = useState<Progress | null>(null);
    // A query tab's last run, a result per statement, after the results
    // kept with Pin; and the one shown.
    const [runs, setRuns] = useState<StatementRun[]>([]);
    const runsRef = useRef<StatementRun[]>([]);
    const [shownRun, setShownRun] = useState("");
    // The results the runs hold, by query: kept open while they show.
    const kept = useRef(new Map<string, Current>());
    const runSeq = useRef(0);
    const [timings, setTimings] = useState<Timings>({});
    const [error, setError] = useState("");
    // A statement the connection's policy held back, and whether a dry
    // run is checking one.
    const [hold, setHold] = useState<PolicyHoldState | null>(null);
    const [gating, setGating] = useState(false);
    const [, tick] = useState(0);
    const [tableColumns, setTableColumns] = useState<TableColumn[] | null>(
      null,
    );
    const [picked, setPicked] = useState<PickedRow | null>(null);
    // Row edits waiting to be committed, the row editor, and the review.
    const [edits, setEdits] = useState<PendingChange[]>([]);
    const [editing, setEditing] = useState<EditTarget | null>(null);
    const { browseRows } = useSettings();
    // The focused column of the picked row, and the cell open in a viewer.
    const [cellCol, setCellCol] = useState<number | null>(null);
    const [viewing, setViewing] = useState<{
      index: number;
      col: number;
    } | null>(null);
    const [reviewing, setReviewing] = useState(false);
    const [structure, setStructure] = useState<StructureData | null>(null);
    const [structureN, setStructureN] = useState(0);
    // Rows picked together for a bulk change: by index, with the row a
    // Shift range runs to. The picked row is where a range starts.
    const [selection, setSelection] = useState<Set<number>>(new Set());
    const [lead, setLead] = useState<number | null>(null);
    const [bulk, setBulk] = useState<Row[] | null>(null);
    const [wantIndexes, setWantIndexes] = useState(false);
    const [filters, setFilters] = useState<Filter[]>(
      tab.kind === "object" ? tab.request.filters : [],
    );
    // How the rows are sorted and which columns show; refs so a load reads
    // the latest.
    const [sort, setSort] = useState<SortKey[]>([]);
    const [layout, setLayout] = useState<ColumnLayout | null>(null);
    // What the rows are ordered by in meaning, where the engine can.
    const [near, setNear] = useState<Near | null>(null);
    const viewRef = useRef({ sort, layout, filters, near });
    viewRef.current.filters = filters;
    const layoutTimer = useRef(0);
    // A load put off while another tab's query runs.
    const [pending, setPending] = useState<{
      filters: Filter[];
      pickFirst: boolean;
    } | null>(null);

    const pickFirstRef = useRef(false);
    // Counts loads, so only the latest one shows after an await.
    const openSeq = useRef(0);
    const scrollerRef = useRef<HTMLDivElement>(null);
    // Refs mirror state and props for callbacks that outlive a render.
    const currentRef = useRef<Current | null>(null);
    const progressRef = useRef<Progress | null>(null);
    const firstRowsWaiter = useRef<((ms: number) => void) | null>(null);
    const endWaiters = useRef<((p: Progress) => void)[]>([]);
    const cancelStarted = useRef(0);
    const busyRef = useRef(busyElsewhere);
    busyRef.current = busyElsewhere;
    const cb = useRef(props);
    cb.current = props;

    const applyProgress = useCallback((p: Progress) => {
      const cur = currentRef.current;
      if (!cur || p.queryId !== cur.id) return;
      progressRef.current = p;
      setProgress(p);
      if (ended(p)) {
        if (p.state === "cancelled" && cancelStarted.current) {
          const ms = performance.now() - cancelStarted.current;
          cancelStarted.current = 0;
          setTimings((t) => ({ ...t, cancelMs: ms }));
        }
        if (p.rows === 0) resolveFirstRows(cur);
        cb.current.onEnded(p);
        const waiters = endWaiters.current;
        endWaiters.current = [];
        waiters.forEach((w) => w(p));
      }
    }, []);

    useEffect(() => onProgress(applyProgress), [applyProgress]);

    // A closed tab lets go of its results, cancelling a query still running.
    useEffect(
      () => () => {
        runSeq.current++;
        const cur = currentRef.current;
        if (cur && !kept.current.has(cur.id)) release(cur);
        kept.current.forEach(release);
        kept.current.clear();
      },
      [],
    );

    const running = !!current && !ended(progress);
    useEffect(() => cb.current.onRunningChange(running), [running]);
    // Tick the elapsed time while a query runs.
    useEffect(() => {
      if (!running) return;
      const t = setInterval(() => tick((n) => n + 1), 100);
      return () => clearInterval(t);
    }, [running]);

    useEffect(() => cb.current.onColumns(tableColumns), [tableColumns]);

    // A query opened to run again from the history runs at once.
    useEffect(() => {
      if (tab.kind === "query" && tab.runOnOpen)
        runEditor().catch((e) => {
          if (!(e instanceof PolicyHold))
            setError(e instanceof Error ? e.message : String(e));
        });
      else if (tab.kind === "query" && tab.explainOnOpen)
        explain().catch((e) =>
          setError(e instanceof Error ? e.message : String(e)),
        );
    }, []); // once, on opening

    // Load an object tab when it opens, and again for each new request.
    const requestN = tab.kind === "object" ? tab.request.n : 0;
    useEffect(() => {
      if (tab.kind === "object")
        open(tab.request.filters, tab.request.pickFirst);
    }, [requestN]); // only a new request reloads

    // A put-off load starts once the other tab's query ends.
    useEffect(() => {
      if (pending && !busyElsewhere) open(pending.filters, pending.pickFirst);
    }, [pending, busyElsewhere]);

    function resolveFirstRows(cur: Current) {
      const ms = performance.now() - cur.startedAt;
      setTimings((t) =>
        t.firstRowsMs === undefined ? { ...t, firstRowsMs: ms } : t,
      );
      firstRowsWaiter.current?.(ms);
      firstRowsWaiter.current = null;
    }

    /**
     * Runs sql, or the editor's text, in a query tab. Its :name parameters
     * are sent as bound values; an empty one is NULL.
     */
    function run(
      text?: string,
      inRun = false,
    ): Promise<{ queryId: string; firstRows: Promise<number> }> {
      openSeq.current++;
      pickFirstRef.current = false;
      setView("results");
      const statement = text ?? sql;
      ranSql.current = statement;
      const names = paramNames(statement);
      const values =
        names.length === 0
          ? null
          : Object.fromEntries(
              names.map((n) => [n, paramValuesRef.current[n] || null]),
            );
      const types = values ? paramTypes(savedParams) : null;
      const begin = () =>
        values
          ? api.runParams(session.id, statement, values, types ?? {})
          : api.run(session.id, statement);
      if (tab.kind !== "query") return start(begin);
      if (!inRun) clearRuns();
      return checkPolicy(statement, values, types).then((ok) => {
        if (!ok) throw new PolicyHold("held by the connection's policy");
        return start(begin, inRun);
      });
    }

    /**
     * Asks the connection's policy about a statement before it runs. A
     * write that needs approval runs first in a transaction that is rolled
     * back; it and a blocked statement are held, shown instead of results.
     * Resolves true when the statement may run now.
     */
    async function checkPolicy(
      statement: string,
      values: Record<string, string | null> | null,
      types: Record<string, string> | null,
    ): Promise<boolean> {
      setHold(null);
      if (!ended(progressRef.current) && currentRef.current) return true;
      // Only a slow check, such as a dry run, shows that it is checking.
      const slow = window.setTimeout(() => setGating(true), 200);
      try {
        const g = await api.gate(session.id, statement, values, types);
        if (!g.blocked && !g.approval) return true;
        setError("");
        setHold({ gate: g, statement, values, types });
        return false;
      } catch {
        // The core checks again as it runs; let it say what is wrong.
        return true;
      } finally {
        window.clearTimeout(slow);
        setGating(false);
      }
    }

    /** Runs a held write its dry run checked, now that you approved it. */
    function commitHeld() {
      const h = hold;
      if (!h?.gate.approval) return;
      setHold(null);
      start(() =>
        api.runApproved(
          session.id,
          h.statement,
          h.values,
          h.types,
          h.gate.approval,
        ),
      ).catch(() => {});
    }

    /**
     * Loads an object tab: the rows of a table or view matching filters, or a
     * routine's source. Its own running query is cancelled first; another
     * tab's is waited for.
     */
    async function open(withFilters: Filter[], pickFirst = false) {
      if (!object) return;
      const seq = ++openSeq.current;
      setFilters(withFilters);
      setPicked(null);
      setSelection(new Set());
      setLead(null);
      pickFirstRef.current = pickFirst;
      const later = () => {
        if (seq === openSeq.current)
          setTimeout(
            () => setPending({ filters: withFilters, pickFirst }),
            150,
          );
      };
      if (busyRef.current) {
        setPending({ filters: withFilters, pickFirst });
        return;
      }
      setPending(null);
      if (!ended(progressRef.current) && currentRef.current) await cancel();
      if (seq !== openSeq.current) return;
      // A routine tab's RoutineView reads its own definition.
      if (routine) return;
      // Columns first: the sidebar lists them, and the rows are read in
      // primary key order. Without them, rows still load, unordered.
      let columns: TableColumn[] = [];
      try {
        columns = await api.columns(session.id, object);
      } catch (err) {
        if (isBusy(err)) return later();
        // The rows are what was asked for; the column list is extra.
      }
      if (seq !== openSeq.current) return;
      setTableColumns(columns);
      const orderBy = columns.filter((c) => c.primaryKey).map((c) => c.name);
      // A sort on a column since dropped is left out.
      const { sort: keys, layout: chosen } = viewRef.current;
      const view = {
        filters: withFilters,
        near: viewRef.current.near,
        sort: keys.filter(
          (k) =>
            columns.length === 0 || columns.some((c) => c.name === k.column),
        ),
        columns: browseColumns(columns, chosen),
      };
      await start(() =>
        api.browse(session.id, object, view, orderBy, browseRows),
      ).catch((err) => {
        if (isBusy(err)) return later();
        if (seq === openSeq.current)
          setError(err instanceof Error ? err.message : String(err));
      });
    }

    /** Sorts the rows again in the database; sorting stops ordering by meaning. */
    function changeSort(next: SortKey[]) {
      viewRef.current.sort = next;
      setSort(next);
      viewRef.current.near = null;
      setNear(null);
      open(viewRef.current.filters);
    }

    /** Orders the rows by meaning, nearest first, or stops. */
    function searchNear(next: Near | null) {
      viewRef.current.near = next;
      setNear(next);
      open(viewRef.current.filters);
    }

    /** Sorts by a column from its header: a click sorts by it alone, then reverses, then stops; Shift adds it. */
    function sortByHeader(column: string, add: boolean) {
      const cur = viewRef.current.sort;
      const at = cur.findIndex((k) => k.column === column);
      if (add) {
        if (at < 0) changeSort([...cur, { column, desc: false }]);
        else
          changeSort(
            cur.map((k, i) => (i === at ? { ...k, desc: !k.desc } : k)),
          );
      } else if (cur.length === 1 && at === 0) {
        changeSort(cur[0].desc ? [] : [{ column, desc: true }]);
      } else changeSort([{ column, desc: false }]);
    }

    /** Shows other columns, reading the rows again once the changes stop. */
    function changeLayout(next: ColumnLayout | null) {
      viewRef.current.layout = next;
      setLayout(next);
      clearTimeout(layoutTimer.current);
      layoutTimer.current = window.setTimeout(
        () => open(viewRef.current.filters),
        400,
      );
    }

    async function start(
      begin: () => Promise<string>,
      inRun = false,
    ): Promise<{ queryId: string; firstRows: Promise<number> }> {
      const prev = currentRef.current;
      if (prev) {
        if (!ended(progressRef.current)) throw new Error("a query is running");
        if (!kept.current.has(prev.id)) release(prev);
        currentRef.current = null;
        setCurrent(null);
      }
      // A statement run on its own ends the last run's results.
      if (!inRun) clearRuns();
      setError("");
      setTimings({});
      setPicked(null);
      setSelection(new Set());
      setLead(null);
      setProgress(null);
      progressRef.current = null;
      const startedAt = performance.now();
      const firstRows = new Promise<number>(
        (resolve) => (firstRowsWaiter.current = resolve),
      );
      let id: string;
      try {
        id = await begin();
      } catch (err) {
        if (!isBusy(err))
          setError(err instanceof Error ? err.message : String(err));
        throw err;
      }
      const cache = new RowCache((offset, limit) =>
        api.rows(id, offset, limit),
      );
      const cur = { id, cache, startedAt };
      currentRef.current = cur;
      setCurrent(cur);
      const early = lastProgress(id);
      if (early) applyProgress(early);
      return { queryId: id, firstRows };
    }

    async function cancel(): Promise<number> {
      const cur = currentRef.current;
      if (!cur || ended(progressRef.current)) return 0;
      cancelStarted.current = performance.now();
      const began = cancelStarted.current;
      const end = waitEnd();
      await api.cancel(cur.id);
      await end;
      return performance.now() - began;
    }

    /** Lets go of a result: its rows, here and on the server. */
    function release(cur: Current) {
      cur.cache.close();
      forgetProgress(cur.id);
      api.close(cur.id).catch(() => {});
    }

    function putRuns(next: StatementRun[]) {
      runsRef.current = next;
      setRuns(next);
    }

    /** Ends the last run, keeping the results pinned before it. */
    function clearRuns() {
      runSeq.current++;
      const left = runsRef.current.filter((r) => r.pinned);
      for (const r of runsRef.current) {
        if (r.pinned || !r.queryId) continue;
        // A pinned copy keeps the result.
        if (left.some((x) => x.queryId === r.queryId)) continue;
        const cur = kept.current.get(r.queryId);
        kept.current.delete(r.queryId);
        // The shown result is let go when the next one starts.
        if (cur && cur !== currentRef.current) release(cur);
      }
      if (left.length !== runsRef.current.length) putRuns(left);
    }

    /**
     * Runs the editor's statements one at a time, a result each, and
     * stops at the first that fails, is cancelled or is held by the policy.
     * Resolves once the first has started, as run does.
     */
    async function runEditor(): Promise<{
      queryId: string;
      firstRows: Promise<number>;
    }> {
      // Selected text runs instead of the whole editor.
      const chosen = selectedSql();
      const text = chosen.trim() ? chosen : sql;
      const parts = await api.statements(session.id, text).catch(() => []);
      if (parts.length === 0) return run(text === sql ? undefined : text);
      clearRuns();
      const seq = runSeq.current;
      const pins = runsRef.current.filter((r) => r.pinned);
      const batch: StatementRun[] = parts.map((p, i) => ({
        key: `${seq}-${i}`,
        sql: p.sql,
        command: p.command,
        reads: p.reads,
        state: "waiting",
        queryId: null,
        progress: null,
      }));
      const update = (i: number, patch: Partial<StatementRun>) => {
        if (seq !== runSeq.current) return;
        batch[i] = { ...batch[i], ...patch };
        putRuns([...pins, ...batch]);
      };
      putRuns([...pins, ...batch]);
      setShownRun(batch[0].key);

      let resolveFirst!: (r: {
        queryId: string;
        firstRows: Promise<number>;
      }) => void;
      let rejectFirst!: (err: unknown) => void;
      const first = new Promise<{
        queryId: string;
        firstRows: Promise<number>;
      }>((res, rej) => {
        resolveFirst = res;
        rejectFirst = rej;
      });
      void (async () => {
        let stopped = -1;
        for (let i = 0; i < batch.length; i++) {
          if (seq !== runSeq.current) return;
          update(i, { state: "running" });
          setShownRun(batch[i].key);
          let started;
          try {
            // One statement alone runs as typed, :names and all.
            started = await run(batch.length === 1 ? text : batch[i].sql, true);
          } catch (err) {
            update(i, { state: err instanceof PolicyHold ? "held" : "failed" });
            if (i === 0) rejectFirst(err);
            stopped = i;
            break;
          }
          if (i === 0) resolveFirst(started);
          const cur = currentRef.current;
          if (cur && cur.id === started.queryId) kept.current.set(cur.id, cur);
          update(i, { queryId: started.queryId });
          const end = await waitEnd();
          if (seq !== runSeq.current) return;
          const state =
            end.state === "done"
              ? "done"
              : end.state === "cancelled"
                ? "cancelled"
                : "failed";
          update(i, { state, progress: end });
          if (state !== "done") {
            stopped = i;
            break;
          }
        }
        if (stopped >= 0)
          for (let j = stopped + 1; j < batch.length; j++)
            update(j, { state: "skipped" });
        // Show what failed, or else the last result with rows.
        let pick = stopped;
        if (pick < 0) {
          pick = batch.length - 1;
          while (pick > 0 && !batch[pick].progress?.columns?.length) pick--;
          if (!batch[pick].progress?.columns?.length) pick = batch.length - 1;
        }
        if (stopped < 0 || batch[pick].queryId) showRun(batch[pick].key);
        else setShownRun(batch[pick].key);
      })();
      return first;
    }

    /** Shows one result of the run, or a pinned one. */
    function showRun(key: string) {
      const r = runsRef.current.find((x) => x.key === key);
      setShownRun(key);
      if (!r) return;
      const cur = r.queryId ? kept.current.get(r.queryId) : undefined;
      if (!cur || cur === currentRef.current) return;
      if (!ended(progressRef.current)) return;
      const prev = currentRef.current;
      if (prev && !kept.current.has(prev.id)) release(prev);
      currentRef.current = cur;
      setCurrent(cur);
      progressRef.current = r.progress;
      setProgress(r.progress);
      setPicked(null);
      setSelection(new Set());
      setLead(null);
      setError("");
      setHold(null);
    }

    /** Keeps the shown result after the next run, as its own tab. */
    function pinShown() {
      const cur = currentRef.current;
      const p = progressRef.current;
      if (!cur || !p || !ended(p)) return;
      if (runsRef.current.some((r) => r.pinned && r.queryId === cur.id)) return;
      kept.current.set(cur.id, cur);
      const from = runsRef.current.find((r) => r.queryId === cur.id);
      const pin: StatementRun = {
        key: `pin-${cur.id}`,
        sql: from?.sql ?? ranSql.current,
        command: from?.command ?? "",
        reads: from?.reads ?? true,
        state: "done",
        queryId: cur.id,
        progress: p,
        pinned: true,
      };
      const pins = runsRef.current.filter((r) => r.pinned);
      const rest = runsRef.current.filter((r) => !r.pinned);
      putRuns([...pins, pin, ...rest]);
      // The same result shows; its run tab stays where it was.
      if (!from) setShownRun(pin.key);
    }

    function unpin(key: string) {
      const r = runsRef.current.find((x) => x.key === key);
      if (!r) return;
      const next = runsRef.current.filter((x) => x.key !== key);
      putRuns(next);
      const cur = r.queryId ? kept.current.get(r.queryId) : undefined;
      if (!cur) return;
      // The run still shows the result it was pinned from.
      if (next.some((x) => x.queryId === cur.id)) {
        if (shownRun === key)
          setShownRun(next.find((x) => x.queryId === cur.id)!.key);
        return;
      }
      kept.current.delete(cur.id);
      if (cur === currentRef.current) {
        // Show another result, then let this one go.
        const other = next.find(
          (x) => x.queryId && kept.current.has(x.queryId),
        );
        if (other) showRun(other.key);
        else {
          currentRef.current = null;
          setCurrent(null);
          progressRef.current = null;
          setProgress(null);
        }
      }
      if (cur !== currentRef.current) release(cur);
    }

    function waitEnd(): Promise<Progress> {
      if (ended(progressRef.current))
        return Promise.resolve(progressRef.current!);
      return new Promise((resolve) => endWaiters.current.push(resolve));
    }

    // The query tab's plan, and whether it shows instead of the results.
    const [plan, setPlan] = useState<PlanState | null>(null);
    const [view, setView] = useState<"results" | "plan">("results");
    const inlineRef = useRef<InlineAskHandle>(null);
    const editorRef = useRef<HTMLTextAreaElement>(null);
    // Whether the editor has text selected while it has the focus, and the
    // selection it had when it lost the focus, for a Run button's click.
    const [selecting, setSelecting] = useState(false);
    const blurSel = useRef({ start: 0, end: 0, at: 0 });

    /**
     * The text selected in the editor, or "" for none. A selection counts
     * while the editor has the focus, or just after a click took it.
     */
    function selectedSql(): string {
      const ta = editorRef.current;
      if (!ta) return "";
      if (document.activeElement === ta)
        return ta.value.slice(ta.selectionStart, ta.selectionEnd);
      const b = blurSel.current;
      if (performance.now() - b.at < 1000)
        return ta.value.slice(b.start, b.end);
      return "";
    }

    /**
     * What Explain plans: the selected text, else the statement the cursor
     * is in when the editor holds several.
     */
    async function explainTarget(): Promise<string> {
      const sel = selectedSql();
      if (sel.trim()) return sel;
      const parts = await api.statements(session.id, sql).catch(() => []);
      if (parts.length <= 1) return sql;
      const ta = editorRef.current;
      const cursor =
        ta &&
        document.activeElement !== ta &&
        performance.now() - blurSel.current.at < 1000
          ? blurSel.current.start
          : (ta?.selectionStart ?? 0);
      let from = 0;
      for (const p of parts) {
        const at = sql.indexOf(p.sql, from);
        if (at < 0) break;
        from = at + p.sql.length;
        // The statement runs to its semicolon.
        const end = sql.indexOf(";", from);
        if (cursor <= (end < 0 ? sql.length : end + 1)) return p.sql;
      }
      return parts[parts.length - 1].sql;
    }
    /** The statement last run, which a fix corrects. */
    const ranSql = useRef("");

    /**
     * Puts a suggested statement in the editor, and runs it if asked. A fix
     * replaces only the statement it corrects, when the editor holds it
     * once, and runs only it.
     */
    function acceptSuggestion(next: string, runIt: boolean, replaces?: string) {
      const at = replaces ? sql.indexOf(replaces) : -1;
      const alone = at >= 0 && replaces && sql.indexOf(replaces, at + 1) < 0;
      setSql(
        alone
          ? sql.slice(0, at) + next + sql.slice(at + replaces.length)
          : next,
      );
      editorRef.current?.focus();
      if (runIt)
        run(next).catch((e) => {
          if (!(e instanceof PolicyHold))
            setError(e instanceof Error ? e.message : String(e));
        });
    }

    // ⌘ I asks Rida in the active query tab, as in the design.
    useEffect(() => {
      if (!active || tab.kind !== "query") return;
      const onKey = (e: KeyboardEvent) => {
        if (
          (e.metaKey || e.ctrlKey) &&
          !e.altKey &&
          !e.shiftKey &&
          e.key.toLowerCase() === "i"
        ) {
          e.preventDefault();
          inlineRef.current?.focus();
        }
      };
      window.addEventListener("keydown", onKey);
      return () => window.removeEventListener("keydown", onKey);
    }, [active, tab.kind]);
    const explainCall = useRef<{ cancel: () => void } | null>(null);

    async function explain() {
      const statement = await explainTarget();
      if (!statement.trim()) return;
      explainCall.current?.cancel();
      const names = paramNames(statement);
      const values =
        names.length === 0
          ? null
          : Object.fromEntries(
              names.map((n) => [n, paramValuesRef.current[n] || null]),
            );
      setView("plan");
      setPlan({ state: "running" });
      const call = api.explain(
        session.id,
        statement,
        values,
        paramTypes(savedParams),
      );
      explainCall.current = call;
      call.then(
        (p) => {
          if (explainCall.current === call) setPlan({ state: "done", plan: p });
        },
        (e) => {
          if (explainCall.current !== call) return;
          const msg = String(e instanceof Error ? e.message : e);
          setPlan(
            /cancel/i.test(msg) && !/canceling statement/i.test(msg)
              ? { state: "cancelled" }
              : { state: "error", error: msg },
          );
        },
      );
    }
    useEffect(() => () => explainCall.current?.cancel(), []);

    const isChange = tab.kind === "query" && isSchemaChange(sql);
    const onSchemaChange = props.onSchemaChange;
    useEffect(() => onSchemaChange?.(isChange), [isChange, onSchemaChange]);

    useImperativeHandle(handle, () => ({
      sql: () => sql,
      explain,
      run: (text) =>
        text === undefined && tab.kind === "query" ? runEditor() : run(text),
      waitEnd,
      cancel,
      scroller: () => scrollerRef.current,
      cache: () => currentRef.current?.cache ?? null,
      progress: () => progressRef.current,
    }));

    const columns = progress?.columns ?? [];
    const shownPick =
      picked && current && picked.queryId === current.id ? picked : null;
    const referencedBy = useReferencedBy(
      session.id,
      table,
      columns,
      shownPick,
      objectsKey,
    );
    const keyCols = useMemo(
      () => (tableColumns ?? []).filter((c) => c.primaryKey),
      [tableColumns],
    );
    const editable =
      !!table &&
      table.kind === ObjectKind.KindTable &&
      session.capabilities.EditRows &&
      keyCols.length > 0 &&
      !!current &&
      columns.length > 0;
    // Some columns hidden: the rows on screen are not whole.
    const partial =
      !!tableColumns &&
      layoutColumns(tableColumns, layout).length < tableColumns.length;
    const fields = useMemo(
      () =>
        structure && tableColumns
          ? fieldInfo(columns, tableColumns, structure.columns)
          : null,
      [structure, tableColumns, columns],
    );
    // Pending edits are marked in the grid by key, so the marks stay right
    // when the rows are read again.
    const markByKey = useMemo(
      () =>
        new Map(
          edits
            .filter((e) => e.change.kind !== RowChangeKind.RowInsert)
            .map((e) => [
              JSON.stringify(e.change.key),
              e.change.kind as string,
            ]),
        ),
      [edits],
    );
    const markOf = useCallback(
      (row: Row) => {
        if (markByKey.size === 0) return undefined;
        const k = rowKey(columns, row, keyCols);
        return k ? markByKey.get(JSON.stringify(k)) : undefined;
      },
      [markByKey, columns, keyCols],
    );

    // The editor and the review need the table's structure: its defaults,
    // generated columns and allowed values.
    const needStructure =
      (!!editing ||
        !!viewing ||
        reviewing ||
        !!bulk ||
        selection.size > 1 ||
        wantIndexes) &&
      !!table &&
      !structure;
    useEffect(() => {
      if (!needStructure || !table) return;
      if (busyElsewhere) return;
      let live = true;
      api.structure
        .read(session.id, table)
        .then((st) => live && setStructure(st))
        .catch((err) => {
          if (!live) return;
          if (isBusy(err))
            setTimeout(() => live && setStructureN((n) => n + 1), 200);
          else
            props.onToast(
              `Could not read ${table.name}: ${err instanceof Error ? err.message : String(err)}`,
            );
        });
      return () => {
        live = false;
      };
    }, [needStructure, structureN, busyElsewhere]);

    const onPendingCount = props.onPendingCount;
    useEffect(
      () => onPendingCount?.(edits.length),
      [edits.length, onPendingCount],
    );
    useEffect(() => () => onPendingCount?.(0), [onPendingCount]);

    // Queries that failed for a lost connection, since reconnected.
    const [recovered, setRecovered] = useState<Set<string>>(new Set());
    /** Once a lost connection is back, a table reads its rows again; a query waits to be run. */
    function reconnected(queryId: string) {
      if (table) open(viewRef.current.filters);
      else setRecovered((r) => new Set(r).add(queryId));
    }

    // New rows: an open cell would point at another row.
    useEffect(() => setViewing(null), [current?.id]);

    /** Stages a new value for one cell, joined to the row's other edits. */
    function applyCell(index: number, column: string, v: string | null) {
      const row = current?.cache.get(index);
      const key = row && rowKey(columns, row, keyCols);
      if (!row || !key) return;
      const original = rowMap(columns, row);
      setEdits((es) =>
        upsertPending(
          es,
          {
            id: changeId(RowChangeKind.RowUpdate, key),
            change: {
              kind: RowChangeKind.RowUpdate,
              key,
              values: { [column]: v },
              original,
            },
            label: keyLabel(key),
          },
          true,
        ),
      );
      props.onToast(
        `${column} of ${keyLabel(key)} changed; review and commit with the other edits`,
      );
    }

    /** A cell's value as it would be committed: a pending edit's, else as read. */
    function cellValue(row: Row, column: string): string | null {
      const key = rowKey(columns, row, keyCols);
      const i = columns.findIndex((c) => c.name === column);
      const read = row[i] ?? null;
      if (!key) return read;
      const id = JSON.stringify(key);
      const p = edits.find(
        (e) =>
          e.change.kind === RowChangeKind.RowUpdate &&
          JSON.stringify(e.change.key) === id,
      );
      const vals = p?.change.values ?? {};
      return column in vals ? (vals[column] ?? null) : read;
    }

    function editRow(index: number) {
      setReviewing(false);
      setEditing({ mode: "update", index });
    }

    /** The selected rows in grid order, reading any that left the cache. */
    async function selectedRows(): Promise<Row[]> {
      if (!current) return [];
      const cur = current;
      const idx = [...selection].sort((a, b) => a - b);
      const missing = idx.filter((i) => !cur.cache.get(i));
      const fetched = new Map<number, Row>();
      for (let k = 0; k < missing.length;) {
        let j = k;
        while (j + 1 < missing.length && missing[j + 1] === missing[j] + 1) j++;
        const rows = await api.rows(
          cur.id,
          missing[k],
          missing[j] - missing[k] + 1,
        );
        rows.forEach((r, n) => fetched.set(missing[k] + n, r));
        k = j + 1;
      }
      return idx
        .map((i) => cur.cache.get(i) ?? fetched.get(i))
        .filter((r): r is Row => !!r);
    }

    function withRows(fn: (rows: Row[]) => void) {
      selectedRows()
        .then(fn)
        .catch((err) =>
          props.onToast(
            `Could not read the selected rows: ${err instanceof Error ? err.message : String(err)}`,
          ),
        );
    }

    function openBulk() {
      if (selection.size < 2) return;
      withRows(setBulk);
    }

    /** Clears the selection after its rows went to the pending changes. */
    function addSelected(changes: PendingChange[], what: string) {
      setEdits((es) => upsertAll(es, changes, true));
      setSelection(new Set());
      setLead(null);
      setBulk(null);
      props.onToast(`${what}; review them before committing`);
    }

    function deleteSelected() {
      withRows((rows) => {
        const group = { id: `bulk:${Date.now()}`, label: "deleted together" };
        const changes: PendingChange[] = [];
        for (const r of rows) {
          const key = rowKey(columns, r, keyCols);
          if (!key) continue;
          changes.push({
            id: changeId(RowChangeKind.RowDelete, key),
            change: {
              kind: RowChangeKind.RowDelete,
              key,
              values: null,
              original: rowMap(columns, r),
            },
            label: keyLabel(key),
            group,
          });
        }
        addSelected(
          changes,
          `Marked ${plural(changes.length, "row")} for deletion`,
        );
      });
    }

    function duplicateSelected() {
      if (!fields) return;
      withRows((rows) => {
        const n = Date.now();
        const group = { id: `bulk:${n}`, label: "copies of selected rows" };
        const changes: PendingChange[] = rows.map((r, i) => ({
          id: changeId(RowChangeKind.RowInsert, null, n + i),
          change: {
            kind: RowChangeKind.RowInsert,
            key: null,
            values: duplicateOf(fields, rowMap(columns, r)),
            original: null,
          },
          label: "new row",
          group,
        }));
        addSelected(
          changes,
          changes.length === 1
            ? "Added 1 copy"
            : `Added ${changes.length} copies`,
        );
      });
    }

    /**
     * Copies the selected rows, the focused cell, or the picked row, as
     * text a spreadsheet pastes into cells: tab-separated, with a header
     * row for rows. NULL is an empty cell.
     */
    async function copySelection() {
      const cur = currentRef.current;
      if (!cur) return;
      const names = columns.map((c) => c.name);
      let rows: Row[];
      if (selection.size > 0) {
        const picked = [...selection].sort((a, b) => a - b);
        const first = picked[0];
        const last = picked[picked.length - 1];
        if (last - first >= MAX_COPY_SPAN) {
          props.onToast(
            `Copy takes up to ${MAX_COPY_SPAN.toLocaleString()} rows; export the result instead.`,
          );
          return;
        }
        const got = await api.rows(cur.id, first, last - first + 1);
        rows = picked.map((i) => got[i - first]).filter(Boolean);
      } else if (shownPick && cellCol !== null) {
        const v = shownPick.values[cellCol];
        await writeClipboard(v ?? "", "Copied the value");
        return;
      } else if (shownPick) {
        rows = [shownPick.values];
      } else return;
      const text = [names, ...rows]
        .map((r) => r.map(tsvField).join("\t"))
        .join("\n");
      await writeClipboard(
        text,
        rows.length === 1 ? "Copied 1 row" : `Copied ${rows.length} rows`,
      );
    }

    async function writeClipboard(text: string, done: string) {
      try {
        // The app's clipboard, not the page's: the rows are read first,
        // and the page may only write while a key press is handled.
        await Clipboard.SetText(text);
        props.onToast(done);
      } catch {
        props.onToast("Could not copy to the clipboard");
      }
    }

    /** Grid shortcuts for editing; true when e was one. */
    function onShortcut(e: React.KeyboardEvent): boolean {
      const mod = e.metaKey || e.ctrlKey;
      const key = e.key.toLowerCase();
      if (mod && !e.altKey && key === "e") {
        e.preventDefault();
        if (selection.size > 1) openBulk();
        else if (shownPick) editRow(shownPick.index);
        return true;
      }
      if (mod && !e.altKey && key === "n") {
        e.preventDefault();
        addRow();
        return true;
      }
      if (mod && !e.altKey && key === "a") {
        e.preventDefault();
        const n = Math.min(progress?.rows ?? 0, browseRows);
        setSelection(new Set(Array.from({ length: n }, (_, i) => i)));
        setLead(null);
        return true;
      }
      if (e.key === "Escape" && selection.size > 0) {
        e.preventDefault();
        setSelection(new Set());
        setLead(null);
        return true;
      }
      return false;
    }

    function addRow() {
      setReviewing(false);
      setEditing({ mode: "insert", n: Date.now(), from: {} });
    }

    function editPending(p: PendingChange) {
      if (p.change.kind === RowChangeKind.RowInsert) {
        setReviewing(false);
        setEditing({ mode: "insert", n: Number(p.id.split(":")[1]), from: {} });
      } else if (current) {
        // Find the row among those read, which may have moved since.
        const want = JSON.stringify(p.change.key);
        const rows = Math.min(progress?.rows ?? 0, browseRows);
        for (let i = 0; i < rows; i++) {
          const r = current.cache.get(i);
          const k = r && rowKey(columns, r, keyCols);
          if (k && JSON.stringify(k) === want) return editRow(i);
        }
        props.onToast(
          `${p.label} is not among the rows shown; change the filters to find it`,
        );
      }
    }

    /**
     * Commits pending edits, with the editor's current one, in one
     * transaction. Resolves with an error to show, or "" when committed.
     */
    async function commitEdits(
      chosen: PendingChange[],
      saveUndo: boolean,
      confirm = "",
    ): Promise<string> {
      if (!table || chosen.length === 0) return "";
      try {
        const done = await api.edits.apply(
          session.id,
          table,
          chosen.map((c) => c.change),
          confirm,
        );
        const ids = new Set(chosen.map((c) => c.id));
        setEdits((es) => es.filter((e) => !ids.has(e.id)));
        setEditing(null);
        setReviewing(false);
        props.onToast(
          `Committed ${plural(chosen.length, "change")} to ${table.name}`,
        );
        if (done.undoFile) {
          props.onToast(
            `Kept the undo script as ${done.undoFile}, as the connection's policy asks`,
          );
        } else if (saveUndo && done.undo.length > 0) {
          api.edits
            .saveUndo(`${table.schema}.${table.name}`, done.undo)
            .then(
              (path) =>
                path && props.onToast(`Saved the undo script to ${path}`),
            )
            .catch((err) =>
              props.onToast(
                `Undo script not saved: ${err instanceof Error ? err.message : String(err)}`,
              ),
            );
        }
        open(filters);
        return "";
      } catch (err) {
        const text = err instanceof Error ? err.message : String(err);
        // "change 2: …" names the change by its place in the list.
        return text.replace(/^change (\d+): /, (m, n) => {
          const c = chosen[Number(n) - 1];
          return c ? `${c.label}: ` : m;
        });
      }
    }

    const elapsed =
      progress && ended(progress)
        ? progress.elapsedMs
        : current
          ? performance.now() - current.startedAt
          : 0;
    const state = progress?.state ?? (current ? "running" : "");
    const lineCount = Math.max(1, sql.split("\n").length);
    // The editor's height is dragged at its lower edge and kept for every tab.
    const [editorH, setEditorH, resetEditorH] = useStoredSize(
      "editor-height",
      EDITOR_HEIGHT,
      EDITOR_MIN,
      4000,
    );
    const tabMainRef = useRef<HTMLDivElement>(null);
    const lineNumbersRef = useRef<HTMLDivElement>(null);

    const shownItem = runs.find((r) => r.key === shownRun);
    let body: React.ReactNode;
    if (shownItem && shownItem.state === "skipped") {
      body = (
        <div className="empty">
          {stopLine(runs)} This statement did not run.
        </div>
      );
    } else if (hold) {
      body = (
        <PolicyGateCard
          hold={hold}
          connection={props.connectionName}
          production={props.environment === "production"}
          onCommit={commitHeld}
          onCancel={() => setHold(null)}
          onReview={
            props.onReviewChange
              ? () => props.onReviewChange?.(hold.statement)
              : undefined
          }
        />
      );
    } else if (gating) {
      body = (
        <LoadingRows label="Dry run, in a transaction that is rolled back…" />
      );
    } else if (pending) {
      body = (
        <div className="empty">
          Waiting for the running query to finish. Esc cancels it.
        </div>
      );
    } else if (
      current &&
      progress?.queryId === current.id &&
      progress.state === "running" &&
      progress.rows === 0
    ) {
      // The column names come before the rows; until rows arrive there
      // is nothing for a grid to show.
      body = (
        <LoadingRows
          key={current.id}
          label={table ? "Loading rows…" : "Running…"}
          onCancel={() => void cancel()}
        />
      );
    } else if (current && columns.length > 0) {
      body = (
        <Grid
          key={current.id}
          layoutKey={
            table ? `grid:${table.schema}.${table.name}` : `grid:tab:${tab.id}`
          }
          persistLayout={!!table}
          columns={columns}
          rowCount={progress?.rows ?? 0}
          cache={current.cache}
          scrollerRef={scrollerRef}
          onFirstRows={() => {
            resolveFirstRows(current);
            const first = pickFirstRef.current
              ? current.cache.get(0)
              : undefined;
            pickFirstRef.current = false;
            if (first)
              setPicked({ queryId: current.id, index: 0, values: first });
          }}
          selectedRow={lead ?? shownPick?.index ?? null}
          selectedCol={cellCol}
          onSelectCol={setCellCol}
          onOpenCell={(index, col) => {
            const values = current.cache.get(index);
            if (!values) return;
            setPicked({ queryId: current.id, index, values });
            setCellCol(col);
            setViewing({ index, col });
          }}
          selection={selection}
          sort={table ? sort : undefined}
          onSortColumn={table ? sortByHeader : undefined}
          markOf={markOf}
          onSelectRow={(index, how) => {
            if (how === "range" && editable && shownPick) {
              // Shift: every row from the picked one to this one.
              const next = new Set<number>();
              const a = Math.min(shownPick.index, index);
              const b = Math.max(shownPick.index, index);
              for (let i = a; i <= b; i++) next.add(i);
              setSelection(next);
              setLead(index);
              return;
            }
            if (how === "toggle" && editable) {
              // Cmd or Ctrl: add the row to the selection, or take it out.
              setSelection((sel) => {
                const next = new Set(
                  sel.size === 0 && shownPick ? [shownPick.index] : sel,
                );
                if (next.has(index)) next.delete(index);
                else next.add(index);
                return next;
              });
            } else setSelection(new Set());
            setLead(null);
            // A row still loading has nothing to show yet.
            const values = current.cache.get(index);
            if (values) setPicked({ queryId: current.id, index, values });
          }}
        />
      );
      if (progress?.state === "done" && progress.rows === 0 && table) {
        body =
          filters.length > 0 ? (
            <StatePanel
              icon="filter"
              title="No rows match these filters"
              actions={
                <button className="btn" onClick={() => open([])}>
                  Clear filters
                </button>
              }
            >
              {table.name} has rows; none of them pass every filter.
            </StatePanel>
          ) : (
            <StatePanel
              icon="table"
              title={`${table.name} has no rows`}
              actions={
                table.kind === ObjectKind.KindTable && (
                  <>
                    {editable && (
                      <button className="btn primary" onClick={addRow}>
                        Add a row
                      </button>
                    )}
                    {props.onImport && session.capabilities.Import && (
                      <button className="btn" onClick={props.onImport}>
                        Import a file
                      </button>
                    )}
                    {props.onOpenStructure && (
                      <button className="btn" onClick={props.onOpenStructure}>
                        Open structure
                      </button>
                    )}
                  </>
                )
              }
            >
              {table.kind === ObjectKind.KindTable
                ? `The table exists and has ${plural(tableColumns?.length ?? columns.length, "column")}.`
                : `The ${table.kind === ObjectKind.KindView ? "view" : "relation"} returns no rows now.`}
            </StatePanel>
          );
      }
    } else if (progress?.state === "failed" && progress.lost) {
      body = recovered.has(progress.queryId) ? (
        <div className="message">
          Reconnected. Run the query again with {MOD} Enter.
        </div>
      ) : (
        <LostPanel
          key={progress.queryId}
          sessionId={session.id}
          name={props.connectionName}
          pending={edits.length}
          error={progress.error}
          onReconnected={() => reconnected(progress.queryId)}
        />
      );
    } else if (
      progress?.state === "failed" &&
      progress.code === "42501" &&
      table
    ) {
      body = (
        <PermissionPanel
          schema={table.schema}
          name={table.name}
          role={session.user}
          error={progress.error}
          onToast={props.onToast}
        />
      );
    } else if (progress?.state === "failed" && tab.kind === "query") {
      const failed = progress;
      const item = runs.find((r) => r.queryId === failed.queryId);
      const statement = item?.sql ?? ranSql.current;
      const where =
        paramNames(statement).length === 0
          ? errorWhere(statement, failed.position)
          : "";
      body = (
        <div className="failed-panel">
          <div className="error-card" role="alert">
            <b>{errorText(failed.error)}</b>
            {(where || failed.code) && (
              <span className="m">
                {[where, failed.code && `SQLSTATE ${failed.code}`]
                  .filter(Boolean)
                  .join(" · ")}
              </span>
            )}
          </div>
          <FixPanel
            sessionId={session.id}
            sql={statement}
            error={failed.error}
            code={failed.code}
            onApply={(fixed, runIt) =>
              acceptSuggestion(fixed, runIt, statement)
            }
            onAskFix={() => inlineRef.current?.fix(statement, failed.error)}
          />
          {item?.reads && (
            <span className="muted">
              Nothing was changed. The statement was read-only.
            </span>
          )}
        </div>
      );
    } else if (progress?.state === "failed") {
      body = <div className="message failed">{progress.error}</div>;
    } else if (progress && ended(progress)) {
      body = (
        <div className="message">
          {progress.state === "cancelled"
            ? "Cancelled."
            : progress.tag || "Done."}
        </div>
      );
    } else if (error && table && isLostError(error)) {
      body = (
        <LostPanel
          key={error}
          sessionId={session.id}
          name={props.connectionName}
          pending={edits.length}
          error={error}
          onReconnected={() => open(viewRef.current.filters)}
        />
      );
    } else if (error && table && /permission denied/i.test(error)) {
      body = (
        <PermissionPanel
          schema={table.schema}
          name={table.name}
          role={session.user}
          error={error}
          onToast={props.onToast}
        />
      );
    } else if (error && table) {
      body = <div className="message failed">{error}</div>;
    } else if (running && tab.kind === "query") {
      body = (
        <RunningQuery
          key={current?.id}
          sessionId={session.id}
          pid={session.processId}
          watch={session.capabilities.Activity}
          onCancel={() => void cancel()}
        />
      );
    } else if (running || table) {
      body = (
        <LoadingRows
          label={table ? "Loading rows…" : "Running…"}
          onCancel={running ? () => void cancel() : undefined}
        />
      );
    } else {
      body = <div className="empty">Run a query with {MOD} Enter.</div>;
    }

    const meta = current && !pending && (
      <span className="results-meta">
        {rowsLabel(progress?.rows ?? 0, filters.length > 0 ? null : table)} ·{" "}
        {fmtMs(elapsed)}
      </span>
    );

    return (
      <div
        className={`tab-view${active ? "" : " inactive"}`}
        role="tabpanel"
        id={`tabpanel-${tab.id}`}
        aria-labelledby={`tab-${tab.id}`}
        inert={!active}
      >
        {routine ? (
          <RoutineView
            routine={routine}
            session={session}
            busyElsewhere={busyElsewhere}
            objectsKey={objectsKey}
            onOpenRef={props.onOpenRef}
          />
        ) : (
          <>
            <div className="tab-main" ref={tabMainRef}>
              {tab.kind === "query" && (
                <>
                  <InlineAsk
                    ref={inlineRef}
                    sessionId={session.id}
                    sql={sql}
                    onAccept={acceptSuggestion}
                    onOpenSettings={props.onOpenAISettings}
                  />
                  <div className="editor-card" style={{ height: editorH }}>
                    {selecting && (
                      <span className="editor-hint" aria-live="polite">
                        {MOD} Enter runs the selected text
                      </span>
                    )}
                    <div
                      className="line-numbers m"
                      aria-hidden="true"
                      ref={lineNumbersRef}
                    >
                      {Array.from({ length: lineCount }, (_, i) => (
                        <div key={i}>{i + 1}</div>
                      ))}
                    </div>
                    <textarea
                      ref={editorRef}
                      onSelect={(e) =>
                        setSelecting(
                          e.currentTarget.selectionStart !==
                            e.currentTarget.selectionEnd,
                        )
                      }
                      onBlur={(e) => {
                        blurSel.current = {
                          start: e.currentTarget.selectionStart,
                          end: e.currentTarget.selectionEnd,
                          at: performance.now(),
                        };
                        setSelecting(false);
                      }}
                      value={sql}
                      onChange={(e) => setSql(e.target.value)}
                      onScroll={(e) => {
                        // The line numbers follow the text.
                        if (lineNumbersRef.current)
                          lineNumbersRef.current.scrollTop =
                            e.currentTarget.scrollTop;
                      }}
                      spellCheck={false}
                      autoCapitalize="off"
                      autoCorrect="off"
                      aria-label={
                        engineInfo(session.driver)?.queryLanguage || "SQL"
                      }
                      placeholder={`${engineInfo(session.driver)?.queryLanguage || "SELECT"} …`}
                    />
                  </div>
                  <ResizeHandle
                    edge="bottom"
                    className="editor-resize"
                    label="Editor height"
                    size={editorH}
                    min={EDITOR_MIN}
                    max={() =>
                      (tabMainRef.current?.clientHeight ?? 600) - RESULTS_MIN
                    }
                    onSize={setEditorH}
                    onReset={resetEditorH}
                  />
                  {queryParams.length > 0 && (
                    <div className="params-bar" aria-label="Parameters">
                      <ParamFields
                        params={queryParams.map(
                          (n) =>
                            savedParams.find((p) => p.name === n) ?? {
                              name: n,
                              type: "",
                              default: "",
                              choices: [],
                            },
                        )}
                        values={paramValues}
                        onChange={(n, v) =>
                          setParamValues((x) => ({ ...x, [n]: v }))
                        }
                      />
                      <span className="muted">
                        Sent as bound values; empty is NULL.
                      </span>
                    </div>
                  )}
                  <div className="results-bar">
                    {plan ? (
                      <div
                        className="results-switch"
                        role="tablist"
                        aria-label="Results or plan"
                      >
                        <button
                          role="tab"
                          aria-selected={view === "results"}
                          className={view === "results" ? "on" : ""}
                          onClick={() => setView("results")}
                        >
                          Results
                        </button>
                        <button
                          role="tab"
                          aria-selected={view === "plan"}
                          className={view === "plan" ? "on" : ""}
                          onClick={() => setView("plan")}
                        >
                          Plan
                        </button>
                      </div>
                    ) : (
                      <span className="results-title">Results</span>
                    )}
                    <button
                      className="btn small"
                      onClick={() => props.onSave(sql)}
                      disabled={!sql.trim()}
                      title={
                        savedRef?.record
                          ? `Save to ${savedRef.query.path}`
                          : "Keep this query as a .sql file in your saved queries"
                      }
                    >
                      {savedRef?.record ? "Save" : "Save query…"}
                    </button>
                    <div className="spacer" />
                    {meta}
                  </div>
                  {runs.length > 1 && (
                    <StatementStrip
                      runs={runs}
                      shown={shownRun}
                      locked={edits.length > 0 || running}
                      onShow={showRun}
                      onUnpin={unpin}
                    />
                  )}
                </>
              )}
              {table && (
                <FilterBar
                  sessionId={session.id}
                  object={table}
                  view={{
                    filters,
                    sort,
                    near,
                    columns: browseColumns(tableColumns ?? [], layout),
                  }}
                  layout={layout}
                  columns={
                    tableColumns && tableColumns.length > 0
                      ? tableColumns
                      : columns.map((c) => ({ ...c, primaryKey: false }))
                  }
                  indexes={structure?.indexes ?? null}
                  onWantIndexes={() => setWantIndexes(true)}
                  onFilters={(next) => open(next)}
                  onSort={changeSort}
                  onLayout={changeLayout}
                  onNear={
                    session.capabilities.SearchByMeaning
                      ? searchNear
                      : undefined
                  }
                  meta={
                    <>
                      {meta}
                      {table.kind === ObjectKind.KindTable &&
                        session.capabilities.Import &&
                        props.onImport && (
                          <button
                            className="btn small"
                            onClick={props.onImport}
                            title={`Add rows to ${table.name} from a CSV or Excel file`}
                          >
                            Import
                          </button>
                        )}
                      {editable && (
                        <button className="btn small" onClick={addRow}>
                          Add row
                        </button>
                      )}
                      {current &&
                        ended(progress) &&
                        (progress?.columns?.length ?? 0) > 0 && (
                          <ExportButton
                            queryId={current.id}
                            name={table.name}
                            onToast={props.onToast}
                          />
                        )}
                    </>
                  }
                />
              )}
              {tab.kind === "query" && view === "plan" && plan ? (
                <PlanView
                  plan={plan}
                  onCancel={() => explainCall.current?.cancel()}
                  onRetry={explain}
                  onOpenSql={(q) => props.onOpenSql?.(q)}
                  onReview={
                    props.onReviewChange
                      ? (q) => props.onReviewChange?.(q, sql)
                      : undefined
                  }
                />
              ) : (
                <div
                  className="results"
                  onKeyDown={(e) => {
                    // Cmd C copies rows or a cell, unless text is selected.
                    if (
                      (e.metaKey || e.ctrlKey) &&
                      !e.altKey &&
                      e.key.toLowerCase() === "c" &&
                      !(
                        e.target instanceof HTMLInputElement ||
                        e.target instanceof HTMLTextAreaElement
                      ) &&
                      !window.getSelection()?.toString() &&
                      (selection.size > 0 || shownPick)
                    ) {
                      e.preventDefault();
                      void copySelection();
                      return;
                    }
                    if (editable && onShortcut(e)) return;
                    // E edits the picked row, as in the design.
                    if (
                      e.key === "e" &&
                      !e.metaKey &&
                      !e.ctrlKey &&
                      !e.altKey &&
                      editable &&
                      shownPick &&
                      !(
                        e.target instanceof HTMLInputElement ||
                        e.target instanceof HTMLTextAreaElement
                      )
                    ) {
                      e.preventDefault();
                      editRow(shownPick.index);
                    }
                  }}
                >
                  {body}
                </div>
              )}
              {tab.kind === "query" &&
                view === "results" &&
                current &&
                ended(progress) &&
                !hold &&
                (runs.filter((r) => !r.pinned).length > 1 ||
                  (progress?.columns?.length ?? 0) > 0) && (
                  <div className="results-foot">
                    <span className="muted">
                      {runs.filter((r) => !r.pinned).length > 1 &&
                        stopLine(runs)}
                    </span>
                    <div className="spacer" />
                    {progress?.state === "done" &&
                      (progress.columns?.length ?? 0) > 0 &&
                      !runs.some(
                        (r) => r.pinned && r.queryId === current.id,
                      ) && (
                        <button
                          className="btn small"
                          onClick={pinShown}
                          title="Keep this result after the next run, as its own tab"
                        >
                          Pin this result
                        </button>
                      )}
                    {(progress?.columns?.length ?? 0) > 0 && (
                      <ExportButton
                        queryId={current.id}
                        name={tabTitle(tab)}
                        onToast={props.onToast}
                      />
                    )}
                  </div>
                )}
              {selection.size > 1 && (
                <div
                  className="selection-bar"
                  role="toolbar"
                  aria-label="Selected rows"
                >
                  <span className="pill sel">
                    {plural(selection.size, "row")} selected
                  </span>
                  {selection.size > MAX_BULK && (
                    <span className="warn">
                      A commit takes at most {MAX_BULK} rows.
                    </span>
                  )}
                  <div className="spacer" />
                  <button
                    className="btn small"
                    onClick={openBulk}
                    title={`Set a column of every selected row (${MOD} E)`}
                  >
                    Edit {plural(selection.size, "row")}{" "}
                    <span className="kbd">{MOD} E</span>
                  </button>
                  <button
                    className="btn small"
                    onClick={duplicateSelected}
                    disabled={!fields || partial}
                    title={
                      partial
                        ? "Show all columns to copy rows whole"
                        : undefined
                    }
                  >
                    Duplicate
                  </button>
                  <button className="btn small danger" onClick={deleteSelected}>
                    Delete
                  </button>
                  <button
                    className="btn small"
                    onClick={() => {
                      setSelection(new Set());
                      setLead(null);
                    }}
                  >
                    Clear
                  </button>
                </div>
              )}
              {edits.length > 0 && (
                <div className="pending-bar" role="status">
                  <span className="pill changed">
                    {plural(edits.length, "pending change")}
                  </span>
                  <span className="muted">not sent to the database yet</span>
                  <div className="spacer" />
                  <button className="btn small" onClick={() => setEdits([])}>
                    Discard
                  </button>
                  <button
                    className="btn small"
                    onClick={() => setReviewing(true)}
                  >
                    Review and commit
                  </button>
                </div>
              )}
            </div>
            {shownPick && props.rowPanel && (
              <ResizeHandle
                edge="left"
                className="gap"
                label="Row details width"
                size={props.rowPanel.size}
                min={props.rowPanel.min}
                max={() =>
                  (tabMainRef.current?.parentElement?.clientWidth ?? 1200) - 360
                }
                onSize={props.rowPanel.set}
                onReset={props.rowPanel.reset}
              />
            )}
            {shownPick && (
              <RowDetails
                row={shownPick}
                columns={columns}
                table={table}
                tableColumns={tableColumns}
                onClose={() => setPicked(null)}
                onFollow={props.onFollow}
                referencedBy={referencedBy}
                onOpenReferencing={props.onOpenReferencing}
                onEdit={editable ? () => editRow(shownPick.index) : undefined}
                pendingKind={markOf(shownPick.values)}
                sessionId={session.id}
                onSimilar={(() => {
                  if (
                    !table ||
                    !session.capabilities.SearchByMeaning ||
                    keyCols.length !== 1
                  )
                    return undefined;
                  const at = columns.findIndex(
                    (c) => c.name === keyCols[0].name,
                  );
                  const key = at < 0 ? null : shownPick.values[at];
                  if (key == null) return undefined;
                  return () => searchNear({ text: "", key });
                })()}
              />
            )}
            {viewing &&
              current &&
              (() => {
                const row = current.cache.get(viewing.index);
                const column = columns[viewing.col];
                // A table's cell waits for its structure: what it may hold.
                if (!row || !column || (table && tableColumns && !fields))
                  return null;
                const field =
                  fields?.find((f) => f.name === column.name) ?? null;
                const key = editable ? rowKey(columns, row, keyCols) : null;
                return (
                  <CellViewer
                    key={`${viewing.index}:${viewing.col}`}
                    session={session}
                    findTable={props.findTable}
                    column={column}
                    field={field}
                    value={cellValue(row, column.name)}
                    rowLabel={key ? keyLabel(key) : `row ${viewing.index + 1}`}
                    editable={!!key && !!field && !field.readOnly}
                    onApply={(v) => applyCell(viewing.index, column.name, v)}
                    onClose={() => {
                      setViewing(null);
                      scrollerRef.current?.focus();
                    }}
                    onToast={props.onToast}
                  />
                );
              })()}
            {editing && table && current && tableColumns && (
              <RowEditor
                session={session}
                table={table}
                environment={props.environment}
                columns={columns}
                tableColumns={tableColumns}
                fields={fields}
                cache={current.cache}
                rowCount={progress?.rows ?? 0}
                target={editing}
                pending={edits}
                busyElsewhere={busyElsewhere}
                onTarget={(t) => {
                  setEditing(t);
                  if (t.mode === "update") {
                    const values = current.cache.get(t.index);
                    if (values)
                      setPicked({
                        queryId: current.id,
                        index: t.index,
                        values,
                      });
                  }
                }}
                onPending={(p) => setEdits((es) => upsertPending(es, p))}
                onRemovePending={(id) =>
                  setEdits((es) => es.filter((e) => e.id !== id))
                }
                onCommit={(cur) =>
                  commitEdits(cur ? upsertPending(edits, cur) : edits, false)
                }
                onReview={() => {
                  setEditing(null);
                  setReviewing(true);
                }}
                onClose={() => setEditing(null)}
                onFollow={props.onFollow}
              />
            )}
            {bulk && table && tableColumns && (
              <BulkEdit
                session={session}
                table={table}
                columns={columns}
                tableColumns={tableColumns}
                fields={fields}
                rows={bulk}
                busyElsewhere={busyElsewhere}
                onAdd={(changes) =>
                  addSelected(
                    changes,
                    `Added ${plural(changes.length, "update")}`,
                  )
                }
                onClose={() => setBulk(null)}
              />
            )}
            {reviewing && table && (
              <PendingChanges
                session={session}
                table={table}
                environment={props.environment}
                pending={edits}
                busyElsewhere={busyElsewhere}
                onRevert={(ids) =>
                  setEdits((es) => es.filter((e) => !ids.includes(e.id)))
                }
                onDiscardAll={() => {
                  setEdits([]);
                  setReviewing(false);
                }}
                onEdit={editPending}
                connectionName={props.connectionName}
                onCommit={(ids, saveUndo, confirm) =>
                  commitEdits(
                    edits.filter((e) => ids.includes(e.id)),
                    saveUndo,
                    confirm,
                  )
                }
                onClose={() => setReviewing(false)}
                onToast={props.onToast}
              />
            )}
          </>
        )}
        {active &&
          statusTarget &&
          createPortal(
            <>
              {state && <span className={`badge ${state}`}>{state}</span>}
              {progress?.truncated && (
                <span className="badge truncated">
                  truncated at the spool limit
                </span>
              )}
              {timings.firstRowsMs !== undefined && (
                <span>First rows {fmtMs(timings.firstRowsMs)}</span>
              )}
              {timings.cancelMs !== undefined && (
                <span>Cancel {fmtMs(timings.cancelMs)}</span>
              )}
              {current && (
                <span className="muted">
                  {current.cache.stats.cachedRows === 1
                    ? "1 row"
                    : `${fmtInt(current.cache.stats.cachedRows)} rows`}{" "}
                  held in the view
                </span>
              )}
              <div className="spacer" />
              {error && <span className="error">{error}</span>}
              {progress?.tag && progress.state === "done" && (
                <span className="muted m">{progress.tag}</span>
              )}
            </>,
            statusTarget,
          )}
      </div>
    );
  },
);

export function fmtMs(ms: number): string {
  return ms < 1000 ? `${Math.round(ms)} ms` : `${(ms / 1000).toFixed(2)} s`;
}

/** A definition with line numbers, read-only, as in the design's function viewer. */
export function SourceView({ text, label }: { text: string; label: string }) {
  const lines = text.replace(/\n$/, "").split("\n");
  return (
    <div className="source m" role="region" aria-label={label} tabIndex={0}>
      {lines.map((line, i) => (
        <div key={i} className="source-line">
          <span className="source-n" aria-hidden="true">
            {i + 1}
          </span>
          <span>{line}</span>
        </div>
      ))}
    </div>
  );
}

/** "1,000 rows", or "1,000 of about 1.2M rows" when an unfiltered table has more. */
function rowsLabel(rows: number, table: DbObject | null): string {
  const total = table?.rowEstimate ?? -1;
  if (total > rows)
    return `${fmtInt(rows)} of about ${fmtEstimate(total)} rows`;
  return rows === 1 ? "1 row" : `${fmtInt(rows)} rows`;
}

function fmtInt(n: number): string {
  return n.toLocaleString("en-US");
}
