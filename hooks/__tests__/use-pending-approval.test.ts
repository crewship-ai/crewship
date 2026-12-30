import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"

// Capture the latest realtime callback per event so tests can fire it.
const realtimeCallbacks: Record<string, (event: unknown) => void> = {}

vi.mock("@/hooks/use-realtime", () => ({
  useRealtimeEvent: vi.fn((eventType: string, cb: (event: unknown) => void) => {
    realtimeCallbacks[eventType] = cb
  }),
}))

import { renderHook, act } from "@testing-library/react"
import { usePendingApproval } from "@/hooks/use-pending-approval"
import type { DecisionResult } from "@/lib/approval-outcome"

async function flushAsync() {
  for (let i = 0; i < 6; i++) await Promise.resolve()
}

const RUN = "run_abc123"
const wp = (over: Record<string, unknown> = {}) => ({
  token: "tok_1",
  pipeline_run_id: RUN,
  step_id: "approve",
  kind: "approval",
  prompt: "Restart the auth-svc pods in production",
  timeout_at: "2026-06-30T13:15:10.000Z",
  created_at: "2026-06-29T13:15:10.000Z",
  ...over,
})

describe("usePendingApproval", () => {
  let mockFetch: ReturnType<typeof vi.fn>

  beforeEach(() => {
    mockFetch = vi.fn()
    vi.stubGlobal("fetch", mockFetch)
    for (const k of Object.keys(realtimeCallbacks)) delete realtimeCallbacks[k]
  })
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it.each([[{ queue_paused: true }, { queuePaused: true }], [{ queue_paused: false }, { queuePaused: false }], [{}, true]])("a decision answered with %o returns %o", async (body, want) => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [wp()] })
    const { result } = renderHook(() => usePendingApproval("ws-1", RUN))
    await act(async () => { await flushAsync() })
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => body })
    await act(async () => { expect(await result.current.decide(true)).toEqual(want) })
  })

  it("T2 sends a flat typed decision with false and zero", async () => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [wp()] })
    const { result } = renderHook(() => usePendingApproval("ws-1", RUN))
    await act(async () => {
      await flushAsync()
    })
    mockFetch.mockResolvedValueOnce({ ok: true })
    await act(async () => {
      expect(
        await result.current.decide(true, "", {
          action_id: "go",
          data: { count: 0, enabled: false },
        }),
      ).toBe(true)
    })
    expect(mockFetch).toHaveBeenLastCalledWith(
      "/api/v1/workspaces/ws-1/pipelines/waitpoints/tok_1/approve",
      expect.objectContaining({
        body: '{"approved":true,"comment":"","action_id":"go","data":{"count":0,"enabled":false}}',
      }),
    )
  })

  it("does not fetch when workspace or run is missing", async () => {
    const { result } = renderHook(() => usePendingApproval(null, RUN))
    await act(async () => {
      await flushAsync()
    })
    expect(result.current.waitpoint).toBeNull()
    expect(mockFetch).not.toHaveBeenCalled()

    const { result: r2 } = renderHook(() => usePendingApproval("ws-1", null))
    await act(async () => {
      await flushAsync()
    })
    expect(r2.current.waitpoint).toBeNull()
  })

  it("resolves the approval waitpoint for THIS run only", async () => {
    mockFetch.mockResolvedValueOnce({
      ok: true,
      json: async () => [wp({ token: "other", pipeline_run_id: "run_zzz" }), wp()],
    })
    const { result } = renderHook(() => usePendingApproval("ws-1", RUN))
    await act(async () => {
      await flushAsync()
    })

    expect(mockFetch).toHaveBeenCalledWith(
      "/api/v1/workspaces/ws-1/pipelines/waitpoints",
      expect.objectContaining({ credentials: "include" }),
    )
    expect(result.current.waitpoint?.token).toBe("tok_1")
    expect(result.current.waitpoint?.pipeline_run_id).toBe(RUN)
  })

  it("ignores non-approval kinds and other runs", async () => {
    mockFetch.mockResolvedValueOnce({
      ok: true,
      json: async () => [wp({ kind: "event" }), wp({ pipeline_run_id: "run_other" })],
    })
    const { result } = renderHook(() => usePendingApproval("ws-1", RUN))
    await act(async () => {
      await flushAsync()
    })
    expect(result.current.waitpoint).toBeNull()
  })

  it("surfaces a 503 as a retryable error, not silent 'nothing pending'", async () => {
    // apiFetch synthesizes a 503 on a transient session-refresh failure; the
    // list endpoint never signals empty state that way. Hiding a real pending
    // approval behind an auth blip would be worse than a retryable error.
    mockFetch.mockResolvedValueOnce({ ok: false, status: 503, json: async () => ({}) })
    const { result } = renderHook(() => usePendingApproval("ws-1", RUN))
    await act(async () => {
      await flushAsync()
    })
    expect(result.current.waitpoint).toBeNull()
    expect(result.current.error).toContain("503")
  })

  it("clears the prior run's waitpoint immediately when the tracked run changes", async () => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [wp()] })
    const { result, rerender } = renderHook(
      ({ run }: { run: string }) => usePendingApproval("ws-1", run),
      { initialProps: { run: RUN } },
    )
    await act(async () => {
      await flushAsync()
    })
    expect(result.current.waitpoint?.token).toBe("tok_1")

    // Switch to run B whose fetch is still in flight: the stale A waitpoint must
    // be dropped right away rather than lingering until B resolves.
    let resolveB: (v: unknown) => void = () => {}
    mockFetch.mockReturnValueOnce(
      new Promise((r) => {
        resolveB = r
      }),
    )
    await act(async () => {
      rerender({ run: "run_b" })
    })
    expect(result.current.waitpoint).toBeNull()

    // And A's response, if it ever lands late, is ignored (reqId moved on).
    resolveB({ ok: true, json: async () => [] })
    await act(async () => {
      await flushAsync()
    })
    expect(result.current.waitpoint).toBeNull()
  })

  it("decide() POSTs to the approve endpoint and clears the banner", async () => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [wp()] })
    const { result } = renderHook(() => usePendingApproval("ws-1", RUN))
    await act(async () => {
      await flushAsync()
    })
    expect(result.current.waitpoint?.token).toBe("tok_1")

    mockFetch.mockResolvedValueOnce({ ok: true, text: async () => "" })
    let ok: DecisionResult = false
    await act(async () => {
      ok = await result.current.decide(true, "LGTM")
      await flushAsync()
    })
    expect(ok).toBe(true)
    expect(mockFetch).toHaveBeenLastCalledWith(
      "/api/v1/workspaces/ws-1/pipelines/waitpoints/tok_1/approve",
      expect.objectContaining({
        method: "POST",
        body: JSON.stringify({ approved: true, comment: "LGTM" }),
      }),
    )
    expect(result.current.waitpoint).toBeNull()
  })

  it("re-fetches on the pipeline.waitpoint.created realtime event", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [] })
    renderHook(() => usePendingApproval("ws-1", RUN))
    await act(async () => {
      await flushAsync()
    })
    expect(mockFetch).toHaveBeenCalledTimes(1)

    await act(async () => {
      realtimeCallbacks["pipeline.waitpoint.created"]?.({})
      await flushAsync()
    })
    expect(mockFetch).toHaveBeenCalledTimes(2)
    expect(realtimeCallbacks["inbox.updated"]).toBeTypeOf("function")
  })

  it("sends one decision on a double click and ignores its late completion after navigation", async () => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [wp()] })
    const { result, rerender } = renderHook(({ run }) => usePendingApproval("ws-1", run), {
      initialProps: { run: RUN },
    })
    await act(flushAsync)
    let finish!: (value: unknown) => void
    mockFetch.mockReturnValueOnce(
      new Promise((resolve) => {
        finish = resolve
      }),
    )
    let decision!: Promise<DecisionResult>
    await act(async () => {
      decision = result.current.decide(true)
      expect(await result.current.decide(false)).toBe(false)
    })
    expect(mockFetch).toHaveBeenCalledTimes(2)
    mockFetch.mockResolvedValueOnce({
      ok: true,
      json: async () => [wp({ token: "tok_b", pipeline_run_id: "run_b" })],
    })
    await act(async () => {
      rerender({ run: "run_b" })
      await flushAsync()
    })
    expect(result.current.waitpoint?.token).toBe("tok_b")
    await act(async () => {
      finish({ ok: true })
      expect(await decision).toBe(true)
    })
    expect(result.current.waitpoint?.token).toBe("tok_b")
    expect(result.current.deciding).toBe(false)
  })

  it("does not restore an accepted decision from an older list response", async () => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [wp()] })
    const { result } = renderHook(() => usePendingApproval("ws-1", RUN))
    await act(flushAsync)
    let finishList!: (value: unknown) => void
    mockFetch.mockReturnValueOnce(
      new Promise((resolve) => {
        finishList = resolve
      }),
    )
    let pendingList!: Promise<void>
    act(() => {
      pendingList = result.current.refresh()
    })
    mockFetch.mockResolvedValueOnce({ ok: true })
    await act(async () => {
      expect(await result.current.decide(true)).toBe(true)
    })
    await act(async () => {
      finishList({ ok: true, json: async () => [wp()] })
      await pendingList
    })
    expect(result.current.waitpoint).toBeNull()
    expect(result.current.loading).toBe(false)
  })
})
