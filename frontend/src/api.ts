// Thin wrappers over the generated Wails bindings, plus the progress event
// stream. Everything that crosses into Go goes through this file.
import { Events } from "@wailsio/runtime";
import type { Engine } from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type {
  BackupProgress as BackupProgressModel,
  RestoreCheck as RestoreCheckModel,
  RestorePrep as RestorePrepModel,
  RestoreProgress as RestoreProgressModel,
} from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type {
  Info as BackupInfoModel,
  Meta as BackupMetaModel,
  Options as BackupOptionsModel,
  Archive as ArchiveModel,
  RestoreOptions as RestoreOptionsModel,
} from "../bindings/github.com/suberahq/rida/internal/backup/models";
import { Format, Into, Stage, Verified } from "../bindings/github.com/suberahq/rida/internal/backup/models";
import * as AISvc from "../bindings/github.com/suberahq/rida/cmd/app/aiservice";
import * as AskSvc from "../bindings/github.com/suberahq/rida/cmd/app/askservice";
import * as BackupSvc from "../bindings/github.com/suberahq/rida/cmd/app/backupservice";
import * as RestoreSvc from "../bindings/github.com/suberahq/rida/cmd/app/restoreservice";
import * as BoardSvc from "../bindings/github.com/suberahq/rida/cmd/app/boardservice";
import * as Bench from "../bindings/github.com/suberahq/rida/cmd/app/benchservice";
import * as Connections from "../bindings/github.com/suberahq/rida/cmd/app/connectionservice";
import * as HistorySvc from "../bindings/github.com/suberahq/rida/cmd/app/historyservice";
import * as ImportSvc from "../bindings/github.com/suberahq/rida/cmd/app/importservice";
import * as LogSvc from "../bindings/github.com/suberahq/rida/cmd/app/logservice";
import * as MonitorSvc from "../bindings/github.com/suberahq/rida/cmd/app/monitorservice";
import * as HealthSvc from "../bindings/github.com/suberahq/rida/cmd/app/healthservice";
import * as ChangeSvc from "../bindings/github.com/suberahq/rida/cmd/app/changeservice";
import * as PolicySvc from "../bindings/github.com/suberahq/rida/cmd/app/policyservice";
import * as AgentSvc from "../bindings/github.com/suberahq/rida/cmd/app/agentservice";
import * as AuditSvc from "../bindings/github.com/suberahq/rida/cmd/app/auditservice";
import type {
  AgentChange,
  AgentConn,
  AgentView,
  AgentsOverview,
  AuditEntry,
  AuditFilter,
  Correction,
  Inbox,
  InlineAnswer,
  InlineRequest,
  WriteRequest,
} from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type { RowDiff } from "../bindings/github.com/suberahq/rida/internal/core/models";
import type { AgentCounts, AgentTools } from "../bindings/github.com/suberahq/rida/internal/store/models";
import type {
  PoliciesView,
  PolicyConn,
  PolicyTestResult,
  PolicyView,
  PolicyStep,
} from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type { Gate } from "../bindings/github.com/suberahq/rida/internal/core/models";
import { Actor, Check, type Policy } from "../bindings/github.com/suberahq/rida/internal/policy/models";
import * as NotesSvc from "../bindings/github.com/suberahq/rida/cmd/app/notesservice";
import * as CellSvc from "../bindings/github.com/suberahq/rida/cmd/app/cellservice";
import * as Queries from "../bindings/github.com/suberahq/rida/cmd/app/queryservice";
import * as SavedSvc from "../bindings/github.com/suberahq/rida/cmd/app/savedservice";
import * as SettingsSvc from "../bindings/github.com/suberahq/rida/cmd/app/settingsservice";
import type {
  About,
  AIProviderView,
  AISettingsView,
  BoardDraft,
  BoardDraftTile,
  ChatItem,
  ChatState,
  SavedDraft,
  TileParam,
  TileResult,
  MaskSample,
  MaskSuggestion,
  SentRequest,
} from "../bindings/github.com/suberahq/rida/cmd/app/models";
import { AskStepState, ChatItemKind, UndoState } from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type { RowEvent, UndoColumn, UndoReview, UndoRow } from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type { HealthReport } from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type {
  ChangeOutcome,
  ChangeReviewView,
  StagingRun,
  StagingTarget,
} from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type {
  ChangeCheck,
  ChangeEdit,
  ChangeNote,
  ChangeProgress,
  ChangeReview,
  QueryEffect,
} from "../bindings/github.com/suberahq/rida/internal/driver/models";
export { ChangeKind, EffectMethod, Level } from "../bindings/github.com/suberahq/rida/internal/driver/models";
import type { NotesView, TermOption, TermTry } from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type {
  ColumnNote,
  TableNotes as TableNotesModel,
  Term as TermModel,
} from "../bindings/github.com/suberahq/rida/internal/store/models";
export { TermKind } from "../bindings/github.com/suberahq/rida/internal/store/models";
import type {
  HealthCheck as HealthCheckModel,
  HealthFigure,
  HealthItem,
  LargeTable,
} from "../bindings/github.com/suberahq/rida/internal/driver/models";
export { HealthAction, HealthStatus } from "../bindings/github.com/suberahq/rida/internal/driver/models";
import type {
  ActivityEntry,
  ConnectForm,
  ConnectResult,
  ImportCheckView,
  ImportFile,
  ImportPreview,
  ImportRequest,
  ImportResultView,
  ServerLogResult,
} from "../bindings/github.com/suberahq/rida/cmd/app/models";
import type {
  Options as ImportOptions,
  TextOptions,
} from "../bindings/github.com/suberahq/rida/internal/importer/models";
import type {
  ConnTest,
  Progress,
  SessionInfo,
  TestStep,
} from "../bindings/github.com/suberahq/rida/internal/core/models";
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
  Near,
  Select,
  SortKey,
  Plan,
  PlanFinding,
  PlanNode,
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
  ServerSession,
  SessionLock,
  Catalog,
  CatalogRelation,
  CatalogRoutine,
  CatalogSequence,
  CatalogType,
  CatalogRole,
  CatalogExtension,
  CatalogSchema,
  RoleAccess,
  TableAccess,
} from "../bindings/github.com/suberahq/rida/internal/driver/models";
import {
  FilterOp,
  ObjectKind,
  RowChangeKind,
  TLSMode,
} from "../bindings/github.com/suberahq/rida/internal/driver/models";
import { StepState } from "../bindings/github.com/suberahq/rida/internal/core/models";
import type {
  AIProvider,
  AISettings,
  Board,
  BoardInfo,
  BoardTile,
  Connection,
  HistoryEntry,
  SavedList,
  SavedParam,
  SavedQuery,
  SSHTunnel,
} from "../bindings/github.com/suberahq/rida/internal/store/models";
export type { SSHTunnel };
import {
  AIKind,
  MaskMode,
  TileShow,
  TileSize,
  Accent,
  Density,
  Environment,
  Notify,
  OnLaunch,
  Theme,
} from "../bindings/github.com/suberahq/rida/internal/store/models";
import type { Settings } from "../bindings/github.com/suberahq/rida/internal/store/models";
import {
  AgentsChanged,
  SavedChanged,
  AgentsOpen,
  AgentsRequest,
  AppCloseBlocked,
  AskChat,
  BackupProgress as BackupProgressEvent,
  ConnectionTest,
  HistoryAdded,
  ImportDropped,
  QueryProgress,
  RestoreProgress as RestoreProgressEvent,
} from "../bindings/events";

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
  Near,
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
export {
  Accent,
  Density,
  Environment,
  FilterOp,
  Notify,
  ObjectKind,
  OnLaunch,
  RowChangeKind,
  StepState,
  Theme,
  TLSMode,
};
export type { About, Settings };
export type { TestStep };

