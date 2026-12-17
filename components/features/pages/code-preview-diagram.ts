import type { InitializeConfig, Mermaid } from "mermaid"
import { sanitizeDiagramSvg } from "@/lib/diagram-svg"
import type { PreviewResult } from "./document-code-blocks"

/**
 * Diagram preview for Docs code blocks whose language is `mermaid`.
 *
 * Mermaid is pinned (package.json) and loaded only when a diagram is first
 * shown. Docs draws with its own Mermaid object, so its settings never mix
 * with chat's renderer. Mermaid 13 draws without the page: it returns SVG
 * markup and inserts nothing into any document, fetches nothing and runs no
 * script while it draws. Its output holds only SVG text labels (no HTML
 * labels), and directives inside a diagram cannot change its settings.
 * Sources that name images, icons, URLs or CSS escapes are refused before
 * Mermaid runs.
 *
 * The SVG it returns is not trusted: it is parsed where nothing runs or loads
 * and cleaned before it reaches the page (no scripts, links, foreign (HTML)
 * content, images, `use` references, event handlers, or styles and
 * attributes that could load a URL), by the same cleaning chat diagrams go
 * through (lib/diagram-svg.ts). It is shown in its own shadow root so
 * its style sheet can only style the diagram. A diagram Mermaid cannot read
 * shows the reason in that block, above its source; the source is never
 * changed.
 */

/**
 * Bounds that keep one diagram from freezing the tab, for every diagram type:
 * source length, connections (arrows and links; `edges`), statements,
 * subgraph count and nesting. They are checked before Mermaid runs.
 */
export const DIAGRAM_LIMITS = { chars: 5_000, edges: 150, subgraphs: 50, depth: 6, statements: 300 }

/**
 * A first layer, before Mermaid and the SVG cleaning: sources that name an
 * image, an icon, a URL or use escapes are refused before Mermaid sees them.
 * Image and icon shapes (any key quoting), sequence `properties` (participant
 * icons), `url(` (also entity-encoded as `url#40;`), `image-set`,
 * `cross-fade`, `image()`, `element()`, `src()` and any backslash.
 */
const LOADING_SOURCE = /url\s*(?:\(|#)|\\|image-set|cross-fade|\b(?:image|element|src)\s*\(|\b(?:img|icon)['"]?\s*:|\bproperties\b/i

/** Connections in any diagram type: flowchart, state, class, ER and sequence arrows, and links. */
const CONNECTION = /<?[-=.~]{2,}[>x)o|*]*|<\|--|\|\|--|}o--|-[>x)]+/g

/** Why this source is refused before Mermaid runs, or null when it may be drawn. */
export function refuseDiagram(source: string): string | null {
  if (LOADING_SOURCE.test(source)) return "it refers to an image, icon, URL or escaped text, which previews never load"
  let depth = 0, deepest = 0, subgraphs = 0
  // Subgraphs can be opened and closed anywhere on a line (`subgraph a; subgraph b; … end; end`). The total
  // count is the hard bound; depth is approximate, since a label may also contain the word "end".
  for (const [token] of source.matchAll(/\b(?:subgraph|end)\b/g)) {
    if (token === "subgraph") { subgraphs++; deepest = Math.max(deepest, ++depth) } else depth = Math.max(0, depth - 1)
  }
  // State diagrams nest composite states with braces (other types use braces for shapes and relations).
  if (/^\s*stateDiagram/m.test(source)) {
    let braces = 0
    for (const char of source) { if (char === "{") deepest = Math.max(deepest, ++braces); else if (char === "}") braces = Math.max(0, braces - 1) }
  }
  if (deepest > DIAGRAM_LIMITS.depth) return `it is nested deeper than ${DIAGRAM_LIMITS.depth} levels`
  if (subgraphs > DIAGRAM_LIMITS.subgraphs) return `it has more than ${DIAGRAM_LIMITS.subgraphs} subgraphs`
  const connections = source.match(CONNECTION)?.length ?? 0
  if (connections > DIAGRAM_LIMITS.edges) return `it has more than ${DIAGRAM_LIMITS.edges} connections`
  const statements = source.split(/[\n;]/).filter(part => part.trim()).length
  if (statements > DIAGRAM_LIMITS.statements) return `it has more than ${DIAGRAM_LIMITS.statements} statements`
  return null
}

/**
 * Settings a diagram's own `%%{init}%%` directive or front matter may not
 * override. Mermaid 13 also never lets diagram text set its integrator-only
 * options (security level, limits and the like); they are listed here too.
 */
const SECURE_KEYS = ["secure", "securityLevel", "startOnLoad", "limits", "theme", "themeVariables", "darkMode", "fontFamily", "layout", "flowchart"]

export const MERMAID_OPTIONS = {
  startOnLoad: false,
  // Relative links only, and no external image sources (the cleaned SVG keeps no links or images either).
  securityLevel: "stricter",
  // Over a limit Mermaid refuses the diagram (a LIMIT error) before drawing it.
  limits: { maxSourceLength: DIAGRAM_LIMITS.chars, maxEdges: DIAGRAM_LIMITS.edges },
  secure: SECURE_KEYS,
} satisfies InitializeConfig

let ready: Promise<Mermaid> | undefined
/** Docs' own Mermaid object, set up once: its settings are separate from the instance chat's renderer uses. */
const load = () => ready ??= import("mermaid").then(module => {
  const mermaid = module.createMermaid()
  mermaid.initialize(MERMAID_OPTIONS)
  return mermaid
})

let sequence = 0
const nextId = () => `docs-diagram-${++sequence}-${Math.random().toString(36).slice(2, 8)}`

// One diagram at a time, so the time each preview reports is its own render's (see the page's preview budget).
let queue: Promise<unknown> = Promise.resolve()

export function renderDiagram(source: string): Promise<PreviewResult> {
  const run = queue.then(() => draw(source), () => draw(source))
  queue = run
  return run
}

async function draw(source: string): Promise<PreviewResult> {
  if (!source.trim()) return { ok: false, error: "Nothing to show yet. Write a Mermaid diagram in Source." }
  if (source.length > DIAGRAM_LIMITS.chars) return { ok: false, error: `This diagram is longer than ${DIAGRAM_LIMITS.chars.toLocaleString("en-US")} characters, so only its source is shown.` }
  const refused = refuseDiagram(source)
  if (refused) return { ok: false, error: `Cannot show this diagram: ${refused}.` }
  const mermaid = await load().catch(() => null)
  if (!mermaid) return { ok: false, error: "The preview could not be loaded. The source is unchanged." }
  const started = performance.now()
  const ms = () => performance.now() - started
  let markup: string
  try {
    markup = (await mermaid.render(nextId(), source)).svg
  } catch (cause) {
    const message = cause instanceof Error && cause.message ? cause.message.replace(/\s+/g, " ").trim() : "it could not be read"
    return { ok: false, error: `Cannot show this diagram: ${message.slice(0, 300)}`, ms: ms() }
  }
  const svg = sanitizeDiagramSvg(markup)
  if (!svg) return { ok: false, error: "Cannot show this diagram: it could not be drawn safely.", ms: ms() }
  svg.setAttribute("role", "img")
  if (!svg.getAttribute("aria-label")) svg.setAttribute("aria-label", "Diagram")
  svg.style.maxWidth = svg.style.maxWidth || "100%"
  const host = document.createElement("div")
  host.dataset.diagramPreview = ""
  const shadow = host.attachShadow({ mode: "open" })
  shadow.append(svg)
  return { ok: true, node: host, ms: ms() }
}
