// @ts-check
import { defineConfig } from "astro/config";

// A static one-page site. Screenshots and the logo are imported from the
// repository (docs/screenshots, assets/brand) so the site and the README
// always show the same pictures.
export default defineConfig({
  output: "static",
  vite: {
    server: { fs: { allow: [".."] } },
  },
});
