// What the cell viewers know about values: arrays, binary, JSON and text,
// as PostgreSQL writes them as text.

/** Which viewer fits a column. */
export type ViewerKind = "json" | "array" | "binary" | "text";

export function viewerKind(type: string): ViewerKind {
  if (type === "json" || type === "jsonb") return "json";
  if (type.endsWith("[]") || type.startsWith("_")) return "array";
  if (type === "bytea") return "binary";
  return "text";
}

/**
 * Reads a one-dimensional array literal: {a,"b c",NULL}. Elements are text,
 * or null for NULL. Returns null for what it cannot read, such as an
 * array of arrays, so the value is shown as text instead.
 */
export function parseArray(text: string): (string | null)[] | null {
  const s = text.trim();
  // A lower bound written first: [0:2]={a,b,c}.
  const body = s.replace(/^\[[^\]]*\]=/, "");
  if (!body.startsWith("{") || !body.endsWith("}")) return null;
  const inner = body.slice(1, -1);
  if (inner.trim() === "") return [];
  const out: (string | null)[] = [];
  let i = 0;
  while (i <= inner.length) {
    while (inner[i] === " ") i++;
    if (inner[i] === "{") return null;
    let item = "";
    let quoted = false;
    if (inner[i] === '"') {
      quoted = true;
      i++;
      while (i < inner.length && inner[i] !== '"') {
        if (inner[i] === "\\") i++;
        item += inner[i] ?? "";
        i++;
      }
      if (inner[i] !== '"') return null;
      i++;
      while (inner[i] === " ") i++;
    } else {
      while (i < inner.length && inner[i] !== ",") {
        if (inner[i] === "\\") i++;
        item += inner[i] ?? "";
        i++;
      }
      item = item.trim();
    }
    out.push(!quoted && item.toUpperCase() === "NULL" ? null : item);
    if (i >= inner.length) break;
    if (inner[i] !== ",") return null;
    i++;
  }
  return out;
}

/** Writes an array literal, every element quoted so any text survives. */
export function formatArray(items: (string | null)[]): string {
  return `{${items.map((v) => (v === null ? "NULL" : `"${v.replace(/\\/g, "\\\\").replace(/"/g, '\\"')}"`)).join(",")}}`;
}

/** A binary value's bytes as hex, without PostgreSQL's \x, or null when it is not written as hex. */
export function byteaHex(value: string): string | null {
  return value.startsWith("\\x") && /^[0-9a-fA-F]*$/.test(value.slice(2)) && value.length % 2 === 0
    ? value.slice(2).toLowerCase()
    : null;
}

/** The first bytes as "25 50 44 46 …". */
export function hexHead(hex: string, bytes = 16): string {
  const pairs = hex.slice(0, bytes * 2).match(/../g) ?? [];
  return pairs.join(" ") + (hex.length > bytes * 2 ? " …" : "");
}

export interface Sniffed {
  label: string;
  ext: string;
  /** For an image the window can show. */
  mime?: string;
}

const MAGIC: [string, Sniffed][] = [
  ["25504446", { label: "Looks like a PDF", ext: "pdf" }],
  ["89504e47", { label: "Looks like a PNG image", ext: "png", mime: "image/png" }],
  ["ffd8ff", { label: "Looks like a JPEG image", ext: "jpg", mime: "image/jpeg" }],
  ["47494638", { label: "Looks like a GIF image", ext: "gif", mime: "image/gif" }],
  ["504b0304", { label: "Looks like a ZIP archive, or an Office file", ext: "zip" }],
  ["1f8b", { label: "Looks like gzip", ext: "gz" }],
];

/** What the bytes look like, from how they start. */
export function sniff(hex: string): Sniffed | null {
  for (const [magic, s] of MAGIC) if (hex.startsWith(magic)) return s;
  if (hex.startsWith("52494646") && hex.slice(16, 24) === "57454250")
    return { label: "Looks like a WebP image", ext: "webp", mime: "image/webp" };
  const head = hex.slice(0, 512).match(/../g) ?? [];
  if (head.length > 0 && head.every((b) => isText(parseInt(b, 16)))) return { label: "Looks like text", ext: "txt" };
  return null;
}

function isText(b: number): boolean {
  return b === 9 || b === 10 || b === 13 || (b >= 32 && b < 127) || b >= 128;
}

/** Hex to base64, for showing an image. */
export function hexToBase64(hex: string): string {
  let bin = "";
  for (let i = 0; i < hex.length; i += 2) bin += String.fromCharCode(parseInt(hex.slice(i, i + 2), 16));
  return btoa(bin);
}

/** Hex as UTF-8 text, for bytes that look like text. */
export function hexToText(hex: string): string {
  const bytes = new Uint8Array(hex.length / 2);
  for (let i = 0; i < bytes.length; i++) bytes[i] = parseInt(hex.slice(i * 2, i * 2 + 2), 16);
  return new TextDecoder().decode(bytes);
}

/** "2 lines · 128 characters · no trailing spaces" */
export function textStats(text: string): string {
  const lines = text.split("\n");
  const trailing = lines.filter((l) => /[ \t]+$/.test(l)).length;
  return [
    `${lines.length.toLocaleString("en-US")} ${lines.length === 1 ? "line" : "lines"}`,
    `${[...text].length.toLocaleString("en-US")} characters`,
    trailing === 0 ? "no trailing spaces" : `trailing spaces on ${trailing} ${trailing === 1 ? "line" : "lines"}`,
  ].join(" · ");
}

/** "48 KB" */
export function fmtSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} ${bytes === 1 ? "byte" : "bytes"}`;
  if (bytes < 1024 * 1024) return `${Math.round(bytes / 1024)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}

/** One step down a JSON value: a key of an object, or an index of an array. */
export type JsonStep = string | number;

/**
 * A path into a JSON column as SQL: metadata->'utm'->>'campaign'. The last
 * step reads text when it ends at a value that is not an object or array.
 */
export function jsonPathSql(column: string, path: JsonStep[], leaf: boolean): string {
  const col = /^[a-z_][a-z0-9_]*$/.test(column) ? column : `"${column.replace(/"/g, '""')}"`;
  return path.reduce<string>((sql, step, i) => {
    const op = leaf && i === path.length - 1 ? "->>" : "->";
    return `${sql}${op}${typeof step === "number" ? step : `'${step.replace(/'/g, "''")}'`}`;
  }, col);
}

/** The pieces of JSON text, for colour: keys, strings, and the words true, false and null. */
export function highlightJson(text: string): { text: string; kind: "" | "key" | "s" | "k" }[] {
  const out: { text: string; kind: "" | "key" | "s" | "k" }[] = [];
  const re = /("(?:[^"\\]|\\.)*")(\s*:)?|\b(true|false|null)\b|([^"tfn]+|.)/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(text))) {
    if (m[1]) {
      out.push({ text: m[1], kind: m[2] ? "key" : "s" });
      if (m[2]) out.push({ text: m[2], kind: "" });
    } else if (m[3]) out.push({ text: m[3], kind: "k" });
    else out.push({ text: m[0], kind: "" });
  }
  return out;
}
