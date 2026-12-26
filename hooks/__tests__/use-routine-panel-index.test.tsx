import { act, renderHook, waitFor } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import { apiFetch } from "@/lib/api-fetch"
import type { Pipeline } from "@/hooks/use-pipelines"
import { useRoutinePanelIndex } from "@/hooks/use-routine-panel-index"

const h = vi.hoisted(() => ({ schedulesError: null as string | null, webhooksError: null as string | null, schedules: vi.fn(), webhooks: vi.fn(), none: [] as never[] }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn(() => new Promise(() => {})) }))
vi.mock("@/hooks/use-pipeline-schedules", () => ({ usePipelineSchedules: () => ({ schedules: h.none, error: h.schedulesError, refresh: h.schedules }) }))
vi.mock("@/hooks/use-pipeline-webhooks", () => ({ usePipelineWebhooks: () => ({ webhooks: h.none, error: h.webhooksError, refresh: h.webhooks }) }))
vi.mock("@/hooks/use-routine-budget", () => ({ useBudgetSummary: () => ({ summary: null }) }))

it("offers another read only while schedules or webhooks could not be read", () => {
  const { result, rerender } = renderHook(() => useRoutinePanelIndex("ws", h.none))
  expect(result.current.retryTriggers).toBeUndefined()
  for (const which of ["schedulesError", "webhooksError"] as const) {
    h[which] = "500"
    rerender()
    expect(result.current.retryTriggers).toBeDefined()
    h[which] = null
  }
  act(() => result.current.retryTriggers?.())
  expect(h.schedules).toHaveBeenCalledOnce()
  expect(h.webhooks).toHaveBeenCalledOnce()
  rerender()
  expect(result.current.retryTriggers).toBeUndefined()
})

const ROUTINES = [{ id: "p1", slug: "digest" }] as Pipeline[]
const commands = (body: unknown, status = 200) => vi.mocked(apiFetch).mockResolvedValueOnce(new Response(JSON.stringify(body), { status }))
const digest = [{ id: "routine.run:digest" }]

it.each([["500", {}, 500], ["an answer without a list", {}, 200]])("offers another read when the chat commands could not be read (%s)", async (_name, body, status) => {
  commands(body, status)
  const { result } = renderHook(() => useRoutinePanelIndex("ws", ROUTINES))
  await waitFor(() => expect(result.current.retryTriggers).toBeDefined())
  commands(digest)
  await act(async () => result.current.retryTriggers?.())
  await waitFor(() => expect(result.current.triggers.get("digest")).toEqual(["chat"]))
  expect(result.current.retryTriggers).toBeUndefined()
})

it.each([[500, ["chat"]], [401, []], [403, []], [404, []]] as const)("after %s on a later read the chat triggers are %j", async (status, left) => {
  commands(digest)
  const { result, rerender } = renderHook(() => useRoutinePanelIndex("ws", ROUTINES))
  await waitFor(() => expect(result.current.triggers.get("digest")).toEqual(["chat"]))
  // Another list failed, so Retry is offered; it reads the chat commands too.
  h.schedulesError = "500"
  rerender()
  commands({}, status)
  await act(async () => result.current.retryTriggers?.())
  h.schedulesError = null
  rerender()
  await waitFor(() => expect(result.current.retryTriggers).toBeDefined())
  expect(result.current.triggers.get("digest")).toEqual(left)
})
