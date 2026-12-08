// Thin wrappers over the generated Wails bindings, plus the progress event
// stream. Everything that crosses into Go goes through this file.
import { Events } from "@wailsio/runtime";
import * as Bench from "../bindings/github.com/suberahq/rida/cmd/app/benchservice";
import * as Connections from "../bindings/github.com/suberahq/rida/cmd/app/connectionservice";
import * as HistorySvc from "../bindings/github.com/suberahq/rida/cmd/app/historyservice";
import * as LogSvc from "../bindings/github.com/suberahq/rida/cmd/app/logservice";
import * as Queries from "../bindings/github.com/suberahq/rida/cmd/app/queryservice";
import * as SavedSvc from "../bindings/github.com/suberahq/rida/cmd/app/savedservice";
import type {
  ActivityEntry,
  ConnectForm,
  ConnectResult,
  ServerLogResult,
} from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type { Progress, SessionInfo } from "../bindings/github.com/suberahq/rida/internal/core/models";
import type {
  Grant,
  RoutineArg,
  RoutineInfo,
  RoutineRef,
  TryResult,
  LogChunk,
  LogCursor,
  LogLine,
  Column,
  ColumnRef,
  $Object as DbObject,
  Filter,
  ForeignKey,
  IndexInfo,
  Reference,
  SchemaInfo,
  Select,
  SortKey,
  TableColumn,
  TableInfo,
  ColumnChange,
  StructColumn,
  StructConstraint,
  StructIndex,
  StructTrigger,
  StructurePlan,
  TableStructure,
  RowChange,
  RowProblem,
  RowsPlan,
} from "../bindings/github.com/suberahq/rida/internal/driver/models";
import { FilterOp, ObjectKind, RowChangeKind } from "../bindings/github.com/suberahq/rida/internal/driver/models";
import type {
  Connection,
  HistoryEntry,
  SavedList,
  SavedParam,
  SavedQuery,
} from "../bindings/github.com/suberahq/rida/internal/store/models";
import { Environment } from "../bindings/github.com/suberahq/rida/internal/store/models";
import { HistoryAdded, QueryProgress } from "../bindings/events";

export type {
  Grant,
  RoutineArg,
  RoutineRef,
  ActivityEntry,
  LogCursor,
  LogLine,
  ServerLogResult,
  Column,
  ColumnRef,
  Connection,
  HistoryEntry,
  ConnectForm,
  ConnectResult,
  DbObject,
  Filter,
  Progress,
  Reference,
  SchemaInfo,
  Select,
  SessionInfo,
  SortKey,
  TableColumn,
  TableInfo,
  ColumnChange,
  StructColumn,
  StructConstraint,
  StructIndex,
  StructTrigger,
  StructurePlan,
  TableStructure,
  RowChange,
  RowProblem,
};
export { Environment, FilterOp, ObjectKind, RowChangeKind };

/** A saved query with its lists present. */
export type SavedQueryData = Omit<SavedQuery, "tags" | "params"> & { tags: string[]; params: SavedParamData[] };
export type SavedParamData = Omit<SavedParam, "choices"> & { choices: string[] };
export interface SavedQueries {
  /** Where the files are, as the user would write it: "~/rida/queries". */
  dir: string;
  folders: string[];
  queries: SavedQueryData[];
}

function savedData(q: SavedQuery): SavedQueryData {
  return {
    ...q,
    tags: q.tags ?? [],
    params: (q.params ?? []).map((p) => ({ ...p, choices: p.choices ?? [] })),
  };
}

/** RoutineInfo with every list present, as api.routine returns it. */
export type RoutineData = Omit<RoutineInfo, "args" | "dependsOn" | "usedBy" | "grants"> & {
  args: RoutineArg[];
  dependsOn: RoutineRef[];
  usedBy: RoutineRef[];
  grants: Grant[];
};
/** TryResult with its lists present. */
export type TryData = Omit<TryResult, "columns" | "rows"> & { columns: Column[]; rows: (string | null)[][] };

