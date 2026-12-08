import { useEffect, useMemo, useState } from "react";
import { api, type CatalogData, type DbObject, type RoleAccessData, type SessionInfo, type TableAccess } from "./api";
import { Access, ObjectKind } from "../bindings/github.com/suberahq/rida/internal/driver/models";
import { fmtBytes } from "./SchemaView";
import { SqlText } from "./SavedView";

interface Props {
  id: string;
  active: boolean;
  session: SessionInfo;
  schema: string;
  /** The connection's name, for "the role Rida connects as on …". */
  label: string;
  busyElsewhere: boolean;
  /** Changes when objects were created or changed, to read them again. */
  objectsKey: number;
  /** The session's tables, views and routines, to open them from here. */
  objects: DbObject[];
  onSchemaChange: (schema: string) => void;
  /** Back to the tables and their diagram. */
  onBack: () => void;
  onOpen: (o: DbObject) => void;
  onEditStructure: (o: DbObject) => void;
  onOpenSql: (sql: string) => void;
  onToast: (text: string) => void;
}

type Kind = "tables" | "views" | "matviews" | "functions" | "sequences" | "types" | "roles" | "extensions" | "schemas";

/** A sequence this far through its range is worth a look. */
const SEQUENCE_WARN = 0.75;

/**
 * ObjectsView is the objects page, as in the design: a schema's tables,
 * views, functions, sequences and types, and the database's roles,
 * extensions and schemas, each a list with the picked one on the right.
 * Roles show what each may do on the schema's tables.
 */
