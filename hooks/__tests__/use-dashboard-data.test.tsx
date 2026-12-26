import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import React from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { renderHook, waitFor, act } from "@testing-library/react"

import {
  dashboardKeys,
  useAgentSummaries,
  useCrewSummaries,
  useProjectSummaries,
  useDashboardMissions,
  useDashboardActiveRuns,
  useMissionMetrics,
  useRecentRuns,
  usePendingEscalationCount,
  useKeeperRequests,
  useMetricsTimeseries,
  useRunsInsights,
  useRuntimeCapacity,
  useMemoryHealth,
  useCrewSpend,
  useCrewServiceSummaries,
  useInvalidateDashboard,
  DASHBOARD_THROUGHPUT_PARAMS,
  DASHBOARD_COST_PARAMS,
} from "@/hooks/use-dashboard-data"

// Tests run against a fresh QueryClient per test with retries disabled so a
// rejected mock surfaces immediately instead of silently being retried.
function makeWrapper(qc: QueryClient) {
  return function Wrapper({ children }: { children: React.ReactNode }) {
    return <QueryClientProvider client={qc}>{children}</QueryClientProvider>
  }
}

function newQueryClient(): QueryClient {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: 0 },
      mutations: { retry: false },
    },
  })
}

function okJSON(body: unknown): Response {
  return {
    ok: true,
    status: 200,
    text: async () => JSON.stringify(body),
    json: async () => body,
  } as unknown as Response
}

function errStatus(status: number): Response {
  return {
    ok: false,
    status,
    text: async () => "",
    json: async () => ({}),
  } as unknown as Response
}

