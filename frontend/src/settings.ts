import { Window } from "@wailsio/runtime";
import { createContext, useContext } from "react";
import { Accent, Density, Notify, OnLaunch, Theme, type Settings } from "./api";

/** What the app uses until the saved settings are read. */
export const DEFAULT_SETTINGS: Settings = {
  theme: Theme.ThemeSystem,
  density: Density.DensityCompact,
  fontSize: 13,
  accent: Accent.AccentBlue,
  onLaunch: OnLaunch.LaunchWelcome,
  browseRows: 1000,
  closeWithoutAsking: false,
  nullText: "NULL",
  notify: Notify.NotifyBannerSound,
};

export const SettingsContext = createContext<Settings>(DEFAULT_SETTINGS);

/** Saves new settings and applies them; rejects with why when they are not saved. */
export const UpdateSettingsContext = createContext<(next: Settings) => Promise<void>>(async () => {});

/** The function that changes the settings. */
export const useUpdateSettings = () => useContext(UpdateSettingsContext);

/** The settings in effect. */
export const useSettings = () => useContext(SettingsContext);

/** An accent's shades: the fill, its hover, the soft background and text in it. */
interface Shades {
  color: string;
  dark: string;
  soft: string;
  link: string;
  linkStrong: string;
}

/** The accent colors offered, with their shades on light and on dark. */
export const ACCENTS: { accent: Accent; label: string; light: Shades; night: Shades }[] = [
  {
    accent: Accent.AccentBlue,
    label: "Rida blue",
    light: { color: "#0e6ba8", dark: "#0a4f7d", soft: "#e6f1f8", link: "#0e6ba8", linkStrong: "#0a4f7d" },
    night: { color: "#1670ae", dark: "#1d80c4", soft: "#17344a", link: "#7fbbe3", linkStrong: "#a9d0e8" },
  },
  {
    accent: Accent.AccentTeal,
    label: "Teal",
    light: { color: "#0f766e", dark: "#0b5852", soft: "#d6efec", link: "#0f766e", linkStrong: "#0b5852" },
    night: { color: "#14857c", dark: "#1a9a90", soft: "#133a37", link: "#6fd1c6", linkStrong: "#9fe0d8" },
  },
  {
    accent: Accent.AccentViolet,
    label: "Violet",
    light: { color: "#5b4bc4", dark: "#463a9e", soft: "#e6e2f8", link: "#5b4bc4", linkStrong: "#463a9e" },
    night: { color: "#6a5ad6", dark: "#7c6de0", soft: "#2a2550", link: "#b3a9f2", linkStrong: "#cec7f7" },
  },
  {
    accent: Accent.AccentGraphite,
    label: "Graphite",
    light: { color: "#3a4250", dark: "#262c36", soft: "#e3e6ea", link: "#3a4250", linkStrong: "#262c36" },
    night: { color: "#5a6474", dark: "#6b7686", soft: "#2a3038", link: "#c5cbd3", linkStrong: "#e6e8eb" },
  },
];

const systemDark = window.matchMedia("(prefers-color-scheme: dark)");

/** Whether the window is dark: chosen, or the system's when following it. */
export function isDark(t: Theme): boolean {
  return t === Theme.ThemeDark || (t !== Theme.ThemeLight && systemDark.matches);
}

let current: Settings | null = null;
// Following the system, the window turns when the system does.
systemDark.addEventListener("change", () => {
  if (current?.theme === Theme.ThemeSystem) applySettings(current);
});

/** The interface font size the stylesheet is written for. */
const BASE_FONT_SIZE = 13;

/** A grid row's height in pixels for each density. */
export function rowHeight(d: Density): number {
  return d === Density.DensityComfortable ? 38 : 31;
}

/** Applies the settings that change the whole window: accent, density and font size. */
export function applySettings(s: Settings) {
  current = s;
  const dark = isDark(s.theme);
  document.documentElement.dataset.theme = dark ? "dark" : "light";
  const a = ACCENTS.find((x) => x.accent === s.accent) ?? ACCENTS[0];
  const shades = dark ? a.night : a.light;
  const root = document.documentElement.style;
  root.setProperty("--accent", shades.color);
  root.setProperty("--accent-dark", shades.dark);
  root.setProperty("--accent-soft", shades.soft);
  root.setProperty("--link", shades.link);
  root.setProperty("--link-strong", shades.linkStrong);
  document.documentElement.dataset.density = s.density;
  // The page zoom scales everything alike, so layout keeps its proportions.
  void Window.SetZoom(s.fontSize / BASE_FONT_SIZE).catch(() => {});
}
