import { act, render, screen } from "@testing-library/react"
import { VirtuosoMockContext } from "react-virtuoso"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { ChatTurn } from "@/hooks/use-chat"
import { VirtualConversation, virtualChatEnabled } from "../../virtual-conversation"
import { revealThreadTurn } from "../thread/v5-thread-window"

const at = new Date("2026-12-02T10:00:00Z")
const make = (n: number): ChatTurn[] => Array.from({ length: n }, (_, i) => ({
  id: `t${i}`, role: i % 2 ? "assistant" : "user", timestamp: at,
  parts: [{ id: `p${i}`, type: "text", content: `Message ${i}`, timestamp: at }],
} as ChatTurn))

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 50)) })
const drawn = () => [...document.querySelectorAll("[data-turn-id]")].map((node) => node.getAttribute("data-turn-id"))

function mount(turns: ChatTurn[]) {
  const renderTurn = vi.fn((turn: ChatTurn) => <p data-turn-id={turn.id}>{turn.parts[0]?.content}</p>)
  const props = { sessionId: "s1", agentId: "a1", historyLoading: false, isStreaming: true, animateAfter: 0, onCopy: vi.fn(), onFileClick: vi.fn(), resolveAuthorName: () => null, renderTurn, header: <p data-testid="list-header">Started by the routine</p> }
  const tree = (list: ChatTurn[]) => (
    <VirtuosoMockContext.Provider value={{ viewportHeight: 800, itemHeight: 100 }}>
      <VirtualConversation {...props} turns={list} />
    </VirtuosoMockContext.Provider>
  )
  const view = render(tree(turns))
  return { renderTurn, rerender: (list: ChatTurn[]) => view.rerender(tree(list)) }
}

describe("V12 the virtual list is the v5 default", () => {
  const store = new Map<string, string>()
  beforeEach(() => {
    vi.mocked(window.localStorage.getItem).mockImplementation((key: string) => store.get(key) ?? null)
  })
  afterEach(() => { store.clear(); vi.mocked(window.localStorage.getItem).mockReset() })

  it("is on under v5 unless this browser turned it off, and stays off for the classic chat", () => {
    expect(virtualChatEnabled()).toBe(false)
    expect(virtualChatEnabled(true)).toBe(true)
    store.set("crewship.virtualChat", "0")
    expect(virtualChatEnabled(true)).toBe(false)
    store.set("crewship.virtualChat", "1")
    expect(virtualChatEnabled()).toBe(true)
    store.delete("crewship.virtualChat")
    expect(virtualChatEnabled(true)).toBe(true)
  })
})

describe("V12 a 2 000-message thread in the virtual list", () => {
  it("opens at the newest message, mounts only the rows around the viewport, and a streaming token re-renders only those", async () => {
    const turns = make(2000)
    const { renderTurn, rerender } = mount(turns)
    await settle()
    const rows = drawn()
    expect(rows).toContain("t1999")
    expect(rows).not.toContain("t0")
    expect(rows.length).toBeGreaterThan(0)
    expect(rows.length).toBeLessThan(40)

    renderTurn.mockClear()
    const started = performance.now()
    let list = turns
    for (let tick = 0; tick < 20; tick++) {
      const last = list[list.length - 1]
      list = [...list.slice(0, -1), { ...last, parts: [{ ...last.parts[0], content: `${last.parts[0].content} more` }] }]
      rerender(list)
    }
    // A generous ceiling: 20 ticks over 2 000 messages stay well under a second.
    expect(performance.now() - started).toBeLessThan(1000)
    await settle()
    // At most the mounted window per tick, never the whole history.
    expect(renderTurn.mock.calls.length).toBeLessThanOrEqual(21 * 40)
    expect(renderTurn.mock.calls.every(([turn]) => Number((turn as ChatTurn).id.slice(1)) >= 1950)).toBe(true)
  })

  it("search reaches a turn outside the window by scrolling the list to it", async () => {
    mount(make(2000))
    await settle()
    expect(drawn()).not.toContain("t15")
    act(() => revealThreadTurn("t15"))
    await settle()
    expect(drawn()).toContain("t15")
  })

  it("draws the header slot above the first turn", async () => {
    mount(make(3))
    await settle()
    expect(document.querySelector('[data-testid="list-header"]')).not.toBeNull()
  })
})

describe("V12 opening a chat", () => {
  it("goes to the end of a last reply longer than the view, not to its start", async () => {
    render(
      <VirtuosoMockContext.Provider value={{ viewportHeight: 400, itemHeight: 1500 }}>
        <VirtualConversation sessionId="s1" agentId="a1" historyLoading={false} isStreaming={false} animateAfter={0} onCopy={vi.fn()} onFileClick={vi.fn()} resolveAuthorName={() => null} turns={make(2)} renderTurn={(turn) => <p>{turn.id}</p>} renderJump={({ atBottom }) => <p>{atBottom ? "at the end" : "further up"}</p>} />
      </VirtuosoMockContext.Provider>,
    )
    // The list goes there a few frames after its rows are measured.
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 400)) })
    expect(screen.getByText(/at the end|further up/).textContent).toBe("at the end")
  })
})
