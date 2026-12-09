import { WolfMark } from "./Welcome";

/** The sections of the app the rail switches between, as in the design. */
export type Section =
  | "tables"
  | "query"
  | "saved"
  | "boards"
  | "schema"
  | "history"
  | "logs"
  | "activity"
  | "health"
  | "notes"
  | "change"
  | "policies"
  | "agents"
  | "review"
  | "approvals"
  | "audit"
  | "settings"
  | "backup"
  | "restore";

const ICONS: Record<Section, React.ReactNode> = {
  tables: (
    <>
      <rect x="3" y="4" width="18" height="16" rx="2" />
      <path d="M3 10h18M9 4v16" />
    </>
  ),
  query: <path d="M5 7l5 5-5 5M13 17h6" />,
  saved: <path d="M7 4h10v16l-5-4-5 4z" />,
  boards: (
    <>
      <rect x="3" y="4" width="8" height="7" rx="1.5" />
      <rect x="13" y="4" width="8" height="4" rx="1.5" />
      <rect x="13" y="10" width="8" height="10" rx="1.5" />
      <rect x="3" y="13" width="8" height="7" rx="1.5" />
    </>
  ),
  schema: (
    <>
      <rect x="3" y="3" width="7" height="6" rx="1" />
      <rect x="14" y="15" width="7" height="6" rx="1" />
      <path d="M6.5 9v5a2 2 0 0 0 2 2H14" />
    </>
  ),
  history: (
    <>
      <circle cx="12" cy="12" r="8" />
      <path d="M12 8v4l3 2" />
    </>
  ),
  logs: <path d="M5 7h14M5 12h14M5 17h9" />,
  activity: (
    <>
      <circle cx="12" cy="12" r="8" />
      <path d="M8 12h2l1-3 2 6 1-3h2" />
    </>
  ),
  health: <path d="M3 12h4l2-6 4 12 2-6h6" />,
  notes: (
    <>
      <path d="M5 4h10l4 4v12H5z" />
      <path d="M9 12h6M9 16h4" />
    </>
  ),
  change: (
    <>
      <rect x="3" y="3" width="7" height="6" rx="1" />
      <path d="M14 6h7M17.5 2.5v7M6.5 9v5a2 2 0 0 0 2 2H14" />
      <rect x="14" y="13" width="7" height="6" rx="1" />
    </>
  ),
  backup: (
    <>
      <rect x="3" y="4" width="18" height="5" rx="1.5" />
      <path d="M5 9v9a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V9M10 13h4" />
    </>
  ),
  restore: (
    <>
      <rect x="3" y="4" width="18" height="5" rx="1.5" />
      <path d="M5 9v9a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V9M12 18v-6M9.5 14.5 12 12l2.5 2.5" />
    </>
  ),
  agents: <path d="M12 3l7 3v5c0 5-3 8-7 10-4-2-7-5-7-10V6z" />,
  review: <path d="M12 3l7 3v5c0 5-3 8-7 10-4-2-7-5-7-10V6z" />,
  approvals: (
    <>
      <path d="M12 3l7 3v5c0 5-3 8-7 10-4-2-7-5-7-10V6z" />
      <path d="M9 12l2 2 4-4" />
    </>
  ),
  audit: (
    <>
      <path d="M12 3l7 3v5c0 5-3 8-7 10-4-2-7-5-7-10V6z" />
      <path d="M9 10h6M9 14h4" />
    </>
  ),
  policies: (
    <>
      <path d="M10 6h10M10 12h10M10 18h10" />
      <path d="M4 6l1.5 1.5L8 5M4 12l1.5 1.5L8 11M4 18l1.5 1.5L8 17" />
    </>
  ),
  settings: (
    <>
      <path d="M4 7h10M18 7h2M4 17h2M10 17h10" />
      <circle cx="16" cy="7" r="2" />
      <circle cx="8" cy="17" r="2" />
    </>
  ),
};

/**
 * Sections a session's engine has no use for: Health and Activity read the
 * server's statistics and connections, and Backup and Restore run the
 * engine's own tools, which only some engines have.
 */