/** A connection test, its steps never null. */
export type ConnTestData = Omit<ConnTest, "steps"> & { steps: TestStep[] };

/** A saved query with its lists present. */
/** A saved query; connection is the one its file names, empty for none. */
export type SavedQueryData = Omit<SavedQuery, "tags" | "params" | "connection"> & {
  tags: string[];
  params: SavedParamData[];
  connection?: string;
};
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

export type BackupInfo = Omit<BackupInfoModel, "meta"> & { meta: BackupMetaModel | null };
export type BackupOptions = Omit<BackupOptionsModel, "tables" | "excludeData"> & {
  tables: string[];
  excludeData: string[];
};
export type { BackupPrep, BackupProgress } from "../bindings/github.com/suberahq/rida/cmd/app/models";
export { Format as BackupFormat, Stage as BackupStage, Verified as BackupVerified };

/** Calls a backup progress listener; returns the unsubscribe. */
export function onBackupProgress(l: (p: BackupProgressModel) => void): () => void {
  return Events.On(BackupProgressEvent, (ev) => l(ev.data as BackupProgressModel));
}

export type RestoreOptions = Omit<RestoreOptionsModel, "skip"> & { skip: string[] };
export type RestoreArchive = Omit<ArchiveModel, "info" | "tables" | "roles" | "extensions" | "schemas" | "counts"> & {
  info: BackupInfo;
  tables: NonNullable<ArchiveModel["tables"]>;
  roles: string[];
  extensions: string[];
  schemas: string[];
  counts: Record<string, number>;
};
export type RestoreCheck = Omit<
  RestoreCheckModel,
  | "archive"
  | "missingRoles"
  | "missingExtensions"
  | "missingSchemas"
  | "missingSchemasHere"
  | "existing"
  | "blockers"
  | "databases"
> & {
  archive: RestoreArchive;
  missingRoles: string[];
  missingExtensions: string[];
  missingSchemas: string[];
  missingSchemasHere: string[];
  existing: Record<string, number>;
  blockers: NonNullable<RestoreCheckModel["blockers"]>;
  databases: string[];
};
export type RestorePrep = Omit<RestorePrepModel, "backups"> & { backups: BackupInfo[] };
export type { RestoreProgress } from "../bindings/github.com/suberahq/rida/cmd/app/models";
export { Into as RestoreInto };

/** Calls a restore progress listener; returns the unsubscribe. */
export function onRestoreProgress(l: (p: RestoreProgressModel) => void): () => void {
  return Events.On(RestoreProgressEvent, (ev) => l(ev.data as RestoreProgressModel));
}

/** The window's session, which saved queries and boards are listed for. */
let scopeSession = "";

/** The form that connects a saved connection, with its password and SSH secret from the keychain. */
export function savedForm(c: Connection): ConnectForm {
  return {
    connectionId: c.id,
    name: c.name,
    driver: c.driver,
    environment: c.environment,
    tls: (c.tls ?? "") as TLSMode,
    tlsCa: c.tlsCa ?? "",
    tlsCert: c.tlsCert ?? "",
    tlsKey: c.tlsKey ?? "",
    host: c.host,
    port: c.port,
    database: c.database,
    user: c.user,
    password: "",
    ssh: c.ssh ?? null,
    sshSecret: "",
  };
}

