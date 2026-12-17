import { renderHook, waitFor } from "@testing-library/react"
import { describe, expect, it } from "vitest"
import { CHAT_MERMAID_CONFIG, useStreamdownPlugins } from "../use-streamdown-plugins"

// The real Mermaid. Streamdown puts the SVG it returns into the page as markup, without a sanitizer of its own,
// so what Mermaid returns is checked here exactly as it comes back.
type Rendered = { svg: string; warnings?: { code: string; path?: string }[] }
type DiagramPlugin = { getMermaid: () => { render: (id: string, source: string) => Promise<Rendered> } }

async function chatMermaid() {
  const { result } = renderHook(() => useStreamdownPlugins("```mermaid\nflowchart LR\n  Draft --> Review\n```"))
  await waitFor(() => expect(result.current.mermaid).toBeDefined(), { timeout: 10_000 })
  return (result.current.mermaid as DiagramPlugin).getMermaid()
}

let sequence = 0
const draw = async (source: string) => (await chatMermaid()).render(`chat-diagram-${++sequence}`, source)

/** `classic` fills nodes with #ECECFF; Mermaid 13's `default` and `dark` themes do not. */
const CLASSIC_FILL = "#ececff"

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