export function unusedSections(session: { capabilities: { Health: boolean; Activity: boolean; Backup: boolean } }) {
  const out = new Set<Section>();
  if (!session.capabilities.Health && !session.capabilities.Activity) out.add("health");
  if (!session.capabilities.Activity) out.add("activity");
  if (!session.capabilities.Backup) {
    out.add("backup");
    out.add("restore");
  }
  return out;
}

/** Sections on the rail; the rest open from the command bar and menus. */
export const SECTIONS: { section: Section; label: string; title: string; rail?: false }[] = [
  { section: "tables", label: "Tables", title: "Browse tables and views" },
  { section: "query", label: "Query", title: "Write and run SQL" },
  { section: "saved", label: "Saved", title: "Saved queries" },
  { section: "boards", label: "Boards", title: "Saved queries side by side, as numbers, charts and tables" },
  {
    section: "schema",
    label: "Schema",
    title: "Tables, keys, indexes and DDL",
  },
  {
    section: "history",
    label: "History",
    title: "Statements you have run on this connection",
  },
  { section: "logs", label: "Logs", title: "The server's log and Rida's own" },
  {
    section: "notes",
    label: "Semantic notes",
    title: "Your team's terms and column notes, which Ask Rida reads",
    rail: false,
  },
  {
    section: "change",
    label: "Schema change review",
    title: "What a schema change would lock, cost and need, before it runs",
    rail: false,
  },
  { section: "health", label: "Health", title: "Checks on the database's statistics, and its largest tables" },
  {
    section: "activity",
    label: "Activity",
    title: "The server's sessions, what they hold and wait for",
    rail: false,
  },
  {
    section: "agents",
    label: "Agents",
    title: "Agents that use Rida over MCP, what they may do, and their writes waiting for you",
  },
  { section: "review", label: "Review", title: "An agent's write, before it runs", rail: false },
  {
    section: "approvals",
    label: "Approvals",
    title: "What agents asked to change: waiting for you, and decided today",
    rail: false,
  },
  {
    section: "audit",
    label: "Audit log",
    title: "Everything run on every connection, and what agents asked for: who, what, and what happened",
    rail: false,
  },
  {
    section: "policies",
    label: "Policies",
    title: "Who may write to each connection, and the limits on every write",
  },
  { section: "settings", label: "Settings", title: "Settings (⌘ ,)" },
  { section: "backup", label: "Backup", title: "Back up this database with pg_dump", rail: false },
  { section: "restore", label: "Restore", title: "Restore a backup with pg_restore", rail: false },
];

/** The dark rail down the left edge: the mark, then one button per section. */
export function Rail({
  current,
  onSelect,
  badges = {},
  hidden,
}: {
  current: Section;
  onSelect: (s: Section) => void;
  /** Sections the session has no use for. */
  hidden?: Set<Section>;
  /** A count to show on a section, such as requests waiting under Agents. */
  badges?: Partial<Record<Section, number>>;
}) {
  return (
    <nav className="rail" aria-label="Main">
      <span className="rail-mark">
        <WolfMark size={34} />
      </span>
      {SECTIONS.filter((s) => s.rail !== false && !hidden?.has(s.section)).map((s) => {
        // The activity monitor is under Health, as in the design.
        const on =
          s.section === current ||
          (s.section === "health" && current === "activity") ||
          (s.section === "agents" && (current === "review" || current === "approvals" || current === "audit")) ||
          (s.section === "schema" && (current === "notes" || current === "change"));
        const badge = badges[s.section] ?? 0;
        return (
          <button
            key={s.section}
            className={`rail-button${on ? " on" : ""}`}
            aria-current={on ? "page" : undefined}
            aria-label={badge > 0 ? `${s.label}, ${badge} waiting` : undefined}
            title={s.title}
            onClick={() => onSelect(s.section)}
          >
            <svg
              width="20"
              height="20"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.8"
              strokeLinecap="round"
              strokeLinejoin="round"
              aria-hidden="true"
            >
              {ICONS[s.section]}
            </svg>
            <span>{s.label}</span>
            {badge > 0 && (
              <span className="rail-badge" aria-hidden="true">
                {badge > 99 ? "99+" : badge}
              </span>
            )}
          </button>
        );
      })}
    </nav>
  );
}
