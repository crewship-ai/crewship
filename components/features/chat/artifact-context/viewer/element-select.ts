import DOMPurify from "dompurify"
import { isAppKit } from "@/lib/pages/app-kit/check"
import { markVersionFiles, projectPath, VERSION_FILES_BRIDGE, type VersionFile } from "@/lib/pages/version-files"
import type { ArtifactFile, ArtifactManifest } from "../projects/types"

/**
 * The preview shows the artifact's own HTML, without its code, in an
 * opaque-origin sandbox where only this module's scripts run. The parent cannot reach into it, so selection,
 * screen links and highlighting travel as postMessage. Messages go out with
 * targetOrigin "*" because an opaque origin has no name; the receiver checks
 * `event.source` instead.
 */
export const SELECT_MESSAGE = "crewship-artifact-select"
export const NAVIGATE_MESSAGE = "crewship-artifact-navigate"
export const HIGHLIGHT_MESSAGE = "crewship-artifact-highlight"

/**
 * Longest anchor quote the frame sends. The quote is never truncated (the
 * server compares it with the element's full text), so a larger element is
 * shown as not commentable instead; a smaller part inside it is.
 */
export const ANCHOR_QUOTE_MAX = 5000

// Go's unicode.IsSpace, which strings.Fields splits on. JS `\s` differs: it
// includes U+FEFF and lacks U+0085.
const SPACE = "[\\t\\n\\v\\f\\r \\u0085\\u00a0\\u1680\\u2000-\\u200a\\u2028\\u2029\\u202f\\u205f\\u3000]+"
const SPACES = new RegExp(SPACE, "g")
const EDGES = new RegExp(`^${SPACE}|${SPACE}$`, "g")

/** strings.Join(strings.Fields(text), " "), as the server normalizes an anchor's text. */
export function normalizeQuote(text: string): string {
  return text.replace(SPACES, " ").replace(EDGES, "")
}

const UNREAD = ["script", "style", "noscript", "iframe", "template", "noembed", "noframes", "xmp", "plaintext", "foreignobject", "annotation-xml"]

/**
 * The server's anchor text, as source for the frame: every descendant text
 * node in document order, skipping the subtrees of UNREAD (what the preview
 * removes or never shows, artifactAnchorUnread on the server), joined with
 * nothing (no space between adjacent tags), then normalized. Not textContent,
 * which includes script and style text. Exported so tests run the same code.
 */
export const ANCHOR_QUOTE_SOURCE = `function quoteOf(root){
var parts=[],sp=${JSON.stringify(SPACE)};
(function walk(n){for(var c=n.firstChild;c;c=c.nextSibling){
  if(c.nodeType===3)parts.push(c.nodeValue);
  else if(c.nodeType===1&&!/^(?:${UNREAD.join("|")})$/i.test(c.localName))walk(c)}})(root);
return parts.join("").replace(new RegExp(sp,"g")," ").replace(new RegExp("^"+sp+"|"+sp+"$","g"),"")}`

/** `CSS.escape` per CSSOM, inlined: jsdom and older engines lack it, and the selector must match what the frame posts. */
function cssEscape(value: string): string {
  let out = ""
  for (let i = 0; i < value.length; i++) {
    const ch = value.charAt(i)
    const code = value.charCodeAt(i)
    if (code === 0) out += "\uFFFD"
    else if ((code >= 0x1 && code <= 0x1f) || code === 0x7f || (i === 0 && code >= 0x30 && code <= 0x39) || (i === 1 && code >= 0x30 && code <= 0x39 && value.charCodeAt(0) === 0x2d)) out += `\\${code.toString(16)} `
    else if (i === 0 && value.length === 1 && code === 0x2d) out += `\\${ch}`
    else if (code >= 0x80 || code === 0x2d || code === 0x5f || /[0-9A-Za-z]/.test(ch)) out += ch
    else out += `\\${ch}`
  }
  return out
}

export function anchorSelectorForId(id: string): string { return `#${cssEscape(id)}` }

