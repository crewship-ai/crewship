import { afterEach, describe, expect, it, vi } from "vitest"

// Docs' own Mermaid object. The shared default object is there only to show Docs never touches it.
const mermaid = vi.hoisted(() => ({ initialize: vi.fn(), render: vi.fn() }))
const shared = vi.hoisted(() => ({ initialize: vi.fn(), render: vi.fn() }))
const createMermaid = vi.hoisted(() => vi.fn(() => mermaid))
vi.mock("mermaid", () => ({ default: shared, createMermaid }))

import { sanitizeDiagramSvg } from "@/lib/diagram-svg"
import { DIAGRAM_LIMITS, MERMAID_OPTIONS, renderDiagram } from "../code-preview-diagram"

afterEach(() => { mermaid.render.mockReset(); vi.restoreAllMocks(); delete (window as unknown as { __ran?: boolean }).__ran })

const svgOf = (inner: string, id = "d") => `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" id="${id}" viewBox="0 0 100 50">${inner}</svg>`
const shadow = (node: HTMLElement) => node.shadowRoot ?? node
/** A mermaid render that, like the real one, returns the SVG as markup. */
const drawing = (inner: string) => async (id: string) => ({ svg: svgOf(inner, id) })

describe("sanitizeDiagramSvg", () => {
  it("keeps shapes, text, markers and plain styles", () => {
    const svg = sanitizeDiagramSvg(svgOf(`<style>#d .node rect{fill:#eee;stroke:#333}</style><defs><marker id="m"><path d="M0 0L5 5"/></marker></defs><g class="node"><rect width="10" height="10"/><text>Start</text></g><path d="M0 0L10 10" marker-end="url(#m)"/>`))!
    expect(svg.tagName.toLowerCase()).toBe("svg")
    expect(svg.querySelector("rect")).not.toBeNull()
    expect(svg.querySelector("text")!.textContent).toBe("Start")
    expect(svg.querySelector("path[marker-end]")!.getAttribute("marker-end")).toBe("url(#m)")
    expect(svg.querySelector("style")!.textContent).toContain("fill:#eee")
  })

  it("removes scripts, links, foreign content, images, use and event handlers", () => {
    const svg = sanitizeDiagramSvg(svgOf([
      `<script>window.__ran = true</script>`,
      `<a href="javascript:window.__ran=true" xlink:href="javascript:window.__ran=true"><text>Click me</text></a>`,
      `<foreignObject><div xmlns="http://www.w3.org/1999/xhtml"><img src="x" onerror="window.__ran=true"/></div></foreignObject>`,
      `<image href="https://example.test/a.png"/>`, `<use xlink:href="https://example.test/s.svg#x"/>`,
      `<rect onclick="window.__ran=true" onmouseover="window.__ran=true" width="1" height="1"/>`,
      `<animate attributeName="href" to="javascript:alert(1)"/><set attributeName="onclick" to="alert(1)"/>`,
    ].join("")))!
    expect(svg.querySelector("script, a, foreignObject, foreignobject, image, img, use, animate, set")).toBeNull()
    expect(svg.querySelector("[onclick], [onmouseover], [onerror], [href]")).toBeNull()
    expect(svg.outerHTML).not.toMatch(/javascript:|xlink:href|example\.test/)
    // A link's label stays visible as plain text.
    expect(svg.querySelector("text")!.textContent).toBe("Click me")
  })

  it("drops styles and attributes that would load anything", () => {
    const svg = sanitizeDiagramSvg(svgOf([
      `<style>@import url(https://example.test/x.css); #d{fill:red}</style>`,
      `<style>#d .label{background:url("https://example.test/t.png")}</style>`,
      `<style>@font-face{font-family:x;src:url(https://example.test/f.woff)}</style>`,
      `<style>#d{fill:\\75 rl(https://example.test/e)}</style>`,
      `<rect style="fill:url(https://example.test/p.svg#g)" width="1" height="1"/>`,
      `<rect fill="url(https://example.test/p.svg#g)" filter="url(//example.test/f)" width="1" height="1"/>`,
    ].join("")))!
    expect(svg.querySelector("style")).toBeNull()
    expect(svg.outerHTML).not.toContain("example.test")
    expect(svg.querySelectorAll("rect")).toHaveLength(2)
  })

  it.each(["fill", "filter", "mask", "cursor", "stroke", "marker-end", "clip-path"])("drops a CSS escape or external url in a plain %s attribute", attr => {
    const svg = sanitizeDiagramSvg(svgOf([
      `<rect id="a" width="1" height="1" ${attr}="\\75 rl(https://evil.test/esc)"/>`,
      `<rect id="b" width="1" height="1" ${attr}="u\\72 l(https://evil.test/esc2)"/>`,
      `<rect id="c" width="1" height="1" ${attr}="URL( 'https://evil.test/up')"/>`,
      `<rect id="d" width="1" height="1" ${attr}="url(#m) url(https://evil.test/two)"/>`,
      `<rect id="e" width="1" height="1" ${attr}="url(#m)"/>`,
    ].join("")))!
    for (const id of ["a", "b", "c", "d"]) expect(svg.querySelector(`#${id}`)!.hasAttribute(attr)).toBe(false)
    expect(svg.querySelector("#e")!.getAttribute(attr)).toBe("url(#m)")
    expect(svg.outerHTML).not.toContain("evil.test")
  })

  it("drops a style sheet that targets the host and rules that position anything", () => {
    const host = sanitizeDiagramSvg(svgOf(`<style>:host{position:fixed;inset:0;z-index:99999;background:#fff}</style><text>x</text>`))!
    expect(host.querySelector("style")).toBeNull()
    const positioned = sanitizeDiagramSvg(svgOf(`<style>#d .node{fill:#eee} #d .tip{position:fixed;top:0} #d .edge{stroke:#333}</style>`))!
    const text = positioned.querySelector("style")!.textContent!
    expect(text).toContain("fill:#eee")
    expect(text).toContain("stroke:#333")
    expect(text).not.toMatch(/position/)
  })

  it("reads output with HTML-only markup such as <br> instead of dropping it", () => {
    const svg = sanitizeDiagramSvg(svgOf(`<g><text>one<br>two</text></g>`))
    expect(svg).not.toBeNull()
    expect(svg!.querySelector("br")).toBeNull()
    expect(svg!.querySelector("text")!.textContent).toBe("onetwo")
  })

  it("returns null for anything that is not a single SVG", () => {
    expect(sanitizeDiagramSvg("<div>no</div>")).toBeNull()
    expect(sanitizeDiagramSvg("")).toBeNull()
  })
})