export const api = {
  drivers: async () => (await Connections.Drivers()) ?? [],
  /** The engines, in the order they ask to be listed. */
  engines: loadEngines,
  saved: async () => (await Connections.Saved()) ?? [],
  connect: (f: ConnectForm) => Connections.Connect(f),
  /** Saves the connection without connecting; an empty password keeps the saved one. */
  save: (f: ConnectForm) => Connections.Save(f),
  /** Connects with the form's settings and disconnects again; saves nothing. */
  /** Tests the settings one step at a time; the steps also arrive through onTestProgress as they run. */
  test: async (f: ConnectForm, testId: string): Promise<ConnTestData> => {
    const r = await Connections.Test(f, testId);
    return { ...r, steps: r.steps ?? [] };
  },
  /** Trusts an SSH server's host key, when it still has the fingerprint the test showed. */
  trustHost: (t: SSHTunnel, fingerprint: string) => Connections.TrustHost(t, fingerprint),
  /** Asks for an SSH private key; "" when cancelled. */
  chooseKeyFile: () => Connections.ChooseKeyFile(),
  /** Asks for a database file, such as an SQLite one; "" when none is chosen. */
  chooseDatabaseFile: () => Connections.ChooseDatabaseFile(),
  /** Asks for a CA certificate, a client certificate or its key; "" when none is chosen. */
  chooseCertFile: (kind: "ca" | "cert" | "key") => Connections.ChooseCertFile(kind),
  /** Saves a copy of a connection, password included, named "<name> copy". */
  duplicate: (id: string) => Connections.Duplicate(id),
  /** Saves a copy of the session's connection for another database on its server. */
  addDatabase: (sessionId: string, database: string) => Connections.AddDatabase(sessionId, database),
  /** Removes a saved connection and its keychain password. */
  remove: (id: string) => Connections.Delete(id),
  disconnect: (sessionId: string) => Connections.Disconnect(sessionId),

  run: (sessionId: string, sql: string) => Queries.Run(sessionId, sql),
  /**
   * How the database runs sql, step by step: measured when it only reads,
   * planned otherwise. values bind :names; null when there are none. The
   * promise's cancel() stops it on the server.
   */
  /** The editor's text split into statements, as the editor runs them one at a time, in the session engine's language. */
  statements: async (sessionId: string, text: string) => (await Queries.Statements(sessionId, text)) ?? [],
  /** Saves a query's whole result as CSV or JSON, to a file the user picks; path is "" when they cancel. */
  exportResult: (queryId: string, name: string, format: "csv" | "json") => Queries.ExportResult(queryId, name, format),
  /** The name a statement that failed on an unknown column or table most likely meant, or null. */
  didYouMean: (sessionId: string, sql: string, message: string, code: string) =>
    Queries.DidYouMean(sessionId, sql, message, code),
  explain: (
    sessionId: string,
    sql: string,
    values: Record<string, string | null> | null,
    types: Record<string, string>,
  ) => {
    const call = Queries.Explain(sessionId, sql, values, types);
    return Object.assign(call.then(queryPlan), { cancel: () => call.cancel() });
  },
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
  /** Opens a new connection for a session that lost its own. */
  reconnect: (sessionId: string) => Queries.Reconnect(sessionId),
  /** A few rows matching sel at once, for searching a foreign key's table. */
  lookup: async (sessionId: string, sel: Select): Promise<{ columns: Column[]; rows: Row[] }> => {
    const r = await Queries.Lookup(sessionId, sel);
    return { columns: r.columns ?? [], rows: (r.rows ?? []).map((x) => x ?? []) };
  },
  settings: {
    get: () => SettingsSvc.Get(),
    /** Saves and returns the settings as saved. */
    set: (s: Settings) => SettingsSvc.Set(s),
    defaults: () => SettingsSvc.Defaults(),
    choices: async () => {
      const c = await SettingsSvc.Choices();
      return { ...c, fontSizes: c.fontSizes ?? [], browseRows: c.browseRows ?? [] };
    },
    about: () => SettingsSvc.About(),
    /** Where Rida's executable is, and the command that puts `rida` on the PATH. */
    commandLine: () => SettingsSvc.CommandLine(),
    /** How many changes wait to be committed across all tabs, so closing can ask first. */
    setPending: (n: number) => SettingsSvc.SetPending(n),
    /** Closes the app without asking. */
    closeNow: () => SettingsSvc.CloseNow(),
  },
  cells: {
    /** Asks where to save a cell's value and writes it; "" when cancelled. Binary values are saved as their bytes. */
    saveValue: (name: string, value: string, binary: boolean) => CellSvc.SaveValue(name, value, binary),
    /** Asks for a file and reads it as a binary value; null when cancelled. */
    readBinary: () => CellSvc.ReadBinary(),
  },
  /** A schema's views, functions, sequences and types, and the database's roles, extensions and schemas. */
  catalog: async (sessionId: string, schema: string): Promise<CatalogData> => {
    const c = await Queries.Catalog(sessionId, schema);
    return {
      currentRole: c.currentRole,
      relations: c.relations ?? [],
      routines: c.routines ?? [],
      sequences: c.sequences ?? [],
      types: (c.types ?? []).map((t) => ({ ...t, labels: t.labels ?? [] })),
      roles: (c.roles ?? []).map((r) => ({ ...r, memberOf: r.memberOf ?? [] })),
      extensions: c.extensions ?? [],
      schemas: c.schemas ?? [],
    };
  },
  /** What a role may do on the tables of a schema, with the grants as SQL. */
  roleAccess: async (sessionId: string, schema: string, role: string): Promise<RoleAccessData> => {
    const a = await Queries.RoleAccess(sessionId, schema, role);
    return { ...a, tables: a.tables ?? [] };
  },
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
    /** Runs the changes in one transaction. */
    apply: async (sessionId: string, o: DbObject, changes: ColumnChange[]) =>
      planData(await Queries.ApplyStructure(sessionId, o, changes)),
    /** Asks where to save the statements as a migration, starting in the connection's folder; "" when cancelled. */
    saveMigration: (sessionId: string, table: string, summary: string, statements: string[]) =>
      Queries.SaveMigration(sessionId, table, summary, statements),
  },
  /** Row edits from the table browser. */
  /** Importing rows from a file into a table. Files are read in Go, on this computer. */
  notes: {
    /** The session's connection's semantic notes. */
    get: async (sessionId: string): Promise<NotesData> => notesData(await NotesSvc.Get(sessionId)),
    /** Saves a term as reviewed; previous is its saved name, "" for a new one. */
    saveTerm: async (sessionId: string, previous: string, t: Term): Promise<NotesData> =>
      notesData(await NotesSvc.SaveTerm(sessionId, previous, t)),
    deleteTerm: async (sessionId: string, name: string): Promise<NotesData> =>
      notesData(await NotesSvc.DeleteTerm(sessionId, name)),
    /** Replaces a table's notes; table is schema.table. */
    saveTable: async (sessionId: string, table: string, notes: TableNotes): Promise<NotesData> =>
      notesData(await NotesSvc.SaveTable(sessionId, table, notes)),
    /** Asks the model for draft notes on tables, or the least noted ones. */
    draft: async (sessionId: string, tables: string[]) => {
      const r = await NotesSvc.Draft(sessionId, tables);
      return { ...r, notes: notesData(r.notes) };
    },
    /** The SQL Ask Rida would write for a question with the term as edited. Planned, not run. */
    try: async (sessionId: string, previous: string, t: Term, question: string): Promise<TermTryData> => {
      const r = await NotesSvc.Try(sessionId, previous, t, question);
      return { ...r, options: r.options ?? [] };
    },
  },
  change: {
    /** Reads what a schema change would do on the session's database, without making it. */
    review: async (sessionId: string, req: ChangeRequest): Promise<ChangeReviewData> => {
      const r = await ChangeSvc.Review(sessionId, {
        sql: req.sql,
        asWritten: req.asWritten ?? false,
        trial: req.trial ?? false,
        context: req.context ?? "",
      });
      return {
        ...r,
        edits: r.edits ?? [],
        checks: r.checks ?? [],
        notes: r.notes ?? [],
        effects: r.effects ?? [],
        staging: r.staging ?? [],
      };
    },
    /** Makes a reviewed change on a connection of its own; cancel() stops it. A failure is in its error. */
    run: (sessionId: string, statement: string) => ChangeSvc.Run(sessionId, statement),
    /** Names the invalid index a stopped or failed concurrent build left behind, or "". */
    leftover: (sessionId: string, statement: string) => ChangeSvc.Leftover(sessionId, statement),
    /** Makes the change as written on a saved connection marked staging. */
    runOnStaging: async (connectionId: string, statement: string): Promise<StagingRunData> => {
      const r = await ChangeSvc.RunOnStaging(connectionId, statement);
      return { ...r, checks: r.checks ?? [] };
    },
    /** How far an index build on the table is. */
    progress: (sessionId: string, schema: string, table: string) => ChangeSvc.Progress(sessionId, schema, table),
    /** Asks where to save the change as a migration file; "" when cancelled. */
    saveFile: (sessionId: string, review: ChangeReviewData) => ChangeSvc.SaveFile(sessionId, review),
  },
  policies: {
    /** The policies and which connections use each. */
    list: async (): Promise<PoliciesData> => policiesData(await PolicySvc.List()),
    /** Keeps a policy, replacing the one named was, or adding it when was is "". */
    save: async (p: Policy, was: string): Promise<PoliciesData> => policiesData(await PolicySvc.Save(p, was)),
    /** Removes a policy; its connections go back to their environment's. */
    remove: async (name: string): Promise<PoliciesData> => policiesData(await PolicySvc.Delete(name)),
    /** Asks for a policies file and adds its policies; null when cancelled. */
    import: async (): Promise<PoliciesData | null> => {
      const v = await PolicySvc.Import();
      return v ? policiesData(v) : null;
    },
    /** What a policy, as edited, would do with a statement, without running it. */
    test: async (p: Policy, sql: string, actor: Actor, sessionId: string): Promise<PolicyTestData> => {
      const r = await PolicySvc.Test({ policy: p, sql, actor, sessionId });
      return { ...r, steps: r.steps ?? [] };
    },
    /** The policy the session's connection uses; its name is "" when none does. */
    forSession: async (sessionId: string): Promise<Policy> => tidyPolicy(await PolicySvc.SessionPolicy(sessionId)),
  },
  agents: {
    /** The agents, what they did today, and the connections and policies they may be given. */
    overview: async (): Promise<AgentsData> => {
      const v = await AgentSvc.Overview();
      return {
        ...v,
        agents: (v.agents ?? []).map(agentData),
        connections: v.connections ?? [],
        policies: v.policies ?? [],
      };
    },
    /** Adds an agent, with a new token, using the connections that are not production. */
    add: async (name: string): Promise<AgentData> => agentData(await AgentSvc.Add(name)),
    /** Changes an agent's name, tools, connections, policy, or pauses it. */
    save: async (id: string, change: AgentChange): Promise<AgentData> => agentData(await AgentSvc.Save(id, change)),
    /** Gives an agent a new token; its old settings stop working. */
    rotate: async (id: string): Promise<AgentData> => agentData(await AgentSvc.Rotate(id)),
    remove: (id: string) => AgentSvc.Remove(id),
    /** Pauses every agent and closes their connections. */
    stopAll: () => AgentSvc.StopAll(),
    /** Agents' requests, newest first, without their rows. */
    requests: async (): Promise<WriteRequestData[]> => ((await AgentSvc.Requests()) ?? []).map(requestData),
    /** One request, with the rows its dry run changed. */
    request: async (id: string): Promise<WriteRequestData> => requestData(await AgentSvc.Request(id)),
    /** Runs a write after a fresh dry run on the rows reviewed. */
    approve: async (id: string): Promise<WriteRequestData> => requestData(await AgentSvc.Approve(id)),
    reject: async (id: string, why: string): Promise<WriteRequestData> => requestData(await AgentSvc.Reject(id, why)),
    /** Records how a proposed schema change ended in Review change. */
    resolve: async (id: string, ran: boolean, outcome: string): Promise<WriteRequestData> =>
      requestData(await AgentSvc.Resolve(id, ran, outcome)),
    /** Requests waiting and those decided today, with how many of each. */
    inbox: async (): Promise<InboxData> => {
      const v = await AgentSvc.Inbox();
      return { ...v, requests: (v.requests ?? []).map(requestData) };
    },
    /** Asks the agent a question about a waiting request; it answers beside the request. */
    ask: async (id: string, question: string): Promise<WriteRequestData> =>
      requestData(await AgentSvc.Ask(id, question)),
  },
  /**
   * Checks a statement against the connection's policy. A write that needs
   * approval runs first in a transaction that is rolled back; its approval
   * token then lets runApproved run it.
   */
  gate: (
    sessionId: string,
    sql: string,
    values: Record<string, string | null> | null,
    types: Record<string, string> | null,
  ) => Queries.Gate(sessionId, sql, values, types),
  /** Starts a write its dry run checked and you approved. */
  runApproved: (
    sessionId: string,
    sql: string,
    values: Record<string, string | null> | null,
    types: Record<string, string> | null,
    token: string,
  ) => Queries.RunApproved(sessionId, sql, values, types, token),
  health: {
    /** Runs every health check on the monitor's own connection. */
    check: async (sessionId: string): Promise<HealthData> => {
      const r = await HealthSvc.Check(sessionId);
      return {
        ...r,
        checks: (r.checks ?? []).map((c) => ({ ...c, items: c.items ?? [] })),
        largest: r.largest ?? [],
        figures: r.figures ?? [],
        sizeSince: r.sizeSince ?? null,
      };
    },
  },
  monitor: {
    /** Every session on the server, as the monitor's own connection sees them. */
    activity: async (sessionId: string): Promise<ServerActivity> => {
      const a = await MonitorSvc.Activity(sessionId);
      return {
        truncated: a.truncated,
        noCancel: a.noCancel,
        noEnd: a.noEnd,
        sessions: (a.sessions ?? []).map((x) => ({ ...x, blockedBy: x.blockedBy ?? [], locks: x.locks ?? [] })),
      };
    },
    /** Stops a session's statement; the session stays. */
    cancelStatement: (sessionId: string, pid: number) => MonitorSvc.CancelStatement(sessionId, pid),
    /** Ends a session; on production, confirm is its number, typed. */
    endSession: (sessionId: string, pid: number, confirm: string) => MonitorSvc.EndSession(sessionId, pid, confirm),
  },
  imports: {
    /** Asks for a file and reads it; null when cancelled. */
    choose: async () => importFile(await ImportSvc.Choose()),
    /** Reads rows pasted from a spreadsheet, or typed as CSV. */
    paste: async (text: string) => importFile(await ImportSvc.Paste(text)),
    /** Reads a text file again with another delimiter, quote or encoding. */
    reread: async (id: string, opts: TextOptions) => importFile(await ImportSvc.Reread(id, opts)),
    /** Where the data is in a sheet, and the sheet's first rows as they are. */
    preview: async (id: string, o: ImportOptions): Promise<ImportPreviewData> => {
      const p = (await ImportSvc.Preview(id, o))!;
      return {
        ...p,
        headers: p.headers ?? [],
        raw: (p.raw ?? []).map((r) => ({ ...r, cells: r.cells ?? [] })),
        rawColumns: p.rawColumns ?? [],
        samples: (p.samples ?? []).map((s) => s ?? []),
      };
    },
    /** What importing would do; changes nothing. */
    check: async (sessionId: string, id: string, o: DbObject, req: ImportRequest) =>
      importCheck((await ImportSvc.Check(sessionId, id, o, req))!),
    /** Imports the rows; refused on production. */
    run: async (sessionId: string, id: string, o: DbObject, req: ImportRequest): Promise<ImportResultData> => {
      const r = (await ImportSvc.Run(sessionId, id, o, req))!;
      return { ...r, skipped: r.skipped ?? [], skippedHeaders: r.skippedHeaders ?? [], check: importCheck(r.check) };
    },
    /** Asks where to save the last import's undo script; "" when cancelled. */
    saveUndo: (id: string) => ImportSvc.SaveUndo(id),
    /** Asks where to save the rows the last import left out, as CSV; "" when cancelled. */
    saveSkipped: (id: string) => ImportSvc.SaveSkipped(id),
    close: (id: string) => ImportSvc.Close(id),
  },
  edits: {
    /** What committing the changes would run and set off, and what would fail; changes nothing. */
    check: async (sessionId: string, o: DbObject, changes: RowChange[]) =>
      rowsPlanData(await Queries.CheckRows(sessionId, o, changes)),
    /** Commits the changes in one transaction; on production, confirm is the connection's name, typed. */
    apply: async (sessionId: string, o: DbObject, changes: RowChange[], confirm = "") => {
      const r = await Queries.ApplyRows(sessionId, o, changes, confirm);
      return { plan: rowsPlanData(r.plan), undo: r.undo ?? [], undoFile: r.undoFile };
    },
    /** Asks where to save an undo script; "" when cancelled. */
    saveUndo: (table: string, statements: string[]) => Queries.SaveUndo(table, statements),
    /** What undoing a kept commit would put back, read from the rows as they are now. */
    undoReview: async (sessionId: string, commitId: string): Promise<UndoReviewData> => {
      const r = await Queries.UndoReview(sessionId, commitId);
      return {
        ...r,
        rows: (r.rows ?? []).map(undoRow),
        statements: r.statements ?? [],
        problems: r.problems ?? [],
      };
    },
    /** Puts back the rows of a kept commit unchanged since; on production, confirm is the connection's name. */
    undo: (sessionId: string, commitId: string, confirm = "") => Queries.Undo(sessionId, commitId, confirm),
    /** Changes committed in Rida to one row, newest first. */
    history: async (sessionId: string, o: DbObject, key: Record<string, string>): Promise<RowEventData[]> =>
      ((await Queries.RowHistory(sessionId, o, key)) ?? []).map((e) => ({ ...e, columns: e.columns ?? [] })),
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
  /**
   * Sets the window's session. Saved queries and boards are listed for its
   * connection only, and new ones are tied to it.
   */
  useSession: (id: string) => {
    scopeSession = id;
  },
  backup: {
    /** Finds pg_dump and reads the database's name, version and size. */
    prepare: (sessionId: string) => BackupSvc.Prepare(sessionId),
    /** The backups in a folder, newest first. */
    list: async (dir: string): Promise<BackupInfo[]> => (await BackupSvc.List(dir)) ?? [],
    /** Free space where the folder is or would be; -1 when not known. */
    free: (dir: string) => BackupSvc.Free(dir),
    /** The command, without a password, to show and copy. */
    command: (sessionId: string, o: BackupOptions) => BackupSvc.Command(sessionId, o),
    /** Starts a backup; progress comes through onBackupProgress. */
    start: (sessionId: string, o: BackupOptions) => BackupSvc.Start(sessionId, o),
    cancel: (id: string) => BackupSvc.Cancel(id),
    /** Asks for a folder; "" when cancelled. */
    chooseFolder: (dir: string) => BackupSvc.ChooseFolder(dir),
    reveal: (path: string) => BackupSvc.Reveal(path),
  },
  restore: {
    /** Reads the database and lists the backups of it in the usual folder. */
    prepare: async (sessionId: string): Promise<RestorePrep> => {
      const p = await RestoreSvc.Prepare(sessionId);
      return { ...p, backups: (p.backups ?? []) as BackupInfo[] };
    },
    /** Reads a backup and checks it against the server. */
    inspect: async (sessionId: string, path: string): Promise<RestoreCheck> => {
      const c = await RestoreSvc.Inspect(sessionId, path);
      const a = c.archive;
      return {
        ...c,
        archive: {
          ...a,
          info: a.info as BackupInfo,
          tables: a.tables ?? [],
          roles: a.roles ?? [],
          extensions: a.extensions ?? [],
          schemas: a.schemas ?? [],
          counts: (a.counts ?? {}) as Record<string, number>,
        },
        missingRoles: c.missingRoles ?? [],
        missingExtensions: c.missingExtensions ?? [],
        missingSchemas: c.missingSchemas ?? [],
        missingSchemasHere: c.missingSchemasHere ?? [],
        existing: (c.existing ?? {}) as Record<string, number>,
        blockers: c.blockers ?? [],
        databases: c.databases ?? [],
      };
    },
    /** The commands, without a password, to show and copy. */
    command: (sessionId: string, o: RestoreOptions) => RestoreSvc.Command(sessionId, o),
    /** Starts a restore; progress comes through onRestoreProgress. */
    start: (sessionId: string, o: RestoreOptions) => RestoreSvc.Start(sessionId, o),
    cancel: (id: string) => RestoreSvc.Cancel(id),
    /** Asks for a backup file or folder; "" when cancelled. */
    chooseFile: (dir: string) => RestoreSvc.ChooseFile(dir),
  },
  boards: {
    list: async () => {
      const l = await BoardSvc.List(scopeSession);
      return { dir: l.dir, boards: l.boards ?? [] };
    },
    get: async (path: string) => boardData(await BoardSvc.Get(scopeSession, path)),
    /** Writes a board, as a new file when its path is empty. */
    save: async (b: BoardData) =>
      boardData(await BoardSvc.Save({ ...b, connection: b.connection ?? "" } as Board, scopeSession)),
    delete: (path: string) => BoardSvc.Delete(scopeSession, path),
    /** The parameters of the board's saved queries, each name once. */
    params: async (queries: string[]): Promise<TileParamData[]> =>
      ((await BoardSvc.Params(scopeSession, queries)) ?? []).map((p) => ({ ...p, choices: p.choices ?? [] })),
    /** Runs a tile's saved query read-only; a run by the timer stays out of history. */
    runTile: (sessionId: string, query: string, values: Record<string, string>, byTimer: boolean) => {
      const p = BoardSvc.RunTile(sessionId, query, values, byTimer);
      const out = p.then((r: TileResult): TileResultData => ({
        ...r,
        params: (r.params ?? []).map((x) => ({ ...x, choices: x.choices ?? [] })),
        columns: r.columns ?? [],
        rows: (r.rows ?? []).map((row) => row ?? []),
      })) as Promise<TileResultData> & { cancel: () => void };
      out.cancel = () => p.cancel();
      return out;
    },
  },
  savedQueries: {
    list: async (): Promise<SavedQueries> => {
      const l: SavedList = await SavedSvc.List(scopeSession);
      return { dir: l.dir, folders: l.folders ?? [], queries: (l.queries ?? []).map(savedData) };
    },
    /** Writes q, as a new file when oldPath is empty. */
    save: async (q: SavedQueryData, oldPath: string) =>
      savedData(await SavedSvc.Save({ ...q, connection: q.connection ?? "" } as SavedQuery, oldPath, scopeSession)),
    import: async (fileName: string, text: string, folder: string) =>
      savedData(await SavedSvc.Import(fileName, text, folder, scopeSession)),
    remove: (path: string) => SavedSvc.Delete(scopeSession, path),
    newFolder: (folder: string) => SavedSvc.NewFolder(scopeSession, folder),
    setFavorite: (path: string, on: boolean) => SavedSvc.SetFavorite(scopeSession, path, on),
    recordRun: (path: string, state: string, rows: number, elapsedMs: number, connection: string) =>
      SavedSvc.RecordRun(scopeSession, path, state, rows, elapsedMs, connection),
    /** Saved queries and boards from before each connection had its own folder, tied to none. */
    unassigned: () => SavedSvc.Unassigned(),
    /** Moves the saved queries and boards tied to no connection to this one. */
    adopt: () => SavedSvc.Adopt(scopeSession),
  },
  ai: {
    get: async () => aiSettings(await AISvc.Get()),
    /** Saves which provider does what, the context and masked columns. */
    save: async (s: AISettings) => aiSettings(await AISvc.Save(s)),
    /** Adds or changes a provider; an empty key keeps the one kept. */
    saveProvider: async (p: AIProvider, apiKey: string) => aiSettings(await AISvc.SaveProvider(p, apiKey)),
    deleteProvider: async (id: string) => aiSettings(await AISvc.DeleteProvider(id)),
    /** Reaches the provider and lists its models. */
    test: async (p: AIProvider, apiKey: string) => (await AISvc.Test(p, apiKey)) ?? [],
  },
  ask: {
    start: async (sessionId: string) => chatState(await AskSvc.Start(sessionId)),
    /** The session's chat still held, working or done, which the panel opens on; null when none. */
    current: async (sessionId: string) => {
      const c = await AskSvc.Current(sessionId);
      return c ? chatState(c) : null;
    },
    /** The chats kept for the session's connection, the latest first. */
    chats: async (sessionId: string): Promise<ChatInfoData[]> =>
      ((await AskSvc.Chats(sessionId)) ?? []) as unknown as ChatInfoData[],
    /** Carries on a kept chat, shown as it was, without the rows its steps read. */
    open: async (sessionId: string, chatId: string) => chatState(await AskSvc.Open(sessionId, chatId)),
    /** Forgets a kept chat. */
    deleteChat: (sessionId: string, chatId: string) => AskSvc.DeleteChat(sessionId, chatId),
    send: (chatId: string, text: string, focus: string) => AskSvc.Send(chatId, text, focus),
    stop: (chatId: string) => AskSvc.Stop(chatId),
    end: (chatId: string) => AskSvc.End(chatId),
    /**
     * Asks Ask Rida to write, fix or explain a statement in the query editor,
     * from the schema alone. Cancel the promise to stop it.
     */
    inline: (sessionId: string, req: InlineRequest) => AskSvc.Inline(sessionId, req),
    /** What the last request to a model contained, or null before any. */
    lastSent: async (): Promise<SentRequestData | null> => {
      const [r, ok] = await AskSvc.LastSent();
      return ok ? { ...r, parts: r.parts ?? [] } : null;
    },
    /** Saves the saved query the model wrote in a chat item; saving again writes over it. */
    saveDraft: async (chatId: string, item: number) => savedData(await AskSvc.SaveDraft(chatId, item)),
    /** Creates the board the model laid out in a chat item, and the saved queries its tiles need. */
    createBoard: async (chatId: string, item: number) => boardData(await AskSvc.CreateBoard(chatId, item)),
    /** Columns that look personal or secret and are not masked yet. */
    suggestMasks: async (sessionId: string) => (await AskSvc.SuggestMasks(sessionId)) ?? [],
    /** Reads one value of a column, read-only, and masks it as a model would see it. */
    sampleMask: (sessionId: string, column: string, mode: MaskMode) => AskSvc.SampleMask(sessionId, column, mode),
  },
  audit: {
    /** What ran on every connection, and what agents asked for, newest first. */
    list: async (f: AuditFilter): Promise<AuditData> => {
      const v = await AuditSvc.List(f);
      return { entries: v.entries ?? [], total: v.total };
    },
    /** Asks where to save the entries the filter picks, as CSV or JSON; "" when cancelled. */
    export: (f: AuditFilter) => AuditSvc.Export(f),
  },
  history: {
    /** The statements recorded on this window's connection, newest first. */
    list: async (): Promise<HistoryEntry[]> => (await HistorySvc.List(scopeSession)) ?? [],
    /** Deletes this connection's history, with the commits it kept for undo. */
    clear: () => HistorySvc.Clear(scopeSession),
  },
};

