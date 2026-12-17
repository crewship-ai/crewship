import { render, renderHook, waitFor } from "@testing-library/react"
import { createMermaidPlugin, type DiagramPlugin } from "@streamdown/mermaid"
import { Streamdown } from "streamdown"
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest"
import { CHAT_MERMAID_CONFIG, useStreamdownPlugins, withCleanDiagrams } from "../use-streamdown-plugins"

// The real Mermaid and the real Streamdown. Streamdown puts a diagram's SVG into the page as markup
// (`dangerouslySetInnerHTML`) without a sanitizer of its own; chat's plugin cleans it first, with Docs' cleaning.
type Rendered = { svg: string; warnings?: { code: string; path?: string }[] }
type Plugin = { getMermaid: () => { render: (id: string, source: string) => Promise<Rendered> } }

async function chatMermaid() {
  const { result } = renderHook(() => useStreamdownPlugins("```mermaid\nflowchart LR\n  Draft --> Review\n```"))
  await waitFor(() => expect(result.current.mermaid).toBeDefined(), { timeout: 10_000 })
  return (result.current.mermaid as Plugin).getMermaid()
}

let sequence = 0
const draw = async (source: string) => (await chatMermaid()).render(`chat-diagram-${++sequence}`, source)
/** The same Mermaid and settings without the cleaning: what Streamdown would otherwise have inserted. */
const drawRaw = (source: string) => createMermaidPlugin({ config: CHAT_MERMAID_CONFIG }).getMermaid().render(`raw-diagram-${++sequence}`, source) as Promise<Rendered>

/** One of each diagram type chat draws, with the labels a reader sees. */
const DIAGRAMS: [string, string, string[]][] = [
  ["a flowchart", "flowchart TD\n  A[Start] --> B{Choose}\n  B -->|Yes| C[Done]\n  B -->|No| D((Retry))\n  subgraph S[Group]\n    C\n  end", ["Start", "Choose", "Yes", "No", "Done", "Retry", "Group"]],
  ["a sequence diagram", "sequenceDiagram\n  participant Alice\n  participant Bob\n  Alice->>Bob: Hello\n  Note over Bob: Thinks\n  Bob-->>Alice: Hi", ["Alice", "Bob", "Hello", "Thinks", "Hi"]],
  ["a class diagram", "classDiagram\n  class Animal {\n    +String name\n    +speak() void\n  }\n  Animal <|-- Dog", ["Animal", "name", "speak", "Dog"]],
  ["a state diagram", "stateDiagram-v2\n  [*] --> Still\n  Still --> Moving : push\n  Moving --> [*]", ["Still", "Moving", "push"]],
  ["a gantt chart", "gantt\n  title Release\n  dateFormat YYYY-MM-DD\n  section Build\n  Code :a1, 2026-01-01, 3d\n  Test :after a1, 2d", ["Release", "Build", "Code", "Test"]],
  ["a pie chart", 'pie title Pets\n  "Dogs" : 40\n  "Cats" : 35\n  "Fish" : 25', ["Pets", "Dogs", "Cats", "Fish"]],
  ["an ER diagram", "erDiagram\n  CUSTOMER ||--o{ ORDER : places\n  ORDER {\n    string id\n  }", ["CUSTOMER", "ORDER", "places", "id"]],
]

/** Markup parsed as SVG (XML): happy-dom's HTML parser drops everything after an SVG `<style>`, browsers do not. */
function parseSvg(markup: string) {
  const doc = new DOMParser().parseFromString(markup.replace(/<br\s*>/gi, "<br/>"), "image/svg+xml")
  expect(doc.getElementsByTagName("parsererror")).toHaveLength(0)
  return doc.documentElement
}

/** `classic` fills nodes with #ECECFF; Mermaid 13's `default` and `dark` themes do not. */
const CLASSIC_FILL = "#ececff"

/** Streamdown draws a diagram only once it scrolls into view; here everything is in view at once. */
beforeAll(() => {
  vi.stubGlobal("IntersectionObserver", class {
    constructor(private readonly callback: IntersectionObserverCallback) {}
    observe(target: Element) { this.callback([{ isIntersecting: true, intersectionRatio: 1, target } as unknown as IntersectionObserverEntry], this as unknown as IntersectionObserver) }
    unobserve() {}
    disconnect() {}
    takeRecords() { return [] }
  })
})
afterEach(() => { delete (window as unknown as { __ran?: boolean }).__ran })

