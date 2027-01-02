import { describe, it, expect, vi, beforeEach } from "vitest"
import { renderHook, waitFor } from "@testing-library/react"

// A roster read that never reached the server (Chromium's ERR_NETWORK_CHANGED,
// a Wi-Fi or VPN switch) left the chat page on "Agents could not be loaded"
// with an empty roster, so a deep link to a session never opened. It is now
// retried a few times; an HTTP answer is still reported at once.

const apiFetchMock = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => apiFetchMock(...args) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-1", loading: false, workspaces: [] }) }))

import { useChatTreeData, ROSTER_NETWORK_RETRIES } from "../chat-tree-data"

const agents = [{ id: "agent-1", name: "Sam", slug: "sam", status: "IDLE" }]
const rosterCalls = () => apiFetchMock.mock.calls.filter(([url]) => String(url).startsWith("/api/v1/agents?")).length

function answer(roster: (call: number) => Response | Error) {
  let n = 0
  apiFetchMock.mockImplementation(async (input: unknown) => {
    const url = String(input)
    if (url.startsWith("/api/v1/agents?")) {
      const result = roster(n++)
      if (result instanceof Error) throw result
      return result
    }
    return Response.json([])
  })
}

describe("useChatTreeData · roster read that never reached the server", () => {
  beforeEach(() => apiFetchMock.mockReset())

  it("retries a network failure and loads the roster without showing an error", async () => {
    answer(call => call === 0 ? new TypeError("Failed to fetch") : Response.json(agents))
    const { result } = renderHook(() => useChatTreeData())
    await waitFor(() => expect(result.current.agents?.map(a => a.slug)).toEqual(["sam"]), { timeout: 3000 })
    expect(result.current.error).toBeNull()
    expect(rosterCalls()).toBe(2)
  })

  it("reports an HTTP failure at once, without retrying", async () => {
    answer(() => new Response("{}", { status: 500 }))
    const { result } = renderHook(() => useChatTreeData())
    await waitFor(() => expect(result.current.error).toBe("HTTP 500"))
    await new Promise(r => setTimeout(r, 600))
    expect(rosterCalls()).toBe(1)
  })

  it("says the agents could not be loaded once the retries are spent", async () => {
    answer(() => new TypeError("Failed to fetch"))
    const { result } = renderHook(() => useChatTreeData())
    await waitFor(() => expect(result.current.error).toBe("Failed to fetch"), { timeout: 6000 })
    expect(rosterCalls()).toBe(ROSTER_NETWORK_RETRIES + 1)
    expect(result.current.agents).toEqual([])
  }, 10_000)
})
