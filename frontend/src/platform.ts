import { Events, System } from "@wailsio/runtime";
import { WindowFullscreen } from "../bindings/events";

/**
 * Marks the page with what the window chrome needs. On macOS Rida's header
 * is the title bar, so it leaves room for the window buttons, except in
 * full screen, where macOS hides them.
 */
export function setupPlatform() {
  const root = document.documentElement;
  let mac = false;
  try {
    mac = System.IsMac();
  } catch {
    // Outside the app, in a plain browser: no window buttons to make room for.
  }
  if (!mac) return;
  root.dataset.platform = "mac";
  Events.On(WindowFullscreen, (ev) => {
    if (ev.data) root.dataset.fullscreen = "true";
    else delete root.dataset.fullscreen;
  });
}
