import { describe, expect, it } from "vitest"
import { sanitizeDiagramMarkup, sanitizeDiagramSvg } from "../diagram-svg"

const svgOf = (inner: string, attrs = `id="d"`) => `<svg xmlns="http://www.w3.org/2000/svg" ${attrs} viewBox="0 0 100 50">${inner}</svg>`
const sheetOf = (css: string, attrs?: string) => sanitizeDiagramSvg(svgOf(`<style>${css}</style><rect class="n" width="1" height="1"/>`, attrs))?.querySelector("style")?.textContent ?? null

describe("sanitizeDiagramSvg: nodes other than elements and text", () => {
  it("removes comments and processing instructions, anywhere in the tree", () => {
    const markup = sanitizeDiagramMarkup(svgOf(`<?x ><img src=x onerror=alert(1)>?><!-- <img src=x onerror=alert(1)> --><g><?y data?><text>A<!-- c -->B</text></g>`))!
    expect(markup).not.toMatch(/<\?|<!--|<img/i)
    expect(sanitizeDiagramSvg(svgOf(`<g><text>A<!-- c -->B</text></g>`))!.textContent).toBe("AB")
  })

  it("keeps no CDATA section, so nothing in one becomes markup", () => {
    // Browsers turn the section into the label's text (escaped in the markup); happy-dom's XML parser reads it
    // differently, so here only the outcome is checked: no CDATA and no element from inside it.
    const markup = sanitizeDiagramMarkup(svgOf(`<text><![CDATA[</text><img src=x onerror=alert(1)>]]></text>`))!
    expect(markup).not.toMatch(/<!\[CDATA\[|<img/i)
    // Parsed again as HTML, as Streamdown does.
    const host = document.createElement("div")
    host.innerHTML = markup
    expect(host.querySelector("img")).toBeNull()
  })
})

describe("sanitizeDiagramSvg: style sheets select only inside the diagram", () => {
  it("keeps rules under the SVG's id and Mermaid's svg[data-p] scope", () => {
    expect(sheetOf("#d .n{fill:#eee}#d>g{stroke:#333}#d:hover .n,#d .m{opacity:1}")).toBe("#d .n{fill:#eee}#d>g{stroke:#333}#d:hover .n,#d .m{opacity:1}")
    expect(sheetOf("svg[data-p=s1]{--x:#fff}", `id="d" data-p="s1"`)).toBe("svg[data-p=s1]{--x:#fff}")
  })

  it("keeps Mermaid 13's light/dark and reduced-motion sheet as it is", () => {
    const css = "svg[data-p=m1]{--mermaid-mainBkg:#ececff}@media (prefers-color-scheme:dark){svg[data-p=m1]{--mermaid-mainBkg:#1f2020}}" +
      "@media (prefers-reduced-motion:reduce){svg[data-p=m1] .edge-step-dot[data-p=m1],svg[data-p=m1] .edge-step-highlight[data-p=m1]{display:none}}"
    expect(sheetOf(css, `id="mermaid-1" data-p="m1"`)).toBe(css)
  })

  it("drops rules that reach the page: other selectors, sibling combinators, other ids and scopes", () => {
    expect(sheetOf("body{visibility:hidden}#d .n{fill:#eee}")).toBe("#d .n{fill:#eee}")
    expect(sheetOf("#d .n,html{display:none}#d ~ div{display:none}#d.x + p{color:red}#d:not(.a)~p{color:red}#d .n{fill:#eee}")).toBe("#d .n{fill:#eee}")
    expect(sheetOf("#dd .n{fill:red}#d-x .n{fill:red}svg[data-p=s2] .n{fill:red}#d .n{fill:#eee}", `id="d" data-p="s1"`)).toBe("#d .n{fill:#eee}")
    expect(sheetOf("* {display:none}")).toBeNull()
  })

  it("keeps only scoped rules inside @media, and drops other at-rules whole", () => {
    expect(sheetOf("@media (prefers-color-scheme:dark){#d .n{fill:#333}html{display:none}}@media print{#d .n{fill:red}}@keyframes k{from{opacity:0}to{opacity:1}}@supports (display:grid){body{display:none}}#d .n{fill:#eee}"))
      .toBe("@media (prefers-color-scheme:dark){#d .n{fill:#333}}#d .n{fill:#eee}")
  })

  it("drops a sheet it cannot read plainly: comments, quotes, nested or unclosed blocks", () => {
    expect(sheetOf("/* x */#d .n{fill:#eee}")).toBeNull()
    expect(sheetOf(`#d .n{font-family:"a{"}`)).toBeNull()
    expect(sheetOf("#d .n{fill:#eee")).toBeNull()
    expect(sheetOf("@media (prefers-color-scheme:dark){@media (prefers-reduced-motion:reduce){#d .n{fill:#eee}}}")).toBeNull()
    expect(sheetOf("#d .n{fill:#eee}}body{display:none}")).toBeNull()
  })

  it("drops every rule when the SVG has no id or scope to anchor them", () => {
    expect(sheetOf("#d .n{fill:#eee}", `class="x"`)).toBeNull()
  })
})
