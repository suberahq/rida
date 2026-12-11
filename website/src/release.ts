// Where the download links point. The version is read from the app's
// build/config.yml when the site is built, so the links follow each release.
// File names match what scripts/release.sh collects and checks
// (release_files), which names every package, the Linux ones included.
import config from "../../build/config.yml?raw";

const found = config.match(/^\s+version:\s*"([^"]+)"/m);
if (!found) throw new Error("no info.version in build/config.yml");

export const version = found[1];
export const repo = "https://github.com/suberahq/rida";
/** The release's tag on GitHub. */
export const tag = `v${version}`;
export const releasePage = `${repo}/releases/tag/${tag}`;
export const allReleases = `${repo}/releases`;

const file = (name: string) => `${repo}/releases/download/${tag}/${name}`;
export const checksums = file("SHA256SUMS");

export type Platform = "macos" | "windows" | "linux";

export interface Download {
  platform: Platform;
  name: string;
  detail: string;
  primary: { label: string; href: string };
  more: { label: string; href: string }[];
  /** A line under the buttons, for what to expect on first launch. */
  note?: string;
}

export const downloads: Download[] = [
  {
    platform: "macos",
    name: "macOS",
    detail: "Universal: Apple silicon and Intel",
    primary: { label: "Download .dmg", href: file(`rida-${version}-macos-universal.dmg`) },
    more: [],
    note: "Not signed by Apple yet: the first time, allow it in System Settings → Privacy & Security → Open Anyway.",
  },
  {
    platform: "windows",
    name: "Windows",
    detail: "64-bit installer",
    primary: { label: "Download installer", href: file(`rida-${version}-windows-amd64-setup.exe`) },
    more: [],
  },
  {
    platform: "linux",
    name: "Linux",
    detail: "64-bit, runs on most distributions",
    primary: { label: "Download AppImage", href: file(`rida-${version}-linux-amd64.AppImage`) },
    more: [
      { label: ".deb", href: file(`rida_${version}_amd64.deb`) },
      { label: ".rpm", href: file(`rida-${version}-1.x86_64.rpm`) },
      { label: "Arch", href: file(`rida-${version}-1-x86_64.pkg.tar.zst`) },
    ],
  },
];
