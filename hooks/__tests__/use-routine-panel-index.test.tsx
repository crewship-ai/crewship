import { act, renderHook } from "@testing-library/react"
import { expect, it, vi } from "vitest"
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