// One id selector: `#` and an escaped identifier, no combinators, classes or pseudos.
const ANCHOR = /^#(?:[A-Za-z0-9_\u0080-\uFFFF-]|\\[0-9a-fA-F]{1,6} ?|\\[^0-9a-fA-F\n\r\f])+$/

/** The server accepts only a single `#id` anchor. */
export function isValidAnchorSelector(selector: string): boolean { return ANCHOR.test(selector) }

/** HTML files of a manifest, entrypoint first, the rest in manifest order. An App made of blocks has none, whatever lies beside its app.json. */
export function screensOf(manifest: Pick<ArtifactManifest, "entrypoint" | "files">): string[] {
  if (isAppKit(manifest)) return []
  const html = manifest.files.map(file => file.path).filter(path => /\.html?$/i.test(path))
  return html.includes(manifest.entrypoint) ? [manifest.entrypoint, ...html.filter(path => path !== manifest.entrypoint)] : html
}

const TITLE_MAX = 24
const ENTITIES: Record<string, string> = { amp: "&", lt: "<", gt: ">", quot: "\"", apos: "'", nbsp: "\u00a0" }
const decode = (text: string) => text.replace(/&(#x[0-9a-f]+|#\d+|[a-z]+);/gi, (whole, name: string) => {
  if (name[0] !== "#") return ENTITIES[name.toLowerCase()] ?? whole
  const code = name[1] === "x" || name[1] === "X" ? parseInt(name.slice(2), 16) : parseInt(name.slice(1), 10)
  return code > 0 && code <= 0x10ffff ? String.fromCodePoint(code) : whole
})

/** The document's <title>, when it is short enough for a tab. */
function titleOf(html: string): string | null {
  const raw = /<title\b[^>]*>([\s\S]*?)<\/title\s*>/i.exec(html)?.[1]
  const title = raw === undefined ? "" : normalizeQuote(decode(raw))
  return title && title.length <= TITLE_MAX ? title : null
}

/** "pages/pricing.html" → "Pricing", "faq.html" → "FAQ". */
function fileLabel(path: string): string {
  const name = (path.split("/").pop() ?? path).replace(/\.[^.]+$/, "")
  if (!name) return path
  return name.length <= 3 && /^[a-z]+$/i.test(name) ? name.toUpperCase() : name.charAt(0).toUpperCase() + name.slice(1)
}

/** A screen's name: its short <title> when the HTML is given and has one, otherwise the file name. */
export function screenLabel(path: string, html?: string): string {
  return (html !== undefined ? titleOf(html) : null) ?? fileLabel(path)
}

/** Labels for every screen. Titles count only when they tell the screens apart; one shared site title would not. */
export function screenLabels(manifest: Pick<ArtifactManifest, "entrypoint" | "files">): Map<string, string> {
  const paths = screensOf(manifest)
  const titles = paths.map(path => titleOf(manifest.files.find(file => file.path === path)?.content ?? ""))
  const distinct = titles.every(Boolean) && new Set(titles).size === titles.length
  return new Map(paths.map((path, i) => [path, distinct ? titles[i]! : fileLabel(path)]))
}

/** JSON safe inside a <script>: no "</script", no HTML comment openers, no line separators. */
function scriptJson(value: unknown): string {
  return JSON.stringify(value).replace(/</g, "\\u003c").replace(/>/g, "\\u003e").replace(/\u2028/g, "\\u2028").replace(/\u2029/g, "\\u2029")
}

