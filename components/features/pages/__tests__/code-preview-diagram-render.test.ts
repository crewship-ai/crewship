import { afterEach, describe, expect, it } from "vitest"

import { DIAGRAM_LIMITS, renderDiagram } from "../code-preview-diagram"

// The real Mermaid: from version 13 it draws without the page, so it runs here as it does in a browser.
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
    const source = [
      `%%{init: {"securityLevel": "loose", "theme": "dark", "htmlLabels": true, "flowchart": {"htmlLabels": true}}}%%`,
      "flowchart LR",
      `  A["<b onclick=window.__ran=true>html</b><img src=x onerror=window.__ran=true>"] --> B`,
      `  click A href "javascript:window.__ran=true"`,
      "  click B call callback()",
    ].join("\n")
    const result = await renderDiagram(source)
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
