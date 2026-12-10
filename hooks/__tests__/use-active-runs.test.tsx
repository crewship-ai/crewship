import { describe, it, expect, vi, beforeEach } from "vitest"
import { renderHook, waitFor } from "@testing-library/react"
import { apiFetch } from "@/lib/api-fetch"
import { useActiveRuns } from "@/hooks/use-active-runs"

// Agent (chat) runs must not link to /activity?run=<id>: an agent run id has no
// pipeline trace, so that 404s ("Trace unavailable"). They deep-link to the
// agent's chat instead (#846). Routine runs come from useActiveRoutineRuns;
// activity-bell-feeds.test.tsx covers both feeds together.

vi.mock("@/lib/api-fetch", () => ({
  apiFetch: vi.fn(),
}))

// useActiveRuns subscribes to WS events; stub the realtime layer so the hook
// mounts without a websocket provider.
vi.mock("@/hooks/use-realtime", () => ({
  useRealtimeEvent: () => {},
}))

function okJSON(body: unknown): Response {
  return {
    ok: true,
    status: 200,
    text: async () => JSON.stringify(body),
    json: async () => body,
  } as unknown as Response
}

function mockRuns(rows: unknown[]) {
  vi.mocked(apiFetch).mockImplementation(() => Promise.resolve(okJSON({ data: rows })))
}

describe("useActiveRuns", () => {
  beforeEach(() => {
    vi.mocked(apiFetch).mockReset()
  })

  it("routes agent runs to the agent chat, not the pipeline trace", async () => {
    mockRuns([{ id: "a1", status: "RUNNING", agent_name: "Casey", agent_slug: "casey" }])
    const { result } = renderHook(() => useActiveRuns("ws-1"))

    await waitFor(() => expect(result.current.runs.length).toBe(1))
    const agent = result.current.runs.find((r) => r.kind === "agent")
    expect(agent).toBeDefined()
    expect(agent!.href).toBe("/chat/casey")
  })

  it("asks only for the running-agents view, once per refresh", async () => {
    mockRuns([{ id: "a1", status: "RUNNING", agent_slug: "casey" }])
    const { result } = renderHook(() => useActiveRuns("ws-1"))

    await waitFor(() => expect(result.current.runs.length).toBe(1))
    expect(vi.mocked(apiFetch).mock.calls.map(([url]) => url)).toEqual([
      "/api/v1/runs?workspace_id=ws-1&view=running_agents&limit=50",
    ])
  })

  it("never turns a routine run into an agent row", async () => {
    mockRuns([
      { id: "r1", kind: "pipeline", status: "RUNNING", pipeline_slug: "digest" },
      { id: "a1", kind: "agent", status: "RUNNING", agent_slug: "casey" },
    ])
    const { result } = renderHook(() => useActiveRuns("ws-1"))

    await waitFor(() => expect(result.current.runs.map((r) => r.id)).toEqual(["a1"]))
  })

  it("shows nothing live when the request fails", async () => {
    vi.mocked(apiFetch).mockRejectedValue(new Error("offline"))
    const { result } = renderHook(() => useActiveRuns("ws-1"))

    await waitFor(() => expect(apiFetch).toHaveBeenCalled())
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.runs).toEqual([])
  })

  it("encodes agent slugs that need escaping", async () => {
    mockRuns([{ id: "a2", status: "RUNNING", agent_name: "Doc Grabber", agent_slug: "sběrač dokladů" }])
    const { result } = renderHook(() => useActiveRuns("ws-1"))

    await waitFor(() => expect(result.current.runs.length).toBe(1))
    const agent = result.current.runs.find((r) => r.kind === "agent")
    expect(agent!.href).toBe(`/chat/${encodeURIComponent("sběrač dokladů")}`)
  })

  it("falls back to the /chat index when an agent run has no slug", async () => {
    mockRuns([{ id: "a3", status: "RUNNING", agent_name: "Nameless" }])
    const { result } = renderHook(() => useActiveRuns("ws-1"))

    await waitFor(() => expect(result.current.runs.length).toBe(1))
    const agent = result.current.runs.find((r) => r.kind === "agent")
    // Never /activity?run=<id> — that 404s for agent ids.
    //
    // This used to be /crews, because a bare /chat had no page in the static
    // export and would itself have 404'd. app/(dashboard)/chat/page.tsx now
    // exists, so the slug-less case lands one level up from where it was
    // headed — the conversation index — instead of sideways onto the agent
    // roster. Same click count to the thread, and it is the same surface.
    expect(agent!.href).toBe("/chat")
  })
})
