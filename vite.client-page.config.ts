import path from "node:path"
import { defineConfig, type Plugin } from "vite"
import react from "@vitejs/plugin-react"

/** The app serves its fonts from /fonts; here they are bundled, so that every file is under /c/. */
const ownFonts: Plugin = {
  name: "client-page-fonts", enforce: "pre",
  transform: (code, id) => id.endsWith(".css") ? code.replace(/url\((["']?)\/fonts\//g, "url($1@/public/fonts/") : undefined,
}

/**
 * The page of a client link, /c/<id>. It is built apart from the Next.js
 * export: a proxy can then let clients through to /c/* and /api/v1/client/*
 * alone, and no code of the member's sign-in reaches them. It lands in the
 * same out/ directory, so it is embedded in the same binary.
 */
export default defineConfig({
  root: path.resolve(import.meta.dirname, "components/features/client-page"),
  base: "/c/",
  publicDir: false,
  plugins: [ownFonts, react()],
  resolve: { alias: { "@": import.meta.dirname } },
  build: {
    outDir: path.resolve(import.meta.dirname, "out/c"),
    emptyOutDir: true,
    assetsDir: "assets",
    // A data: script or font would need a wider policy than /c/ has.
    assetsInlineLimit: 0,
    modulePreload: { polyfill: false },
    target: "es2022",
  },
})
