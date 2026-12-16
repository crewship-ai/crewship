import { describe, expect, it, vi, beforeEach } from "vitest"
import { renderHook } from "@testing-library/react"

// Harbor 4, badges match: the sidebar row, the phone tab dot and the More tile
// show the top-bar bell's number — read from the same active list with the
// same rule (inboxBadge), not the server's raw unread count.

const ctx = vi.hoisted(() => ({
  items: [] as unknown[],
  calls: [] as unknown[][],
  badge: { count: 0, tone: "active" as string },
  server: {} as { decisionCount?: number; unreadCount?: number },
  badgeArgs: [] as unknown[][],
}))

vi.mock("@/hooks/use-inbox", () => ({
  useInbox: (...args: unknown[]) => { ctx.calls.push(args); return { items: ctx.items, ...ctx.server } },
}))
vi.mock("@/components/features/inbox/inbox-bell-new", () => ({
  inboxBadge: (...args: unknown[]) => { ctx.badgeArgs.push(args); return { ...ctx.badge, seen: (args[0] as unknown[]).length } },
}))

import { useInboxBadge } from "../use-inbox-badge"

beforeEach(() => { ctx.items = []; ctx.calls = []; ctx.badge = { count: 0, tone: "active" }; ctx.server = {}; ctx.badgeArgs = [] })

describe("useInboxBadge", () => {
  it("reads the bell's active list for the workspace", () => {
    renderHook(() => useInboxBadge("ws-1"))
    // Polling stays on: the badge must move even after the WebSocket gave up.
    expect(ctx.calls[0]).toEqual(["ws-1", "active", { poll: true }])
  })

  it("counts from the server's decision and unread numbers, not the first page", () => {
    ctx.server = { decisionCount: 140, unreadCount: 300 }
    renderHook(() => useInboxBadge("ws-1"))
    expect(ctx.badgeArgs[0][1]).toEqual({ decisionCount: 140, unreadCount: 300 })
  })

  it("says decisions when someone is waiting, the bell's urgent tone", () => {
    ctx.badge = { count: 2, tone: "urgent" }
    const { result } = renderHook(() => useInboxBadge("ws-1"))
    expect(result.current).toMatchObject({ count: 2, tone: "urgent", label: "2 awaiting a decision" })
  })

  it("says unread otherwise", () => {
    ctx.badge = { count: 5, tone: "active" }
    const { result } = renderHook(() => useInboxBadge("ws-1"))
    expect(result.current.label).toBe("5 unread")
  })

  it("counts nothing without a workspace (a restricted session)", () => {
    ctx.items = [{ id: "x" }]
    ctx.badge = { count: 0, tone: "active" }
    const { result } = renderHook(() => useInboxBadge(null))
    expect(result.current.count).toBe(0)
  })
})
