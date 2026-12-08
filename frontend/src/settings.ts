import { Window } from "@wailsio/runtime";
import { createContext, useContext } from "react";
import { Accent, Density, OnLaunch, type Settings } from "./api";

/** What the app uses until the saved settings are read. */
export const DEFAULT_SETTINGS: Settings = {
  density: Density.DensityCompact,
  fontSize: 13,
  accent: Accent.AccentBlue,
  onLaunch: OnLaunch.LaunchWelcome,
  browseRows: 1000,
  closeWithoutAsking: false,
  nullText: "NULL",
};

export const SettingsContext = createContext<Settings>(DEFAULT_SETTINGS);

/** Saves new settings and applies them; rejects with why when they are not saved. */
export const UpdateSettingsContext = createContext<(next: Settings) => Promise<void>>(async () => {});

/** The function that changes the settings. */
export const useUpdateSettings = () => useContext(UpdateSettingsContext);

/** The settings in effect. */
export const useSettings = () => useContext(SettingsContext);

/** The accent colors offered, each with the darker and softer shades the interface uses. */
export const ACCENTS: { accent: Accent; label: string; color: string; dark: string; soft: string }[] = [
  { accent: Accent.AccentBlue, label: "Rida blue", color: "#0e6ba8", dark: "#0a4f7d", soft: "#ddebf5" },
  { accent: Accent.AccentTeal, label: "Teal", color: "#0f766e", dark: "#0b5852", soft: "#d6efec" },
  { accent: Accent.AccentViolet, label: "Violet", color: "#5b4bc4", dark: "#463a9e", soft: "#e6e2f8" },
  { accent: Accent.AccentGraphite, label: "Graphite", color: "#3a4250", dark: "#262c36", soft: "#e3e6ea" },
];

/** The interface font size the stylesheet is written for. */
const BASE_FONT_SIZE = 13;

/** A grid row's height in pixels for each density. */
export function rowHeight(d: Density): number {
  return d === Density.DensityComfortable ? 38 : 31;
}

/** Applies the settings that change the whole window: accent, density and font size. */
export function applySettings(s: Settings) {
  const a = ACCENTS.find((x) => x.accent === s.accent) ?? ACCENTS[0];
  const root = document.documentElement.style;
  root.setProperty("--accent", a.color);
  root.setProperty("--accent-dark", a.dark);
  root.setProperty("--accent-soft", a.soft);
  document.documentElement.dataset.density = s.density;
  // The page zoom scales everything alike, so layout keeps its proportions.
  void Window.SetZoom(s.fontSize / BASE_FONT_SIZE).catch(() => {});
}
