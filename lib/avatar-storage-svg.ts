// Adapt only SVG produced locally by the pinned DiceBear styles. The server
// independently validates every upload and never accepts <use> or href.
export function avatarStorageSVG(svg: string): string {
  const doc = new DOMParser().parseFromString(svg, "image/svg+xml")
  const root = doc.documentElement
  if (root.localName !== "svg") throw new Error("Invalid avatar SVG")
  root.removeAttribute("aria-hidden")
  for (const node of Array.from(root.childNodes)) {
    if (node.nodeType === 8) node.remove()
  }

  // Components can reference other components, and a pair of eyes or ears
  // can reuse a single definition. Move the original on its last use.
  const uses = Array.from(root.querySelectorAll("use"))
  const last = new Map(uses.map(use => [use.getAttribute("href"), use]))
  for (const use of uses) {
    const href = use.getAttribute("href")
    const target = href?.startsWith("#") && doc.getElementById(href.slice(1))
    if (!target || !target.closest("defs")) throw new Error("Unknown avatar component")
    const group = doc.createElementNS(root.namespaceURI, "g")
    for (const { name, value } of Array.from(use.attributes)) {
      if (name !== "href" && name !== "data-dicebear-component") group.setAttribute(name, value)
    }
    const shape = last.get(href) === use ? target : target.cloneNode(true) as Element
    shape.removeAttribute("id")
    // A clipPath takes a shape directly. Wrapping it in a group loses the clip.
    if (group.hasAttributes()) {
      group.appendChild(shape)
      use.replaceWith(group)
    } else {
      use.replaceWith(shape)
    }
  }
  return new XMLSerializer().serializeToString(root)
}
