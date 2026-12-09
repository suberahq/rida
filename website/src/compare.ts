// The comparison pages: Rida beside the database clients people already
// use. What is said of each was checked against its own site on the date
// below; keep it to facts that can be checked, say where the other client
// is ahead, and name no prices, which change.

/** When the facts about the other clients were last checked. */
export const checked = "December 2026";

export interface Row {
  topic: string;
  rida: string;
  them: string;
}

export interface Competitor {
  slug: string;
  name: string;
  site: string;
  /** One sentence on what it is, for the overview. */
  summary: string;
  /** For the overview table. */
  license: string;
  openSource: string;
  databases: string;
  ai: string;
  mcp: string;
  rows: Row[];
  /** Where the other client is ahead, said plainly. */
  theyLead: string[];
  /** Where Rida is ahead. */
  ridaLeads: string[];
  chooseThem: string;
  chooseRida: string;
  sources: { label: string; href: string }[];
}

/** Rida, for the overview table. */
export const rida = {
  license: "Free, Apache 2.0",
  openSource: "All of it",
  databases: "8: PostgreSQL, MySQL, ClickHouse, SQL Server, SQLite, MongoDB, Redis, Weaviate",
  ai: "Ask Rida: reads and charts your data; changes come back as SQL you run",
  mcp: "Built in; reads masked, writes dry-run and wait for your approval",
};

const ridaDatabases = "PostgreSQL, MySQL, ClickHouse, SQL Server, SQLite, MongoDB, Redis and Weaviate.";
const ridaAI =
  "Ask Rida, with Ollama on your computer, Anthropic, OpenAI or any OpenAI-compatible gateway. It runs read-only queries, draws charts, and writes saved queries and boards; a change comes back as SQL for you to run.";
const ridaMCP =
  "Built in. Coding agents get only the connections you give them; rows they read are masked, and their writes are tried first, then wait for your approval.";

