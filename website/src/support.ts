// What works on each database, and what is planned. Keep in step with the
// drivers' Capabilities and with the README's "What works where" and
// "Roadmap" sections.

/** yes: works today. planned: on the roadmap. none: the database has no such thing. */
export type Mark = "yes" | "planned" | "none";

export const engines = [
  "PostgreSQL",
  "MySQL and MariaDB",
  "ClickHouse",
  "SQL Server",
  "SQLite",
  "MongoDB",
  "Redis",
  "Weaviate",
] as const;

const all: Mark[] = ["yes", "yes", "yes", "yes", "yes", "yes", "yes", "yes"];

export const support: { feature: string; marks: Mark[] }[] = [
  { feature: "Browse, filter and query", marks: all },
  { feature: "Ask Rida, saved queries and boards", marks: all },
  { feature: "Edit rows, checked first", marks: all },
  { feature: "Import CSV and Excel", marks: all },
  { feature: "Health checks", marks: all },
  { feature: "Edit structure", marks: ["yes", "yes", "yes", "yes", "yes", "planned", "none", "planned"] },
  { feature: "Explain a query", marks: ["yes", "yes", "yes", "yes", "yes", "yes", "none", "none"] },
  { feature: "Activity and blocking", marks: ["yes", "yes", "yes", "yes", "none", "yes", "yes", "none"] },
  { feature: "Backup and restore", marks: ["yes", "yes", "yes", "planned", "yes", "yes", "yes", "planned"] },
  { feature: "Server log", marks: ["yes", "planned", "planned", "planned", "none", "planned", "none", "none"] },
  {
    feature: "Objects and privileges",
    marks: ["yes", "planned", "planned", "planned", "none", "none", "none", "none"],
  },
  { feature: "Search by meaning", marks: ["none", "none", "none", "none", "none", "none", "none", "yes"] },
];

/** What is not built yet, built when people ask for it. */
export const roadmap: { title: string; detail: string }[] = [
  {
    title: "Backup and restore for SQL Server",
    detail: "SQL Server's own backups are written on the server, so Rida would write the tables and their rows itself.",
  },
  {
    title: "Backup and restore for Weaviate",
    detail: "Objects with their vectors, without a storage module on the server.",
  },
  {
    title: "Server log beyond PostgreSQL",
    detail: "MySQL and MariaDB, SQL Server, ClickHouse and MongoDB, read and searched as PostgreSQL's is.",
  },
  {
    title: "Objects and privileges beyond PostgreSQL",
    detail: "Every object and who may do what, for MySQL and MariaDB, SQL Server and ClickHouse.",
  },
  {
    title: "Edit structure in MongoDB and Weaviate",
    detail:
      "MongoDB's indexes and validation rules, and Weaviate's classes and properties, previewed before they change.",
  },
  {
    title: "More databases",
    detail: "Each engine is its own package behind one interface, so a new one does not touch the rest.",
  },
];
