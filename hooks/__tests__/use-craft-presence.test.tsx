// Word and Sheet presence: who is here, who edits and which version is current,
// until the server refuses.
import { act, cleanup, render, renderHook, screen, waitFor } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { DocsPresence } from "@/components/features/artifacts-library/kinds/docs/docs-presence"
import { presenceVersions, useCraftPresence } from "../use-craft-presence"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: request, broadcastSessionExpired: vi.fn() }))
afterEach(() => { cleanup(); request.mockReset() })

const reply = (status: number, body: unknown = {}) => ({ ok: status < 400, status, json: async () => body })
const jana = { client: "tab-jana-0001", user_id: "jana", name: "Jana Nova", color: 1, tabs: 1, kind: "human", editing: false }
const agent = { client: "agent", user_id: "agent:riley", name: "Riley", color: 2, tabs: 1, kind: "agent", editing: true }
const open = () => renderHook(() => useCraftPresence({ workspaceId: "w", pageId: "p", enabled: true }))

it("lists people and the agent that edits, and follows the version", async () => {
  let version = "1"
  request.mockImplementation(async () => reply(200, { peers: [jana, agent], color: 0, editing: false, version, interval_ms: 500 }))
  const hook = open()
  await waitFor(() => expect(hook.result.current.peers).toHaveLength(2))
  expect(hook.result.current.peers[1]).toMatchObject({ kind: "agent", editing: true })
  expect(hook.result.current.revision).toBe("1/")
  version = "2"
  await waitFor(() => expect(hook.result.current.revision).toBe("2/"), { timeout: 3000 })
  render(<DocsPresence peers={hook.result.current.peers} />)
  expect(screen.getAllByRole("listitem").map(item => item.getAttribute("aria-label"))).toEqual(["Riley · editing", "Jana Nova"])
  hook.unmount()
  await waitFor(() => expect(request.mock.calls.some(([, init]) => JSON.parse(String((init as RequestInit).body)).leave === true)).toBe(true))
})

it.each([401, 403, 404])("clears everybody, asks for a new read and stops when access ends (%i)", async status => {
  let refuse = false
  request.mockImplementation(async () => refuse ? reply(status) : reply(200, { peers: [jana], version: "1", interval_ms: 500 }))
  const hook = open()
  await waitFor(() => expect(hook.result.current.peers).toHaveLength(1))
  refuse = true
  await waitFor(() => expect(hook.result.current).toEqual({ peers: [], revision: "refused" }), { timeout: 3000 })
  const sent = request.mock.calls.length
  await new Promise(resolve => setTimeout(resolve, 800))
  expect(request.mock.calls.length).toBe(sent)
})

it("keeps asking after 503 with a growing pause and recovers by itself", async () => {
  vi.useFakeTimers()
  try {
    let down = false
    request.mockImplementation(async () => down ? reply(503) : reply(200, { peers: [jana], version: "1", interval_ms: 500 }))
    const hook = open()
    const pass = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    await pass(0)
    expect(hook.result.current.peers).toHaveLength(1)
    down = true
    await pass(500)
    // Nobody is listed, but it is not a lost access: the document is not read again.
    expect(hook.result.current).toEqual({ peers: [], revision: "1/" })
    let sent = request.mock.calls.length
    await pass(999)
    expect(request.mock.calls.length).toBe(sent)
    await pass(1)
    expect(request.mock.calls.length).toBe(++sent)
    await pass(1999)
    expect(request.mock.calls.length).toBe(sent)
    await pass(1)
    expect(request.mock.calls.length).toBe(++sent)
    down = false
    await pass(4000)
    expect(hook.result.current.peers).toHaveLength(1)
    // Back to the ordinary interval.
    sent = request.mock.calls.length
    await pass(500)
    expect(request.mock.calls.length).toBe(sent + 1)
  } finally { vi.useRealTimers() }
})

it.each([
  ["500", () => reply(500)],
  ["429", () => reply(429)],
  ["no connection", () => { throw new TypeError("offline") }],
])("lists nobody past the TTL without an answer, and recovers (%s)", async (_name, failure) => {
  vi.useFakeTimers()
  try {
    let down = false
    request.mockImplementation(async () => down ? failure() : reply(200, { peers: [jana, agent], version: "1", interval_ms: 500, ttl_ms: 6000 }))
    const hook = open()
    const pass = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    await pass(0)
    down = true
    await pass(5999)
    expect(hook.result.current.peers).toHaveLength(2)
    await pass(1)
    // Nobody is said to be here or editing, and the document is not read again.
    expect(hook.result.current).toEqual({ peers: [], revision: "1/" })
    down = false
    await pass(60_000)
    expect(hook.result.current.peers).toHaveLength(2)
  } finally { vi.useRealTimers() }
})

it("names the latest and the shared version only once the server named the latest", () => {
  expect(presenceVersions("5/2")).toEqual({ latest: 5, shared: 2 })
  expect(presenceVersions("5/")).toEqual({ latest: 5, shared: 0 })
  for (const none of ["", "/2", "refused"]) expect(presenceVersions(none)).toBeNull()
})