/** The diagram's SVG as Streamdown put it into the message. */
async function insertedSvg(container: HTMLElement) {
  let svg: SVGSVGElement | null = null
  await waitFor(() => {
    svg = container.querySelector<SVGSVGElement>('[data-streamdown="mermaid"] svg[id]')
    expect(svg).not.toBeNull()
  }, { timeout: 15_000 })
  return svg as unknown as SVGSVGElement
}

/** Nothing in the inserted markup can run, load or link. */
function expectInert(host: Element) {
  const html = host.innerHTML
  expect(host.querySelector("script, foreignObject, foreignobject, img, image, use, iframe, a")).toBeNull()
  for (const element of host.querySelectorAll("*")) {
    for (const { name } of element.attributes) {
      expect(name.toLowerCase().startsWith("on"), `${element.localName} ${name}`).toBe(false)
      expect(name.toLowerCase()).not.toContain("href")
    }
  }
  expect(html).not.toMatch(/javascript:/i)
  expect(html).not.toMatch(/url\(\s*['"]?(?!#)/i)
  expect(html).not.toContain("evil.example")
  expect((window as unknown as { __ran?: boolean }).__ran).toBeUndefined()
}

describe("message mermaid rendering", () => {
  it("loads the mermaid plugin only for a mermaid fence", () => {
    const { result } = renderHook(() => useStreamdownPlugins("No diagram here."))
    expect(result.current.mermaid).toBeUndefined()
  })

  it("draws chat diagrams with the classic palette they have always used", async () => {
    const { svg } = await draw("flowchart LR\n  Draft --> Review")
    expect(svg).toContain("Draft")
    expect(svg).toContain("Review")
    expect(svg.toLowerCase()).toContain(CLASSIC_FILL)
  })

  it.each(DIAGRAMS)("cleaning keeps everything visible in %s", async (_name, source, labels) => {
    const raw = await drawRaw(source)
    const { svg } = await draw(source)
    const before = parseSvg(raw.svg)
    const after = parseSvg(svg)
    // Mermaid 13 draws labels as SVG text: the cleaning removes nothing a reader sees.
    expect(before.querySelector("foreignObject, foreignobject")).toBeNull()
    for (const label of labels) expect(after.textContent).toContain(label)
    expect(after.textContent).toBe(before.textContent)
    const shapes = "path, rect, circle, ellipse, line, polygon, polyline, text, tspan, marker"
    expect(after.querySelectorAll(shapes).length).toBe(before.querySelectorAll(shapes).length)
    expect(after.querySelectorAll(shapes).length).toBeGreaterThan(0)
    // With the classic theme Mermaid 13 writes no style sheet: its colours are the root's style attribute,
    // which stays, and so does the size Streamdown fits the diagram by.
    expect(before.querySelectorAll("style")).toHaveLength(0)
    expect(after.querySelectorAll("style")).toHaveLength(0)
    expect(after.getAttribute("style")).toBe(before.getAttribute("style"))
    expect(after.getAttribute("style")!.toLowerCase()).toContain(CLASSIC_FILL)
    expect(after.getAttribute("viewBox")).toBe(before.getAttribute("viewBox"))
  })

  it.each(DIAGRAMS)("keeps the light and dark style sheet of the auto theme in %s", async (_name, source) => {
    // The one style sheet Mermaid 13 writes: `svg[data-p=…]` rules for light and dark (and reduced motion).
    const plugin = createMermaidPlugin({ config: { ...CHAT_MERMAID_CONFIG, theme: "auto" } })
    const raw = await plugin.getMermaid().render(`auto-raw-${++sequence}`, source) as Rendered
    const { svg } = await withCleanDiagrams(plugin).getMermaid().render(`auto-clean-${++sequence}`, source)
    const before = parseSvg(raw.svg)
    const after = parseSvg(svg)
    const sheet = before.querySelector("style")
    expect(sheet).not.toBeNull()
    expect(sheet!.textContent).toMatch(/^svg\[data-p=[\w-]+\]\{.*@media \(prefers-color-scheme:dark\)\{svg\[data-p=[\w-]+\]\{/)
    expect(after.querySelector("style")).not.toBeNull()
    // Only the scope differs between two renders.
    const unscoped = (text: string) => text.replaceAll(/data-p=[\w-]+/g, "data-p=*")
    expect(unscoped(after.querySelector("style")!.textContent!)).toBe(unscoped(sheet!.textContent!))
    expect(after.textContent!.replace(after.querySelector("style")!.textContent!, "")).toBe(before.textContent!.replace(sheet!.textContent!, ""))
    // Nothing on the root moves or grows its box, so its style attribute is kept as Mermaid wrote it.
    expect(unscoped(after.getAttribute("style")!)).toBe(unscoped(before.getAttribute("style")!))
  })

  it("returns inert SVG for hostile diagram text, and the text cannot change chat's settings", async () => {
    const source = [
      `%%{init: {"securityLevel": "loose", "theme": "dark", "htmlLabels": true, "flowchart": {"htmlLabels": true}, "themeCSS": ".node rect { fill: url(https://evil.example/x) }"}}%%`,
      "flowchart LR",
      `  A["<b onclick=alert(1)>bold</b><script>alert(1)</script>"] --> B["<img src=x onerror=alert(1)>"]`,
      "  B --> C",
      `  click A href "javascript:alert(1)"`,
      "  click B call foo()",
    ].join("\n")
    const { svg, warnings = [] } = await draw(source)
    expect(svg).not.toMatch(/<script/i)
    expect(svg).not.toMatch(/\son[a-z]+\s*=/i)
    expect(svg).not.toMatch(/javascript:/i)
    expect(svg).not.toMatch(/<foreignObject/i)
    expect(svg).not.toMatch(/<img/i)
    // Only references to the SVG's own elements (`url(#id)`).
    expect(svg).not.toMatch(/url\(\s*['"]?(?!#)/i)
    expect(svg).not.toContain("evil.example")
    // The label's HTML is drawn as text.
    expect(svg).toContain("bold")
    // The directive could change neither the security level nor the theme.
    expect(svg.toLowerCase()).toContain(CLASSIC_FILL)
    expect(warnings).toEqual(expect.arrayContaining([
      expect.objectContaining({ code: "CONFIG_SECURE_KEY", path: "securityLevel" }),
      expect.objectContaining({ code: "CONFIG_SECURE_KEY", path: "theme" }),
    ]))
  })

  it("cleans what Mermaid returns before Streamdown inserts it", async () => {
    // A Mermaid that returned everything the cleaning removes. (The style sheet that stays comes last only
    // because happy-dom, unlike browsers, drops what follows an SVG `<style>` set as inner HTML.)
    const hostile = [
      `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" id="hostile" viewBox="0 0 200 100" onload="window.__ran=true">`,
      `<script>window.__ran=true</script>`,
      `<style>@import url(https://evil.example/a.css); #hostile text{fill:red}</style>`,
      `<a href="javascript:window.__ran=true" xlink:href="javascript:window.__ran=true"><text x="5" y="20">Linked</text></a>`,
      `<foreignObject width="50" height="20"><div xmlns="http://www.w3.org/1999/xhtml"><img src="https://evil.example/i.png" onerror="window.__ran=true"/>html label</div></foreignObject>`,
      `<rect class="n" width="20" height="20" onclick="window.__ran=true" style="fill:url(https://evil.example/f)"/>`,
      `<image href="https://evil.example/i.png" width="5" height="5"/>`,
      `<use href="#hostile"/>`,
      `<animate attributeName="href" to="javascript:window.__ran=true"/>`,
      `<text x="5" y="60">Safe label</text>`,
      `<style>#hostile .n{fill:#ececff}</style>`,
      `</svg>`,
    ].join("")
    const fake: DiagramPlugin = {
      name: "mermaid", type: "diagram", language: "mermaid",
      getMermaid: () => ({ initialize: () => {}, render: async () => ({ svg: hostile }) }),
    }
    const { container } = render(<Streamdown plugins={{ mermaid: withCleanDiagrams(fake) }}>{"```mermaid\nflowchart LR\n  A --> B\n```\n"}</Streamdown>)
    const svg = await insertedSvg(container)
    expect(svg.textContent).toContain("Linked")
    expect(svg.textContent).toContain("Safe label")
    expect(svg.textContent).not.toContain("html label")
    expect(svg.querySelector("rect.n")).not.toBeNull()
    expect(svg.querySelector("rect.n")!.getAttribute("style")).toBeNull()
    expect(svg.querySelectorAll("style")).toHaveLength(1)
    expectInert(svg.parentElement!)
  })

  it("drops comments, processing instructions and CDATA that would turn into markup when parsed again as HTML", async () => {
    // As HTML, `<?x >` is a comment that ends at the first `>`: what follows it would become a real <img>.
    const run = "window.__ran=true"
    const hostile = [
      `<svg xmlns="http://www.w3.org/2000/svg" id="mx" viewBox="0 0 200 100">`,
      `<?x ><img src=x onerror=${run}>?>`,
      `<!-- --><img src=x onerror=${run}> -->`,
      `<text x="5" y="20"><?y ><img src=x onerror=${run}>?>Label</text>`,
      `<text x="5" y="60"><![CDATA[</text><img src=x onerror=${run}>]]></text>`,
      `</svg>`,
    ].join("")
    const fake: DiagramPlugin = {
      name: "mermaid", type: "diagram", language: "mermaid",
      getMermaid: () => ({ initialize: () => {}, render: async () => ({ svg: hostile }) }),
    }
    const { svg: markup } = await withCleanDiagrams(fake).getMermaid().render("mx", "flowchart LR\n  A --> B")
    expect(markup).not.toMatch(/<\?|<!--|<!\[CDATA\[|<img/i)
    const { container } = render(<Streamdown plugins={{ mermaid: withCleanDiagrams(fake) }}>{"```mermaid\nflowchart LR\n  A --> B\n```\n"}</Streamdown>)
    const svg = await insertedSvg(container)
    expect(svg.textContent).toContain("Label")
    expect(container.querySelector("img")).toBeNull()
    expectInert(svg.parentElement!)
    await new Promise(resolve => setTimeout(resolve, 50))
    expect((window as unknown as { __ran?: boolean }).__ran).toBeUndefined()
  })

  it("keeps only the style rules that select inside the diagram, which chat puts into the page itself", async () => {
    const sheet = [
      "body{visibility:hidden}",
      "#scoped .n{fill:#ececff}",
      "#scoped ~ div,#scoped + p{display:none}",
      "#scoped .n,main{color:red}",
      "#scopedother .n{fill:red}",
      "@media (prefers-color-scheme:dark){#scoped .n{fill:#333}html{display:none}}",
      "@keyframes k{from{opacity:0}to{opacity:1}}",
      "svg[data-p=s1] .e{stroke:#123456}",
      "#scoped .tip{position:fixed;top:0}",
      "#scoped:not(:not(*)) ~ *{display:none}",
      "#scoped :is(g + g){opacity:.5}",
      "#scoped{transform:scale(40);z-index:9;margin:-100px;overflow:visible;inset:0;translate:9px;--k:#fff}",
    ].join("")
    const fake: DiagramPlugin = {
      name: "mermaid", type: "diagram", language: "mermaid",
      getMermaid: () => ({ initialize: () => {}, render: async () => ({ svg: `<svg xmlns="http://www.w3.org/2000/svg" id="scoped" data-p="s1" viewBox="0 0 10 10"><rect class="n" width="5" height="5"/><style>${sheet}</style></svg>` }) }),
    }
    const { svg } = await withCleanDiagrams(fake).getMermaid().render("scoped", "flowchart LR\n  A --> B")
    expect(parseSvg(svg).querySelector("style")!.textContent).toBe(
      "#scoped .n{fill:#ececff}@media (prefers-color-scheme:dark){#scoped .n{fill:#333}}svg[data-p=s1] .e{stroke:#123456}#scoped{--k:#fff}",
    )
  })

  it("keeps the root from moving or growing over the page through its style attribute", async () => {
    const fake: DiagramPlugin = {
      name: "mermaid", type: "diagram", language: "mermaid",
      getMermaid: () => ({ initialize: () => {}, render: async () => ({ svg: `<svg xmlns="http://www.w3.org/2000/svg" id="big" viewBox="0 0 10 10" style="max-width:10px;transform:scale(50);z-index:99;margin-top:-500px;overflow:visible;inset:0;scale:9;rotate:1deg;translate:1px;position:fixed;--_mb:var(--mermaid-mainBkg,#ececff)"><rect width="5" height="5"/></svg>` }) }),
    }
    const { svg } = await withCleanDiagrams(fake).getMermaid().render("big", "flowchart LR\n  A --> B")
    expect(parseSvg(svg).getAttribute("style")).toBe("max-width:10px;--_mb:var(--mermaid-mainBkg,#ececff)")
  })

  it("does not let a diagram's directive change chat's colours or fonts", async () => {
    const plain = await draw("flowchart LR\n  A --> B")
    const { svg, warnings = [] } = await draw(`%%{init: {"themeVariables": {"mainBkg": "#ff0000", "primaryColor": "#ff0000", "fontFamily": "Comic Sans MS"}, "darkMode": true, "fontFamily": "Comic Sans MS", "flowchart": {"curve": "step"}}}%%\nflowchart LR\n  A --> B`)
    expect(svg.toLowerCase()).not.toContain("#ff0000")
    expect(svg).not.toContain("Comic Sans")
    expect(svg.toLowerCase()).toContain(CLASSIC_FILL)
    expect(parseSvg(svg).getAttribute("style")!.replaceAll(/chat-diagram-\d+/g, "")).toBe(parseSvg(plain.svg).getAttribute("style")!.replaceAll(/chat-diagram-\d+/g, ""))
    expect(warnings).toEqual(expect.arrayContaining([
      expect.objectContaining({ code: "CONFIG_SECURE_KEY", path: "themeVariables" }),
      expect.objectContaining({ code: "CONFIG_SECURE_KEY", path: "darkMode" }),
      expect.objectContaining({ code: "CONFIG_SECURE_KEY", path: "fontFamily" }),
    ]))
  })

  it("refuses markup that is not one SVG, so nothing of it reaches the page", async () => {
    const fake: DiagramPlugin = {
      name: "mermaid", type: "diagram", language: "mermaid",
      getMermaid: () => ({ initialize: () => {}, render: async () => ({ svg: `<img src=x onerror="window.__ran=true"><svg xmlns="http://www.w3.org/2000/svg"></svg>` }) }),
    }
    await expect(withCleanDiagrams(fake).getMermaid().render("x", "flowchart LR\n  A --> B")).rejects.toThrow("could not be drawn safely")
  })

  it.each([
    ["a style", "flowchart LR\n  A --> B\n  style A fill:url(https://evil.example/y)"],
    ["a quoted style", 'flowchart LR\n  A --> B\n  style A fill:"url(https://evil.example/y)"'],
    ["a class definition", "flowchart LR\n  A --> B\n  classDef c fill:url(https://evil.example/y)\n  class A c"],
    ["a theme variable", '%%{init: {"themeVariables": {"primaryColor": "url(https://evil.example/y)"}}}%%\nflowchart LR\n  A --> B'],
  ])("never draws a remote url() from %s", async (_name, source) => {
    // Mermaid either refuses the diagram or draws it without the url.
    const drawn = await draw(source).then(result => result.svg, (error: { code?: string }) => `refused: ${error.code}`)
    expect(drawn).not.toContain("evil.example")
    expect(drawn).not.toMatch(/url\(\s*['"]?(?!#)/i)
  })

  it("refuses a diagram with more connections than Mermaid 12 allowed", async () => {
    expect(CHAT_MERMAID_CONFIG).toMatchObject({ maxEdges: 500, maxTextSize: 50_000 })
    const edges = "flowchart LR\n" + Array.from({ length: 501 }, (_, i) => `  n${i} --> n${i + 1}`).join("\n")
    await expect(draw(edges)).rejects.toMatchObject({ code: "LIMIT" })
    const long = "flowchart LR\n  A --> B\n%% " + "x".repeat(50_000)
    await expect(draw(long)).rejects.toMatchObject({ code: "LIMIT" })
    expect((await draw("flowchart LR\n" + Array.from({ length: 400 }, (_, i) => `  n${i} --> n${i + 1}`).join("\n"))).svg).toContain("n400")
  })
})
