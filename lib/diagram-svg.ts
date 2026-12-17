/**
 * Cleaning of the SVG Mermaid draws, shared by every place that shows a
 * diagram: Docs' code previews and chat messages. Mermaid's output is not
 * trusted. It is parsed where nothing runs or loads and only what is listed
 * below reaches the page: no scripts, links, foreign (HTML) content, images,
 * `use` references, event handlers, or styles and attributes that could load
 * a URL or reach outside the diagram's own box.
 */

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

function cleanAttributes(element: Element) {
  for (const { name, value } of [...element.attributes]) {
    const lower = name.toLowerCase()
    if (lower.startsWith("on") || lower.includes("href") || FORBID_ATTR.includes(lower) || unsafeValue(value) || (lower === "style" && (LOADS.test(value) || /position/i.test(value)))) element.removeAttribute(name)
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

/**
 * Mermaid's SVG with everything that could run or load removed, or null when
 * it is not one SVG element. The markup is parsed in an inert document
 * (XML, or a detached HTML document; nothing in it runs or loads), walked
 * against an element allowlist and cleaned of event handlers, link attributes and styles or values that
 * reference a URL, and only then adopted into the page.
 */
export function sanitizeDiagramSvg(svg: string): SVGSVGElement | null {
  if (!svg) return null
  const parsed = parseInert(svg)
  if (!parsed || parsed.namespaceURI !== SVG_NS || parsed.localName !== "svg") return null
  const clean = (element: Element) => {
    for (const child of [...element.children]) {
      const name = child.localName.toLowerCase()
      if (child.namespaceURI !== SVG_NS || !ALLOWED.has(name)) {
        if (UNWRAP.has(name) && child.namespaceURI === SVG_NS) {
          // Mermaid wraps a node with a link in `a` and positions the `a`: keep it as a plain group, without the link.
          const group = child.ownerDocument.createElementNS(SVG_NS, "g")
          for (const { name: attr, value } of [...child.attributes]) if (!attr.includes(":")) group.setAttribute(attr, value)
          group.append(...[...child.childNodes])
          child.replaceWith(group)
          clean(group); cleanAttributes(group)
          continue
        }
        child.remove(); continue
      }
      clean(child)
    }
    if (element.localName.toLowerCase() === "style") {
      // A style sheet holds text only, and only text that loads nothing.
      if (element.childElementCount || LOADS.test(element.textContent ?? "") || ESCAPES_BOX.test(element.textContent ?? "")) { element.remove(); return }
      // Nothing in a diagram may be positioned out of its box (an overlay over the page): drop such rules.
      element.textContent = (element.textContent ?? "").replace(/[^{}]*\{[^{}]*\bposition\s*:[^{}]*\}/gi, "")
    }
    cleanAttributes(element)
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