/** A server log read with its lines present, as api.logs.server returns it. */
export interface ServerLogRead extends Omit<ServerLogResult, "chunk"> {
  chunk: Omit<LogChunk, "lines"> & { lines: LogLine[] };
}
/** A line of Rida's own log with its attributes present. */
export type ActivityLine = Omit<ActivityEntry, "attrs"> & { attrs: string[] };

/** SchemaInfo with every list present, as api.schema returns it. */
export interface SchemaData {
  name: string;
  tables: SchemaTable[];
  foreignKeys: (Omit<ForeignKey, "columns" | "refColumns"> & { columns: string[]; refColumns: string[] })[];
}
export interface SchemaTable extends Omit<TableInfo, "columns" | "indexes"> {
  columns: TableColumn[];
  indexes: (Omit<IndexInfo, "columns"> & { columns: string[] })[];
}

/** A row as display text; null is SQL NULL. */
export type Row = (string | null)[];

export const api = {
  drivers: async () => (await Connections.Drivers()) ?? [],
  saved: async () => (await Connections.Saved()) ?? [],
  connect: (f: ConnectForm) => Connections.Connect(f),
  /** Saves the connection without connecting; an empty password keeps the saved one. */
  save: (f: ConnectForm) => Connections.Save(f),
  /** Connects with the form's settings and disconnects again; saves nothing. */
  test: (f: ConnectForm) => Connections.Test(f),
  /** Saves a copy of a connection, password included, named "<name> copy". */
  duplicate: (id: string) => Connections.Duplicate(id),
  /** Removes a saved connection and its keychain password. */
  remove: (id: string) => Connections.Delete(id),
  disconnect: (sessionId: string) => Connections.Disconnect(sessionId),

  run: (sessionId: string, sql: string) => Queries.Run(sessionId, sql),
  cancel: (queryId: string) => Queries.Cancel(queryId),
  close: (queryId: string) => Queries.Close(queryId),
  /**
   * Starts reading up to limit rows of a table or view: the chosen columns
   * (all when none), matching the filters, sorted by sort then orderBy;
   * returns the query ID, like run.
   */
  browse: (sessionId: string, o: DbObject, view: BrowseView, orderBy: string[], limit: number) =>
    Queries.Browse(sessionId, { schema: o.schema, name: o.name, ...view, orderBy, limit }),
  /** The statement browsing with these filters and sort runs, with the values written in, for reading. */
  previewSelect: (sessionId: string, o: DbObject, view: BrowseView) =>
    Queries.PreviewSelect(sessionId, { schema: o.schema, name: o.name, ...view, orderBy: [], limit: 1 }),
  /** Every table of a schema with its columns, indexes, sizes and DDL, and the foreign keys between them. */
  schema: async (sessionId: string, schema: string): Promise<SchemaData> => {
    const s = await Queries.Schema(sessionId, schema);
    return {
      name: s.name,
      tables: (s.tables ?? []).map((t) => ({
        ...t,
        columns: t.columns ?? [],
        indexes: (t.indexes ?? []).map((ix) => ({ ...ix, columns: ix.columns ?? [] })),
      })),
      foreignKeys: (s.foreignKeys ?? []).map((fk) => ({
        ...fk,
        columns: fk.columns ?? [],
        refColumns: fk.refColumns ?? [],
      })),
    };
  },
  /** A function or procedure's arguments, dependencies, grants and call stats. */
  routine: async (sessionId: string, o: DbObject): Promise<RoutineData> => {
    const r = await Queries.Routine(sessionId, o);
    return {
      ...r,
      args: r.args ?? [],
      dependsOn: r.dependsOn ?? [],
      usedBy: r.usedBy ?? [],
      grants: r.grants ?? [],
    };
  },
  /** Runs a function read-only; a null argument is NULL, trailing nulls keep defaults. */
  tryRoutine: async (sessionId: string, o: DbObject, args: (string | null)[]): Promise<TryData> => {
    const r = await Queries.TryRoutine(sessionId, o, args);
    return { ...r, columns: r.columns ?? [], rows: (r.rows ?? []).map((row) => row ?? []) };
  },
  /** The foreign keys in any table that point at the table o. */
  references: async (sessionId: string, o: DbObject): Promise<Reference[]> =>
    (await Queries.References(sessionId, o)) ?? [],
  /** Counts rows matching each select's filters, up to max+1; -1 where a count timed out or failed. */
  countRows: async (sessionId: string, sels: Select[], max: number): Promise<number[]> =>
    (await Queries.CountRows(sessionId, sels, max)) ?? [],
  /** The columns of a table or view, in their defined order. */
  columns: async (sessionId: string, o: DbObject): Promise<TableColumn[]> =>
    (await Queries.Columns(sessionId, o)) ?? [],
  /** The source of a function or procedure from objects. */
  definition: (sessionId: string, o: DbObject) => Queries.Definition(sessionId, o),
  /** Tables, views, functions and procedures, sorted by schema and name. */
  objects: async (sessionId: string): Promise<DbObject[]> => (await Queries.Objects(sessionId)) ?? [],
  rows: async (queryId: string, offset: number, limit: number): Promise<Row[]> =>
    ((await Queries.Rows(queryId, offset, limit)) ?? []).map((r) => r ?? []),

  structure: {
    /** A table's columns with their keys, and its indexes, constraints and triggers. */
    read: async (sessionId: string, o: DbObject): Promise<StructureData> => {
      const s = await Queries.Structure(sessionId, o);
      return {
        ...s,
        columns: (s.columns ?? []).map((c) => ({
          ...c,
          keys: c.keys ?? [],
          views: c.views ?? [],
          choices: c.choices ?? [],
          checks: c.checks ?? [],
        })),
        indexes: s.indexes ?? [],
        constraints: s.constraints ?? [],
        triggers: s.triggers ?? [],
        views: s.views ?? [],
      };
    },
    /** What the changes would run and cost; changes nothing. */
    plan: async (sessionId: string, o: DbObject, changes: ColumnChange[]) =>
      planData(await Queries.PlanStructure(sessionId, o, changes)),
    /** Runs the changes in one transaction; refused on production. */
    apply: async (sessionId: string, o: DbObject, changes: ColumnChange[]) =>
      planData(await Queries.ApplyStructure(sessionId, o, changes)),
    /** Asks where to save the statements as a migration; "" when cancelled. */
    saveMigration: (table: string, summary: string, statements: string[]) =>
      Queries.SaveMigration(table, summary, statements),
  },
  /** Row edits from the table browser. */
  edits: {
    /** What committing the changes would run and set off, and what would fail; changes nothing. */
    check: async (sessionId: string, o: DbObject, changes: RowChange[]) =>
      rowsPlanData(await Queries.CheckRows(sessionId, o, changes)),
    /** Commits the changes in one transaction; refused on production. */
    apply: async (sessionId: string, o: DbObject, changes: RowChange[]) => {
      const r = await Queries.ApplyRows(sessionId, o, changes);
      return { plan: rowsPlanData(r.plan), undo: r.undo ?? [] };
    },
    /** Asks where to save an undo script; "" when cancelled. */
    saveUndo: (table: string, statements: string[]) => Queries.SaveUndo(table, statements),
  },
  /** Asks where to save a schema diagram as SVG; "" when cancelled. */
  saveDiagram: (schema: string, svg: string) => Queries.SaveDiagram(schema, svg),
  bench: Bench,
  logs: {
    /** Reads the server's log from a cursor; the zero cursor starts near the end. */
    server: async (sessionId: string, cur: LogCursor): Promise<ServerLogRead> => {
      const r = await LogSvc.ServerLog(sessionId, cur);
      return { ...r, chunk: { ...r.chunk, lines: r.chunk.lines ?? [] } };
    },
    /** Rida's own log lines after seq. */
    activity: async (seq: number): Promise<ActivityLine[]> =>
      ((await LogSvc.Activity(seq)) ?? []).map((e) => ({ ...e, attrs: e.attrs ?? [] })),
  },
  /** Starts sql with each :name in it sent as values[name]; null is NULL. */
  runParams: (sessionId: string, sql: string, values: Record<string, string | null>, types: Record<string, string>) =>
    Queries.RunParams(sessionId, sql, values, types),
  savedQueries: {
    list: async (): Promise<SavedQueries> => {
      const l: SavedList = await SavedSvc.List();
      return { dir: l.dir, folders: l.folders ?? [], queries: (l.queries ?? []).map(savedData) };
    },
    /** Writes q, as a new file when oldPath is empty. */
    save: async (q: SavedQueryData, oldPath: string) => savedData(await SavedSvc.Save(q as SavedQuery, oldPath)),
    import: async (fileName: string, text: string, folder: string) =>
      savedData(await SavedSvc.Import(fileName, text, folder)),
    remove: (path: string) => SavedSvc.Delete(path),
    newFolder: (folder: string) => SavedSvc.NewFolder(folder),
    setFavorite: (path: string, on: boolean) => SavedSvc.SetFavorite(path, on),
    recordRun: (path: string, state: string, rows: number, elapsedMs: number, connection: string) =>
      SavedSvc.RecordRun(path, state, rows, elapsedMs, connection),
  },
  history: {
    /** Every recorded statement, newest first. */
    list: async (): Promise<HistoryEntry[]> => (await HistorySvc.List()) ?? [],
    clear: () => HistorySvc.Clear(),
  },
};