/** A term with its lists present. */
export type Term = Omit<TermModel, "aliases"> & { aliases: string[] };
/** A table's notes with its columns present. */
export type TableNotes = Omit<TableNotesModel, "columns"> & { columns: Record<string, ColumnNote> };
/** A connection's notes with every list present. */
export type NotesData = Omit<NotesView, "terms" | "tables" | "asked" | "saved"> & {
  terms: Term[];
  tables: Record<string, TableNotes>;
  asked: Record<string, number>;
  saved: Record<string, number>;
};
export type TermTryData = Omit<TermTry, "options"> & { options: TermOption[] };
export type { ColumnNote, TermOption };

function notesData(v: NotesView): NotesData {
  const tables: Record<string, TableNotes> = {};
  for (const [k, t] of Object.entries(v.tables ?? {})) {
    if (t) tables[k] = { ...t, columns: (t.columns ?? {}) as Record<string, ColumnNote> };
  }
  return {
    ...v,
    terms: (v.terms ?? []).map((t) => ({ ...t, aliases: t.aliases ?? [] })),
    tables,
    asked: (v.asked ?? {}) as Record<string, number>,
    saved: (v.saved ?? {}) as Record<string, number>,
  };
}

/** A health check with its items present. */
export type HealthCheckData = Omit<HealthCheckModel, "items"> & { items: HealthItem[] };
/** A run of the health checks with its lists present. */
export type HealthData = Omit<HealthReport, "checks" | "largest" | "figures" | "sizeSince"> & {
  checks: HealthCheckData[];
  largest: LargeTable[];
  /** The engine's own figures, shown in place of the usual four when there are any. */
  figures: HealthFigure[];
  sizeSince: string | null;
};
export type { HealthFigure, HealthItem, LargeTable };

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
  /** Orders the rows by meaning, nearest first, where the engine can. */
  near?: Near | null;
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

