import type { DOMPurify } from "dompurify"

/**
 * A version's attached files inside the static preview. The author writes
 * `<img src="photos/a.jpg">` and `<a href="docs/a.pdf">`; the frame has no
 * network and no address of its own, so it only names a path and the host,
 * which holds the viewer's session, reads the bytes.
 */
export interface VersionFile { path: string; sha256: string; size: number; media_type: string; inline: boolean }

export const FILE_REQUEST_MESSAGE = "crewship-artifact-file"
export const FILE_OPEN_MESSAGE = "crewship-artifact-file-open"
export const FILE_BYTES_MESSAGE = "crewship-artifact-file-bytes"

const IMAGE_ATTR = "data-crewship-file"
const LINK_ATTR = "data-crewship-open"
const IMAGES = new Set(["image/png", "image/jpeg", "image/gif", "image/webp"])

/** Raster images only: never SVG, whatever the server's list says. */
export function isVersionImage(file: VersionFile): boolean { return file.inline && IMAGES.has(file.media_type) }

/** A 3D model the server checked when it was attached. */
export function isVersionModel(file: VersionFile): boolean { return file.media_type === "model/gltf-binary" }

/** A relative reference from the screen at `from`, as a project path; null when it is not one or leaves the project. */
export function projectPath(from: string, ref: string): string | null {
  const value = ref.trim()
  if (/^[a-z][a-z0-9+.-]*:/i.test(value) || /^[/\\]/.test(value)) return null
  const parts = from.split("/").slice(0, -1)
  for (const raw of value.split(/[?#]/)[0].split("/")) {
    let segment: string
    try { segment = decodeURIComponent(raw) } catch { return null }
    if (/[/\\\0]/.test(segment)) return null
    if (segment === "..") { if (!parts.length) return null; parts.pop() }
    else if (segment && segment !== ".") parts.push(segment)
  }
  return parts.join("/")
}

/** Marks the images and links that name a file of this version. Only this function's marks survive; the author's are removed. */
export function markVersionFiles(purifier: DOMPurify, path: string, files: readonly VersionFile[], screens: readonly string[] = []): void {
  const byPath = new Map(files.map(file => [file.path, file]))
  const marks = new WeakMap<Node, [string, string]>()
  purifier.addHook("beforeSanitizeAttributes", node => {
    const ref = node.localName === "img" ? node.getAttribute("src") : node.localName === "a" ? node.getAttribute("href") : null
    const target = ref ? projectPath(path, ref) : null
    const file = target ? byPath.get(target) : undefined
    if (!file) return
    if (node.localName === "a") { if (!screens.includes(file.path)) marks.set(node, [LINK_ATTR, file.path]) }
    else if (isVersionImage(file)) marks.set(node, [IMAGE_ATTR, file.path])
  })
  purifier.addHook("afterSanitizeAttributes", node => {
    // From the prototype: a form's own method may be one of its fields.
    for (const name of [IMAGE_ATTR, LINK_ATTR]) Element.prototype.removeAttribute.call(node, name)
    const mark = marks.get(node)
    if (!mark) return
    node.removeAttribute(mark[0] === IMAGE_ATTR ? "src" : "href")
    node.setAttribute(mark[0], mark[1])
    // Keeps the link focusable and looking like one; the bridge below takes the click.
    if (mark[0] === LINK_ATTR) node.setAttribute("href", "#")
  })
}

/**
 * Runs inside the frame. An image is asked for when it comes near the screen,
 * once per path; its address is made here, because a host `blob:` address does
 * not work in an opaque origin, and released once the image has it. A failed
 * image shows its alt text until the host sends its bytes on a retry. The
 * second click of a double click opens nothing.
 */
export const VERSION_FILES_BRIDGE = `(function(){
var asked=new Set();
function images(p){return Array.prototype.filter.call(document.querySelectorAll("img[${IMAGE_ATTR}]"),function(i){return i.getAttribute("${IMAGE_ATTR}")===p})}
function ask(i){var p=i.getAttribute("${IMAGE_ATTR}");if(asked.has(p))return;asked.add(p);parent.postMessage({type:"${FILE_REQUEST_MESSAGE}",path:p},"*")}
window.addEventListener("message",function(e){
  var d=e.data;if(e.source!==parent||!d||d.type!=="${FILE_BYTES_MESSAGE}"||!asked.has(d.path))return;
  images(d.path).forEach(function(i){
    if(!d.bytes){i.src="data:,";return}
    var u=URL.createObjectURL(new Blob([d.bytes],{type:d.media_type}));
    i.onload=i.onerror=function(){URL.revokeObjectURL(u)};i.src=u;
  });
});
document.addEventListener("click",function(e){
  var a=e.target&&e.target.closest?e.target.closest("a[${LINK_ATTR}]"):null;if(!a)return;
  e.preventDefault();if(e.isTrusted&&e.detail<2)parent.postMessage({type:"${FILE_OPEN_MESSAGE}",path:a.getAttribute("${LINK_ATTR}")},"*");
},true);
var seen=new IntersectionObserver(function(es){es.forEach(function(e){if(e.isIntersecting){seen.unobserve(e.target);ask(e.target)}})},{root:document,rootMargin:"600px"});
document.querySelectorAll("img[${IMAGE_ATTR}]").forEach(function(i){seen.observe(i)});
})();`
