import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"

import { useAccessModeWatcher } from "@/hooks/use-access-mode"
import { _resetWorkspaceStoreForTests, useWorkspace } from "@/hooks/use-workspace"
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
  let reads: number

  beforeEach(() => {
    vi.useFakeTimers()
    reads = 0
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url !== "/api/v1/workspaces") return new Response("{}")
      reads++
      return new Response(answer)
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
    const { result } = renderHook(() => { useAccessModeWatcher(); return useWorkspace() })
    await act(async () => { await vi.advanceTimersByTimeAsync(0) })
    return result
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
    const result = await open()
    expect(result.current.error).toBe(true)
    await expect(work()).rejects.toBeInstanceOf(WorkspaceUnavailableError)

    answer = JSON.stringify(LIST)
    expect(await waitForNextRead()).toBeLessThanOrEqual(60_000)
    expect(result.current).toMatchObject({ error: false, workspaceId: "ws-a", workspaceUnavailable: false })
    expect((await work()).status).toBe(200)
  })

  it.each(NONSENSE)("keeps working when a later read answers with %s", async (_name, body) => {
    answer = JSON.stringify(LIST)
    const result = await open()
    answer = body
    await waitForNextRead()
    expect(result.current).toMatchObject({ error: false, workspaceId: "ws-a", workspaceUnavailable: false })
    expect((await work()).status).toBe(200)
  })
})
