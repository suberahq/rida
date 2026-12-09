import { Browser } from "@wailsio/runtime";
import { useEffect, useState } from "react";
import { api, Density, OnLaunch, Theme, type About, type Settings } from "./api";
import { AISettings, MaskingSettings } from "./AISettings";
import { CommandLineSettings } from "./CommandLineSettings";
import { ACCENTS, useSettings, useUpdateSettings } from "./settings";
import { MOD } from "./TabView";

type Page = "general" | "ai" | "masking" | "cli" | "shortcuts" | "about";

const PAGES: { page: Page; label: string }[] = [
  { page: "general", label: "General" },
  { page: "ai", label: "AI" },
  { page: "masking", label: "Column masking" },
  { page: "cli", label: "Command line" },
  { page: "shortcuts", label: "Keyboard shortcuts" },
  { page: "about", label: "About" },
];

const LAUNCH: { value: OnLaunch; label: string }[] = [
  { value: OnLaunch.LaunchWelcome, label: "Welcome screen" },
  { value: OnLaunch.LaunchConnections, label: "Saved connections" },
  { value: OnLaunch.LaunchLast, label: "Connect to the last connection" },
];

const SHORTCUTS: [string, string][] = [
  [`${MOD} K`, "Jump to a table, view, function, saved query or page"],
  [`${MOD} P`, "Search saved queries"],
  [`${MOD} ,`, "Open settings"],
  [`${MOD} Enter`, "Run the query, or only the selected text"],
  [`${MOD} I`, "Ask Rida to write a query in the editor"],
  ["Tab", "Accept Ask Rida's suggested query"],
  ["Esc", "Cancel the running query, on the server"],
  ["↑ ↓", "Move between rows in the results"],
  ["← →", "Move between cells of the picked row"],
  ["Space", "Open the cell in its viewer"],
  [`${MOD} C`, "Copy the focused cell, or the selected rows for a spreadsheet"],
  ["E", "Edit the picked row"],
  [`${MOD} N`, "Add a row"],
  [`Shift click, ${MOD} click, ${MOD} A`, "Select rows for a bulk change"],
  ["Click a column header, Shift click", "Sort by it, add it as a further sort"],
  [`${MOD} E`, "Edit the selected rows together"],
  [MOD === "⌘" ? "⌥ ↑ ⌥ ↓" : "Alt ↑ Alt ↓", "Move between rows in the row editor"],
  [`${MOD} S`, "Commit pending row changes"],
];

/** One setting: what it is, what it does, and its control. */
interface Row {
  page: Page;
  group: string;
  label: string;
  hint: string;
  control: React.ReactNode;
}

const fmtInt = (n: number) => n.toLocaleString("en-US");

/**
 * SettingsView is the settings page, as in the design: sections on the
 * left, a searchable list of settings on the right. A change is saved and
 * applied at once.
 */