export type { ImportRequest, ImportOptions, TextOptions };
export type ImportFileData = Omit<ImportFile, "sheets"> & { sheets: NonNullable<ImportFile["sheets"]> };
export type ImportPreviewData = Omit<ImportPreview, "headers" | "raw" | "rawColumns" | "samples"> & {
  headers: string[];
  raw: { line: number; cells: string[]; hidden: boolean }[];
  rawColumns: string[];
  samples: string[][];
};
export type ImportCheckData = Omit<
  ImportCheckView,
  "columns" | "unmapped" | "problems" | "missing" | "match" | "triggers" | "preview"
> & {
  columns: string[];
  unmapped: string[];
  problems: NonNullable<ImportCheckView["problems"]>;
  missing: string[];
  match: string[];
  triggers: string[];
  preview: (string | null)[][];
};
export type ImportResultData = Omit<ImportResultView, "check" | "skipped" | "skippedHeaders"> & {
  skipped: NonNullable<ImportResultView["skipped"]>;
  skippedHeaders: string[];
  check: ImportCheckData;
};

function importFile(f: ImportFile | null): ImportFileData | null {
  return f && { ...f, sheets: f.sheets ?? [] };
}

function importCheck(c: ImportCheckView): ImportCheckData {
  return {
    ...c,
    columns: c.columns ?? [],
    unmapped: c.unmapped ?? [],
    problems: c.problems ?? [],
    missing: c.missing ?? [],
    match: c.match ?? [],
    triggers: c.triggers ?? [],
    preview: (c.preview ?? []).map((r) => r ?? []),
  };
}