// Runs inside the frame in both modes: screen links become navigate messages
// (a sandboxed frame must never leave for another URL), a link inside the page
// scrolls to its target without navigating at all, and the parent can
// ask for an element to be outlined.
const BASE_SCRIPT = `(function(){
var screens=__SCREENS__,current=__PATH__;
function post(m){parent.postMessage(m,"*")}
function toFragment(id){
  try{id=decodeURIComponent(id)}catch(_){}
  var el=id&&document.getElementById(id);if(el)el.scrollIntoView();else if(!id||id==="top")window.scrollTo(0,0)}
function follow(e){
  var a=e.target,href=null;
  while(a&&a.getAttribute){href=a.getAttribute("href");if(href===null)href=a.getAttribute("xlink:href");if(href!==null)break;a=a.parentNode}
  if(href===null)return;
  e.preventDefault();
  if(a.hasAttribute("data-crewship-open"))return;
  if(/^[\\x00-\\x20]*#/.test(href)){if(e.type==="click")toFragment(href.slice(href.indexOf("#")+1));return}
  try{var u=new URL(href,"https://artifact.invalid/"+current);
    if(u.origin==="https://artifact.invalid"){var p=decodeURIComponent(u.pathname.slice(1));if(screens.indexOf(p)>=0)post({type:"${NAVIGATE_MESSAGE}",path:p})}}catch(_){}
}
document.addEventListener("click",follow,true);document.addEventListener("auxclick",follow,true);
var st=document.createElement("style");
st.textContent="[data-crewship-highlight]{outline:2px solid #f59e0b!important;outline-offset:2px;transition:outline-color .3s}";
(document.head||document.documentElement).appendChild(st);
window.addEventListener("message",function(e){
  if(e.source!==parent||!e.data||e.data.type!=="${HIGHLIGHT_MESSAGE}")return;
  var prev=document.querySelectorAll("[data-crewship-highlight]");for(var i=0;i<prev.length;i++)prev[i].removeAttribute("data-crewship-highlight");
  var el=null;try{el=document.querySelector(e.data.selector)}catch(_){}
  if(!el)return;el.setAttribute("data-crewship-highlight","");el.scrollIntoView({block:"center"});
  setTimeout(function(){el.removeAttribute("data-crewship-highlight")},2400);
});
})();`

// Only in select mode: elements with an id (or inside one) are pickable and
// dashed; the rest show not-allowed, because the server anchors by #id only.
// An element whose text exceeds the quote limit is not pickable either.
// The picked element stays solid while the pin card is open.
const SELECT_SCRIPT = `(function(){
${ANCHOR_QUOTE_SOURCE}
var quotes=new WeakMap();
function quote(el){if(!quotes.has(el))quotes.set(el,quoteOf(el));return quotes.get(el)}
function pickable(el){return quote(el).length<=${ANCHOR_QUOTE_MAX}}
var st=document.createElement("style");
st.textContent="*{cursor:not-allowed!important}[id],[id] *{cursor:crosshair!important}body [id]{outline:1px dashed rgba(59,130,246,.55);outline-offset:2px}[data-crewship-hover]{outline:2px solid #3b82f6!important;background-color:rgba(59,130,246,.06)}[data-crewship-picked]{outline:2px solid #3b82f6!important}";
(document.head||document.documentElement).appendChild(st);
var hovered=null;
function target(n){return n&&n.closest?n.closest("[id]"):null}
document.addEventListener("mouseover",function(e){
  var el=target(e.target);if(el&&!pickable(el)){if(!el.hasAttribute("title"))el.setAttribute("title","Too much text to comment on; select a smaller part");el.style.setProperty("cursor","not-allowed","important");el=null}
  if(hovered&&hovered!==el)hovered.removeAttribute("data-crewship-hover");
  hovered=el;if(el)el.setAttribute("data-crewship-hover","");
  else if(!target(e.target)&&e.target&&e.target.setAttribute&&!e.target.hasAttribute("title"))e.target.setAttribute("title","This element cannot be commented on");
},true);
document.addEventListener("click",function(e){
  e.preventDefault();e.stopPropagation();
  var el=target(e.target);if(!el||!pickable(el))return;
  var was=document.querySelectorAll("[data-crewship-picked]");for(var i=0;i<was.length;i++)was[i].removeAttribute("data-crewship-picked");
  el.setAttribute("data-crewship-picked","");
  parent.postMessage({type:"${SELECT_MESSAGE}",selector:"#"+CSS.escape(el.id),quote:quote(el)},"*");
},true);
})();`

