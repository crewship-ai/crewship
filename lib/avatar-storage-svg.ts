// The stored copy of an avatar (#1297) must pass the server's allowlist
// (validateAgentAvatarSVG in internal/api/agents_avatar.go), which refuses
// <use>, href, comments, aria-hidden, data-* and filters. DiceBear 11 draws
// every style with <use href="#component">, so the stored copy inlines each
// component where it is used and drops what the allowlist refuses.
//
// Only SVG this app rendered from its pinned DiceBear styles comes through
// here, but the conversion still fails closed: anything outside the shapes
// DiceBear emits throws, and storeAgentAvatar then skips the upload (the
// avatar keeps being drawn live). The server validates every upload anyway.

/** Same cap as maxAgentAvatarBytes in internal/api/agents_avatar.go. */
export const AVATAR_STORAGE_MAX_BYTES = 64 << 10

/**
 * Elements the inlining may create. The largest DiceBear 11 render inlines a
 * few hundred; the budget only stops crafted input whose nested <use>
 * references multiply on every level.
 */
export const AVATAR_STORAGE_MAX_NODES = 5000

const SVG_NS = "http://www.w3.org/2000/svg"

/** Attributes a <use> may carry; they move to the group that replaces it. */
const USE_ATTRS_KEPT = new Set(["transform", "fill", "fill-opacity", "stroke", "stroke-width", "clip-path", "opacity"])
/** Attributes that only point at or label the component. */
const USE_ATTRS_DROPPED = new Set(["href", "data-dicebear-component"])
/** What a <clipPath> may hold directly once the reference is inlined. */
const CLIP_SHAPES = new Set(["path", "rect", "circle", "ellipse", "polygon", "polyline", "line"])

export class AvatarStorageError extends Error {
  constructor(message: string) {
    super(message)
    this.name = "AvatarStorageError"
  }
}

function fail(message: string): never {
  throw new AvatarStorageError(message)
}

/**
 * The stored copy of a still DiceBear render, or a thrown AvatarStorageError
 * when it cannot be converted within the limits above.
 *
 * Filters are dropped from the stored copy: the allowlist has no filter
 * primitives, and Bottts draws only the glow of its glowing-bulb tops with
 * one. The stored Bottts keeps the bulb without the glow; the live render
 * keeps both.
 */
export function avatarStorageSVG(svg: string): string {
  const doc = new DOMParser().parseFromString(svg, "image/svg+xml")
  const root = doc.documentElement
  if (!root || root.localName !== "svg" || doc.getElementsByTagName("parsererror").length > 0) {
    fail("Invalid avatar SVG")
  }

  root.removeAttribute("aria-hidden")
  removeComments(root)
  for (const filter of Array.from(root.getElementsByTagName("filter"))) filter.remove()
  for (const el of Array.from(root.querySelectorAll("[filter]"))) el.removeAttribute("filter")

  let budget = AVATAR_STORAGE_MAX_NODES
  const targets = new Set<Element>()
  // Components are expanded where they are used, never in place: their
  // originals in <defs> are removed below.
  const referenced = new Set(
    Array.from(root.getElementsByTagName("use"), (use) => (use.getAttribute("href") ?? "").slice(1)).filter(Boolean),
  )

  // Replace every <use> under `node` with a copy of what it points at. The
  // copy is expanded before it is inserted, with the chain of components
  // being expanded in `chain`, so a reference cycle fails instead of looping.
  const expand = (node: Element, chain: string[]) => {
    for (const child of Array.from(node.children)) {
      if (child.localName === "use") child.replaceWith(inline(child, chain))
      else if (!referenced.has(child.getAttribute("id") ?? "")) expand(child, chain)
    }
  }

  const inline = (use: Element, chain: string[]): Element => {
    const href = use.getAttribute("href") ?? ""
    if (!/^#[A-Za-z0-9_-]+$/.test(href)) fail("Unsupported avatar reference")
    const id = href.slice(1)
    if (chain.includes(id)) fail("Circular avatar reference")
    const target = doc.getElementById(id)
    if (!target || !target.closest("defs") || target.localName === "use") fail("Unknown avatar component")
    // Ids inside a copy would repeat once a component is used twice.
    if (target.querySelector("[id]")) fail("Avatar component holds nested ids")
    targets.add(target)

    const kept: Attr[] = []
    for (const attr of Array.from(use.attributes)) {
      if (USE_ATTRS_DROPPED.has(attr.name)) continue
      // x, y, width and height would need translating; DiceBear never sets them.
      if (!USE_ATTRS_KEPT.has(attr.name)) fail(`Unsupported <use> attribute ${attr.name}`)
      kept.push(attr)
    }

    budget -= target.getElementsByTagName("*").length + 1
    if (budget < 0) fail("Avatar expands past the node budget")
    const copy = target.cloneNode(true) as Element
    copy.removeAttribute("id")
    expand(copy, [...chain, id])

    if (use.parentElement?.localName.toLowerCase() === "clippath") {
      // A clip path takes shapes directly; a wrapping <g> would drop the clip.
      if (kept.length > 0 || !CLIP_SHAPES.has(copy.localName)) fail("Unsupported clip path reference")
      return copy
    }
    if (kept.length === 0) return copy
    budget -= 1
    const group = doc.createElementNS(root.namespaceURI ?? SVG_NS, "g")
    for (const attr of kept) group.setAttribute(attr.name, attr.value)
    group.appendChild(copy)
    return group
  }

  expand(root, [])

  // The originals are no longer referenced. Remove them so the stored copy
  // has no unused definitions and no id appears twice.
  for (const target of targets) {
    if (!svgReferences(root, target.getAttribute("id") ?? "")) target.remove()
  }
  if (root.getElementsByTagName("use").length > 0) fail("Avatar keeps an unresolved reference")

  const out = new XMLSerializer().serializeToString(root)
  if (new TextEncoder().encode(out).length > AVATAR_STORAGE_MAX_BYTES) fail("Avatar exceeds the storage cap")
  return out
}

function removeComments(node: Node) {
  for (const child of Array.from(node.childNodes)) {
    if (child.nodeType === 8) child.remove()
    else removeComments(child)
  }
}

/** Whether anything still points at `id` through url(#id). */
function svgReferences(root: Element, id: string): boolean {
  if (!id) return false
  const ref = `url(#${id})`
  for (const el of Array.from(root.getElementsByTagName("*"))) {
    for (const attr of Array.from(el.attributes)) if (attr.value.includes(ref)) return true
  }
  return false
}