describe("renderDiagram", () => {
  it("configures its own mermaid object strictly, once, and renders each diagram with its own id", async () => {
    mermaid.render.mockImplementation(drawing(`<g><text>A</text></g>`))
    const first = await renderDiagram("flowchart LR\n  A --> B")
    const second = await renderDiagram("flowchart LR\n  B --> C")
    expect(first.ok && second.ok).toBe(true)
    // Docs draws with a Mermaid object of its own, made and configured once for the module (whichever test
    // draws first): the object chat's renderer shares is never configured or used.
    expect(createMermaid).toHaveBeenCalledTimes(1)
    expect(mermaid.initialize).toHaveBeenCalledTimes(1)
    expect((await renderDiagram("flowchart LR\n  C --> D")).ok).toBe(true)
    expect(createMermaid).toHaveBeenCalledTimes(1)
    expect(mermaid.initialize).toHaveBeenCalledTimes(1)
    expect(mermaid.initialize).toHaveBeenCalledWith(MERMAID_OPTIONS)
    expect(shared.initialize).not.toHaveBeenCalled()
    expect(shared.render).not.toHaveBeenCalled()
    expect(MERMAID_OPTIONS).toMatchObject({ startOnLoad: false, securityLevel: "stricter", limits: { maxSourceLength: 5_000, maxEdges: 150 } })
    // Directives in a diagram cannot loosen these settings or restyle the page.
    expect(MERMAID_OPTIONS.secure).toEqual(expect.arrayContaining(["securityLevel", "limits", "theme", "themeVariables", "fontFamily", "flowchart"]))
    const [[idA, textA], [idB]] = mermaid.render.mock.calls
    expect(textA).toBe("flowchart LR\n  A --> B")
    expect(idA).toMatch(/^docs-diagram-/)
    expect(idA).not.toBe(idB)
    if (!first.ok) return
    const svg = shadow(first.node).querySelector("svg")!
    expect(svg.getAttribute("role")).toBe("img")
    expect(svg.getAttribute("aria-label")).toBe("Diagram")
    expect(first.node.dataset.diagramPreview).toBe("")
  })

  it("never lets a click callback, javascript: link or HTML label through", async () => {
    mermaid.render.mockImplementation(drawing(`<g class="node" onclick="window.__ran=true"><a href="javascript:window.__ran=true"><text>A</text></a></g><foreignObject><div xmlns="http://www.w3.org/1999/xhtml"><b>html</b><img src="x" onerror="window.__ran=true"/></div></foreignObject><script>window.__ran=true</script>`))
    const result = await renderDiagram("flowchart LR\n  A-->B\n  click A \"javascript:window.__ran=true\"\n  click B callback")
    expect(result.ok).toBe(true)
    if (!result.ok) return
    document.body.append(result.node)
    const root = shadow(result.node)
    expect(root.querySelector("a, script, foreignObject, foreignobject, img, b, [onclick], [href]")).toBeNull()
    expect(root.querySelector("text")!.textContent).toBe("A")
    expect((window as unknown as { __ran?: boolean }).__ran).toBeUndefined()
    result.node.remove()
  })

  it("explains a diagram mermaid cannot read, in that block only", async () => {
    mermaid.render.mockRejectedValue(new Error("Error at line 2, column 8: Expected a node id, got the end of the text.\n2 |   A -->\n  |        ^\nExpected: a node id"))
    const result = await renderDiagram("flowchart LR\n  A -->")
    expect(result).toEqual({ ok: false, error: "Cannot show this diagram: Error at line 2, column 8: Expected a node id, got the end of the text. 2 | A --> | ^ Expected: a node id", ms: expect.any(Number) })
  })

  it("refuses output that sanitizes to nothing", async () => {
    mermaid.render.mockResolvedValue({ svg: "<div>not svg</div>" })
    expect(await renderDiagram("flowchart LR\n A")).toMatchObject({ ok: false, error: "Cannot show this diagram: it could not be drawn safely." })
    mermaid.render.mockResolvedValue({ svg: "" })
    expect(await renderDiagram("flowchart LR\n A")).toMatchObject({ ok: false, error: "Cannot show this diagram: it could not be drawn safely." })
  })

  it("refuses empty and oversized sources without running mermaid", async () => {
    expect(await renderDiagram(" \n")).toEqual({ ok: false, error: "Nothing to show yet. Write a Mermaid diagram in Source." })
    expect(await renderDiagram("a".repeat(DIAGRAM_LIMITS.chars + 1))).toEqual({ ok: false, error: "This diagram is longer than 5,000 characters, so only its source is shown." })
    expect(mermaid.render).not.toHaveBeenCalled()
  })

  // Sources that would load anything are refused before Mermaid runs.
  it.each([
    ["an image shape", 'flowchart LR\n  A@{ img: "https://evil.test/shape.png", label: "x" }\n  A-->B'],
    ["a quoted image key", 'flowchart LR\n  A@{ "img": "/api/v1/me" }'],
    ["an icon shape", 'flowchart LR\n  A@{ icon: "fa:user" }'],
    ["sequence properties", 'sequenceDiagram\n  participant A\n  properties A: {"icon":"https://evil.test/seqicon.png"}'],
    ["a classDef url", "stateDiagram-v2\n  s1-->s2\n  classDef c fill:url(https://evil.test/sc)\n  class s1 c"],
    ["a style url", "flowchart LR\n  A-->B\n  style A fill:URL( https://evil.test/u )"],
    ["a CSS escape", "stateDiagram-v2\n  s1-->s2\n  classDef c fill:\\75 rl(https://evil.test/esc)"],
    ["a single-quoted image key", "flowchart LR\n  A@{ 'img': 'https://evil.test/sqimg', label: x }\n  A-->B"],
    ["a single-quoted icon key", "flowchart LR\n  A@{ 'icon': 'fa:user', label: x }"],
    ["an image-set mask", 'stateDiagram-v2\n  s1-->s2\n  classDef c mask-image:image-set("https://evil.test/is1" 1x)\n  class s1 c'],
    ["a webkit image-set", 'stateDiagram-v2\n  s1-->s2\n  classDef c -webkit-mask-image:-webkit-image-set("https://evil.test/wis" 1x)'],
    ["a cross-fade", 'flowchart LR\n  A-->B\n  style A background:cross-fade("https://evil.test/cf" 50%, red)'],
    ["an image()", 'flowchart LR\n  A-->B\n  style A background:image("https://evil.test/im")'],
    ["an entity-encoded url", "stateDiagram-v2\n  s1-->s2\n  classDef c fill:url#40;https://evil.test/ent#41;"],
  ])("refuses %s without running mermaid", async (_name, source) => {
    const result = await renderDiagram(source)
    expect(result).toEqual({ ok: false, error: "Cannot show this diagram: it refers to an image, icon, URL or escaped text, which previews never load." })
    expect(mermaid.render).not.toHaveBeenCalled()
  })

  it("refuses too many or too deeply nested subgraphs without running mermaid", async () => {
    const deep = "flowchart LR\n" + Array.from({ length: DIAGRAM_LIMITS.depth + 1 }, (_, i) => `subgraph s${i}`).join("\n") + "\n  A\n" + "end\n".repeat(DIAGRAM_LIMITS.depth + 1)
    expect(await renderDiagram(deep)).toEqual({ ok: false, error: `Cannot show this diagram: it is nested deeper than ${DIAGRAM_LIMITS.depth} levels.` })
    // On one line, separated by semicolons.
    const inline = "flowchart TD\n" + Array.from({ length: 280 }, (_, i) => `subgraph s${i};`).join("") + "a-->b;" + "end;".repeat(280)
    expect((await renderDiagram(inline)).ok).toBe(false)
    const states = "stateDiagram-v2\n" + Array.from({ length: DIAGRAM_LIMITS.depth + 1 }, (_, i) => `state S${i} {\n`).join("") + "a-->b\n" + "}\n".repeat(DIAGRAM_LIMITS.depth + 1)
    expect(await renderDiagram(states)).toEqual({ ok: false, error: `Cannot show this diagram: it is nested deeper than ${DIAGRAM_LIMITS.depth} levels.` })
    const many = "flowchart LR\n" + Array.from({ length: DIAGRAM_LIMITS.subgraphs + 1 }, (_, i) => `subgraph s${i}\n  n${i}\nend`).join("\n")
    expect(await renderDiagram(many)).toEqual({ ok: false, error: `Cannot show this diagram: it has more than ${DIAGRAM_LIMITS.subgraphs} subgraphs.` })
    expect(mermaid.render).not.toHaveBeenCalled()
  })

  it.each([
    ["state transitions", "stateDiagram-v2\n" + Array.from({ length: 151 }, (_, i) => `s${i}-->s${i + 1}`).join("\n")],
    ["sequence messages", "sequenceDiagram\n" + Array.from({ length: 151 }, (_, i) => `A${i % 5}->>A${(i + 1) % 5}: m`).join("\n")],
    ["class relations", "classDiagram\n" + Array.from({ length: 151 }, (_, i) => `C${i} <|-- C${i + 1}`).join("\n")],
    ["ER relations", "erDiagram\n" + Array.from({ length: 151 }, (_, i) => `E${i} ||--o{ E${i + 1} : r`).join("\n")],
  ])("refuses more than the connection limit in %s without running mermaid", async (_name, source) => {
    expect(await renderDiagram(source)).toEqual({ ok: false, error: `Cannot show this diagram: it has more than ${DIAGRAM_LIMITS.edges} connections.` })
    expect(mermaid.render).not.toHaveBeenCalled()
  })

  it("refuses more statements than the limit, and accepts an ER diagram with many relations under it", async () => {
    const tasks = "gantt\n  dateFormat YYYY-MM-DD\n  section S\n" + Array.from({ length: DIAGRAM_LIMITS.statements }, () => "  T :1d").join("\n")
    expect(await renderDiagram(tasks)).toEqual({ ok: false, error: `Cannot show this diagram: it has more than ${DIAGRAM_LIMITS.statements} statements.` })
    mermaid.render.mockImplementation(drawing("<g/>"))
    expect((await renderDiagram("erDiagram\n" + Array.from({ length: 20 }, (_, i) => `E${i} ||--o{ E${i + 1} : r`).join("\n"))).ok).toBe(true)
  })

  it("reports how long the render took", async () => {
    mermaid.render.mockImplementation(async (id: string) => {
      await new Promise(done => setTimeout(done, 60))
      return drawing("<g/>")(id)
    })
    const result = await renderDiagram("flowchart LR\n A-->B")
    expect(result.ms).toBeGreaterThanOrEqual(50)
  })
})
