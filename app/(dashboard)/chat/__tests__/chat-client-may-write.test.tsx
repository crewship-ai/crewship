import { describe, it, expect, vi, beforeEach } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"

// A manager may read a colleague's chat and not write in it. Opened by a link, the
// chat's row may be missing from the loaded list; the panel must not take that for
// a right to write.

let searchParams = new URLSearchParams()
vi.mock("next/navigation", () => ({ useSearchParams: () => searchParams }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-1", loading: false }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))
vi.mock("@/lib/telemetry", () => ({ emitChatEvent: vi.fn() }))
vi.mock("@/components/features/chat/v5/list/v5-conversation-list", () => ({
  V5ConversationList: ({ onScopeChange }: { onScopeChange: (s: string) => void }) => (
    <button data-testid="scope-routine" onClick={() => onScopeChange("routine")} />
  ),
}))
const seen: string[] = []
vi.mock("@/components/features/chat/chat-panel", () => ({
  ChatPanel: ({ mayWrite, onRetryMayWrite, onNewConversation, sessionId }: {
    mayWrite?: string; onRetryMayWrite?: () => void; onNewConversation?: () => void; sessionId: string
  }) => {
    seen.push(String(mayWrite))
    return <div data-testid="chat-panel" data-may-write={String(mayWrite)} data-session={sessionId}>
      <button onClick={onRetryMayWrite}>Retry</button>
      <button onClick={onNewConversation}>New session</button>
    </div>
  },
}))
const apiFetchMock = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => apiFetchMock(...args) }))

import { ChatClient } from "../chat-client"

const reply = (body: unknown, status = 200) => ({ ok: status < 400, status, headers: new Headers(), json: async () => body }) as Response
const row = (id: string, extra: object = {}) => ({ id, title: id, status: "ACTIVE", message_count: 2, kind: "direct", origin: "UI", mode: "CHAT",
  started_at: "2026-08-30T09:00:00Z", last_activity_at: "2026-08-30T09:00:00Z", ...extra })

let listed: object[] = []
let one: () => Response | Promise<Response>
const open = (session: string) => {
  Object.defineProperty(window, "location", { configurable: true, value: { pathname: "/chat/casey", search: `?session=${session}`, href: `http://localhost/chat/casey?session=${session}` } })
  searchParams = new URLSearchParams({ session })
  render(<ChatClient />)
}
const right = () => screen.getByTestId("chat-panel").getAttribute("data-may-write")
const asked = () => apiFetchMock.mock.calls.filter((c) => String(c[0]).includes("chat_id=")).length

describe("<ChatClient> — the right to write is known before a message field is shown", () => {
  beforeEach(() => {
    seen.length = 0
    listed = [row("mine", { caller_can_write: true })]
    one = () => reply([])
    window.history.replaceState = vi.fn()
    window.history.pushState = vi.fn()
    apiFetchMock.mockReset()
    apiFetchMock.mockImplementation(async (url: string) => {
      if (/\/api\/v1\/agents\?/.test(url)) return reply([{ id: "a-casey", name: "Casey", slug: "casey", status: "IDLE", crew_id: "c1" }])
      if (url.includes("chat_id=")) return one()
      if (/\/chats\?/.test(url)) return reply(/kind=routine/.test(url) ? [] : listed)
      return reply({})
    })
  })

  it("waits for a linked chat that is not in the list, and never offers to write in it", async () => {
    let answer!: (r: Response) => void
    one = () => new Promise((resolve) => { answer = resolve })
    open("theirs")
    await waitFor(() => expect(asked()).toBe(1))
    expect(right()).toBe("checking")
    await act(async () => answer(reply([row("theirs", { caller_can_write: false })])))
    expect(right()).toBe("no")
    expect(seen).not.toContain("yes")
  })

  it("offers to write in the person's own older chat once the server said so", async () => {
    one = () => reply([row("older", { caller_can_write: true })])
    open("older")
    await waitFor(() => expect(right()).toBe("yes"))
  })

  it("says when the check failed and asks again on Retry", async () => {
    one = () => reply({ error: "no" }, 500)
    open("theirs")
    await waitFor(() => expect(right()).toBe("failed"))
    one = () => reply([row("theirs", { caller_can_write: false })])
    fireEvent.click(screen.getByText("Retry"))
    await waitFor(() => expect(right()).toBe("no"))
    expect(asked()).toBe(2)
  })

  it("keeps the answer when the list moves to another kind of chats", async () => {
    listed = [row("theirs", { caller_can_write: false })]
    open("theirs")
    await waitFor(() => expect(right()).toBe("no"))
    seen.length = 0
    fireEvent.click(screen.getByTestId("scope-routine"))
    await waitFor(() => expect(apiFetchMock.mock.calls.some((c) => /kind=routine/.test(String(c[0])))).toBe(true))
    await act(async () => { await new Promise((r) => setTimeout(r, 30)) })
    expect(new Set(seen)).toEqual(new Set(["no"]))
  })

  it("does not ask about a listed chat of an older server, nor about a new one", async () => {
    listed = [row("mine")]
    open("mine")
    await waitFor(() => expect(right()).toBe("yes"))
    fireEvent.click(screen.getByText("New session"))
    await waitFor(() => expect(screen.getByTestId("chat-panel").getAttribute("data-session")).not.toBe("mine"))
    expect(right()).toBe("yes")
    expect(asked()).toBe(0)
  })
})