/** Calls l with each file dropped on the import page, read, or with why it could not be. */
export function onImportDropped(l: (file: ImportFileData | null, error: string) => void): () => void {
  return Events.On(ImportDropped, (ev) => l(importFile(ev.data.file), ev.data.error));
}

/** Calls l when closing waits to confirm, with how many changes are not committed. */
export function onCloseBlocked(l: (pending: number) => void): () => void {
  return Events.On(AppCloseBlocked, (ev) => l(ev.data));
}

/** Calls l with a running connection test's steps as they change. */
export function onTestProgress(l: (testId: string, steps: TestStep[]) => void): () => void {
  return Events.On(ConnectionTest, (ev) => l(ev.data.testId, ev.data.steps ?? []));
}

export type SavedDraftData = Omit<SavedDraft, "tags" | "params"> & { tags: string[]; params: SavedParamData[] };
export type BoardDraftData = Omit<BoardDraft, "tiles"> & { tiles: BoardDraftTile[] };
export type ChatItemData = Omit<ChatItem, "columns" | "rows" | "draft" | "board"> & {
  columns: string[];
  rows: (string | null)[][];
  draft: SavedDraftData | null;
  board: BoardDraftData | null;
};
export type ChatStateData = Omit<ChatState, "items"> & { items: ChatItemData[] };
export type AISettingsData = Omit<AISettingsView, "providers" | "masked" | "maskModes"> & {
  providers: AIProviderView[];
  masked: string[];
  maskModes: Record<string, MaskMode>;
};
export type BoardData = Omit<Board, "params" | "tiles" | "connection"> & {
  params: Record<string, string>;
  tiles: BoardTile[];
  connection?: string;
};
export type TileParamData = Omit<TileParam, "choices"> & { choices: string[] };
export type TileResultData = Omit<TileResult, "params" | "columns" | "rows"> & {
  params: TileParamData[];
  columns: Column[];
  rows: (string | null)[][];
};
export type { BoardInfo, BoardTile };
export { TileShow, TileSize };

