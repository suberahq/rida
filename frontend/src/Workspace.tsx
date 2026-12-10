import { forwardRef, useCallback, useEffect, useImperativeHandle, useMemo, useRef, useState } from "react";
import {
  api,
  onSavedChanged,
  engineLabel,
  onAgentOpen,
  onAgentRequest,
  onAgents,
  onAskChat,
  type WriteRequestData,
  FilterOp,
  Notify,
  ObjectKind,
  type ColumnRef,
  type DbObject,
  type Environment,
  type Filter,
  type RoutineRef,
  type SavedQueries,
  type SavedQueryData,
  type SessionInfo,
  type TableColumn,
} from "./api";
import { CommandBar, type CommandBarHandle } from "./CommandBar";
import { envLabel } from "./ConnectForm";
import { HistoryView } from "./HistoryView";
import { LogsView } from "./LogsView";
import { ActivityView } from "./ActivityView";
import { HealthView } from "./HealthView";
import { NotesView } from "./NotesView";
import { ChangeView, type ChangeOpen } from "./ChangeView";
import { PoliciesView } from "./PoliciesView";
import { AgentsView } from "./AgentsView";
import { WriteReview } from "./WriteReview";
import { ApprovalsView } from "./ApprovalsView";
import { AuditView } from "./AuditView";
import { useSettings } from "./settings";
import { chime } from "./chime";
import { AskPanel } from "./AskPanel";
import { SettingsView } from "./SettingsView";
import { BackupView } from "./BackupView";
import { RestoreView } from "./RestoreView";
import { ObjectsView } from "./ObjectsView";
import { ObjectsSidebar } from "./ObjectsSidebar";
import { Rail, unusedSections, type Section } from "./Rail";
import { initialValues } from "./saved";
import { SavedEditor, SavedView } from "./SavedView";
import { BoardsView } from "./BoardsView";
import { isRoutine, sameObject } from "./objects";
import type { RefLink } from "./referencedBy";
import { SchemaView } from "./SchemaView";
import { ResizeHandle, useSize } from "./resize";
import { StructureView } from "./StructureView";
import { ImportView } from "./ImportView";
import { MOD, TabView, tabTitle, type SavedTabRef, type TabHandle, type TabSpec } from "./TabView";

interface Props {
  session: SessionInfo;
  /** Names the connection in the header. */
  label: string;
  /** The connection's environment, shown beside its name; empty when not set. */
  environment?: Environment | "";
  /** The saved connection's ID, to tell its history from other connections'. */
  connectionId?: string;
  onDisconnect: () => void;
  /** Lists tables and views in a sidebar. Off in benchmark mode, so catalog queries stay out of the timings. */
  showObjects?: boolean;
}

/** Imperative access for the benchmark runner: the active query tab. */
export type WorkspaceHandle = TabHandle;

let nextTabId = 0;
const newTabId = () => `t${++nextTabId}`;

