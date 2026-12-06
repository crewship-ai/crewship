import { render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

import type { ChatTurn } from "@/hooks/use-chat"
import { NETWORK_CONTINUATION_TEXT } from "@/lib/network-continuation"
import { TurnRenderer } from "../turn-renderer"

function userTurn(content: string): ChatTurn {
  return {
    id: "u1",
    role: "user",
    parts: [{ id: "p1", type: "text", content, timestamp: new Date() }],
    isStreaming: false,
    timestamp: new Date("2026-12-06T23:06:00Z"),
  }
}

describe("TurnRenderer: network continuation", () => {
  it("shows Crewship's continuation as a notice, not as the person's message", () => {
    render(<TurnRenderer turn={userTurn(NETWORK_CONTINUATION_TEXT)} onCopy={async () => true} onFileClick={vi.fn()} onEditUserMessage={vi.fn()} />)
    expect(screen.getByTestId("network-continuation").textContent).toMatch(/approved site is available/)
    expect(screen.queryByText(NETWORK_CONTINUATION_TEXT)).toBeNull()
    expect(screen.queryByRole("button", { name: /edit/i })).toBeNull()
  })
})