function boardData(b: Board): BoardData {
  const params: Record<string, string> = {};
  for (const [k, v] of Object.entries(b.params ?? {})) if (v != null) params[k] = v;
  return { ...b, params, tiles: b.tiles ?? [] };
}

export type SentRequestData = Omit<SentRequest, "parts"> & { parts: NonNullable<SentRequest["parts"]> };
export type { AIProvider, AIProviderView, AISettings, MaskSample, MaskSuggestion };
export { AIKind, AskStepState, ChatItemKind, MaskMode };

function aiSettings(s: AISettingsView): AISettingsData {
  return {
    ...s,
    providers: s.providers ?? [],
    masked: s.masked ?? [],
    maskModes: Object.fromEntries(Object.entries(s.maskModes ?? {}).filter(([, m]) => m)) as Record<string, MaskMode>,
  };
}

/** A kept Ask Rida chat, as the list of chats shows it. */
export interface ChatInfoData {
  id: string;
  /** The chat's first question. */
  title: string;
  started: string;
  updated: string;
  provider: string;
  model: string;
}

function chatState(c: ChatState): ChatStateData {
  return {
    ...c,
    items: (c.items ?? []).map((it) => ({
      ...it,
      columns: it.columns ?? [],
      rows: (it.rows ?? []).map((r) => r ?? []),
      draft: it.draft
        ? {
            ...it.draft,
            tags: it.draft.tags ?? [],
            params: (it.draft.params ?? []).map((p) => ({ ...p, choices: p.choices ?? [] })),
          }
        : null,
      board: it.board ? { ...it.board, tiles: it.board.tiles ?? [] } : null,
    })),
  };
}

/** Calls l with a chat each time it changes. */
export function onAskChat(l: (c: ChatStateData) => void): () => void {
  return Events.On(AskChat, (ev) => l(chatState(ev.data)));
}

export type QueryPlanNode = Omit<PlanNode, "notes" | "children"> & { notes: string[]; children: QueryPlanNode[] };
export type QueryPlan = Omit<Plan, "root" | "findings"> & { root: QueryPlanNode; findings: PlanFinding[] };
export type { PlanFinding };

function queryPlanNode(n: PlanNode): QueryPlanNode {
  return { ...n, notes: n.notes ?? [], children: (n.children ?? []).map(queryPlanNode) };
}

