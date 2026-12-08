import { forwardRef, useImperativeHandle, useRef, useState } from "react";
import { envLabel } from "./ConnectForm";
import { HistoryView } from "./HistoryView";
import { LogsView } from "./LogsView";
import { FilterOp, type RoutineRef, type ColumnRef, type Environment, type DbObject, type Filter, type SessionInfo, type TableColumn } from "./api";
import { Brand } from "./Brand";
import { ObjectsSidebar } from "./ObjectsSidebar";
import { isRoutine, sameObject } from "./objects";
import type { RefLink } from "./referencedBy";
import { SchemaView } from "./SchemaView";
import { MOD, TabView, tabTitle, type TabHandle, type TabSpec } from "./TabView";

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
  const [tabs, setTabs] = useState<TabSpec[]>(() => [
    { id: newTabId(), kind: "query", title: "Query 1", initialSql: "SELECT * FROM big_table" },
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

  const active = tabs.find((t) => t.id === activeId) ?? null;
  const activeObject = active?.kind === "object" ? active.object : null;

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
    const tab: TabSpec = { id: newTabId(), kind: "object", object: o, request: { filters: filters ?? [], pickFirst, n: 1 } };
    setTabs((ts) => [...ts, tab]);
    setActiveId(tab.id);
  }

  /** Opens the schema viewer, or brings its tab forward. */
  function openSchema() {
    const open = tabs.find((t) => t.kind === "schema");
    if (open) {
      setActiveId(open.id);
      return;
    }
    const schema = schemas.includes("public") ? "public" : (schemas[0] ?? "public");
    const tab: TabSpec = { id: newTabId(), kind: "schema", schema };
    setTabs((ts) => [...ts, tab]);
    setActiveId(tab.id);
  }

  /** Opens the query history or the logs, or brings its tab forward. */
  function openSingle(kind: "history" | "logs") {
    const open = tabs.find((t) => t.kind === kind);
    if (open) {
      setActiveId(open.id);
      return;
    }
    const tab: TabSpec = { id: newTabId(), kind };
    setTabs((ts) => [...ts, tab]);
    setActiveId(tab.id);
  }

  /** Opens a new query tab, with sql in its editor; run starts it at once. */
  function newQuery(sql = "", run = false) {
    const tab: TabSpec = {
      id: newTabId(),
      kind: "query",
      title: `Query ${++queryCount.current}`,
      initialSql: sql,
      runOnOpen: run,
    };
    setTabs((ts) => [...ts, tab]);
    setActiveId(tab.id);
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
    if (target) openObject(target, [{ column: ref.column, op: FilterOp.OpEq, value }], true);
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
    };
  });

  function onKeyDown(e: React.KeyboardEvent) {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      if (canRun) activeHandle()?.run().catch(() => {});
    } else if (e.key === "Escape" && runningId) {
      e.preventDefault();
      runningHandle()?.cancel();
    }
  }

  return (
    <div className="workspace" onKeyDown={onKeyDown}>
      <header className="topbar">
        <Brand />
        <div className="conn-pill" title={`Server process ${session.processId}`}>
          <span className="dot" aria-hidden="true" />
          <span style={{ fontWeight: 500 }}>{label}</span>
          <span className="muted">PostgreSQL {session.serverVersion}</span>
        </div>
        {environment && <span className={`env-badge ${environment}`}>{envLabel(environment)}</span>}
        <div className="spacer" />
        <button className="btn" onClick={() => openSingle("history")} title="Statements you have run, on every connection">
          History
        </button>
        <button className="btn" onClick={() => openSingle("logs")} title="The server's log and Rida's own">
          Logs
        </button>
        {showObjects && (
          <button className="btn" onClick={openSchema} title="Tables, keys, indexes and DDL of a schema">
            Schema
          </button>
        )}
        <button className="btn" onClick={onDisconnect}>
          Disconnect
        </button>
        <button className="btn danger" onClick={() => runningHandle()?.cancel()} disabled={!runningId} title="Cancel (Esc)">
          Cancel <span className="kbd">Esc</span>
        </button>
        <button
          className="btn primary"
          onClick={() => activeHandle()?.run().catch(() => {})}
          disabled={!canRun}
          title={active?.kind === "query" ? undefined : "Open a query tab to run SQL"}
        >
          Run <span className="kbd">{MOD} Enter</span>
        </button>
      </header>

      <div className="workspace-body">
        {showObjects && (
          <ObjectsSidebar
            sessionId={session.id}
            reloadKey={objectsKey}
            idleKey={idleKey}
            selected={activeObject}
            columns={activeObject ? (columnsByTab[activeId] ?? null) : null}
            onSelect={(o) => openObject(o)}
            onLoaded={(objects) => {
              objectsRef.current = objects;
              const names = [...new Set(objects.filter((o) => !isRoutine(o)).map((o) => o.schema))];
              setSchemas(names.sort((a, b) => (a === "public" ? -1 : b === "public" ? 1 : a.localeCompare(b))));
            }}
          />
        )}
        <div className="workspace-main">
          <div className="tabs" role="tablist" aria-label="Open tabs">
            {tabs.map((t) => {
              const title = tabTitle(t);
              const isActive = t.id === activeId;
              return (
                <div key={t.id} className={`tab-item${isActive ? " active" : ""}`}>
                  <button
                    role="tab"
                    id={`tab-${t.id}`}
                    aria-selected={isActive}
                    aria-controls={`tabpanel-${t.id}`}
                    className={`tab-button${t.kind === "object" && isRoutine(t.object) ? " m" : ""}`}
                    title={t.kind === "object" ? `${t.object.schema}.${title}` : title}
                    onClick={() => setActiveId(t.id)}
                    onAuxClick={(e) => e.button === 1 && closeTab(t.id)}
                  >
                    {runningId === t.id && <span className="tab-running" aria-label="running" />}
                    {title}
                  </button>
                  <button className="tab-close" aria-label={`Close ${title}`} title="Close tab" onClick={() => closeTab(t.id)}>
                    ×
                  </button>
                </div>
              );
            })}
            <button className="tab-new" aria-label="New query" title="New query" onClick={() => newQuery()}>
              +
            </button>
          </div>
          <div className="tab-views">
            {tabs.map((t) =>
              t.kind === "logs" ? (
                <LogsView
                  key={t.id}
                  id={t.id}
                  active={t.id === activeId}
                  session={session}
                  busy={runningId !== null}
                  onOpenSql={(sql) => newQuery(sql)}
                />
              ) : t.kind === "history" ? (
                <HistoryView
                  key={t.id}
                  id={t.id}
                  active={t.id === activeId}
                  connectionId={connectionId}
                  busy={runningId !== null}
                  onOpen={(sql, run) => newQuery(sql, run)}
                />
              ) : t.kind === "schema" ? (
                <SchemaView
                  key={t.id}
                  id={t.id}
                  session={session}
                  schema={t.schema}
                  schemas={schemas}
                  active={t.id === activeId}
                  busyElsewhere={runningId !== null}
                  objectsKey={objectsKey}
                  onSchemaChange={(schema) => setTabs((ts) => ts.map((x) => (x.id === t.id ? { ...x, schema } : x)))}
                  onOpen={(o) => {
                    const listed = objectsRef.current.find((x) => sameObject(x, o));
                    openObject(listed ?? o);
                  }}
                />
              ) : (
              <TabView
                key={t.id}
                ref={(h) => {
                  if (h) handles.current.set(t.id, h);
                }}
                tab={t}
                session={session}
                active={t.id === activeId}
                busyElsewhere={runningId !== null && runningId !== t.id}
                objectsKey={objectsKey}
                statusTarget={statusEl}
                onRunningChange={(running) =>
                  setRunningId((r) => (running ? t.id : r === t.id ? null : r))
                }
                onEnded={(p) => {
                  // A statement without a result set (CREATE, DROP, ALTER …)
                  // may have changed the tables; SELECTs cannot.
                  if (p.state === "done" && (p.columns?.length ?? 0) === 0) setObjectsKey((k) => k + 1);
                  setIdleKey((k) => k + 1);
                }}
                onColumns={(cols) => setColumnsByTab((m) => ({ ...m, [t.id]: cols }))}
                onFollow={followRef}
                onOpenReferencing={openReferencing}
                onOpenRef={openRef}
              />
              ),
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

      <footer className="statusbar" ref={setStatusEl} />
    </div>
  );
});