/** What this module's scripts and the sanitizer read from `document` or from an element that may be a form. */
export const READ_FROM_DOCUMENT = new Set([
  "addEventListener", "appendChild", "attributes", "childNodes", "children", "closest", "contains", "createElement", "doctype", "documentElement",
  "firstChild", "getAttribute", "getAttributeNode", "getElementById", "hasAttribute", "hasChildNodes", "head", "body", "id", "insertBefore", "length",
  "localName", "namespaceURI", "nextSibling", "nodeName", "nodeType", "nodeValue", "onerror", "onload", "ownerDocument", "parentNode", "querySelector", "querySelectorAll",
  "removeAttribute", "removeAttributeNode", "removeChild", "scrollIntoView", "scrollTo", "setAttribute", "style", "tagName", "target", "textContent",
])

const NAMED = "button,embed,fieldset,form,iframe,img,input,object,output,select,textarea"

/** Methods come from the prototype: on a form, the node's own may already be a field. */
function dropReplacingNames(element: Element): void {
  if (!Element.prototype.matches.call(element, NAMED)) return
  for (const name of ["id", "name"]) {
    const value = Element.prototype.getAttribute.call(element, name)
    if (value !== null && READ_FROM_DOCUMENT.has(value)) Element.prototype.removeAttribute.call(element, name)
  }
}

/**
 * The author's document, safe to read. A form or an image becomes a property of
 * `document`, and a field or an image a property of its form, under its name or
 * id: `<img name="querySelectorAll">` would replace the method. Such a name goes,
 * on these elements only; every other id stays for comments and page links.
 */
function parseAuthor(html: string): Document {
  const doc = new DOMParser().parseFromString(html, "text/html")
  for (const element of Document.prototype.querySelectorAll.call(doc, NAMED)) dropReplacingNames(element)
  return doc
}

/**
 * The screen with the project's own stylesheets written into it.
 * The frame has an opaque origin and no URL of its own, so a relative
 * `styles.css` could never load. References outside the
 * project stay as they are.
 */
export function inlineProjectAssets(html: string, path: string, files: Pick<ArtifactFile, "path" | "content" | "media_type">[]): string {
  if (typeof DOMParser === "undefined") return html
  const byPath = new Map(files.map(file => [file.path, file]))
  // A file counts by its media type or its extension, never by a word somewhere in its name.
  const fileFor = (ref: string | null, mediaType: RegExp, extension: RegExp) => {
    const target = ref == null ? null : projectPath(path, ref)
    const file = target == null ? undefined : byPath.get(target)
    return file && (mediaType.test(file.media_type) || extension.test(file.path)) ? file : undefined
  }
  const doc = parseAuthor(html)
  let changed = false
  for (const link of doc.querySelectorAll("link[href]")) {
    if (!/(^|\s)stylesheet(\s|$)/i.test(link.getAttribute("rel") ?? "")) continue
    const file = fileFor(link.getAttribute("href"), /^text\/css\s*(;|$)/i, /\.css$/i)
    if (!file) continue
    const style = doc.createElement("style")
    style.textContent = file.content
    link.replaceWith(style)
    changed = true
  }
  if (!changed) return html
  return (doc.doctype?.name.toLowerCase() === "html" ? "<!DOCTYPE html>\n" : "") + doc.documentElement.outerHTML
}

export interface PreviewDocumentOptions {
  selectMode: boolean
  /** Screen paths a link may switch to. */
  screens: string[]
  /** Path of the screen being shown, so relative links resolve as on the server. Defaults to the first screen. */
  path?: string
  /** This version's attached files: images and links that name one work, through the host. */
  versionFiles?: readonly VersionFile[]
}