describe("use-dashboard-data", () => {
  let mockFetch: ReturnType<typeof vi.fn>
  let qc: QueryClient

  beforeEach(() => {
    mockFetch = vi.fn()
    vi.stubGlobal("fetch", mockFetch)
    qc = newQueryClient()
  })

  afterEach(() => {
    vi.unstubAllGlobals()
    qc.clear()
  })

  const fetchedUrl = (n = 0) => mockFetch.mock.calls[n][0] as string

  it("reads live agent runs from the running-agents view and keeps routines out", async () => {
    mockFetch.mockResolvedValue(okJSON({ data: [
      { id: "a1", kind: "agent", status: "RUNNING" },
      { id: "r1", kind: "pipeline", status: "RUNNING" },
    ] }))
    const { result } = renderHook(() => useDashboardActiveRuns("ws-1"), { wrapper: makeWrapper(qc) })
    await waitFor(() => expect(result.current.data?.map((run) => run.id)).toEqual(["a1"]))
    expect(fetchedUrl()).toContain("/api/v1/runs?workspace_id=ws-1&view=running_agents&limit=50")
  })

  describe("workspace gating", () => {
    it("every list hook is disabled without a workspaceId — no fetch fires", async () => {
      renderHook(
        () => {
          useAgentSummaries(null)
          useCrewSummaries(null)
          useProjectSummaries(null)
          useDashboardMissions(null)
          useMissionMetrics(null)
          useRecentRuns(null)
          usePendingEscalationCount(null)
          useKeeperRequests(null)
          useMetricsTimeseries(null, DASHBOARD_THROUGHPUT_PARAMS)
          useRunsInsights(null, "24h")
          useMemoryHealth(null)
          useCrewSpend(null, "24h")
          useCrewServiceSummaries(null, [])
        },
        { wrapper: makeWrapper(qc) },
      )
      await act(async () => { await Promise.resolve() })
      expect(mockFetch).not.toHaveBeenCalled()
    })

    it("respects an explicit enabled:false even with a workspaceId (onboarding gate)", async () => {
      renderHook(() => useAgentSummaries("ws-1", { enabled: false }), {
        wrapper: makeWrapper(qc),
      })
      await act(async () => { await Promise.resolve() })
      expect(mockFetch).not.toHaveBeenCalled()
    })
  })

  describe("useAgentSummaries", () => {
    it("fetches /agents and caches under the canonical key", async () => {
      const agents = [{ id: "a1", name: "Eva", slug: "eva" }]
      mockFetch.mockResolvedValueOnce(okJSON(agents))

      const { result } = renderHook(() => useAgentSummaries("ws-1"), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.isSuccess).toBe(true))

      expect(fetchedUrl()).toBe("/api/v1/agents?workspace_id=ws-1")
      expect(result.current.data).toEqual(agents)
      expect(qc.getQueryData(dashboardKeys.agents("ws-1"))).toEqual(agents)
    })

    it.each([
      ["agents", useAgentSummaries],
      ["crews", useCrewSummaries],
    ] as const)("%s: a failed read or a body without a list is an error, and keeps the list", async (_name, useList) => {
      mockFetch.mockResolvedValueOnce(errStatus(500))
      const { result } = renderHook(() => useList("ws-1"), { wrapper: makeWrapper(qc) })
      await waitFor(() => expect(result.current.isError).toBe(true))
      expect(result.current.data).toBeUndefined()

      mockFetch.mockResolvedValueOnce(okJSON([{ id: "x" }]))
      await act(async () => { await result.current.refetch() })
      mockFetch.mockResolvedValueOnce(okJSON({}))
      await act(async () => { await result.current.refetch() })
      await waitFor(() => expect(result.current.isError).toBe(true))
      expect(result.current.data).toEqual([{ id: "x" }])
    })

    it.each([
      ["agents", 401, useAgentSummaries], ["agents", 403, useAgentSummaries], ["agents", 404, useAgentSummaries],
      ["crews", 401, useCrewSummaries], ["crews", 403, useCrewSummaries], ["crews", 404, useCrewSummaries],
    ] as const)("%s: %i drops the list, and a later 500 does not bring it back", async (_name, status, useList) => {
      mockFetch.mockResolvedValueOnce(okJSON([{ id: "x" }]))
      const { result } = renderHook(() => useList("ws-1"), { wrapper: makeWrapper(qc) })
      await waitFor(() => expect(result.current.data).toHaveLength(1))
      for (const code of [status, 500]) {
        // For every request: a 401 also asks to refresh the session.
        mockFetch.mockImplementation(async () => errStatus(code))
        await act(async () => { await result.current.refetch() })
        await waitFor(() => expect(result.current.isError).toBe(true))
        expect(result.current.data).toBeUndefined()
      }
    })

    it("percent-encodes the workspace id", async () => {
      mockFetch.mockResolvedValueOnce(okJSON([]))
      renderHook(() => useAgentSummaries("ws/1 x"), { wrapper: makeWrapper(qc) })
      await waitFor(() => expect(mockFetch).toHaveBeenCalled())
      expect(fetchedUrl()).toBe("/api/v1/agents?workspace_id=ws%2F1%20x")
    })
  })

  describe("useDashboardMissions / useRecentRuns", () => {
    it("missions request carries the dashboard limit + include_tasks params", async () => {
      mockFetch.mockResolvedValueOnce(okJSON([]))
      renderHook(() => useDashboardMissions("ws-1"), { wrapper: makeWrapper(qc) })
      await waitFor(() => expect(mockFetch).toHaveBeenCalled())
      expect(fetchedUrl()).toBe(
        "/api/v1/missions?workspace_id=ws-1&limit=50&include_tasks=true",
      )
    })

    it("runs request carries limit=50 and non-ok maps to null", async () => {
      mockFetch.mockResolvedValueOnce(errStatus(503))
      const { result } = renderHook(() => useRecentRuns("ws-1"), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(fetchedUrl()).toBe("/api/v1/runs?workspace_id=ws-1&limit=50")
      expect(result.current.data).toBeNull()
    })
  })

  describe("useMissionMetrics", () => {
    it("returns the metrics payload, null on failure", async () => {
      mockFetch.mockResolvedValueOnce(
        okJSON({ active_missions: 2, total_missions: 9, total_cost_24h: 1.5 }),
      )
      const { result } = renderHook(() => useMissionMetrics("ws-1"), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(fetchedUrl()).toBe("/api/v1/mission-metrics?workspace_id=ws-1")
      expect(result.current.data?.active_missions).toBe(2)
    })
  })

  describe("usePendingEscalationCount", () => {
    it("coerces the count field to a number", async () => {
      mockFetch.mockResolvedValueOnce(okJSON({ count: "7" }))
      const { result } = renderHook(() => usePendingEscalationCount("ws-1"), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(fetchedUrl()).toBe("/api/v1/escalations/pending-count?workspace_id=ws-1")
      expect(result.current.data).toBe(7)
    })

    it("maps non-ok and malformed payloads to 0", async () => {
      mockFetch.mockResolvedValueOnce(errStatus(403))
      const { result } = renderHook(() => usePendingEscalationCount("ws-1"), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(result.current.data).toBe(0)
    })
  })

  describe("useKeeperRequests", () => {
    it("accepts a bare array response", async () => {
      const rows = [{ id: "k1", agent_name: "eva", credential_name: "gh", decision: null, created_at: "" }]
      mockFetch.mockResolvedValueOnce(okJSON(rows))
      const { result } = renderHook(() => useKeeperRequests("ws-1"), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(fetchedUrl()).toBe("/api/v1/admin/keeper/requests?workspace_id=ws-1&limit=10")
      expect(result.current.data).toEqual(rows)
    })

    it("accepts the enveloped { data: [...] } shape", async () => {
      const rows = [{ id: "k1" }]
      mockFetch.mockResolvedValueOnce(okJSON({ data: rows }))
      const { result } = renderHook(() => useKeeperRequests("ws-1"), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(result.current.data).toEqual(rows)
    })

    it("maps a 403 (RBAC-gated admin endpoint) to an empty list, not an error", async () => {
      mockFetch.mockResolvedValueOnce(errStatus(403))
      const { result } = renderHook(() => useKeeperRequests("ws-1"), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(result.current.data).toEqual([])
    })
  })

  describe("useMetricsTimeseries", () => {
    it("builds the params in the documented order and caches per params object", async () => {
      mockFetch.mockResolvedValueOnce(okJSON({ buckets: [], series_labels: {} }))
      const { result } = renderHook(
        () => useMetricsTimeseries("ws-1", DASHBOARD_THROUGHPUT_PARAMS),
        { wrapper: makeWrapper(qc) },
      )
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(fetchedUrl()).toBe(
        "/api/v1/metrics/timeseries?workspace_id=ws-1&metric=issues_closed&window=24h&bucket=1h&group_by=crew",
      )
      expect(
        qc.getQueryData(dashboardKeys.timeseries("ws-1", DASHBOARD_THROUGHPUT_PARAMS)),
      ).toBeTruthy()
    })

    it("maps a non-ok response to null so charts render their empty state", async () => {
      mockFetch.mockResolvedValueOnce(errStatus(500))
      const { result } = renderHook(
        () => useMetricsTimeseries("ws-1", DASHBOARD_COST_PARAMS),
        { wrapper: makeWrapper(qc) },
      )
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(result.current.data).toBeNull()
    })
  })

  describe("operator overview queries", () => {
    it("fetches fleet insights under a window-specific cache key", async () => {
      const payload = {
        window: "7d",
        totals: { total: 12, succeeded: 10, failed: 2, running: 0 },
        duration: { p50_ms: 1000, p95_ms: 5000 },
        by_trigger: [], by_model: [], by_crew: [], top_agents: [], truncated: false,
      }
      mockFetch.mockResolvedValueOnce(okJSON(payload))
      const { result } = renderHook(() => useRunsInsights("ws-1", "7d"), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(fetchedUrl()).toBe("/api/v1/runs/insights?workspace_id=ws-1&window=7d")
      expect(qc.getQueryData(dashboardKeys.runInsights("ws-1", "7d"))).toEqual(payload)
    })

    it("reads runtime capacity as an instance-scoped query", async () => {
      mockFetch.mockResolvedValueOnce(okJSON({ enabled: true, held: [] }))
      const { result } = renderHook(() => useRuntimeCapacity(), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.isSuccess).toBe(true))
      expect(fetchedUrl()).toBe("/api/v1/runtime/capacity")
      expect(result.current.data?.held).toEqual([])
    })

    it("fetches memory health and actual Paymaster spend for the selected window", async () => {
      mockFetch
        .mockResolvedValueOnce(okJSON({ overall: 87, metrics: {}, details: {} }))
        .mockResolvedValueOnce(okJSON({ rows: [{ crew_id: "c1", cost_usd: 1.25 }] }))

      const { result } = renderHook(() => ({
        memory: useMemoryHealth("ws-1"),
        spend: useCrewSpend("ws-1", "30d"),
      }), { wrapper: makeWrapper(qc) })

      await waitFor(() => expect(result.current.memory.isSuccess && result.current.spend.isSuccess).toBe(true))
      const urls = mockFetch.mock.calls.map((call) => call[0])
      expect(urls).toContain("/api/v1/memory/health?workspace_id=ws-1")
      expect(urls).toContain("/api/v1/paymaster/spend/by-crew?workspace_id=ws-1&range=30d")
    })

    it("keeps per-crew service failures distinct from an honest empty inventory", async () => {
      mockFetch
        .mockResolvedValueOnce(okJSON({ services: [{ status: "running" }, { status: "exited" }] }))
        .mockResolvedValueOnce(errStatus(500))
      const crews = [
        { id: "c1", name: "Docs", slug: "docs", color: null, icon: null },
        { id: "c2", name: "Risk", slug: "risk", color: null, icon: null },
      ]
      const { result } = renderHook(() => useCrewServiceSummaries("ws-1", crews), {
        wrapper: makeWrapper(qc),
      })

      await waitFor(() => expect(result.current.loading).toBe(false))
      expect(result.current.byCrew.get("c1")).toEqual({ total: 2, running: 1, degraded: 1, checked: true })
      expect(result.current.byCrew.get("c2")?.checked).toBe(false)
    })

    it("keeps the service summary map stable across unrelated rerenders", async () => {
      mockFetch.mockResolvedValueOnce(okJSON({ services: [{ status: "running" }] }))
      const crews = [{ id: "c1", name: "Docs", slug: "docs", color: null, icon: null }]
      const { result, rerender } = renderHook(() => useCrewServiceSummaries("ws-1", crews), {
        wrapper: makeWrapper(qc),
      })
      await waitFor(() => expect(result.current.byCrew.get("c1")?.checked).toBe(true))
      const firstMap = result.current.byCrew
      rerender()
      expect(result.current.byCrew).toBe(firstMap)
    })
  })

  describe("useInvalidateDashboard", () => {
    it("invalidates every dashboard query key for the workspace", async () => {
      const invalidateSpy = vi.spyOn(qc, "invalidateQueries")
      const { result } = renderHook(() => useInvalidateDashboard("ws-1"), {
        wrapper: makeWrapper(qc),
      })

      act(() => { result.current() })

      const keys = invalidateSpy.mock.calls.map(
        (c) => (c[0] as { queryKey: readonly unknown[] }).queryKey,
      )
      expect(keys).toContainEqual(dashboardKeys.agents("ws-1"))
      expect(keys).toContainEqual(dashboardKeys.crews("ws-1"))
      expect(keys).toContainEqual(dashboardKeys.projects("ws-1"))
      expect(keys).toContainEqual(dashboardKeys.missions("ws-1"))
      expect(keys).toContainEqual(dashboardKeys.missionMetrics("ws-1"))
      expect(keys).toContainEqual(dashboardKeys.runs("ws-1"))
      expect(keys).toContainEqual(dashboardKeys.escalationCount("ws-1"))
      expect(keys).toContainEqual(dashboardKeys.keeperRequests("ws-1"))
      expect(keys).toContainEqual(dashboardKeys.timeseries("ws-1", DASHBOARD_THROUGHPUT_PARAMS))
      expect(keys).toContainEqual(dashboardKeys.timeseries("ws-1", DASHBOARD_COST_PARAMS))
      expect(keys).toContainEqual(["runs-insights", "ws-1"])
      // The run-volume chart mounts under a window-dependent params object,
      // and invalidateQueries compares that object by deep equality — so the
      // two fixed-param timeseries keys above can never match it. Without the
      // prefix the chart stayed frozen while everything around it moved.
      expect(keys).toContainEqual(["metrics-timeseries", "ws-1"])
      // crew-spend is deliberately absent: nothing mounts it since the cost
      // tile was removed, and invalidating a key no query uses is noise that
      // reads as coverage.
      expect(keys).not.toContainEqual(["crew-spend", "ws-1"])
      // crew-services is deliberately absent too (#2187): it is a live
      // provider (Docker) listing per crew, this callback fires on every
      // debounced realtime burst, and invalidation refetches active queries
      // unconditionally — staleTime offers no protection. The mounted
      // queries refresh under their own bounded one-minute poll instead.
      expect(keys).not.toContainEqual(["crew-services", "ws-1"])
    })

    it("is a no-op without a workspaceId", () => {
      const invalidateSpy = vi.spyOn(qc, "invalidateQueries")
      const { result } = renderHook(() => useInvalidateDashboard(null), {
        wrapper: makeWrapper(qc),
      })
      act(() => { result.current() })
      expect(invalidateSpy).not.toHaveBeenCalled()
    })
  })
})