export const competitors: Competitor[] = [
  {
    slug: "tableplus",
    name: "TablePlus",
    site: "https://tableplus.com",
    summary: "A polished native client for many databases, with an AI assistant and an MCP server.",
    license: "Paid licence",
    openSource: "No",
    databases: "25+, including Oracle, Snowflake and BigQuery",
    ai: "AI assistant: OpenAI, Anthropic, Google AI, Ollama or your coding agent",
    mcp: "MCP server, with safe mode per connection",
    rows: [
      { topic: "Price", rida: "Free, with no paid edition", them: "A paid licence; see their pricing page" },
      { topic: "Source code", rida: "Open, Apache 2.0", them: "Closed" },
      {
        topic: "Platforms",
        rida: "macOS, Windows and Linux",
        them: "macOS and Windows, a Linux build, and an iOS app",
      },
      {
        topic: "Databases",
        rida: ridaDatabases,
        them: "More than 25, among them PostgreSQL, MySQL, SQL Server, SQLite, MongoDB, Redis, Oracle, Snowflake, BigQuery, ClickHouse and DuckDB",
      },
      {
        topic: "AI",
        rida: ridaAI,
        them: "An AI assistant that writes queries, with OpenAI, Anthropic, Google AI, Ollama or the coding agent you use",
      },
      {
        topic: "Coding agents (MCP)",
        rida: ridaMCP,
        them: "An MCP server for Claude Code, Codex and other agents, with safe mode setting what each connection allows",
      },
    ],
    theyLead: [
      "Far more databases, Oracle and the cloud warehouses among them.",
      "A mature, native app on Mac and Windows, and an iOS app for your phone.",
      "Years of polish on the everyday work of browsing and editing.",
    ],
    ridaLeads: [
      "Free and open source: read the code, build it yourself, use it at work without a licence.",
      "AI that answers from your data: it runs read-only queries, draws the result, and writes saved queries and boards you keep.",
      "Column masking on your computer before any row reaches a model, and production connections that use only local models unless you allow more.",
      "Agent writes are tried in a transaction first and wait for your approval, with policies per connection.",
      "Saved queries are .sql files and boards are YAML, so they live in git beside your code.",
    ],
    chooseThem:
      "You work across many kinds of databases, Rida does not support yours yet, or you want a client on your phone.",
    chooseRida:
      "You work in PostgreSQL, MySQL, ClickHouse, SQL Server, SQLite, MongoDB, Redis or Weaviate, want AI and agents near production without handing them the keys, and want a client you can read and change.",
    sources: [
      { label: "tableplus.com", href: "https://tableplus.com" },
      { label: "TablePlus pricing", href: "https://tableplus.com/pricing" },
    ],
  },
  {
    slug: "dbeaver",
    name: "DBeaver",
    site: "https://dbeaver.io",
    summary: "The open source universal client, on Java and Eclipse, with a paid PRO edition.",
    license: "Community free (Apache 2.0); PRO paid",
    openSource: "Community edition",
    databases: "Very many, through JDBC drivers",
    ai: "AI chat and @ai in Community; more in PRO",
    mcp: "In PRO",
    rows: [
      {
        topic: "Price",
        rida: "Free, with no paid edition",
        them: "Community is free; the PRO editions are paid",
      },
      { topic: "Source code", rida: "Open, Apache 2.0", them: "Community is open, Apache 2.0; PRO is closed" },
      {
        topic: "Built with",
        rida: "Go, in the system's own web view: a small app that starts quickly",
        them: "Java, on the Eclipse platform",
      },
      { topic: "Platforms", rida: "macOS, Windows and Linux", them: "macOS, Windows and Linux" },
      {
        topic: "Databases",
        rida: ridaDatabases,
        them: "Almost any database with a JDBC driver, and more in PRO",
      },
      { topic: "AI", rida: ridaAI, them: "AI chat and the @ai command in Community; more AI features in PRO" },
      { topic: "Coding agents (MCP)", rida: ridaMCP, them: "MCP support in the PRO editions" },
    ],
    theyLead: [
      "It connects to almost anything with a JDBC driver.",
      "A deep toolbox built over many years: ER diagrams, data transfer between databases, and much more.",
      "A large community, and paid editions with support for teams that need it.",
    ],
    ridaLeads: [
      "One free edition: AI, MCP for agents and every safety feature are in it.",
      "Starts quickly and stays light, without a Java runtime.",
      "Edits are checked against types, constraints and foreign keys before they are sent; on production you type the connection's name to commit.",
      "AI that answers from your data with charts, and column masking on your computer before rows reach a model.",
      "Agent writes are tried in a transaction first and wait for your approval.",
    ],
    chooseThem: "You need a database Rida does not support, or tools such as ER diagrams and moving data between databases.",
    chooseRida:
      "Your databases are among Rida's, and you want a fast client where AI and agents are free, careful and in the open.",
    sources: [
      { label: "dbeaver.io", href: "https://dbeaver.io" },
      { label: "DBeaver 26.1 release notes", href: "https://dbeaver.com/2026/06/10/dbeaver-26-1/" },
      { label: "DBeaver AI functions", href: "https://dbeaver.com/docs/dbeaver/AI-Functions/" },
    ],
  },
  {
    slug: "datagrip",
    name: "DataGrip",
    site: "https://www.jetbrains.com/datagrip/",
    summary: "The database IDE from JetBrains, with deep SQL code intelligence and AI through JetBrains AI.",
    license: "Paid for work; free for non-commercial use",
    openSource: "No",
    databases: "Many, through JDBC drivers",
    ai: "JetBrains AI Assistant, a separate licence; Claude Agent and Codex in its chat",
    mcp: "MCP server with database tools",
    rows: [
      {
        topic: "Price",
        rida: "Free for any use",
        them: "A subscription for commercial use; free for non-commercial use",
      },
      { topic: "Source code", rida: "Open, Apache 2.0", them: "Closed" },
      {
        topic: "Account and usage data",
        rida: "No account and no telemetry",
        them: "The non-commercial licence is activated with a JetBrains Account and sends anonymous usage statistics",
      },
      { topic: "Built with", rida: "Go, in the system's own web view", them: "The JetBrains platform, on Java" },
      { topic: "Platforms", rida: "macOS, Windows and Linux", them: "macOS, Windows and Linux" },
      { topic: "Databases", rida: ridaDatabases, them: "Many, through JDBC drivers" },
      {
        topic: "AI",
        rida: ridaAI,
        them: "JetBrains AI Assistant, licensed separately; its chat can use Claude Agent and Codex",
      },
      { topic: "Coding agents (MCP)", rida: ridaMCP, them: "An MCP server with tools for databases" },
    ],
    theyLead: [
      "The deepest SQL editor there is: completion, inspections and refactoring that understand your schema.",
      "Many more databases.",
      "It fits in with the other JetBrains IDEs, if your team already lives in them.",
    ],
    ridaLeads: [
      "Free for work too, with no account and no telemetry.",
      "AI that answers from your data with charts, from the model you choose, without another subscription.",
      "Column masking on your computer before rows reach a model, and production connections that use only local models unless you allow more.",
      "Agent writes are tried in a transaction first and wait for your approval, with policies per connection.",
      "Boards: your numbers on one screen, from saved queries kept as files.",
    ],
    chooseThem:
      "You write a lot of complex SQL and want an IDE's code intelligence, or your team already pays for JetBrains tools.",
    chooseRida:
      "You want answers and safe changes more than an IDE, free for work, with AI and agents you can trust near production.",
    sources: [
      { label: "DataGrip", href: "https://www.jetbrains.com/datagrip/" },
      {
        label: "DataGrip is free for non-commercial use",
        href: "https://blog.jetbrains.com/datagrip/2025/10/01/datagrip-is-now-free-for-non-commercial-use/",
      },
      {
        label: "DataGrip 2026.2",
        href: "https://blog.jetbrains.com/datagrip/2026/07/16/datagrip-2026-2-ai-agent-skills-mcp-tools-and-cli-commands-for-data-source-management-bundled-jdbc-drivers-and-improved-session-control/",
      },
    ],
  },
  {
    slug: "beekeeper-studio",
    name: "Beekeeper Studio",
    site: "https://www.beekeeperstudio.io",
    summary: "A friendly, open source SQL client, with a paid Ultimate edition.",
    license: "Community free (GPLv3) for individuals and small companies; paid editions",
    openSource: "Community edition",
    databases: "Many databases",
    ai: "AI Shell, talking to the AI provider you choose",
    mcp: "Not mentioned on its site",
    rows: [
      {
        topic: "Price",
        rida: "Free for anyone",
        them: "Community is meant for individuals, non-profits and companies under 10 people or $1m a year; others buy a paid edition",
      },
      {
        topic: "Source code",
        rida: "Open, Apache 2.0",
        them: "Community is open, GPLv3; the paid editions are under a commercial licence",
      },
      { topic: "Platforms", rida: "macOS, Windows and Linux", them: "macOS, Windows and Linux" },
      { topic: "Databases", rida: ridaDatabases, them: "Many databases" },
      {
        topic: "AI",
        rida: ridaAI,
        them: "AI Shell, which talks to the AI provider you choose, with your consent",
      },
      { topic: "Coding agents (MCP)", rida: ridaMCP, them: "Not mentioned on its site" },
    ],
    theyLead: [
      "Supports more databases.",
      "A friendly, mature app that has been refined for years.",
    ],
    ridaLeads: [
      "Free for companies of any size, under a permissive licence.",
      "Coding agents reach your databases over MCP, with masked reads and writes that wait for your approval.",
      "AI that answers from your data with charts, and column masking on your computer before rows reach a model.",
      "Explain that names the slow step and the index that would help, an activity monitor, and boards.",
    ],
    chooseThem: "You want a simple, friendly SQL client and your database is one Rida does not support yet.",
    chooseRida:
      "Your company is past the Community edition's limits, or you want AI and coding agents working on your databases safely.",
    sources: [
      { label: "beekeeperstudio.io", href: "https://www.beekeeperstudio.io" },
      { label: "Beekeeper Studio Community", href: "https://www.beekeeperstudio.io/community/" },
      { label: "SQL AI Shell", href: "https://docs.beekeeperstudio.io/user_guide/sql-ai-shell/" },
    ],
  },
];
