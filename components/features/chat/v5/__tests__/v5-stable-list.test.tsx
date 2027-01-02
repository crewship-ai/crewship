import { act, render, renderHook } from "@testing-library/react"
import { VirtuosoMockContext } from "react-virtuoso"
import { describe, expect, it, vi } from "vitest"
import type { ChatTurn } from "@/hooks/use-chat"
import { VirtualConversation } from "../../virtual-conversation"
import { useStableListChoice } from "../v5-chat-panel-surface"

const at = new Date("2026-12-02T10:00:00Z")
const make = (n: number, from = 0): ChatTurn[] => Array.from({ length: n }, (_, i) => ({
  id: `t${from + i}`, role: (from + i) % 2 ? "assistant" : "user", timestamp: at,
  parts: [{ id: `p${from + i}`, type: "text", content: `Message ${from + i}`, timestamp: at }],
} as ChatTurn))
const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 50)) })

describe("V12 the list is chosen once per chat", () => {
  it("decides after the chat's own history read, and keeps it through a first turn or a transient empty", () => {
    const { result, rerender } = renderHook((p: { sid: string; loading: boolean; count: number }) => useStableListChoice(p.sid, p.loading, p.count), {
      initialProps: { sid: "a", loading: true, count: 0 },
    })
    expect(result.current).toBe(false)
    rerender({ sid: "a", loading: false, count: 120 })
    expect(result.current).toBe(true)
    // A reload clears the turns for a moment: still the virtual list.
    rerender({ sid: "a", loading: true, count: 0 })
    rerender({ sid: "a", loading: false, count: 0 })
    expect(result.current).toBe(true)

    // A new chat with no history stays on V5Thread when its first turn appears.
    rerender({ sid: "b", loading: false, count: 120 }) // the previous chat's state, one render
    expect(result.current).toBe(false)
    rerender({ sid: "b", loading: true, count: 0 })
    rerender({ sid: "b", loading: false, count: 0 })
    expect(result.current).toBe(false)
    rerender({ sid: "b", loading: false, count: 1 })
    expect(result.current).toBe(false)
  })
})

describe("V12 the virtual list at send", () => {
  function mount(turns: ChatTurn[], pinNonce: number, pinTurnId: string | null) {
    const renderTurn = (turn: ChatTurn) => <p data-turn-id={turn.id}>{turn.parts[0]?.content}</p>
    const tree = (list: ChatTurn[], nonce: number, pin: string | null) => (
      <VirtuosoMockContext.Provider value={{ viewportHeight: 800, itemHeight: 100 }}>
        <VirtualConversation turns={list} sessionId="s" agentId="a" historyLoading={false} isStreaming={false} animateAfter={0} onCopy={vi.fn()} onFileClick={vi.fn()}
          resolveAuthorName={() => null} renderTurn={renderTurn} keepListWhenEmpty pinNonce={nonce} pinTurnId={pin} testId="v5-thread" />
      </VirtuosoMockContext.Provider>
    )
    const view = render(tree(turns, pinNonce, pinTurnId))
    return (list: ChatTurn[], nonce: number, pin: string | null) => view.rerender(tree(list, nonce, pin))
  }
  const drawn = () => [...document.querySelectorAll("[data-turn-id]")].map((node) => node.getAttribute("data-turn-id"))

  it("keeps the list mounted through a transient empty instead of the empty page", async () => {
    const rerender = mount(make(50), 0, null)
    await settle()
    rerender([], 0, null)
    expect(document.querySelector('[data-testid="v5-thread"]')).not.toBeNull()
    expect(document.body).not.toHaveTextContent("Start a conversation")
  })

  it("brings the just-sent message into view once it is in the list", async () => {
    const rerender = mount(make(2000), 0, "t1999")
    await settle()
    // Read further up: search reveals an old turn.
    const { revealThreadTurn } = await import("../thread/v5-thread-window")
    act(() => revealThreadTurn("t10"))
    await settle()
    expect(drawn()).not.toContain("t1999")
    // Send: the nonce moves first, the message lands a render later.
    rerender(make(2000), 1, "t1999")
    rerender(make(2001), 1, "t2000")
    await settle()
    expect(drawn()).toContain("t2000")
    // More rows arrive after the send without another user action.
    rerender(make(2050), 1, "t2000")
    await settle()
    expect(drawn()).toContain("t2049")
  })
})
