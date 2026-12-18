import { afterEach, describe, expect, it, vi } from "vitest"

// The real Mermaid: from version 13 it draws without the page, so it runs here as it does in a browser.
// Each raw result is kept, so what Mermaid returns can be checked before Docs cleans it.
type Raw = { svg: string; warnings: readonly { code: string; path?: string }[] }
const raw = vi.hoisted(() => [] as Raw[])
vi.mock("mermaid", async importOriginal => {
  const real = await importOriginal<typeof import("mermaid")>()
  return {
    ...real,
    createMermaid: () => {
      const mermaid = real.createMermaid()
      const render = mermaid.render.bind(mermaid) as (id: string, text: string) => Promise<Raw>
      return Object.assign(mermaid, { render: async (id: string, text: string) => { const result = await render(id, text); raw.push(result); return result } })
    },
  }
})

import { DIAGRAM_LIMITS, renderDiagram } from "../code-preview-diagram"

/** The colours of a raw SVG: its theme writes them as the fallbacks of its `--mermaid-*` variables. */
const colours = (svg: string) => [...new Set(svg.match(/#[0-9a-f]{6}\b/gi)?.map(colour => colour.toLowerCase()))].sort()
afterEach(() => { delete (window as unknown as { __ran?: boolean }).__ran })

const svgOf = (result: Awaited<ReturnType<typeof renderDiagram>>) => {
  if (!result.ok) throw new Error(result.error)
  return result.node.shadowRoot!.querySelector("svg")!
}

describe("renderDiagram with Mermaid", () => {
  it.each([
    ["a flowchart", "flowchart LR\n  A[Start] --> B{Choose}\n  B -->|Yes| C[Done]\n  subgraph S[Group]\n    C\n  end", ["Start", "Choose", "Yes", "Done", "Group"]],
    ["a sequence diagram", "sequenceDiagram\n  Alice->>Bob: Hello\n  Bob-->>Alice: Hi", ["Alice", "Bob", "Hello", "Hi"]],
    ["a state diagram", "stateDiagram-v2\n  [*] --> Still\n  Still --> Moving\n  Moving --> [*]", ["Still", "Moving"]],
    ["an ER diagram", "erDiagram\n  CUSTOMER ||--o{ ORDER : places", ["CUSTOMER", "ORDER", "places"]],
    ["a gitGraph", "gitGraph\n  commit\n  branch dev\n  checkout dev\n  commit\n  checkout main\n  merge dev", ["main", "dev"]],
  ])("draws %s as cleaned SVG text", async (_name, source, labels) => {
    const svg = svgOf(await renderDiagram(source))
    expect(svg.getAttribute("role")).toBe("img")
    const text = svg.textContent ?? ""
    for (const label of labels) expect(text).toContain(label)
    expect(svg.querySelector("foreignObject, foreignobject, script, a, image, use")).toBeNull()
  })

  it("keeps a diagram's directive from loosening its settings, and draws HTML in a label as text", async () => {
    const diagram = [
      "flowchart LR",
      `  A["<b onclick=window.__ran=true>html</b><script>window.__ran=true</script>"] --> B["<img src=x onerror=window.__ran=true>"]`,
      `  click A href "javascript:window.__ran=true"`,
      "  click B call callback()",
    ].join("\n")
    // (A url() anywhere in the source is refused before Mermaid runs; that layer is covered in code-preview-diagram.test.ts.)
    const directive = `%%{init: {"securityLevel": "loose", "theme": "dark", "htmlLabels": true, "flowchart": {"htmlLabels": true}, "themeCSS": ".node rect { fill: red !important }"}}%%`
    raw.length = 0
    const plain = await renderDiagram(diagram.replace(/^ {2}click .*$/gm, ""))
    const result = await renderDiagram(`${directive}\n${diagram}`)
    expect(plain.ok && result.ok).toBe(true)
    const [before, after] = raw
    // What Mermaid itself returns is already inert, and the directive changed neither the security level nor the theme.
    expect(after.svg).not.toMatch(/<script|<foreignObject|<img|javascript:|!important/i)
    expect(after.svg).not.toMatch(/\son[a-z]+\s*=/i)
    expect(after.svg).not.toMatch(/url\(\s*['"]?(?!#)/i)
    expect(colours(after.svg)).toEqual(colours(before.svg))
    expect(colours(after.svg).length).toBeGreaterThan(0)
    expect(after.warnings).toEqual(expect.arrayContaining([
      expect.objectContaining({ code: "CONFIG_SECURE_KEY", path: "securityLevel" }),
      expect.objectContaining({ code: "CONFIG_SECURE_KEY", path: "theme" }),
    ]))
    // And what reaches the page after cleaning.
    const svg = svgOf(result)
    if (result.ok) document.body.append(result.node)
    expect(svg.querySelector("foreignObject, foreignobject, img, a, [onclick], [onerror], [href]")).toBeNull()
    expect(svg.outerHTML).not.toMatch(/javascript:/)
    expect(svg.textContent).toContain("html")
    expect((window as unknown as { __ran?: boolean }).__ran).toBeUndefined()
    if (result.ok) result.node.remove()
  })

  it("lets Mermaid refuse more connections than the limit where the source check counts fewer", async () => {
    // `a & b & c --> d & e & f & g` is one arrow in the source but twelve connections.
    const source = "flowchart LR\n" + Array.from({ length: DIAGRAM_LIMITS.edges - 10 }, (_, i) => `  n${i} --> n${i + 1}`).join("\n") + "\n  a & b & c --> d & e & f & g"
    const result = await renderDiagram(source)
    expect(result.ok).toBe(false)
    if (!result.ok) expect(result.error).toMatch(/^Cannot show this diagram: .*Edge limit exceeded/)
  })

  it("explains a diagram Mermaid cannot read, with its line", async () => {
    const result = await renderDiagram("flowchart LR\n  A -->")
    expect(result.ok).toBe(false)
    if (!result.ok) expect(result.error).toMatch(/^Cannot show this diagram: .*line 2/)
  })
})