function queryPlan(p: Plan): QueryPlan {
  return { ...p, root: queryPlanNode(p.root), findings: p.findings ?? [] };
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

export type ServerSessionData = Omit<ServerSession, "blockedBy" | "locks"> & {
  blockedBy: number[];
  locks: SessionLock[];
};
export interface ServerActivity {
  sessions: ServerSessionData[];
  truncated: boolean;
  /** Why the engine cannot cancel a statement, or end a session, when it cannot. */
  noCancel: string;
  noEnd: string;
}
export type { SessionLock };

export type CatalogData = Omit<
  Catalog,
  "relations" | "routines" | "sequences" | "types" | "roles" | "extensions" | "schemas"
> & {
  relations: CatalogRelation[];
  routines: CatalogRoutine[];
  sequences: CatalogSequence[];
  types: (Omit<CatalogType, "labels"> & { labels: string[] })[];
  roles: (Omit<CatalogRole, "memberOf"> & { memberOf: string[] })[];
  extensions: CatalogExtension[];
  schemas: CatalogSchema[];
};
export type RoleAccessData = Omit<RoleAccess, "tables"> & { tables: TableAccess[] };
export type { CatalogRelation, CatalogRoutine, CatalogSequence, CatalogExtension, CatalogSchema, TableAccess };

export { UndoState };
export type UndoRowData = Omit<UndoRow, "key" | "columns"> & { key: Record<string, string>; columns: UndoColumn[] };
export type UndoReviewData = Omit<UndoReview, "rows" | "statements" | "problems"> & {
  rows: UndoRowData[];
  statements: string[];
  problems: RowProblem[];
};
export type RowEventData = Omit<RowEvent, "columns"> & { columns: UndoColumn[] };
export type { UndoColumn };

function undoRow(r: UndoRow): UndoRowData {
  return { ...r, key: (r.key ?? {}) as Record<string, string>, columns: r.columns ?? [] };
}

/** A schema change to review, and where it came from. */
export interface ChangeRequest {
  sql: string;
  /** Keeps the statement as written, without Rida's safer form. */
  asWritten?: boolean;
  /** Measures the effect in a transaction that is rolled back. */
  trial?: boolean;
  /** The query that suggested the change, compared first. */
  context?: string;
}

export type ChangeReviewData = Omit<ChangeReviewView, "edits" | "checks" | "notes" | "effects" | "staging"> & {
  edits: ChangeEdit[];
  checks: ChangeCheck[];
  notes: ChangeNote[];
  effects: QueryEffect[];
  staging: StagingTarget[];
};
function tidyPolicy<T extends Policy>(p: T): T & { connections: string[]; blocked: string[] } {
  return { ...p, connections: p.connections ?? [], blocked: p.blocked ?? [] };
}

function policiesData(v: PoliciesView): PoliciesData {
  return {
    ...v,
    policies: (v.policies ?? []).map((p) => ({ ...tidyPolicy(p), uses: p.uses ?? [] })),
    connections: v.connections ?? [],
  };
}

export type PolicyData = Omit<PolicyView, "uses" | "connections" | "blocked"> & {
  uses: PolicyConn[];
  connections: string[];
  blocked: string[];
};
export type PoliciesData = Omit<PoliciesView, "policies" | "connections"> & {
  policies: PolicyData[];
  connections: PolicyConn[];
};
export type PolicyTestData = Omit<PolicyTestResult, "steps"> & { steps: PolicyStep[] };

export type AgentData = Omit<AgentView, "connections"> & { connections: string[] };
export type { AuditEntry, AuditFilter, Correction, InlineAnswer, InlineRequest };
export interface AuditData {
  entries: AuditEntry[];
  total: number;
}

export type AgentsData = Omit<AgentsOverview, "agents" | "connections" | "policies"> & {
  agents: AgentData[];
  connections: AgentConn[];
  policies: string[];
};
export type DiffData = Omit<RowDiff, "key" | "columns" | "changes"> & {
  key: string[];
  columns: string[];
  changes: RowChange[];
};
export type WriteRequestData = Omit<WriteRequest, "diff" | "triggers"> & { diff: DiffData | null; triggers: string[] };
export type InboxData = Omit<Inbox, "requests"> & { requests: WriteRequestData[] };
export type { AgentChange, AgentConn, AgentCounts, AgentTools };

function agentData(a: AgentView): AgentData {
  return { ...a, connections: a.connections ?? [] };
}

function requestData(r: WriteRequest): WriteRequestData {
  const d = r.diff;
  return {
    ...r,
    triggers: r.triggers ?? [],
    diff: d ? { ...d, key: d.key ?? [], columns: d.columns ?? [], changes: d.changes ?? [] } : null,
  };
}

/** Hears that an agent saved a query or a board on the named connection. */
export function onSavedChanged(l: (connection: string) => void): () => void {
  return Events.On(SavedChanged, (ev) => l(ev.data as string));
}

/** Hears how many agents' requests wait for approval, each time agents change. */
export function onAgents(l: (waiting: number) => void): () => void {
  return Events.On(AgentsChanged, (ev) => l(ev.data as number));
}

/** Hears which request to show, when its system notification was clicked. */
export function onAgentOpen(l: (requestId: string) => void): () => void {
  return Events.On(AgentsOpen, (ev) => l(ev.data as string));
}

/** Hears each new request an agent makes. */
export function onAgentRequest(l: (r: WriteRequestData) => void): () => void {
  return Events.On(AgentsRequest, (ev) => l(requestData(ev.data as WriteRequest)));
}
export type { Gate, Policy, PolicyConn, PolicyStep };
export { Actor, Check };

export type StagingRunData = Omit<StagingRun, "checks"> & { checks: ChangeCheck[] };
export type { ChangeOutcome, ChangeProgress, ChangeReview, StagingTarget };

export type { Engine };

/**
 * The engines as their drivers describe themselves. What is particular to
 * an engine, its name, port, URLs and types, comes from here; nothing else
 * in the UI names one. Loaded before the app first draws.
 */
let engineList: Engine[] = [];

/** Reads the engines from the drivers, and keeps them for engineInfo. */
export async function loadEngines(): Promise<Engine[]> {
  engineList = ((await Connections.Engines()) ?? []).map((e) => ({
    ...e,
    urlSchemes: e.urlSchemes ?? [],
    columnTypes: e.columnTypes ?? [],
    defaultExamples: e.defaultExamples ?? [],
  }));
  return engineList;
}

/** The engines, as loaded. */
export const engines = () => engineList;

/** What an engine says of itself. */
export const engineInfo = (driver: string | undefined): Engine | undefined =>
  engineList.find((e) => e.driver === driver);

/** Engines whose database is a file on this computer, with no host or login. */
export const isFileDriver = (driver: string | undefined) => !!engineInfo(driver)?.capabilities.File;

/** An engine's name for people. */
export const engineLabel = (driver: string | undefined) => engineInfo(driver)?.label ?? driver ?? "";

/** The engine whose connection URLs start with scheme://. */
export const engineForScheme = (scheme: string) =>
  engineList.find((e) => (e.urlSchemes ?? []).includes(scheme.toLowerCase()));

/** An example connection URL for each engine that reads them: "postgres://user@host:5432/database". */
export const exampleURLs = () =>
  engineList
    .filter((e) => (e.urlSchemes ?? []).length > 0)
    .map((e) =>
      e.urlDatabaseParam
        ? `${e.urlSchemes![0]}://user@host:${e.defaultPort}?${e.urlDatabaseParam}=database`
        : `${e.urlSchemes![0]}://user@host:${e.defaultPort}/database`,
    );

/** The last part of a path: "shop.db" for "~/data/shop.db". */
export const baseName = (path: string) =>
  path
    .replace(/[/\\]+$/, "")
    .split(/[/\\]/)
    .pop() || path;
