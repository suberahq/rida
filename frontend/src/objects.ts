// Grouping and formatting for the objects sidebar. No imports with side
// effects, so this can run outside the app.
import { ObjectKind, type $Object as DbObject } from "../bindings/github.com/suberahq/rida/internal/driver/models";

export interface Group {
  label: string;
  objects: DbObject[];
}

const isView = (o: DbObject) => o.kind === ObjectKind.KindView || o.kind === ObjectKind.KindMaterializedView;

/** Whether o is a function or procedure, which has a definition rather than rows. */
export function isRoutine(o: DbObject): boolean {
  return o.kind === ObjectKind.KindFunction || o.kind === ObjectKind.KindProcedure;
}

/** The name shown for o: routines carry their argument types, as overloads share a name. */
export function displayName(o: DbObject): string {
  return isRoutine(o) ? `${o.name}(${o.signature})` : o.name;
}

/**
 * Groups objects into "Tables · schema", "Views", "Functions" and
 * "Procedures" sections, public schema first. All but tables carry the schema
 * in their label only when there is more than one.
 */
export function groupObjects(objects: DbObject[], filter: string): Group[] {
  const f = filter.trim().toLowerCase();
  const shown = f ? objects.filter((o) => `${o.schema}.${o.name}`.toLowerCase().includes(f)) : objects;
  const schemas = [...new Set(objects.map((o) => o.schema))].sort((a, b) =>
    a === "public" ? -1 : b === "public" ? 1 : a.localeCompare(b),
  );
  const many = schemas.length > 1;
  const sections: [string, (o: DbObject) => boolean][] = [
    ["Views", isView],
    ["Functions", (o) => o.kind === ObjectKind.KindFunction],
    ["Procedures", (o) => o.kind === ObjectKind.KindProcedure],
  ];
  const groups: Group[] = [];
  for (const s of schemas) {
    const inSchema = shown.filter((o) => o.schema === s);
    const tables = inSchema.filter((o) => o.kind === ObjectKind.KindTable);
    if (tables.length) groups.push({ label: s ? `Tables · ${s}` : "Tables", objects: tables });
    for (const [title, match] of sections) {
      const objs = inSchema.filter(match);
      if (objs.length) groups.push({ label: many && s ? `${title} · ${s}` : title, objects: objs });
    }
  }
  return groups;
}

/** Whether a and b are the same object; overloaded routines differ by signature. */
export function sameObject(a: DbObject | null | undefined, b: DbObject | null | undefined): boolean {
  return (
    !!a && !!b && a.kind === b.kind && a.schema === b.schema && a.name === b.name && a.signature === b.signature
  );
}

/** 950 → "950", 2140 → "2,140", 84_210 → "84k", 1_204_311 → "1.2M". */
export function fmtEstimate(n: number): string {
  if (n < 10_000) return n.toLocaleString("en-US");
  // Thresholds sit where rounding would otherwise print "1000k" or "1000.0M".
  if (n < 999_500) return `${Math.round(n / 1000)}k`;
  if (n < 999_950_000) return `${(n / 1_000_000).toFixed(1)}M`;
  return `${(n / 1_000_000_000).toFixed(1)}B`;
}
