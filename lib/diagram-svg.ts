/**
 * Cleaning of the SVG Mermaid draws, shared by every place that shows a
 * diagram: Docs' code previews and chat messages. Mermaid's output is not
 * trusted. It is parsed where nothing runs or loads and only what is listed
 * below reaches the page: no scripts, links, foreign (HTML) content, images,
 * `use` references, event handlers, comments or processing instructions, or
 * styles and attributes that could load a URL or reach outside the diagram's
 * own box. Chat inserts the SVG into the page itself (Docs uses a shadow
 * root), so a style sheet keeps only rules that select inside this SVG.
 */

/**
 * Mermaid settings a diagram's own `%%{init}%%` directive or front matter
 * may not override, in Docs and chat alike: its theme and colours, fonts,
 * layout and limits. Mermaid 13 also never lets diagram text set its
 * integrator-only options (security level, limits and the like); they are
 * listed here too.
 */
export const DIAGRAM_SECURE_KEYS = ["secure", "securityLevel", "startOnLoad", "limits", "theme", "themeVariables", "darkMode", "fontFamily", "layout", "flowchart"] as const

/** Style text that could load or escape: url(...) to other than `#id`, imports, fonts, CSS escapes. */
const LOADS = /@import|@font-face|\\|expression\s*\(|image-set|url\s*\(\s*(?!['"]?#)/i
/** Style text that could reach outside the diagram's own box. */
const ESCAPES_BOX = /:host|::?slotted|::part/i
/** The only form of url(...) an attribute may hold: a reference to an element of this SVG. */
const LOCAL_URL = /^url\(#[\w-]+\)$/

/** True when an attribute value could load, run or escape anything: a backslash, javascript:/data:, or url(...) other than exactly `url(#id)`. */
function unsafeValue(value: string): boolean {
  const trimmed = value.trim()
  if (value.includes("\\") || /javascript:|data:/i.test(value)) return true
  return /url\s*\(/i.test(value) && !LOCAL_URL.test(trimmed)
}

/**
 * The SVG elements a diagram may keep (lower-case local names). Everything
 * else is removed with its content: scripts, `foreignObject`
 * (HTML labels), `image`, `use`, animation elements and `feImage`.
 * A link (`a`) becomes a plain group, so its label stays visible.
 */
const ALLOWED = new Set(["svg", "g", "path", "rect", "circle", "ellipse", "line", "polyline", "polygon", "text", "tspan", "title", "desc", "defs", "marker", "style", "lineargradient", "radialgradient", "stop", "clippath", "mask", "pattern", "filter",
  "feblend", "fecolormatrix", "fecomponenttransfer", "fecomposite", "feconvolvematrix", "fediffuselighting", "fedisplacementmap", "fedistantlight", "fedropshadow", "feflood", "fefunca", "fefuncb", "fefuncg", "fefuncr", "fegaussianblur", "femerge", "femergenode", "femorphology", "feoffset", "fepointlight", "fespecularlighting", "fespotlight", "fetile", "feturbulence"])
/** Elements replaced by a plain group instead of being removed. */
const UNWRAP = new Set(["a"])
const SVG_NS = "http://www.w3.org/2000/svg"
const FORBID_ATTR = ["src", "srcset", "action", "formaction", "xml:base", "attributename"]

/**
 * Properties that would move or grow the SVG itself over the page (Docs
 * shows it in a shadow root that does not clip it; chat inserts it into the
 * page): dropped from the root's style attribute and from rules that select
 * the root. Mermaid 13 sets none of them on the root.
 */
const MOVES_BOX = /^(?:position|transform|translate|scale|rotate|margin(?:-[\w-]+)?|overflow(?:-[\w-]+)?|inset(?:-[\w-]+)?|z-index)$/i

/** A declaration list without the properties that move or grow the box (unchanged when it has none). */
function withoutBoxMoves(declarations: string): string {
  const moves = (declaration: string) => MOVES_BOX.test(declaration.slice(0, declaration.indexOf(":")).trim())
  const parts = declarations.split(";")
  if (!parts.some(part => part.includes(":") && moves(part))) return declarations
  return parts.filter(part => part.includes(":") && !moves(part)).map(part => part.trim()).join(";")
}

function cleanAttributes(element: Element, root: boolean) {
  for (const { name, value } of [...element.attributes]) {
    const lower = name.toLowerCase()
    if (lower.startsWith("on") || lower.includes("href") || FORBID_ATTR.includes(lower) || unsafeValue(value)) { element.removeAttribute(name); continue }
    if (lower !== "style") continue
    if (LOADS.test(value)) element.removeAttribute(name)
    else if (root) {
      const kept = withoutBoxMoves(value)
      if (kept) element.setAttribute(name, kept)
      else element.removeAttribute(name)
    } else if (/position/i.test(value)) element.removeAttribute(name)
  }
}

/** One root element parsed where nothing runs or loads: as XML first, as HTML in a detached document if that fails. */
function parseInert(markup: string): Element | null {
  // HTML serialization may hold void elements such as <br>; closed, they parse as XML too.
  for (const candidate of [markup, markup.replace(/<br\s*>/gi, "<br/>")]) {
    const xml = new DOMParser().parseFromString(candidate, "image/svg+xml")
    if (!xml.getElementsByTagName("parsererror").length && xml.documentElement) return xml.documentElement
  }
  const inert = document.implementation.createHTMLDocument("")
  inert.body.innerHTML = markup
  return inert.body.childElementCount === 1 ? inert.body.firstElementChild : null
}

/** The `@media` conditions Mermaid 13 writes around its rules: colour scheme and reduced motion. */
const MEDIA = /^@media\s*\(\s*prefers-(?:color-scheme|reduced-motion)\s*:\s*[a-z-]+\s*\)$/i
const SIMPLE_NAME = /^[A-Za-z_][\w-]*$/

/**
 * How a selector list relates to this SVG: "inside" when every selector
 * starts at the SVG (`#id`, or Mermaid's `svg[data-p=scope]`) and goes down
 * into it, "root" when at least one of them selects the SVG itself, or null
 * when any selector could reach the page. A `+` or `~` anywhere (outside an
 * attribute selector) is refused: Mermaid 13 writes none, and inside a
 * pseudo-class such as `:not(…)` it cannot be told apart from one that
 * leaves the SVG.
 */
function selectorScope(list: string, scopes: string[]): "inside" | "root" | null {
  let root = false
  for (const raw of list.split(",")) {
    const selector = raw.trim()
    const scope = scopes.find(prefix => selector.startsWith(prefix) && /^(?:$|[\s>.:[#])/.test(selector.slice(prefix.length)))
    if (!scope) return null
    const rest = selector.slice(scope.length).replace(/\[[^\]]*\]/g, "[]")
    if (/[+~{}]/.test(rest)) return null
    // The SVG itself, unless a descendant or child combinator (outside parentheses) leads into it.
    let depth = 0, down = false
    for (const char of rest) {
      if (char === "(") depth++
      else if (char === ")") depth--
      else if (depth === 0 && (char === ">" || /\s/.test(char))) { down = true; break }
    }
    if (!down) root = true
  }
  return root ? "root" : "inside"
}

/**
 * The rules of a diagram's style sheet that stay inside the diagram, or ""
 * when none does or the sheet cannot be read. A rule stays when each of its
 * selectors starts at this SVG and it positions nothing (and, for the SVG
 * itself, without what would move or grow its box); a `@media` block
 * (colour scheme or reduced motion, which Mermaid 13 writes) stays with the
 * rules inside it that do. Every other at-rule is dropped.
 */
function scopedSheet(css: string, root: Element): string {
  const scopes: string[] = []
  const id = root.getAttribute("id")
  if (id && SIMPLE_NAME.test(id)) scopes.push(`#${id}`)
  const scope = root.getAttribute("data-p")
  if (scope && SIMPLE_NAME.test(scope)) scopes.push(`svg[data-p=${scope}]`)
  if (!scopes.length || /\/\*|["']/.test(css)) return ""
  let at = 0
  /** Rules up to the closing brace of the enclosing block (or the end); null when the text is not a plain sheet. */
  const rules = (nested: boolean): string | null => {
    let kept = ""
    for (;;) {
      while (at < css.length && /\s/.test(css[at])) at++
      if (at >= css.length) return nested ? null : kept
      if (css[at] === "}") { if (!nested) return null; at++; return kept }
      const open = css.indexOf("{", at)
      if (open === -1) return null
      const head = css.slice(at, open).trim()
      at = open + 1
      if (head.includes(";")) return null
      if (head.startsWith("@")) {
        if (nested) return null
        if (!MEDIA.test(head)) {
          // Any other at-rule (keyframes, font faces, layers, ...) is dropped with its whole block.
          for (let depth = 1; depth > 0; at++) {
            if (at >= css.length) return null
            if (css[at] === "{") depth++
            else if (css[at] === "}") depth--
          }
          continue
        }
        const inner = rules(true)
        if (inner === null) return null
        if (inner) kept += `${head}{${inner}}`
        continue
      }
      const close = css.indexOf("}", at)
      if (close === -1) return null
      const body = css.slice(at, close)
      at = close + 1
      if (body.includes("{")) return null
      const target = selectorScope(head, scopes)
      if (!target || /\bposition\s*:/i.test(body)) continue
      // A rule for the SVG itself keeps its other declarations (Mermaid's sheet sets only custom properties there).
      const declarations = target === "root" ? withoutBoxMoves(body) : body
      if (declarations) kept += `${head}{${declarations}}`
    }
  }
  return rules(false) ?? ""
}

/**
 * Mermaid's SVG with everything that could run or load removed, or null when
 * it is not one SVG element. The markup is parsed in an inert document
 * (XML, or a detached HTML document; nothing in it runs or loads), walked
 * against an element allowlist and cleaned of event handlers, link
 * attributes and styles or values that reference a URL, and only then
 * adopted into the page. Only elements and text are kept: comments,
 * processing instructions and the like are removed, and CDATA becomes plain
 * text, so the markup reads the same when it is parsed again as HTML.
 */
export function sanitizeDiagramSvg(svg: string): SVGSVGElement | null {
  if (!svg) return null
  const parsed = parseInert(svg)
  if (!parsed || parsed.namespaceURI !== SVG_NS || parsed.localName !== "svg") return null
  const clean = (element: Element) => {
    for (const child of [...element.childNodes]) {
      if (child.nodeType === Node.TEXT_NODE) continue
      if (child.nodeType === Node.CDATA_SECTION_NODE) { child.replaceWith(element.ownerDocument.createTextNode((child as CharacterData).data)); continue }
      if (child.nodeType !== Node.ELEMENT_NODE) { child.remove(); continue }
      const node = child as Element
      const name = node.localName.toLowerCase()
      if (node.namespaceURI !== SVG_NS || !ALLOWED.has(name)) {
        if (UNWRAP.has(name) && node.namespaceURI === SVG_NS) {
          // Mermaid wraps a node with a link in `a` and positions the `a`: keep it as a plain group, without the link.
          const group = node.ownerDocument.createElementNS(SVG_NS, "g")
          for (const { name: attr, value } of [...node.attributes]) if (!attr.includes(":")) group.setAttribute(attr, value)
          group.append(...[...node.childNodes])
          node.replaceWith(group)
          clean(group); cleanAttributes(group, false)
          continue
        }
        node.remove(); continue
      }
      clean(node)
    }
    if (element.localName.toLowerCase() === "style") {
      // A style sheet holds text only, only text that loads nothing, and only rules that select inside this SVG.
      const css = element.textContent ?? ""
      const kept = element.childElementCount || LOADS.test(css) || ESCAPES_BOX.test(css) ? "" : scopedSheet(css, parsed)
      if (!kept) { element.remove(); return }
      element.textContent = kept
    }
    cleanAttributes(element, element === parsed)
  }
  clean(parsed)
  return document.importNode(parsed, true) as SVGSVGElement
}

/**
 * The cleaned SVG as markup, for renderers that insert markup themselves
 * (chat's Streamdown sets it as the diagram's inner HTML), or null when it
 * is not one SVG element.
 */
export function sanitizeDiagramMarkup(svg: string): string | null {
  return sanitizeDiagramSvg(svg)?.outerHTML ?? null
}
