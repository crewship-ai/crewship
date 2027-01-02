import { act, fireEvent, render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

const stick = vi.hoisted(() => ({ isAtBottom: true, scrollToBottom: vi.fn() }))
vi.mock("use-stick-to-bottom", () => ({ useStickToBottomContext: () => stick }))

import { V5StickJump } from "../thread/v5-jump-to-latest"

describe("V12 jump to latest while a long thread streams", () => {
  it("stays hidden at the bottom, counts what arrives while the reader is up, and resets on return", () => {
    stick.isAtBottom = true
    const { rerender } = render(<V5StickJump messageCount={2000} />)
    expect(screen.queryByTestId("v5-jump-to-latest")).toBeNull()

    // The reader scrolls up; the stream keeps going without moving them.
    stick.isAtBottom = false
    rerender(<V5StickJump messageCount={2000} />)
    expect(screen.getByRole("button", { name: "Jump to latest" })).toBeInTheDocument()
    rerender(<V5StickJump messageCount={2001} />)
    rerender(<V5StickJump messageCount={2003} />)
    expect(screen.getByRole("button", { name: "Jump to latest · 3 new messages" })).toBeInTheDocument()

    fireEvent.click(screen.getByTestId("v5-jump-to-latest"))
    expect(stick.scrollToBottom).toHaveBeenCalledOnce()

    // Back at the bottom: no button; leaving again counts from there.
    stick.isAtBottom = true
    act(() => { rerender(<V5StickJump messageCount={2003} />) })
    expect(screen.queryByTestId("v5-jump-to-latest")).toBeNull()
    stick.isAtBottom = false
    rerender(<V5StickJump messageCount={2004} />)
    expect(screen.getByRole("button", { name: "Jump to latest · 1 new message" })).toBeInTheDocument()
  })

  it("caps the badge at 99+", () => {
    stick.isAtBottom = true
    const { rerender } = render(<V5StickJump messageCount={0} />)
    stick.isAtBottom = false
    rerender(<V5StickJump messageCount={150} />)
    expect(screen.getByTestId("v5-jump-to-latest")).toHaveTextContent("99+")
  })
})