export const Workspace = forwardRef<WorkspaceHandle, Props>(function Workspace(
  { session, label, environment = "", connectionId = "", onDisconnect, showObjects = true },
  handle,
) {
  // Set during render, so the panels' first reads are already scoped.
  api.useSession(session.id);
  const [tabs, setTabs] = useState<TabSpec[]>(() => [
    {
      id: newTabId(),
      kind: "query",
      title: "Query 1",
      initialSql: "",
    },
  ]);
  const [activeId, setActiveId] = useState(() => tabs[0].id);
  const queryCount = useRef(1);
  // The tab whose query is running; the session runs one at a time.
  const [runningId, setRunningId] = useState<string | null>(null);
  const handles = useRef(new Map<string, TabHandle>());
  const [columnsByTab, setColumnsByTab] = useState<Record<string, TableColumn[] | null>>({});
  const [statusEl, setStatusEl] = useState<HTMLElement | null>(null);
  // Bumped after statements that may change the schema, to reload the sidebar.
  const [objectsKey, setObjectsKey] = useState(0);
  // Bumped whenever a query ends, so the sidebar can retry a failed load.
  const [idleKey, setIdleKey] = useState(0);
  // Everything the sidebar listed, to follow a foreign key to its table.
  const objectsRef = useRef<DbObject[]>([]);
  // Schemas with tables, public first, for the schema viewer.
  const [schemas, setSchemas] = useState<string[]>([]);
  const [objects, setObjects] = useState<DbObject[]>([]);
  // Which part of the app the rail shows; Tables and Query both show tabs.
  const [section, setSection] = useState<Section>("query");
  /** A backup to open on the Restore screen. */
  const [restoreRequest, setRestoreRequest] = useState<{ path: string; n: number } | null>(null);
  /** A schema change to review, and the section to go back to after. */
  const [changeRequest, setChangeRequest] = useState<ChangeOpen | null>(null);
  const changeReturn = useRef<Section>("query");
  /** The query tabs whose editor holds one schema change. */
  const [changeTabs, setChangeTabs] = useState<Set<string>>(new Set());
  const changeCallbacks = useRef(new Map<string, (yes: boolean) => void>());
  const [schema, setSchema] = useState("public");
  const [schemaFocus, setSchemaFocus] = useState<{
    name: string;
    n: number;
  } | null>(null);
  // The table the structure editor shows, over the schema page.
  const [structure, setStructure] = useState<DbObject | null>(null);
  // The schema section shows the objects page rather than the tables.
  const [objectsPage, setObjectsPage] = useState(false);
  // The table rows are being imported into, and whether its page shows
  // over the tabs. It stays open while other tabs are shown.
  const [importing, setImporting] = useState<DbObject | null>(null);
  const [showImport, setShowImport] = useState(false);
  const [saved, setSaved] = useState<SavedQueries | null>(null);
  const [savedError, setSavedError] = useState("");
  const [savedSelect, setSavedSelect] = useState<{
    path: string;
    n: number;
  } | null>(null);
  const [savedSearch, setSavedSearch] = useState(0);
  // A query tab's SQL being saved as a new saved query.
  const [saving, setSaving] = useState<{ tabId: string; sql: string } | null>(null);
  const [toast, setToast] = useState("");
  /** The agent's request the review page shows, and the page it was opened from. */
  const [reviewId, setReviewId] = useState("");
  const [reviewFrom, setReviewFrom] = useState<Section>("agents");
  /** Requests waiting for approval, shown on the rail. */
  const [waiting, setWaiting] = useState(0);
  /** A request that just came in, offered until it is opened or put off. */
  const [notice, setNotice] = useState<WriteRequestData | null>(null);
  const settings = useSettings();
  const notifyRef = useRef(settings.notify);
  notifyRef.current = settings.notify;
  // Ask Rida beside the sections, and a nudge for settings to show AI.
  const [asking, setAsking] = useState(false);
  const [askDraft, setAskDraft] = useState<{ text: string; n: number } | null>(null);
  // A chat left working with the panel closed says when it is done.
  const askingRef = useRef(asking);
  askingRef.current = asking;
  useEffect(() => {
    const working = new Set<string>();
    return onAskChat((c) => {
      if (c.sessionId !== session.id) return;
      if (c.busy) {
        working.add(c.id);
      } else if (working.delete(c.id) && !askingRef.current) {
        setToast("Ask Rida is done. Open Ask Rida to see the answer.");
      }
    });
  }, [session.id]);
  // In a narrow window the tables list hides, and opens over the tabs.
  const [listOpen, setListOpen] = useState(false);
  // Side panel widths, dragged at their inner edge and kept across launches.
  const objectsW = useSize("objects-width", 230, 170, 560);
  const rowPanelW = useSize("row-panel-width", 320, 260, 900);
  const askW = useSize("ask-width", 440, 340, 1000);
  const [settingsPage, setSettingsPage] = useState<{ page: "ai"; n: number } | null>(null);

  // Pending changes in each tab, summed for the app so closing can ask first.
  const pendingByTab = useRef(new Map<string, number>());
  const pendingCallbacks = useRef(new Map<string, (n: number) => void>());
  /** Reviews a schema change before it runs. */
  function reviewChange(sql: string, source: string, context?: string, agentRequest?: string) {
    if (section !== "change") changeReturn.current = section;
    setChangeRequest((r) => ({ sql, source, context, agentRequest, at: Date.now(), n: (r?.n ?? 0) + 1 }));
    setSection("change");
  }

  function schemaChangeFor(tabId: string) {
    let f = changeCallbacks.current.get(tabId);
    if (!f) {
      f = (yes: boolean) =>
        setChangeTabs((s) => {
          if (s.has(tabId) === yes) return s;
          const next = new Set(s);
          if (yes) next.add(tabId);
          else next.delete(tabId);
          return next;
        });
      changeCallbacks.current.set(tabId, f);
    }
    return f;
  }

  function pendingFor(tabId: string) {
    let f = pendingCallbacks.current.get(tabId);
    if (!f) {
      f = (n: number) => {
        if (n > 0) pendingByTab.current.set(tabId, n);
        else pendingByTab.current.delete(tabId);
        let sum = 0;
        for (const v of pendingByTab.current.values()) sum += v;
        api.settings.setPending(sum).catch(() => {});
      };
      pendingCallbacks.current.set(tabId, f);
    }
    return f;
  }
  useEffect(
    () => () => {
      api.settings.setPending(0).catch(() => {});
    },
    [],
  );
  // Tabs in the order they were last shown, latest last.
  const shownOrder = useRef<string[]>([]);
  const commandBar = useRef<CommandBarHandle>(null);
  const unused = useMemo(() => unusedSections(session), [session]);

  const active = tabs.find((t) => t.id === activeId) ?? null;
  // Another tab shown, or a new one opened, hides the import page.
  useEffect(() => setShowImport(false), [activeId, tabs.length]);
  const activeObject = active?.kind === "object" ? active.object : null;
  const onTabs = section === "tables" || section === "query";

  useEffect(() => {
    if (!activeId) return;
    shownOrder.current = [...shownOrder.current.filter((id) => id !== activeId), activeId];
    // The rail follows the tab: a query tab is Query, anything else Tables.
    setSection((s) => (s === "tables" || s === "query" ? (active?.kind === "query" ? "query" : "tables") : s));
  }, [activeId]);

  const [showBoard, setShowBoard] = useState<{ path: string; n: number } | null>(null);
  const reloadSaved = useCallback(async () => {
    try {
      setSaved(await api.savedQueries.list());
      setSavedError("");
    } catch (err) {
      setSavedError(err instanceof Error ? err.message : String(err));
    }
  }, []);
  useEffect(() => {
    reloadSaved();
  }, [reloadSaved, session.id]);
  // An agent may save a query while the window is open.
  useEffect(() => onSavedChanged(() => void reloadSaved()), [reloadSaved]);

  useEffect(() => {
    if (!toast) return;
    const t = setTimeout(() => setToast(""), 2500);
    return () => clearTimeout(t);
  }, [toast]);

  useEffect(() => {
    api.agents.overview().then(
      (o) => setWaiting(o.waiting),
      () => {},
    );
    const offCount = onAgents(setWaiting);
    const offNew = onAgentRequest((r) => {
      // Settings › Notify me: a banner, with a sound or without, or only
      // the count on the rail.
      const notify = notifyRef.current;
      if (notify === Notify.NotifyBadge) return;
      setNotice(r);
      if (notify === Notify.NotifyBannerSound && document.hasFocus()) chime();
    });
    return () => {
      offCount();
      offNew();
    };
  }, []);

  // A system notification clicked shows its request.
  const openReviewRef = useRef<(id: string) => void>(() => {});
  openReviewRef.current = openReview;
  useEffect(() => onAgentOpen((id) => openReviewRef.current(id)), []);

  function openReview(requestId: string) {
    setReviewId(requestId);
    setReviewFrom(section === "approvals" || section === "audit" ? section : "agents");
    setNotice(null);
    setSection("review");
  }

  /** Shows a section; Tables and Query bring forward their latest tab. */
  function show(s: Section) {
    if (unused.has(s)) return;
    // An engine with sessions to watch but no health checks: Health is
    // the activity monitor.
    if (s === "health" && !session.capabilities.Health && session.capabilities.Activity) s = "activity";
    if (s === "tables" || s === "query") {
      const wanted = (t: TabSpec) => (s === "query" ? t.kind === "query" : t.kind !== "query");
      const latest = [...shownOrder.current].reverse().find((id) => tabs.some((t) => t.id === id && wanted(t)));
      if (latest) setActiveId(latest);
      else if (s === "query") newQuery();
    }
    // Schema again, from the structure editor, goes back to the diagram.
    if (s === "schema" && section === "schema") setStructure(null);
    setSection(s);
  }

  /**
   * Opens an object in its tab, adding one if it has none. With filters,
   * an open tab reloads with them; without, it is only brought forward.
   */
  function openObject(o: DbObject, filters?: Filter[], pickFirst = false) {
    const open = tabs.find((t) => t.kind === "object" && sameObject(t.object, o));
    if (open) {
      if (filters) {
        setTabs((ts) =>
          ts.map((t) =>
            t.id === open.id && t.kind === "object" ? { ...t, request: { filters, pickFirst, n: t.request.n + 1 } } : t,
          ),
        );
      }
      setActiveId(open.id);
      return;
    }
    const tab: TabSpec = {
      id: newTabId(),
      kind: "object",
      object: o,
      request: { filters: filters ?? [], pickFirst, n: 1 },
    };
    setTabs((ts) => [...ts, tab]);
    setActiveId(tab.id);
  }

  /** Opens a new query tab, with sql in its editor; run starts it at once. */
  function newQuery(sql = "", run: boolean | "explain" = false, title?: string, saved?: SavedTabRef) {
    const tab: TabSpec = {
      id: newTabId(),
      kind: "query",
      title: title ?? `Query ${++queryCount.current}`,
      initialSql: sql,
      runOnOpen: run === true,
      explainOnOpen: run === "explain",
      saved,
    };
    setTabs((ts) => [...ts, tab]);
    setActiveId(tab.id);
    setSection("query");
  }

  /** Opens a saved query in a tab: to run, to EXPLAIN, or only to edit. */
  function openSaved(q: SavedQueryData, values: Record<string, string>, how: "run" | "explain" | "edit") {
    if (how === "explain") {
      newQuery(q.sql, "explain", `Explain · ${q.name}`, {
        query: q,
        values,
        record: false,
      });
      return;
    }
    newQuery(q.sql, how === "run", q.name, { query: q, values, record: true });
  }

  /** Saves a query tab's SQL: to its saved query when it has one, else as a new one. */
  async function saveTab(tabId: string, sql: string) {
    const t = tabs.find((x) => x.id === tabId);
    if (t?.kind !== "query") return;
    if (!t.saved?.record) {
      setSaving({ tabId, sql });
      return;
    }
    try {
      const q = await api.savedQueries.save({ ...t.saved.query, sql }, t.saved.query.path);
      setTabs((ts) =>
        ts.map((x) =>
          x.id === tabId && x.kind === "query" && x.saved ? { ...x, saved: { ...x.saved, query: q } } : x,
        ),
      );
      setToast(`Saved to ${q.path}`);
      reloadSaved();
    } catch (err) {
      setToast(`Not saved: ${err instanceof Error ? err.message : String(err)}`);
    }
  }

  /**
   * Shows the structure editor for the active table; for a view, or with
   * no table open, the schema viewer.
   */
  function showStructure() {
    if (activeObject && !isRoutine(activeObject)) {
      setSchema(activeObject.schema);
      setSchemaFocus((f) => ({ name: activeObject.name, n: (f?.n ?? 0) + 1 }));
    }
    setStructure(activeObject?.kind === ObjectKind.KindTable ? activeObject : null);
    setSection("schema");
  }

  /** Opens a table's data, as the sidebar lists it. */
  function openData(o: DbObject) {
    const listed = objectsRef.current.find((x) => sameObject(x, o));
    openObject(listed ?? o);
    setSection("tables");
  }

  /** Closes a tab, showing its neighbour: the one to the right, else the left. */
  function closeTab(id: string) {
    const i = tabs.findIndex((t) => t.id === id);
    if (i < 0) return;
    const rest = tabs.filter((t) => t.id !== id);
    setTabs(rest);
    handles.current.delete(id);
    setColumnsByTab(({ [id]: _, ...others }) => others);
    if (runningId === id) setRunningId(null);
    if (activeId === id) setActiveId(rest[Math.min(i, rest.length - 1)]?.id ?? "");
  }

  function findTable(schema: string, name: string) {
    return objectsRef.current.find((o) => !isRoutine(o) && o.schema === schema && o.name === name);
  }

  /** Opens the table a foreign key points to, filtered to the referenced row. */
  function followRef(ref: ColumnRef, value: string) {
    const target = findTable(ref.schema, ref.table);
    if (target) openObject(target, [{ column: ref.column, op: FilterOp.OpEq, value, or: false }], true);
  }

  /** Opens a table, view or routine named by a routine's dependencies. */
  function openRef(r: RoutineRef) {
    const routine = r.kind === "function" || r.kind === "procedure";
    const named = objectsRef.current.filter(
      (o) => o.schema === r.schema && o.name === r.name && isRoutine(o) === routine,
    );
    const target = (routine && named.find((o) => o.signature === r.detail)) || named[0];
    if (target) openObject(target);
  }

  /** Opens the rows of another table that point at a picked row. */
  function openReferencing(link: RefLink) {
    const target = findTable(link.ref.schema, link.ref.table);
    if (target) openObject(target, link.filters, link.count === 1);
  }

  const activeHandle = () => handles.current.get(activeId);
  const runningHandle = () => (runningId ? handles.current.get(runningId) : undefined);
  const canRun = active?.kind === "query" && runningId === null;

  useImperativeHandle(handle, () => {
    // The benchmark drives the active tab, a query tab.
    const h = () => {
      const t = activeHandle();
      if (!t) throw new Error("no active tab");
      return t;
    };
    return {
      run: (sql) => h().run(sql),
      waitEnd: () => h().waitEnd(),
      cancel: () => h().cancel(),
      scroller: () => h().scroller(),
      cache: () => h().cache(),
      progress: () => h().progress(),
      explain: () => h().explain(),
      sql: () => h().sql(),
    };
  });

  // Cmd/Ctrl K: the command bar. Cmd/Ctrl P: search saved queries.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (!(e.metaKey || e.ctrlKey) || e.altKey || e.shiftKey) return;
      if (e.key === "k") {
        e.preventDefault();
        commandBar.current?.focus();
      } else if (e.key === "p") {
        e.preventDefault();
        setSection("saved");
        setSavedSearch((n) => n + 1);
      } else if (e.key === ",") {
        e.preventDefault();
        setSection("settings");
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  function onKeyDown(e: React.KeyboardEvent) {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      if (!onTabs) return;
      e.preventDefault();
      if (canRun)
        activeHandle()
          ?.run()
          .catch(() => {});
    } else if (e.key === "Escape" && runningId) {
      e.preventDefault();
      runningHandle()?.cancel();
    }
  }

  const busy = runningId !== null;
  return (
    <div
      className="app-shell"
      onKeyDown={onKeyDown}
      style={
        {
          "--objects-w": `${objectsW.size}px`,
          "--row-panel-w": `${rowPanelW.size}px`,
          "--ask-w": `${askW.size}px`,
        } as React.CSSProperties
      }
    >
      {/* The header is the title bar: on macOS the window buttons sit at its start. */}
      <header className="topbar titlebar">
        {showObjects && onTabs && (
          <button
            className="btn icon narrow-only"
            aria-label={listOpen ? "Hide tables" : "Show tables"}
            aria-expanded={listOpen}
            title="Tables and views"
            onClick={() => setListOpen((o) => !o)}
          >
            ☰
          </button>
        )}
        <ConnectionMenu
          label={label}
          environment={environment}
          version={session.serverVersion}
          processId={session.processId}
          engine={engineLabel(session.driver)}
          unused={unused}
          onDisconnect={onDisconnect}
          onSection={show}
        />
        <CommandBar
          ref={commandBar}
          objects={objects}
          saved={saved?.queries ?? []}
          onObject={(o) => {
            openObject(o);
            setSection("tables");
          }}
          onSaved={(q) => {
            setSavedSelect((x) => ({ path: q.path, n: (x?.n ?? 0) + 1 }));
            setSection("saved");
          }}
          onSection={show}
          hidden={unused}
        />
        <button className="btn wide-only" onClick={() => newQuery()}>
          New query
        </button>
        {showObjects && (
          <button
            className="btn wide-only"
            onClick={showStructure}
            title={
              activeObject && !isRoutine(activeObject)
                ? `The structure of ${activeObject.name}`
                : "Tables, keys and indexes"
            }
          >
            Structure
          </button>
        )}
        <button
          className={`btn${asking ? " on" : ""}`}
          aria-pressed={asking}
          onClick={() => setAsking((a) => !a)}
          title="Ask about your data, or describe a change"
        >
          <span className="wide-only">Ask Rida</span>
          <span className="narrow-only">Ask</span>
        </button>
        {busy && (
          <button className="btn danger" onClick={() => runningHandle()?.cancel()} title="Cancel (Esc)">
            Cancel <span className="kbd">Esc</span>
          </button>
        )}
        {onTabs && active?.kind === "query" && changeTabs.has(active.id) && (
          <button
            className="btn"
            onClick={() => reviewChange(activeHandle()?.sql() ?? "", "a query tab")}
            title="What it locks, costs and needs, and how it changes your queries, before it runs"
          >
            Review change
          </button>
        )}
        {onTabs && active?.kind === "query" && session.capabilities.Explain && (
          <button
            className="btn"
            onClick={() => activeHandle()?.explain()}
            disabled={!canRun}
            title="Show how the database runs this statement, and what slows it"
          >
            Explain
          </button>
        )}
        {onTabs && active?.kind === "query" && (
          <button
            className="btn primary"
            onClick={() =>
              activeHandle()
                ?.run()
                .catch(() => {})
            }
            disabled={!canRun}
          >
            Run <span className="kbd">{MOD} Enter</span>
          </button>
        )}
      </header>
      <div className="app-body">
        <Rail current={section} onSelect={show} badges={{ agents: waiting }} hidden={unused} />
        <div className="workspace">
          <div className="sections-row">
            <div className="sections">
              <div
                className={`tab-view section${onTabs ? "" : " inactive"}${listOpen ? " list-open" : ""}`}
                inert={!onTabs}
              >
                {showObjects && (
                  <ObjectsSidebar
                    sessionId={session.id}
                    reloadKey={objectsKey}
                    idleKey={idleKey}
                    selected={activeObject}
                    columns={activeObject ? (columnsByTab[activeId] ?? null) : null}
                    onSelect={(o) => {
                      openObject(o);
                      setListOpen(false);
                    }}
                    saved={saved?.queries ?? []}
                    onOpenSaved={(q) => {
                      setSavedSelect((x) => ({ path: q.path, n: (x?.n ?? 0) + 1 }));
                      setSection("saved");
                    }}
                    onLoaded={(list) => {
                      objectsRef.current = list;
                      setObjects(list);
                      const names = [...new Set(list.filter((o) => !isRoutine(o)).map((o) => o.schema))];
                      const sorted = names.sort((a, b) =>
                        a === "public" ? -1 : b === "public" ? 1 : a.localeCompare(b),
                      );
                      setSchemas(sorted);
                      setSchema((cur) => (sorted.includes(cur) || sorted.length === 0 ? cur : sorted[0]));
                    }}
                  />
                )}
                {showObjects && (
                  <ResizeHandle
                    edge="right"
                    className="gap objects-resize"
                    label="Tables list width"
                    size={objectsW.size}
                    min={objectsW.min}
                    max={() => Math.min(560, window.innerWidth - 520)}
                    onSize={objectsW.set}
                    onReset={objectsW.reset}
                  />
                )}
                <div className="workspace-main" onMouseDown={() => listOpen && setListOpen(false)}>
                  <div className="tabs" role="tablist" aria-label="Open tabs">
                    {tabs.map((t) => {
                      const title = tabTitle(t);
                      const isActive = t.id === activeId && !showImport;
                      return (
                        <div key={t.id} className={`tab-item${isActive ? " active" : ""}`}>
                          <button
                            role="tab"
                            id={`tab-${t.id}`}
                            aria-selected={isActive}
                            aria-controls={`tabpanel-${t.id}`}
                            className={`tab-button${t.kind === "object" && isRoutine(t.object) ? " m" : ""}`}
                            title={t.kind === "object" ? `${t.object.schema}.${title}` : title}
                            onClick={() => {
                              setActiveId(t.id);
                              setShowImport(false);
                            }}
                            onAuxClick={(e) => e.button === 1 && closeTab(t.id)}
                          >
                            {runningId === t.id && <span className="tab-running" aria-label="running" />}
                            {title}
                          </button>
                          <button
                            className="tab-close"
                            aria-label={`Close ${title}`}
                            title="Close tab"
                            onClick={() => closeTab(t.id)}
                          >
                            ×
                          </button>
                        </div>
                      );
                    })}
                    {importing && (
                      <div className={`tab-item import-tab${showImport ? " active" : ""}`}>
                        <button
                          role="tab"
                          aria-selected={showImport}
                          className="tab-button"
                          title={`Import into ${importing.schema}.${importing.name}`}
                          onClick={() => setShowImport(true)}
                        >
                          Import · {importing.name}
                        </button>
                        <button
                          className="tab-close"
                          aria-label="Close the import"
                          title="Close the import"
                          onClick={() => {
                            setImporting(null);
                            setShowImport(false);
                          }}
                        >
                          ×
                        </button>
                      </div>
                    )}
                    <button className="tab-new" aria-label="New query" title="New query" onClick={() => newQuery()}>
                      +
                    </button>
                  </div>
                  <div className="tab-views">
                    {tabs.map((t) => (
                      <TabView
                        key={t.id}
                        ref={(h) => {
                          if (h) handles.current.set(t.id, h);
                        }}
                        tab={t}
                        rowPanel={rowPanelW}
                        session={session}
                        active={onTabs && t.id === activeId && !showImport}
                        busyElsewhere={runningId !== null && runningId !== t.id}
                        objectsKey={objectsKey}
                        statusTarget={statusEl}
                        onRunningChange={(running) => setRunningId((r) => (running ? t.id : r === t.id ? null : r))}
                        onEnded={(p) => {
                          // A statement without a result set (CREATE, DROP, ALTER …)
                          // may have changed the tables; SELECTs cannot.
                          if (p.state === "done" && (p.columns?.length ?? 0) === 0) setObjectsKey((k) => k + 1);
                          setIdleKey((k) => k + 1);
                          if (t.kind === "query" && t.saved?.record) {
                            api.savedQueries
                              .recordRun(t.saved.query.path, p.state, p.rows, p.elapsedMs, label)
                              .then(reloadSaved)
                              .catch(() => {});
                          }
                        }}
                        onColumns={(cols) => setColumnsByTab((m) => ({ ...m, [t.id]: cols }))}
                        onFollow={followRef}
                        findTable={findTable}
                        connectionName={label.includes(" · ") ? label.slice(0, label.lastIndexOf(" · ")) : label}
                        onOpenStructure={showStructure}
                        onOpenSql={(q) => newQuery(q)}
                        onPendingCount={pendingFor(t.id)}
                        onReviewChange={(q, context) => reviewChange(q, "a query plan", context)}
                        onSchemaChange={schemaChangeFor(t.id)}
                        onOpenReferencing={openReferencing}
                        onOpenRef={openRef}
                        onSave={(sql) => saveTab(t.id, sql)}
                        onOpenAISettings={() => {
                          setSettingsPage((p) => ({ page: "ai", n: (p?.n ?? 0) + 1 }));
                          setSection("settings");
                        }}
                        environment={environment}
                        onToast={setToast}
                        onImport={
                          t.kind === "object"
                            ? () => {
                                setImporting(t.object);
                                setShowImport(true);
                              }
                            : undefined
                        }
                      />
                    ))}
                    {importing && (
                      <ImportView
                        key={`${importing.schema}.${importing.name}`}
                        session={session}
                        table={importing}
                        active={onTabs && showImport}
                        environment={environment}
                        busyElsewhere={busy}
                        onClose={() => {
                          setImporting(null);
                          setShowImport(false);
                        }}
                        onOpenTable={() => {
                          const t = importing;
                          setImporting(null);
                          setShowImport(false);
                          openObject(t, []);
                          setSection("tables");
                        }}
                        onToast={setToast}
                      />
                    )}
                    {tabs.length === 0 && (
                      <div className="empty">
                        <div>
                          Open a table from the sidebar, or{" "}
                          <button className="btn small" onClick={() => newQuery()}>
                            start a new query
                          </button>
                        </div>
                      </div>
                    )}
                  </div>
                </div>
              </div>

              <SavedView
                active={section === "saved"}
                saved={saved}
                loadError={savedError}
                onReload={reloadSaved}
                connection={label}
                busy={busy}
                onRun={(q, v) => openSaved(q, v, "run")}
                onExplain={session.capabilities.Explain ? (q, v) => openSaved(q, v, "explain") : undefined}
                onOpenInEditor={(q, v) => openSaved(q, v, "edit")}
                select={savedSelect}
                focusSearch={savedSearch}
                onToast={setToast}
              />
              <BoardsView
                active={section === "boards"}
                show={showBoard}
                sessionId={session.id}
                connection={label}
                saved={saved}
                onOpen={(q, v) => openSaved(q, v, "edit")}
                onAsk={(text) => {
                  setAskDraft((d) => ({ text, n: (d?.n ?? 0) + 1 }));
                  setAsking(true);
                }}
                onToast={setToast}
              />
              {showObjects && (
                <SchemaView
                  id="schema"
                  session={session}
                  schema={schema}
                  schemas={schemas}
                  active={section === "schema" && !structure && !objectsPage}
                  busyElsewhere={busy}
                  objectsKey={objectsKey}
                  focus={schemaFocus}
                  onSchemaChange={setSchema}
                  onOpen={openData}
                  onEditStructure={(o) => setStructure(objectsRef.current.find((x) => sameObject(x, o)) ?? o)}
                  onToast={setToast}
                  onObjects={() => setObjectsPage(true)}
                  onNotes={() => show("notes")}
                />
              )}
              {showObjects && (
                <ObjectsView
                  id="objects"
                  session={session}
                  schema={schema}
                  label={label}
                  active={section === "schema" && !structure && objectsPage}
                  busyElsewhere={busy}
                  objectsKey={objectsKey}
                  objects={objects}
                  onSchemaChange={setSchema}
                  onBack={() => setObjectsPage(false)}
                  onOpen={openData}
                  onEditStructure={(o) => setStructure(objectsRef.current.find((x) => sameObject(x, o)) ?? o)}
                  onOpenSql={(sql) => newQuery(sql)}
                  onToast={setToast}
                />
              )}
              {showObjects && structure && (
                <StructureView
                  key={`${structure.schema}.${structure.name}`}
                  session={session}
                  table={structure}
                  active={section === "schema"}
                  environment={environment}
                  busyElsewhere={busy}
                  onBack={() => setStructure(null)}
                  onOpenData={() => openData(structure)}
                  onChanged={() => setObjectsKey((k) => k + 1)}
                  onToast={setToast}
                />
              )}
              <HistoryView
                id="history"
                active={section === "history"}
                connectionId={connectionId}
                busy={busy}
                onOpen={(sql, run) => newQuery(sql, run)}
                sessionId={session.id}
                onToast={setToast}
              />
              <LogsView
                id="logs"
                active={section === "logs"}
                session={session}
                busy={busy}
                onOpenSql={(sql) => newQuery(sql)}
              />
              <ActivityView id="activity" active={section === "activity"} session={session} environment={environment} />
              <NotesView
                id="notes"
                active={section === "notes"}
                session={session}
                connection={label}
                objects={objects}
                busyElsewhere={busy}
                onOpenSQL={(sql) => newQuery(sql, false, "Notes")}
                onToast={setToast}
              />
              <ChangeView
                id="change"
                active={section === "change"}
                session={session}
                environment={environment}
                connection={label.includes(" · ") ? label.slice(0, label.lastIndexOf(" · ")) : label}
                request={changeRequest}
                onOpenSql={(sql) => newQuery(sql, false, "Schema change")}
                onChanged={() => setObjectsKey((k) => k + 1)}
                onDone={() => setSection(changeReturn.current)}
                onToast={setToast}
              />
              <HealthView
                id="health"
                active={section === "health"}
                session={session}
                connection={label}
                onOpenActivity={() => show("activity")}
                onOpenSQL={(sql) => newQuery(sql, false, "Health")}
                onReview={(sql) => reviewChange(sql, "the Health dashboard")}
                onOpenTable={(schema, name) =>
                  openData(
                    findTable(schema, name) ?? {
                      schema,
                      name,
                      kind: ObjectKind.KindTable,
                      rowEstimate: -1,
                      signature: "",
                      language: "",
                      ref: "",
                    },
                  )
                }
                onAsk={(text) => {
                  setAskDraft((d) => ({ text, n: (d?.n ?? 0) + 1 }));
                  setAsking(true);
                }}
              />
              <AgentsView
                id="agents"
                active={section === "agents"}
                onReview={openReview}
                onApprovals={() => show("approvals")}
                onAudit={() => show("audit")}
                onToast={setToast}
              />
              <ApprovalsView
                id="approvals"
                active={section === "approvals"}
                onReview={openReview}
                onRules={() => show("policies")}
                onAudit={() => show("audit")}
                onToast={setToast}
              />
              <AuditView
                id="audit"
                active={section === "audit"}
                connectionId={connectionId}
                sessionId={session.id}
                onReview={openReview}
                onOpenSql={(sql) => newQuery(sql, false, "Audit")}
                onToast={setToast}
              />
              <WriteReview
                id="review"
                active={section === "review"}
                requestId={reviewId}
                connectionId={connectionId}
                onOpenSql={(sql) => newQuery(sql, false, "Agent")}
                onReviewChange={(sql, requestId) => reviewChange(sql, "an agent", undefined, requestId)}
                backLabel={
                  reviewFrom === "approvals"
                    ? "Back to Approvals"
                    : reviewFrom === "audit"
                      ? "Back to the audit log"
                      : "Back to Agents"
                }
                onBack={() => show(reviewFrom)}
                onToast={setToast}
              />
              <PoliciesView
                id="policies"
                active={section === "policies"}
                session={session}
                connection={label}
                onToast={setToast}
              />
              <BackupView
                id="backup"
                active={section === "backup"}
                session={session}
                environment={environment}
                objects={objects}
                onToast={setToast}
                onRestore={(path) => {
                  setRestoreRequest((r) => ({ path, n: (r?.n ?? 0) + 1 }));
                  show("restore");
                }}
              />
              <RestoreView
                id="restore"
                active={section === "restore"}
                session={session}
                environment={environment}
                request={restoreRequest}
                onChangedHere={() => setObjectsKey((k) => k + 1)}
                onToast={setToast}
              />
              <SettingsView
                id="settings"
                active={section === "settings"}
                openPage={settingsPage}
                sessionId={session.id}
              />
            </div>
            {asking && (
              <ResizeHandle
                edge="left"
                className="gap"
                label="Ask Rida width"
                size={askW.size}
                min={askW.min}
                max={() => window.innerWidth - 560}
                onSize={askW.set}
                onReset={askW.reset}
              />
            )}
            {asking && (
              <AskPanel
                sessionId={session.id}
                focus={
                  onTabs && activeObject && !isRoutine(activeObject)
                    ? `${activeObject.schema}.${activeObject.name}`
                    : ""
                }
                draft={askDraft}
                onSavedQuery={reloadSaved}
                onOpenBoard={(path) => {
                  setShowBoard((b) => ({ path, n: (b?.n ?? 0) + 1 }));
                  setSection("boards");
                }}
                onClose={() => setAsking(false)}
                onOpenSql={(sql) => {
                  newQuery(sql);
                  setSection("query");
                }}
                onOpenSettings={() => {
                  setSettingsPage((p) => ({ page: "ai", n: (p?.n ?? 0) + 1 }));
                  setSection("settings");
                }}
                onToast={setToast}
              />
            )}
          </div>

          <footer className={`statusbar${onTabs ? "" : " hidden"}`} ref={setStatusEl} />
        </div>
      </div>

      {saving && (
        <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && setSaving(null)}>
          <div className="modal" role="dialog" aria-modal="true" aria-label="Save query">
            <SavedEditor
              query={null}
              folders={saved?.folders ?? []}
              initialSql={saving.sql}
              onCancel={() => setSaving(null)}
              onSaved={async (q) => {
                const ref: SavedTabRef = {
                  query: q,
                  values: initialValues(q.params),
                  record: true,
                };
                setTabs((ts) =>
                  ts.map((x) =>
                    x.id === saving.tabId && x.kind === "query" ? { ...x, title: q.name, saved: ref } : x,
                  ),
                );
                setSaving(null);
                setToast(`Saved to ${q.path}`);
                await reloadSaved();
              }}
            />
          </div>
        </div>
      )}
      {notice && section !== "review" && section !== "agents" && section !== "approvals" && section !== "audit" && (
        <div className="agent-notice" role="status">
          <div className="agent-notice-head">
            <span className="agents-dot" aria-hidden="true" />
            <b>{notice.agentName} needs approval</b>
            <span className="spacer" />
            <span className="muted">now</span>
          </div>
          <span className="muted">
            {notice.connection} · {notice.reason || (notice.kind === "schema" ? "a schema change" : "a write")}
          </span>
          <div className="agent-notice-actions">
            <button className="btn primary" onClick={() => openReview(notice.id)}>
              Review
            </button>
            <button className="btn" onClick={() => setNotice(null)}>
              Later
            </button>
          </div>
        </div>
      )}
      {toast && (
        <div className="toast" role="status">
          {toast}
        </div>
      )}
    </div>
  );
});

