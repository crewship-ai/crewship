import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"

import { useAccessModeWatcher } from "@/hooks/use-access-mode"
import { _resetWorkspaceStoreForTests, bindWorkspaceSession, refreshWorkspaceSettings, useWorkspace } from "@/hooks/use-workspace"
import { apiFetch } from "@/lib/api-fetch"
import { WorkspaceUnavailableError } from "@/lib/workspace-availability"

const LIST = [{ id: "ws-a", name: "Acme", slug: "acme", currentUserRole: "OWNER" }]
/** What can come in place of the list with status 200. */
const NONSENSE: Array<[string, string]> = [
  ["a proxy's HTML page", "<!doctype html><title>Sign in</title>"],
  ["an empty body", ""],
  ["an object", "{}"],
  ["null", "null"],
]

describe("a workspace list that is not a list", () => {
  let answer: string
  let status: number
  let retryAfter: string | undefined
  let reads: number

  beforeEach(() => {
    vi.useFakeTimers()
    reads = 0
    status = 200
    retryAfter = undefined
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url !== "/api/v1/workspaces") return new Response("{}")
      reads++
      return new Response(answer, { status, headers: retryAfter ? { "Retry-After": retryAfter } : {} })
    }))
    vi.spyOn(window.localStorage, "getItem").mockReturnValue(null)
    _resetWorkspaceStoreForTests()
  })
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  const open = async () => {
    const { result, unmount } = renderHook(() => { useAccessModeWatcher(); return useWorkspace() })
    await act(async () => { await vi.advanceTimersByTimeAsync(0) })
    return { result, unmount }
  }
  /** Until the list is read once more, with nobody doing anything. */
  const waitForNextRead = async () => {
    const before = reads
    let waited = 0
    while (reads === before) {
      if (waited > 10 * 60_000) throw new Error("the list is never read again")
      await act(async () => { await vi.advanceTimersByTimeAsync(1_000) })
      waited += 1_000
    }
    return waited
  }
  const work = () => apiFetch("/api/v1/pages?workspace_id=ws-a")

  it.each(NONSENSE)("recovers by itself when the page opens with %s", async (_name, body) => {
    answer = body
    const { result } = await open()
    expect(result.current.error).toBe(true)
    await expect(work()).rejects.toBeInstanceOf(WorkspaceUnavailableError)

    answer = JSON.stringify(LIST)
    expect(await waitForNextRead()).toBeLessThanOrEqual(3_000)
    expect(result.current).toMatchObject({ error: false, workspaceId: "ws-a", workspaceUnavailable: false })
    expect((await work()).status).toBe(200)
  })

  it.each(NONSENSE)("keeps working when a later read answers with %s", async (_name, body) => {
    answer = JSON.stringify(LIST)
    const { result } = await open()
    answer = body
    await waitForNextRead()
    expect(result.current).toMatchObject({ error: false, workspaceId: "ws-a", workspaceUnavailable: false })
    expect((await work()).status).toBe(200)
  })

  /** Reads made while this much time passes. */
  const readsIn = async (ms: number) => {
    const before = reads
    await act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    return reads - before
  }

  it("asks three times early, then once a minute", async () => {
    vi.spyOn(Math, "random").mockReturnValue(0)
    answer = "{}"
    await open()
    expect(await readsIn(1_999)).toBe(0)
    expect(await readsIn(1)).toBe(1)
    expect(await readsIn(5_000)).toBe(1)
    expect(await readsIn(15_000)).toBe(1)
    expect(await readsIn(37_999)).toBe(0)
    expect(await readsIn(1)).toBe(1)
    expect(await readsIn(59_999)).toBe(0)
    expect(await readsIn(1)).toBe(1)
  })

  it("asks early again when the server is only starting", async () => {
    answer = ""
    status = 503
    const { result } = await open()
    answer = JSON.stringify(LIST)
    status = 200
    expect(await waitForNextRead()).toBeLessThanOrEqual(3_000)
    expect(result.current.workspaceId).toBe("ws-a")
  })

  it.each([
    ["seconds", () => "20"],
    ["a date", () => new Date(Date.now() + 20_000).toUTCString()],
  ])("never asks sooner than the server wants, given as %s", async (_name, value) => {
    vi.setSystemTime(new Date("2026-12-27T00:00:00Z"))
    answer = ""
    status = 503
    retryAfter = value()
    await open()
    expect(await readsIn(19_999)).toBe(0)
    expect(await readsIn(501)).toBe(1)
  })

  it("asks as usual when Retry-After makes no sense", async () => {
    vi.spyOn(Math, "random").mockReturnValue(0)
    answer = ""
    status = 429
    retryAfter = "soon"
    await open()
    expect(await readsIn(2_000)).toBe(1)
  })

  /** The person comes back to the tab. */
  const comeBack = () => act(async () => { document.dispatchEvent(new Event("visibilitychange")); await vi.advanceTimersByTimeAsync(0) })
  const wait = (seconds: number, code = 429) => { answer = ""; status = code; retryAfter = String(seconds) }

  it.each([[300, 300_000], [3_600, 600_000]])("asks nothing by itself while the server wants %s seconds, at most ten minutes", async (seconds, ms) => {
    vi.spyOn(Math, "random").mockReturnValue(0)
    wait(seconds)
    await open()
    expect(await readsIn(ms - 1)).toBe(0)
    expect(await readsIn(1)).toBeGreaterThan(0)
  })

  it("keeps to the wait when the person returns to the tab, and asks at once on Retry", async () => {
    wait(40)
    const { result } = await open()
    expect(await readsIn(20_000)).toBe(0)
    await comeBack()
    expect(reads).toBe(1)
    await act(() => result.current.refresh())
    expect(reads).toBe(2)
  })

  it("counts the wait from the last answer and drops the attempt planned before it", async () => {
    vi.spyOn(Math, "random").mockReturnValue(0)
    wait(10)
    const { result } = await open()
    expect(await readsIn(5_000)).toBe(0)
    wait(90)
    await act(() => result.current.refresh())
    expect(reads).toBe(2)
    expect(await readsIn(89_999)).toBe(0)
    expect(await readsIn(1)).toBeGreaterThan(0)
  })

  it("drops the planned attempt when a refusal comes before it", async () => {
    answer = ""
    status = 503
    const { result } = await open()
    status = 403
    await act(() => result.current.refresh())
    expect(reads).toBe(2)
    expect(await readsIn(57_000)).toBe(0)
  })

  it("keeps checking the access of a list it holds, whatever the server asked for", async () => {
    answer = JSON.stringify(LIST)
    const { result } = await open()
    wait(3_600)
    expect(await readsIn(60_000)).toBe(1)
    expect(await readsIn(60_000)).toBe(1)
    await act(async () => { await vi.advanceTimersByTimeAsync(20_000) })
    const before = reads
    await comeBack()
    expect(reads).toBe(before + 1)
    expect(result.current.workspaceId).toBe("ws-a")
  })

  it("asks at once after signing in again", async () => {
    wait(3_600)
    act(() => bindWorkspaceSession("person"))
    const { result } = await open()
    act(() => bindWorkspaceSession(null))
    const before = reads
    answer = JSON.stringify(LIST)
    status = 200
    retryAfter = undefined
    await act(async () => { bindWorkspaceSession("person"); await vi.advanceTimersByTimeAsync(0) })
    expect(reads).toBe(before + 1)
    expect(result.current.workspaceId).toBe("ws-a")
  })

  it("keeps to the wait when the settings are read again by themselves", async () => {
    wait(3_600)
    await open()
    await act(() => refreshWorkspaceSettings())
    expect(reads).toBe(1)
  })

  it("does not ask early again after a refusal", async () => {
    answer = "{}"
    status = 403
    await open()
    expect(await readsIn(59_000)).toBe(0)
  })

  it("stops asking when the page is gone or the person signs out", async () => {
    answer = "{}"
    const { unmount } = await open()
    unmount()
    expect(await readsIn(60_000)).toBe(0)

    _resetWorkspaceStoreForTests()
    await open()
    act(() => bindWorkspaceSession(null))
    expect(await readsIn(59_000)).toBe(0)
  })
})