export function ObjectsView(props: Props) {
  const { active, session, schema, busyElsewhere, objectsKey } = props;
  const [kind, setKind] = useState<Kind>("tables");
  const [cat, setCat] = useState<CatalogData | null>(null);
  const [error, setError] = useState("");
  const [picked, setPicked] = useState<Partial<Record<Kind, string>>>({});
  const [role, setRole] = useState("");
  const [access, setAccess] = useState<RoleAccessData | null>(null);
  const [accessError, setAccessError] = useState("");
  const supported = session.capabilities.Catalog;

  useEffect(() => {
    if (!active || !supported || busyElsewhere) return;
    let live = true;
    api
      .catalog(session.id, schema)
      .then((c) => {
        if (!live) return;
        setCat(c);
        setError("");
        setRole((r) => (r && c.roles.some((x) => x.name === r) ? r : c.currentRole));
      })
      .catch((err) => live && setError(errText(err)));
    return () => {
      live = false;
    };
  }, [active, supported, busyElsewhere, session.id, schema, objectsKey]);

  useEffect(() => {
    if (!active || !role || kind !== "roles" || busyElsewhere) return;
    let live = true;
    api
      .roleAccess(session.id, schema, role)
      .then((a) => {
        if (!live) return;
        setAccess(a);
        setAccessError("");
      })
      .catch((err) => live && setAccessError(errText(err)));
    return () => {
      live = false;
    };
  }, [active, role, kind, busyElsewhere, session.id, schema, objectsKey]);

  const lists = useMemo(() => {
    const rel = cat?.relations ?? [];
    return {
      tables: rel.filter((r) => r.kind === ObjectKind.KindTable),
      views: rel.filter((r) => r.kind === ObjectKind.KindView),
      matviews: rel.filter((r) => r.kind === ObjectKind.KindMaterializedView),
    };
  }, [cat]);

  const counts: Record<Kind, number> = {
    tables: lists.tables.length,
    views: lists.views.length,
    matviews: lists.matviews.length,
    functions: cat?.routines.length ?? 0,
    sequences: cat?.sequences.length ?? 0,
    types: cat?.types.length ?? 0,
    roles: cat?.roles.length ?? 0,
    extensions: cat?.extensions.length ?? 0,
    schemas: cat?.schemas.length ?? 0,
  };

  const pick = (name: string) => setPicked((p) => ({ ...p, [kind]: name }));
  const object = (name: string, sig?: string) =>
    props.objects.find((o) => o.schema === schema && o.name === name && (sig === undefined || o.signature === sig));

  if (!supported) {
    return (
      <Page {...props} kind={kind}>
        <p className="muted objects-page-empty">This database cannot list its other objects and roles.</p>
      </Page>
    );
  }

  let main: React.ReactNode = null;
  let side: React.ReactNode = null;
  if (cat) {
    const chosen = (names: string[]) => {
      const p = picked[kind];
      return p && names.includes(p) ? p : (names[0] ?? "");
    };
    switch (kind) {
      case "tables":
      case "views":
      case "matviews": {
        const list = lists[kind];
        const cur = chosen(list.map((r) => r.name));
        const r = list.find((x) => x.name === cur);
        main = (
          <ListTable
            label={TITLES[kind]}
            cols={
              kind === "tables"
                ? ["Name", "Rows", "Size", "Owner"]
                : kind === "matviews"
                  ? ["Name", "Size", "Owner"]
                  : ["Name", "Owner"]
            }
            widths={kind === "tables" ? "minmax(180px, 1fr) 110px 100px 140px" : undefined}
            rows={list.map((x) => ({
              key: x.name,
              cells:
                kind === "tables"
                  ? [x.name, x.rowEstimate >= 0 ? `~${fmtCount(x.rowEstimate)}` : "", fmtBytes(x.bytes), x.owner]
                  : kind === "matviews"
                    ? [x.name, fmtBytes(x.bytes), x.owner]
                    : [x.name, x.owner],
            }))}
            picked={cur}
            onPick={pick}
            empty={`No ${TITLES[kind].toLowerCase()} in ${schema}.`}
          />
        );
        if (r) {
          const o = object(r.name);
          side = (
            <>
              <SideTitle name={r.name} note={KIND_WORD[kind]} />
              {r.comment && <p>{r.comment}</p>}
              {r.definition && <SqlText sql={r.definition} />}
              <dl className="kv-list">
                {kind === "tables" && (
                  <Kv k="Rows, estimated" v={r.rowEstimate >= 0 ? fmtCount(r.rowEstimate) : "No statistics yet"} />
                )}
                {kind !== "views" && <Kv k="Size with indexes" v={fmtBytes(r.bytes)} />}
                <Kv k="Owner" v={r.owner} mono />
              </dl>
              {o && (
                <div className="row-gap">
                  <button className="btn" onClick={() => props.onOpen(o)}>
                    Open rows
                  </button>
                  {kind === "tables" && session.capabilities.EditStructure && (
                    <button className="btn" onClick={() => props.onEditStructure(o)}>
                      Edit structure
                    </button>
                  )}
                </div>
              )}
            </>
          );
        }
        break;
      }
      case "functions": {
        const key = (f: { name: string; signature: string }) => `${f.name}(${f.signature})`;
        const cur = chosen(cat.routines.map(key));
        const f = cat.routines.find((x) => key(x) === cur);
        main = (
          <ListTable
            label="Functions"
            cols={["Name", "Returns", "Language", "Owner"]}
            widths="minmax(220px, 1.4fr) minmax(120px, 1fr) 100px 130px"
            rows={cat.routines.map((x) => ({
              key: key(x),
              cells: [key(x), x.kind === ObjectKind.KindProcedure ? "procedure" : x.returns, x.language, x.owner],
            }))}
            picked={cur}
            onPick={pick}
            empty={`No functions in ${schema}.`}
          />
        );
        if (f) {
          const o = object(f.name, f.signature);
          side = (
            <>
              <SideTitle
                name={`${f.name}(${f.signature})`}
                note={f.kind === ObjectKind.KindProcedure ? "Procedure" : "Function"}
              />
              {f.comment && <p>{f.comment}</p>}
              <dl className="kv-list">
                {f.kind !== ObjectKind.KindProcedure && <Kv k="Returns" v={f.returns} mono />}
                <Kv k="Language" v={f.language} />
                {f.kind !== ObjectKind.KindProcedure && <Kv k="Volatility" v={f.volatility} />}
                <Kv
                  k="Runs with the rights of"
                  v={f.securityDefiner ? `its owner, ${f.owner}` : "the caller"}
                  tone={f.securityDefiner ? "warn" : undefined}
                />
                <Kv k="Owner" v={f.owner} mono />
              </dl>
              {o && (
                <div className="row-gap">
                  <button className="btn" onClick={() => props.onOpen(o)}>
                    Open definition
                  </button>
                </div>
              )}
            </>
          );
        }
        break;
      }
      case "sequences": {
        const cur = chosen(cat.sequences.map((s) => s.name));
        const q = cat.sequences.find((x) => x.name === cur);
        main = (
          <ListTable
            label="Sequences"
            cols={["Name", "Type", "Last value", "Used", "Column"]}
            widths="minmax(180px, 1fr) 90px 120px 80px minmax(140px, 1fr)"
            rows={cat.sequences.map((x) => {
              const u = used(x);
              return {
                key: x.name,
                cells: [
                  x.name,
                  x.type,
                  x.last === null ? "not used yet" : fmtCount(x.last),
                  u === null ? "" : pct(u),
                  x.ownedBy,
                ],
                tones: [
                  undefined,
                  undefined,
                  x.last === null ? "muted" : undefined,
                  u !== null && u >= SEQUENCE_WARN ? "warn" : undefined,
                ],
              };
            })}
            picked={cur}
            onPick={pick}
            empty={`No sequences in ${schema}.`}
          />
        );
        if (q) {
          const u = used(q);
          side = (
            <>
              <SideTitle name={q.name} note="Sequence" />
              <dl className="kv-list">
                <Kv k="Column" v={q.ownedBy || "None; called by name"} mono={!!q.ownedBy} />
                <Kv k="Type" v={q.type} mono />
                <Kv k="Last value" v={q.last === null ? "Not used yet, or hidden from this user" : fmtCount(q.last)} />
                <Kv k="Starts at" v={fmtCount(q.start)} />
                <Kv k="Step" v={fmtCount(q.increment)} />
                <Kv k="Range" v={`${fmtCount(q.min)} to ${fmtCount(q.max)}`} />
                <Kv k="At the end" v={q.cycle ? "Starts over" : "Stops with an error"} />
                <Kv k="Owner" v={q.owner} mono />
              </dl>
              {u !== null && u >= SEQUENCE_WARN && !q.cycle && (
                <div className="re-card warn">
                  <strong>{pct(u)} of its numbers are used</strong>
                  <span>
                    When they run out, adding a row fails. Changing the column and the sequence to bigint gives it room.
                  </span>
                </div>
              )}
            </>
          );
        }
        break;
      }
      case "types": {
        const cur = chosen(cat.types.map((t) => t.name));
        const t = cat.types.find((x) => x.name === cur);
        main = (
          <ListTable
            label="Types and enums"
            cols={["Name", "Kind", "Values or definition"]}
            widths="minmax(160px, 1fr) 100px minmax(220px, 2fr)"
            rows={cat.types.map((x) => ({
              key: x.name,
              cells: [x.name, x.kind, x.kind === "enum" ? x.labels.join(", ") : x.definition],
            }))}
            picked={cur}
            onPick={pick}
            empty={`No types in ${schema}.`}
          />
        );
        if (t) {
          side = (
            <>
              <SideTitle name={t.name} note={capitalize(t.kind)} />
              {t.comment && <p>{t.comment}</p>}
              {t.kind === "enum" ? (
                <ol className="enum-labels m">
                  {t.labels.map((l) => (
                    <li key={l}>{l}</li>
                  ))}
                </ol>
              ) : (
                <pre className="m sql-text">{t.definition}</pre>
              )}
              <dl className="kv-list">
                {t.kind === "enum" && <Kv k="Values" v={String(t.labels.length)} />}
                <Kv k="Owner" v={t.owner} mono />
              </dl>
              {t.kind === "enum" && (
                <p className="muted">Values are sorted in the order they were added, not by name.</p>
              )}
            </>
          );
        }
        break;
      }
      case "extensions": {
        const cur = chosen(cat.extensions.map((e) => e.name));
        const e = cat.extensions.find((x) => x.name === cur);
        main = (
          <ListTable
            label="Extensions"
            cols={["Name", "Version", "Schema", "Description"]}
            widths="minmax(140px, 1fr) 90px 110px minmax(220px, 2fr)"
            rows={cat.extensions.map((x) => ({ key: x.name, cells: [x.name, x.version, x.schema, x.comment] }))}
            picked={cur}
            onPick={pick}
            empty="No extensions are installed."
          />
        );
        if (e)
          side = (
            <>
              <SideTitle name={e.name} note="Extension" />
              {e.comment && <p>{e.comment}</p>}
              <dl className="kv-list">
                <Kv k="Version" v={e.version} mono />
                <Kv k="Schema" v={e.schema} mono />
              </dl>
            </>
          );
        break;
      }
      case "schemas": {
        const cur = chosen(cat.schemas.map((s) => s.name));
        const s = cat.schemas.find((x) => x.name === cur);
        main = (
          <ListTable
            label="Schemas"
            cols={["Name", "Owner", "Tables", "Views", "Functions"]}
            widths="minmax(160px, 1fr) 130px 80px 80px 90px"
            rows={cat.schemas.map((x) => ({
              key: x.name,
              cells: [x.name, x.owner, fmtCount(x.tables), fmtCount(x.views), fmtCount(x.routines)],
              tones: [x.usable ? undefined : "muted"],
            }))}
            picked={cur}
            onPick={pick}
            empty="No schemas."
          />
        );
        if (s)
          side = (
            <>
              <SideTitle name={s.name} note={s.name === schema ? "Schema · shown" : "Schema"} />
              {s.comment && <p>{s.comment}</p>}
              <dl className="kv-list">
                <Kv k="Owner" v={s.owner} mono />
                <Kv k="Tables" v={fmtCount(s.tables)} />
                <Kv k="Views" v={fmtCount(s.views)} />
                <Kv k="Functions" v={fmtCount(s.routines)} />
                <Kv k="You may use it" v={s.usable ? "Yes" : "No"} tone={s.usable ? "ok" : "bad"} />
              </dl>
              {s.name !== schema && s.usable && (
                <div className="row-gap">
                  <button className="btn" onClick={() => props.onSchemaChange(s.name)}>
                    Show {s.name}
                  </button>
                </div>
              )}
            </>
          );
        break;
      }
      case "roles": {
        const r = cat.roles.find((x) => x.name === role);
        const current = role === cat.currentRole;
        const writes = !!access && (access.superuser || access.tables.some(canWrite));
        main = (
          <>
            <div className="objects-main-head">
              <span className="objects-main-title">Roles</span>
              <span className="muted">What each role may do on the tables in {schema}</span>
              <div className="spacer" />
              <select
                className="re-input m auto"
                aria-label="Role"
                value={role}
                onChange={(e) => setRole(e.target.value)}
              >
                {cat.roles.map((x) => (
                  <option key={x.name} value={x.name}>
                    {x.name}
                    {x.name === cat.currentRole ? " (Rida)" : ""}
                  </option>
                ))}
              </select>
            </div>
            {accessError && <div className="re-card bad">{accessError}</div>}
            {access && access.role === role && (
              <>
                {!access.usage && !access.superuser && (
                  <div className="re-card warn">
                    {role} may not use the schema {schema}, so it reaches none of these tables, whatever they allow.
                  </div>
                )}
                <AccessGrid tables={access.tables} />
                <p className="muted objects-note">
                  {current
                    ? `This is the role Rida connects as on ${props.label}. `
                    : `${role} may do this through its own grants and those of the roles it belongs to. `}
                  {access.superuser
                    ? "It is a superuser, so it may do anything, whatever the grants say."
                    : access.tables.some((t) => [t.select, t.insert, t.update].includes(Access.AccessColumns))
                      ? "A ◐ is a right on some columns only."
                      : ""}
                </p>
              </>
            )}
          </>
        );
        if (r) {
          side = (
            <>
              <SideTitle name={r.name} note={current ? "Rida connects as this role" : "Role"} />
              <dl className="kv-list">
                <Kv k="Can log in" v={r.login ? "Yes" : "No"} />
                <Kv k="Superuser" v={r.superuser ? "Yes" : "No"} tone={r.superuser ? "bad" : "ok"} />
                <Kv
                  k="Member of"
                  v={r.memberOf.length ? r.memberOf.join(", ") : "No other role"}
                  mono={r.memberOf.length > 0}
                />
                <Kv k="Connection limit" v={r.connLimit < 0 ? "None" : String(r.connLimit)} />
                {r.createDb && <Kv k="Creates databases" v="Yes" />}
                {r.createRole && <Kv k="Creates roles" v="Yes" tone="warn" />}
                {r.bypassRls && <Kv k="Bypasses row security" v="Yes" tone="warn" />}
                {r.replication && <Kv k="Replication" v="Yes" />}
                {r.validUntil && <Kv k="Password valid until" v={r.validUntil} />}
              </dl>
              {current && access && access.role === role && writes && (
                <div className="re-card warn">
                  <strong>{access.superuser ? "Rida connects as a superuser" : "This role can change data"}</strong>
                  <span>
                    {access.superuser
                      ? "Anything run here may do anything on this server. "
                      : "Anything run here may change rows. "}
                    For browsing and reports, a read-only role makes a wrong statement fail instead of change data.
                  </span>
                  <button className="btn" onClick={() => props.onOpenSql(access.readOnlyDraft)}>
                    Draft a read-only role
                  </button>
                </div>
              )}
              <div className="spacer-v" />
              <p className="muted">
                The draft opens in a query tab, to review and run yourself. Rida changes no role on its own.
              </p>
            </>
          );
        }
        break;
      }
    }
  }

  return (
    <Page {...props} kind={kind} grants={kind === "roles" && access && access.role === role ? access : null}>
      <nav className="objects-types" aria-label="Object types">
        <div className="objects-type-group">
          <div className="section-label">In {schema}</div>
          {(["tables", "views", "matviews", "functions", "sequences", "types"] as const).map((k) => (
            <TypeButton key={k} k={k} on={kind === k} n={cat ? counts[k] : null} onClick={() => setKind(k)} />
          ))}
        </div>
        <div className="objects-type-group">
          <div className="section-label">Database</div>
          {(["roles", "extensions", "schemas"] as const).map((k) => (
            <TypeButton key={k} k={k} on={kind === k} n={cat ? counts[k] : null} onClick={() => setKind(k)} />
          ))}
        </div>
      </nav>
      <main className="objects-main">
        {error && <div className="re-card bad">{error}</div>}
        {!cat && !error && <p className="muted">{busyElsewhere ? "Waiting for the running query…" : "Reading…"}</p>}
        {main}
      </main>
      <aside className="objects-side" aria-label="Details">
        {side ?? (cat && <p className="muted">Nothing to show.</p>)}
      </aside>
    </Page>
  );
}