/** The connection in use, and the way to leave it for another. */
function ConnectionMenu({
  label,
  environment,
  version,
  processId,
  engine,
  unused,
  onDisconnect,
  onSection,
}: {
  label: string;
  environment: Environment | "";
  version: string;
  processId: number;
  /** The engine's name, such as PostgreSQL. */
  engine: string;
  unused: Set<Section>;
  onDisconnect: () => void;
  onSection: (s: Section) => void;
}) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  // The bar shows the connection's name; who and where it connects to is
  // in the menu.
  const cut = label.lastIndexOf(" · ");
  const name = cut >= 0 ? label.slice(0, cut) : label;
  const address = cut >= 0 ? label.slice(cut + 3) : "";
  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => !ref.current?.contains(e.target as Node) && setOpen(false);
    window.addEventListener("mousedown", close);
    return () => window.removeEventListener("mousedown", close);
  }, [open]);
  return (
    <div className="conn-menu" ref={ref}>
      <button
        className="conn-pill"
        aria-label={`Connection ${name}`}
        title={address ? `${name} · ${address}` : name}
        aria-expanded={open}
        onClick={() => setOpen((o) => !o)}
        onKeyDown={(e) => e.key === "Escape" && setOpen(false)}
      >
        <span className={`dot ${environment}`} aria-hidden="true" />
        <span style={{ fontWeight: 500 }}>{name}</span>
        <span className="muted">
          {engine} {version}
        </span>
      </button>
      {open && (
        <div className="conn-popover" role="dialog" aria-label="Connection">
          {address && <div className="m conn-address">{address}</div>}
          <div className="muted">
            {environment ? `${envLabel(environment)} · ` : ""}
            {engine} {version}
            {processId ? ` · server process ${processId}` : ""}
          </div>
          {!unused.has("backup") && (
            <button
              className="btn"
              onClick={() => {
                setOpen(false);
                onSection("backup");
              }}
            >
              Back up…
            </button>
          )}
          {!unused.has("restore") && (
            <button
              className="btn"
              onClick={() => {
                setOpen(false);
                onSection("restore");
              }}
            >
              Restore…
            </button>
          )}
          <button className="btn" onClick={onDisconnect}>
            Disconnect and choose another
          </button>
        </div>
      )}
    </div>
  );
}
