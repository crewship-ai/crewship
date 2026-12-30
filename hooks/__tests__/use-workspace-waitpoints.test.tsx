import { act, renderHook, waitFor } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import { apiFetch } from "@/lib/api-fetch"
import type { DecisionResult } from "@/lib/approval-outcome"
import { useWorkspaceWaitpoints } from "@/hooks/use-workspace-waitpoints"

vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn() }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))

const fetch = vi.mocked(apiFetch)
const reply = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
const waiting = [{ token: "tok", pipeline_run_id: "run-1", kind: "approval" }]

beforeEach(() => { fetch.mockReset() })

describe("useWorkspaceWaitpoints", () => {
  it.each([["500", {}, 500], ["a body without a list", {}, 200]])("keeps what waits for a decision on %s", async (_name, body, status) => {
    fetch.mockResolvedValueOnce(reply(waiting))
    const { result } = renderHook(() => useWorkspaceWaitpoints("ws"))
    await waitFor(() => expect(result.current.waitpoints).toHaveLength(1))

    fetch.mockResolvedValueOnce(reply(body, status))
    await act(async () => { await result.current.refresh() })
    expect(result.current.waitpoints).toHaveLength(1)
    expect(result.current.error).toBeTruthy()
  })

  it("a decision after a failed first read looks for the run again", async () => {
    fetch.mockResolvedValueOnce(reply({}, 500))
    const { result } = renderHook(() => useWorkspaceWaitpoints("ws"))
    await waitFor(() => expect(result.current.error).toBe("500"))

    fetch.mockResolvedValueOnce(reply(waiting)).mockResolvedValueOnce(reply({})).mockResolvedValueOnce(reply([]))
    let sent: unknown = false
    await act(async () => { sent = await result.current.decide("run-1", true) })
    expect(sent).toBe(true)
    expect(fetch.mock.calls[2][0]).toBe("/api/v1/workspaces/ws/pipelines/waitpoints/tok/approve")
  })

  it("does not show one workspace's list in another", async () => {
    fetch.mockResolvedValueOnce(reply(waiting)).mockResolvedValueOnce(reply({}, 500))
    const { result, rerender } = renderHook(({ ws }) => useWorkspaceWaitpoints(ws), { initialProps: { ws: "a" } })
    await waitFor(() => expect(result.current.waitpoints).toHaveLength(1))
    rerender({ ws: "b" })
    await waitFor(() => expect(result.current.error).toBe("500"))
    expect(result.current.waitpoints).toEqual([])
  })

  it.each([401, 403, 404])("drops the list and its tokens on %i", async (status) => {
    fetch.mockResolvedValueOnce(reply(waiting))
    const { result } = renderHook(() => useWorkspaceWaitpoints("ws"))
    await waitFor(() => expect(result.current.waitpoints).toHaveLength(1))
    fetch.mockImplementation(async () => reply({}, status))
    await act(async () => { await result.current.refresh() })
    expect(result.current).toMatchObject({ waitpoints: [], error: String(status) })
    await act(async () => { expect(await result.current.decide("run-1", true)).toBe(false) })
    expect(fetch.mock.calls.some(([, init]) => init?.method === "POST")).toBe(false)
  })

  it("a decision that finishes after a switch does not bring the old list back", async () => {
    let decided!: (r: Response) => void
    const other = [{ token: "b", pipeline_run_id: "run-b", kind: "approval" }]
    fetch.mockImplementation((url, init) => init?.method === "POST"
      ? new Promise<Response>((resolve) => { decided = resolve })
      : Promise.resolve(reply(String(url).includes("/a/") ? waiting : other)))
    const { result, rerender } = renderHook(({ ws }) => useWorkspaceWaitpoints(ws), { initialProps: { ws: "a" } })
    await waitFor(() => expect(result.current.waitpoints).toHaveLength(1))
    let sent!: Promise<DecisionResult>
    act(() => { sent = result.current.decide("run-1", true) })
    rerender({ ws: "b" })
    await waitFor(() => expect(result.current.waitpoints).toEqual(other))
    await act(async () => { decided(reply({})); expect(await sent).toBe(true) })
    expect(result.current.waitpoints).toEqual(other)
  })

  it("a decision does not act on a read that was overtaken", async () => {
    fetch.mockResolvedValueOnce(reply({}, 500))
    const { result, rerender } = renderHook(({ ws }) => useWorkspaceWaitpoints(ws), { initialProps: { ws: "a" } })
    await waitFor(() => expect(result.current.error).toBe("500"))
    const answers: ((r: Response) => void)[] = []
    fetch.mockImplementation((_url, init) => init?.method === "POST" ? Promise.resolve(reply({})) : new Promise<Response>((resolve) => { answers.push(resolve) }))

    // By a newer read of the same workspace: its answer decides.
    let sent!: Promise<DecisionResult>
    act(() => { sent = result.current.decide("run-1", true) })
    act(() => { void result.current.refresh() })
    await act(async () => { answers[0](reply(waiting)); answers[1](reply([])); expect(await sent).toBe(false) })
    // By a switch of workspace.
    act(() => { sent = result.current.decide("run-1", true) })
    rerender({ ws: "b" })
    await act(async () => { answers[2](reply(waiting)); expect(await sent).toBe(false) })
    expect(fetch.mock.calls.some(([, init]) => init?.method === "POST")).toBe(false)
  })
})

describe("a decision says whether the queue is paused", () => {
  it.each([[{ queue_paused: true }, { queuePaused: true }], [{ queue_paused: false }, { queuePaused: false }], [{}, true]])("%o", async (body, want) => {
    fetch.mockResolvedValueOnce(reply(waiting)).mockResolvedValueOnce(reply(body)).mockResolvedValue(reply([]))
    const { result } = renderHook(() => useWorkspaceWaitpoints("ws"))
    await waitFor(() => expect(result.current.waitpoints).toHaveLength(1))
    await act(async () => { expect(await result.current.decide("run-1", true)).toEqual(want) })
  })
})