export function SettingsView({
  id,
  active,
  openPage,
  sessionId,
}: {
  id: string;
  active: boolean;
  /** The connected session, for reading sample values to mask. */
  sessionId: string;
  /** Shows a page when it changes, as when Ask Rida sends the user to AI. */
  openPage?: { page: Page; n: number } | null;
}) {
  const settings = useSettings();
  const update = useUpdateSettings();
  const [page, setPage] = useState<Page>("general");
  const [search, setSearch] = useState("");
  const [error, setError] = useState("");
  const [about, setAbout] = useState<About | null>(null);
  const [choices, setChoices] = useState<{ fontSizes: number[]; browseRows: number[]; maxNullText: number } | null>(
    null,
  );
  const [nullText, setNullText] = useState(settings.nullText);

  useEffect(() => {
    if (!active || about) return;
    api.settings
      .about()
      .then(setAbout)
      .catch(() => {});
    api.settings
      .choices()
      .then(setChoices)
      .catch(() => {});
  }, [active]);
  useEffect(() => setNullText(settings.nullText), [settings.nullText]);
  useEffect(() => {
    if (openPage) {
      setPage(openPage.page);
      setSearch("");
    }
  }, [openPage]);

  const set = (patch: Partial<Settings>) => {
    setError("");
    update({ ...settings, ...patch }).catch((err) => setError(err instanceof Error ? err.message : String(err)));
  };

  const segmented = <T extends string>(
    value: T,
    options: { value: T; label: string }[],
    label: string,
    pick: (v: T) => void,
  ) => (
    <div className="segmented settings-segmented" role="group" aria-label={label}>
      {options.map((o) => (
        <button key={o.value} aria-pressed={value === o.value} onClick={() => pick(o.value)}>
          {o.label}
        </button>
      ))}
    </div>
  );

  const rows: Row[] = [
    {
      page: "general",
      group: "Appearance",
      label: "Theme",
      hint: "System follows your computer's light or dark setting",
      control: segmented(
        settings.theme,
        [
          { value: Theme.ThemeSystem, label: "System" },
          { value: Theme.ThemeLight, label: "Light" },
          { value: Theme.ThemeDark, label: "Dark" },
        ],
        "Theme",
        (theme) => set({ theme }),
      ),
    },
    {
      page: "general",
      group: "Appearance",
      label: "Density",
      hint: "How much fits in tables and lists",
      control: segmented(
        settings.density,
        [
          { value: Density.DensityCompact, label: "Compact" },
          { value: Density.DensityComfortable, label: "Comfortable" },
        ],
        "Density",
        (density) => set({ density }),
      ),
    },
    {
      page: "general",
      group: "Appearance",
      label: "Interface font size",
      hint: "Applies to the whole window",
      control: (
        <select
          aria-label="Interface font size"
          value={settings.fontSize}
          onChange={(e) => set({ fontSize: Number(e.target.value) })}
        >
          {(choices?.fontSizes ?? [settings.fontSize]).map((n) => (
            <option key={n} value={n}>
              {n} px
            </option>
          ))}
        </select>
      ),
    },
    {
      page: "general",
      group: "Appearance",
      label: "Accent color",
      hint: "Used for selection and primary buttons",
      control: (
        <div className="accent-swatches" role="radiogroup" aria-label="Accent color">
          {ACCENTS.map((a) => (
            <button
              key={a.accent}
              role="radio"
              aria-checked={settings.accent === a.accent}
              aria-label={a.label}
              title={a.label}
              className={`accent-swatch${settings.accent === a.accent ? " on" : ""}`}
              style={{ background: a.light.color, color: a.light.color }}
              onClick={() => set({ accent: a.accent })}
            />
          ))}
        </div>
      ),
    },
    {
      page: "general",
      group: "Behavior",
      label: "On launch",
      hint: "What opens first",
      control: (
        <select
          aria-label="On launch"
          value={settings.onLaunch}
          onChange={(e) => set({ onLaunch: e.target.value as OnLaunch })}
        >
          {LAUNCH.map((o) => (
            <option key={o.value} value={o.value}>
              {o.label}
            </option>
          ))}
        </select>
      ),
    },
    {
      page: "general",
      group: "Behavior",
      label: "Rows loaded per page",
      hint: "Browsing a table reads this many rows at a time. More rows use more memory.",
      control: (
        <select
          aria-label="Rows loaded per page"
          value={settings.browseRows}
          onChange={(e) => set({ browseRows: Number(e.target.value) })}
        >
          {(choices?.browseRows ?? [settings.browseRows]).map((n) => (
            <option key={n} value={n}>
              {fmtInt(n)}
            </option>
          ))}
        </select>
      ),
    },
    {
      page: "general",
      group: "Behavior",
      label: "Confirm before closing with pending changes",
      hint: "Edits that are not committed would be lost",
      control: (
        <label className="check-row">
          <input
            type="checkbox"
            checked={!settings.closeWithoutAsking}
            onChange={(e) => set({ closeWithoutAsking: !e.target.checked })}
          />
          Ask me
        </label>
      ),
    },
    {
      page: "general",
      group: "Behavior",
      label: "Null display",
      hint: "How empty values look in the grid",
      control: (
        <input
          className="m"
          aria-label="Null display"
          value={nullText}
          maxLength={choices?.maxNullText ?? 12}
          placeholder="NULL"
          spellCheck={false}
          onChange={(e) => setNullText(e.target.value)}
          onBlur={() => nullText !== settings.nullText && set({ nullText })}
          onKeyDown={(e) => e.key === "Enter" && e.currentTarget.blur()}
        />
      ),
    },
    {
      page: "about",
      group: "Privacy",
      label: "Usage data",
      hint: "Rida sends none. There is nothing to turn off.",
      control: <span className="ok">No telemetry</span>,
    },
    {
      page: "about",
      group: "Privacy",
      label: "Passwords",
      hint: "Kept in the system keychain, never in Rida's files, logs or history",
      control: <span className="ok">In the keychain</span>,
    },
    {
      page: "about",
      group: "This copy",
      label: "Version",
      hint: "Updates are not checked yet; new versions are on the website",
      control: <span className="m">Rida {about?.version ?? "…"}</span>,
    },
    {
      page: "about",
      group: "This copy",
      label: "Settings, connections and history",
      hint: "Rida's own files",
      control: <span className="m settings-path">{about?.configDir ?? "…"}</span>,
    },
    {
      page: "about",
      group: "This copy",
      label: "Saved queries",
      hint: "Plain .sql files, ready for git",
      control: <span className="m settings-path">{about?.queriesDir ?? "…"}</span>,
    },
    {
      page: "about",
      group: "This copy",
      label: "Made by Subera OÜ",
      hint: "Open source, Apache-2.0",
      control: (
        <button className="btn" onClick={() => Browser.OpenURL("https://suberahq.com")}>
          suberahq.com
        </button>
      ),
    },
    ...SHORTCUTS.map(([keys, does]): Row => ({
      page: "shortcuts",
      group: "Shortcuts",
      label: does,
      hint: "",
      control: <span className="m settings-keys">{keys}</span>,
    })),
  ];

  const q = search.trim().toLowerCase();
  const shown = q
    ? rows.filter((r) => `${r.label} ${r.hint} ${r.group}`.toLowerCase().includes(q))
    : rows.filter((r) => r.page === page);
  const groups = [...new Set(shown.map((r) => (q ? `${pageLabel(r.page)} · ${r.group}` : r.group)))];

  return (
    <div
      className={`tab-view settings-page${active ? "" : " inactive"}`}
      role="region"
      id={`page-${id}`}
      inert={!active}
    >
      <header className="settings-head">
        <h1>Settings</h1>
        <div className="spacer" />
        <input
          className="settings-search"
          type="search"
          placeholder="Search settings"
          aria-label="Search settings"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
      </header>
      <div className="settings-body">
        <nav className="settings-nav" aria-label="Settings sections">
          {PAGES.map((p) => (
            <button
              key={p.page}
              className={`settings-nav-item${!q && p.page === page ? " on" : ""}`}
              aria-current={!q && p.page === page ? "page" : undefined}
              onClick={() => {
                setPage(p.page);
                setSearch("");
              }}
            >
              {p.label}
            </button>
          ))}
        </nav>
        {page === "ai" && !q ? (
          <AISettings active={active} onOpenMasking={() => setPage("masking")} />
        ) : page === "masking" && !q ? (
          <MaskingSettings active={active} sessionId={sessionId} />
        ) : page === "cli" && !q ? (
          <CommandLineSettings />
        ) : (
          <main className="settings-main">
            {error && (
              <div className="alert" role="alert">
                {error}
              </div>
            )}
            {groups.map((g) => (
              <section key={g} className="settings-group" aria-label={g}>
                <div className="group-label">{g}</div>
                {shown
                  .filter((r) => (q ? `${pageLabel(r.page)} · ${r.group}` : r.group) === g)
                  .map((r) => (
                    <div key={r.label} className={`settings-row${r.page === "shortcuts" ? " shortcut" : ""}`}>
                      <span>
                        <span className="strong">{r.label}</span>
                        {r.hint && (
                          <>
                            <br />
                            <span className="muted">{r.hint}</span>
                          </>
                        )}
                      </span>
                      {r.control}
                    </div>
                  ))}
              </section>
            ))}
            {shown.length === 0 && <p className="muted">No setting matches “{search.trim()}”.</p>}
          </main>
        )}
      </div>
    </div>
  );
}

function pageLabel(p: Page): string {
  return PAGES.find((x) => x.page === p)?.label ?? p;
}