/** What the author's page can never do here, however it was written: run code, load or send anything, or leave the frame. */
const inertPolicy = (nonce: string) => `default-src 'none'; script-src 'nonce-${nonce}'; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; connect-src 'none'; frame-src 'none'; object-src 'none'; form-action 'none'; base-uri 'none'`

/** Only what a URL parser itself skips may precede the #: after a no-break space the rest would be a path. */
const FRAGMENT = /^[\0- ]*#/
const RASTER_DATA = /^data:image\/(?:png|jpeg|gif|webp)[;,]/i

/** Resolved like the browser would, so odd spellings of a scheme or host cannot pass as a path. */
function isRelativeRef(ref: string): boolean {
  try { return new URL(ref, "https://artifact.invalid/").origin === "https://artifact.invalid" } catch { return false }
}

/** The author's document without anything active; its layout, styles, ids and text stay. Null when it cannot be cleaned. */
function inertHtml(html: string, path: string, opts: PreviewDocumentOptions): string | null {
  if (typeof window === "undefined" || !DOMPurify.isSupported) return null
  const purifier = DOMPurify(window)
  // The sanitizer parses again and may see elements parseAuthor saw as text. This is the tree it writes out.
  purifier.addHook("afterSanitizeAttributes", dropReplacingNames)
  // Any element can carry a link (area, SVG a, MathML), as href or xlink:href. Only a fragment, or an
  // <a> to a path of this project, stays (and a picture inside an SVG as data); the frame bridge turns the latter into a message.
  purifier.addHook("afterSanitizeAttributes", node => {
    for (const name of ["href", "xlink:href"]) {
      const value = Element.prototype.getAttribute.call(node, name)
      if (value == null || FRAGMENT.test(value) || node.localName === "image" && RASTER_DATA.test(value)) continue
      Element.prototype.removeAttribute.call(node, name)
      if (node.localName === "a" && isRelativeRef(value)) node.setAttribute("href", value)
    }
  })
  markVersionFiles(purifier, path, opts.versionFiles ?? [], opts.screens)
  try { return purifier.sanitize(parseAuthor(html).documentElement.outerHTML, {
    WHOLE_DOCUMENT: true,
    // <use> draws an icon of this same document: the hook above leaves it fragments only.
    ADD_TAGS: ["style", "use"],
    FORBID_TAGS: ["script", "iframe", "frame", "object", "embed", "meta", "base", "link", "template"],
    FORBID_ATTR: ["srcset", "action", "formaction", "target", "download", "ping"],
    // This would drop ids such as #title that comments anchor to. dropReplacingNames removes those that would reach the bridge.
    SANITIZE_DOM: false,
  }) } catch { return null }
}

/**
 * The artifact as an inert document plus the frame bridge. Author code never
 * runs: it is removed, and the document's own policy admits only the scripts
 * carrying this document's nonce.
 */
export function buildPreviewDocument(html: string, opts: PreviewDocumentOptions): string {
  const path = opts.path ?? opts.screens[0] ?? ""
  const clean = inertHtml(html, path, opts)
  if (clean === null) return "<!doctype html><p>Preview unavailable.</p>"
  const nonce = Array.from(crypto.getRandomValues(new Uint8Array(16)), value => value.toString(16).padStart(2, "0")).join("")
  const base = BASE_SCRIPT.replace("__SCREENS__", () => scriptJson(opts.screens)).replace("__PATH__", () => scriptJson(path))
  const injected = `<script nonce="${nonce}">${base}</script>${opts.versionFiles?.length ? `<script nonce="${nonce}">${VERSION_FILES_BRIDGE}</script>` : ""}${opts.selectMode ? `<script nonce="${nonce}">${SELECT_SCRIPT}</script>` : ""}`
  const close = clean.search(/<\/body\s*>(?![\s\S]*<\/body\s*>)/i)
  // The policy comes before every byte the author wrote.
  return `<!doctype html><meta http-equiv="Content-Security-Policy" content="${inertPolicy(nonce)}">` + (close >= 0 ? clean.slice(0, close) + injected + clean.slice(close) : clean + injected)
}