function Page(props: Props & { kind: Kind; grants?: RoleAccessData | null; children: React.ReactNode }) {
  const { id, active, grants } = props;
  return (
    <div
      className={`tab-view objects-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      aria-label="Objects"
      inert={!active}
    >
      <header className="page-head">
        <h1>Objects</h1>
        <span className="muted">Schema {props.schema}</span>
        <div className="spacer" />
        {grants && (
          <button
            className="btn"
            onClick={() =>
              navigator.clipboard
                .writeText(grants.grants)
                .then(() => props.onToast(`Copied the grants of ${grants.role} as SQL`))
                .catch(() => props.onToast("Could not copy"))
            }
          >
            Copy grants as SQL
          </button>
        )}
        <button className="btn" onClick={props.onBack}>
          Tables and diagram
        </button>
      </header>
      <div className="objects-body">{props.children}</div>
    </div>
  );
}

function TypeButton({ k, on, n, onClick }: { k: Kind; on: boolean; n: number | null; onClick: () => void }) {
  return (
    <button className={`objects-type${on ? " on" : ""}`} aria-current={on ? "true" : undefined} onClick={onClick}>
      <span>{TITLES[k]}</span>
      <span className="m muted">{n === null ? "" : n.toLocaleString("en-US")}</span>
    </button>
  );
}

function AccessGrid({ tables }: { tables: TableAccess[] }) {
  const rights = ["select", "insert", "update", "delete", "truncate"] as const;
  return (
    <div className="objects-scroll">
      <div className="access-grid m" role="table" aria-label="Rights on each table">
        <div className="access-row access-head" role="row">
          <span role="columnheader">Table</span>
          {rights.map((r) => (
            <span key={r} role="columnheader">
              {capitalize(r)}
            </span>
          ))}
        </div>
        {tables.map((t) => (
          <div className="access-row" role="row" key={t.name}>
            <span>
              {t.name}
              {t.kind !== ObjectKind.KindTable && <span className="muted"> · view</span>}
            </span>
            {rights.map((r) => (
              <span key={r}>
                <AccessMark a={t[r]} />
              </span>
            ))}
          </div>
        ))}
        {tables.length === 0 && <p className="muted objects-note">No tables in this schema.</p>}
      </div>
    </div>
  );
}

function AccessMark({ a }: { a: Access }) {
  if (a === Access.AccessAll)
    return (
      <span className="ok" aria-label="allowed">
        ✓
      </span>
    );
  if (a === Access.AccessColumns)
    return (
      <span className="warn" aria-label="on some columns" title="On some columns only">
        ◐
      </span>
    );
  return (
    <span className="muted" aria-label="not allowed">
      –
    </span>
  );
}

interface ListRow {
  key: string;
  cells: string[];
  tones?: (string | undefined)[];
}

function ListTable({
  label,
  cols,
  widths,
  rows,
  picked,
  onPick,
  empty,
}: {
  label: string;
  cols: string[];
  widths?: string;
  rows: ListRow[];
  picked: string;
  onPick: (key: string) => void;
  empty: string;
}) {
  const template = widths ?? `minmax(200px, 1fr) repeat(${cols.length - 1}, 140px)`;
  return (
    <>
      <div className="objects-main-head">
        <span className="objects-main-title">{label}</span>
        <span className="muted">{rows.length.toLocaleString("en-US")}</span>
      </div>
      {rows.length === 0 ? (
        <p className="muted">{empty}</p>
      ) : (
        <div className="objects-scroll">
          <div className="objects-list m" role="table" aria-label={label}>
            <div className="objects-row objects-head" role="row" style={{ gridTemplateColumns: template }}>
              {cols.map((c) => (
                <span key={c} role="columnheader">
                  {c}
                </span>
              ))}
            </div>
            {rows.map((r) => (
              <button
                key={r.key}
                role="row"
                className={`objects-row${r.key === picked ? " picked" : ""}`}
                aria-selected={r.key === picked}
                style={{ gridTemplateColumns: template }}
                onClick={() => onPick(r.key)}
              >
                {r.cells.map((c, i) => (
                  <span key={i} className={r.tones?.[i]} title={c}>
                    {c}
                  </span>
                ))}
              </button>
            ))}
          </div>
        </div>
      )}
    </>
  );
}

function SideTitle({ name, note }: { name: string; note: string }) {
  return (
    <div className="objects-side-title">
      <span className="m">{name}</span>
      <span className="muted">{note}</span>
    </div>
  );
}

function Kv({ k, v, mono, tone }: { k: string; v: string; mono?: boolean; tone?: string }) {
  return (
    <div>
      <dt>{k}</dt>
      <dd className={[mono ? "m" : "", tone ?? ""].filter(Boolean).join(" ") || undefined}>{v}</dd>
    </div>
  );
}

const TITLES: Record<Kind, string> = {
  tables: "Tables",
  views: "Views",
  matviews: "Materialized views",
  functions: "Functions",
  sequences: "Sequences",
  types: "Types and enums",
  roles: "Roles",
  extensions: "Extensions",
  schemas: "Schemas",
};

const KIND_WORD: Record<"tables" | "views" | "matviews", string> = {
  tables: "Table",
  views: "View",
  matviews: "Materialized view",
};

function canWrite(t: TableAccess): boolean {
  return [t.insert, t.update, t.delete, t.truncate].some((a) => a !== Access.$zero);
}

/** How much of a sequence's range is used, or null when it has not started. */
function used(q: { last: number | null; min: number; max: number; increment: number }): number | null {
  if (q.last === null || q.max <= q.min) return null;
  const u = q.increment > 0 ? (q.last - q.min) / (q.max - q.min) : (q.max - q.last) / (q.max - q.min);
  return Math.max(0, Math.min(1, u));
}

/** A share as a percentage, rounded down, so a sequence nearly full never reads 100%. */
function pct(u: number): string {
  if (u > 0 && u < 0.001) return "<0.1%";
  const tenths = Math.floor(u * 1000) / 10;
  return u < 0.1 || (u > 0.99 && u < 1) ? `${tenths.toFixed(1)}%` : `${Math.floor(u * 100)}%`;
}

function fmtCount(n: number): string {
  return n.toLocaleString("en-US");
}

function capitalize(s: string): string {
  return s.charAt(0).toUpperCase() + s.slice(1);
}

function errText(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}
