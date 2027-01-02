import { render, screen } from "@testing-library/react"
import { describe, expect, it } from "vitest"
import { V5Prose } from "../thread/v5-turn"
import { MessageResponse } from "@/components/ai-elements/message"

const POEM = "The tide comes in\nthe gulls go out\nthe harbour hums\nthe ropes pull taut\nthe lamps come on\nand we go home"

describe("single line breaks in v5 replies", () => {
  it("keeps a six-line poem as six lines in one paragraph", () => {
    render(<V5Prose content={POEM} streaming={false} />)
    const paragraphs = screen.getByTestId("v5-prose").querySelectorAll("p")
    expect(paragraphs).toHaveLength(1)
    expect(paragraphs[0].querySelectorAll("br")).toHaveLength(5)
    expect(paragraphs[0].textContent?.replace(/\n/g, "")).toBe(POEM.replace(/\n/g, ""))
  })

  it("shows a counted list of lines line by line", () => {
    render(<V5Prose content={"1\n2\n3\nDONE"} streaming={false} />)
    expect(screen.getByTestId("v5-prose").querySelectorAll("br")).toHaveLength(3)
  })

  it("leaves a code fence as it was", () => {
    render(<V5Prose content={"Run this:\n\n```sh\nmake build\nmake test\n```"} streaming={false} />)
    const prose = screen.getByTestId("v5-prose")
    expect(prose.querySelector("pre br")).toBeNull()
    expect(prose.querySelector("pre")?.textContent).toContain("make build")
    expect(prose.querySelector("pre")?.textContent).toContain("make test")
  })

  it("leaves lists and paragraphs as they were", () => {
    render(<V5Prose content={"First paragraph.\n\n- one\n- two\n- three\n\nLast paragraph."} streaming={false} />)
    const prose = screen.getByTestId("v5-prose")
    expect(prose.querySelectorAll("li")).toHaveLength(3)
    expect(prose.querySelectorAll("p")).toHaveLength(2)
    expect(prose.querySelectorAll("br")).toHaveLength(0)
  })

  it("leaves the classic renderer as it was", () => {
    const { container } = render(<MessageResponse>{POEM}</MessageResponse>)
    expect(container.querySelectorAll("br")).toHaveLength(0)
  })
})
