import { renderHook, waitFor } from "@testing-library/react"
import { describe, expect, it } from "vitest"
import { useStreamdownPlugins } from "../use-streamdown-plugins"

type DiagramPlugin = { getMermaid: () => { render: (id: string, source: string) => Promise<{ svg: string }> } }

describe("message mermaid rendering", () => {
  it("loads the mermaid plugin only for a mermaid fence", () => {
    const { result } = renderHook(() => useStreamdownPlugins("No diagram here."))
    expect(result.current.mermaid).toBeUndefined()
  })

  it("draws chat diagrams with the classic palette they have always used", async () => {
    const { result } = renderHook(() => useStreamdownPlugins("```mermaid\nflowchart LR\n  Draft --> Review\n```"))
    await waitFor(() => expect(result.current.mermaid).toBeDefined(), { timeout: 10_000 })
    const { svg } = await (result.current.mermaid as DiagramPlugin).getMermaid().render("chat-diagram", "flowchart LR\n  Draft --> Review")
    expect(svg).toContain("Draft")
    expect(svg).toContain("Review")
    // `classic` fills nodes with #ECECFF; Mermaid 13's new `default` theme does not.
    expect(svg.toLowerCase()).toContain("#ececff")
    expect(svg).not.toMatch(/<foreignObject|<script/i)
  })
})