/** A table's structure with its lists present. */
export type StructColumnData = Omit<StructColumn, "keys" | "views" | "choices" | "checks"> & {
  keys: string[];
  views: string[];
  choices: string[];
  checks: string[];
};
export type StructureData = Omit<TableStructure, "columns" | "indexes" | "constraints" | "triggers" | "views"> & {
  columns: StructColumnData[];
  indexes: StructIndex[];
  constraints: StructConstraint[];
  triggers: StructTrigger[];
  views: string[];
};
/** How a table is browsed: which columns, which rows, in what order. */
export interface BrowseView {
  filters: Filter[];
  sort: SortKey[];
  columns: string[];
}
/** What committing row changes would do, with its lists present. */
export interface RowsPlanData {
  statements: string[];
  problems: RowProblem[];
  triggers: string[];
  effects: string[];
}

function rowsPlanData(p: RowsPlan): RowsPlanData {
  return {
    statements: p.statements ?? [],
    problems: p.problems ?? [],
    triggers: p.triggers ?? [],
    effects: p.effects ?? [],
  };
}

export type PlanData = Omit<StructurePlan, "statements" | "warnings"> & { statements: string[]; warnings: string[] };

function planData(p: StructurePlan): PlanData {
  return { ...p, statements: p.statements ?? [], warnings: p.warnings ?? [] };
}

/** Calls l with each statement as history records it. */
export function onHistoryAdded(l: (e: HistoryEntry) => void): () => void {
  return Events.On(HistoryAdded, (ev) => l(ev.data));
}

type Listener = (p: Progress) => void;

// Progress can arrive before Run's promise resolves, so the latest progress
// of every query is kept until someone asks for it.
const latest = new Map<string, Progress>();
const listeners = new Set<Listener>();

Events.On(QueryProgress, (ev) => {
  const p = ev.data;
  latest.set(p.queryId, p);
  for (const l of listeners) l(p);
});

export function onProgress(l: Listener): () => void {
  listeners.add(l);
  return () => listeners.delete(l);
}

export function lastProgress(queryId: string): Progress | undefined {
  return latest.get(queryId);
}

export function forgetProgress(queryId: string) {
  latest.delete(queryId);
}
