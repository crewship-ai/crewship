"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import type { DecisionAnswer, DecisionForm } from "@/lib/decision-form"
import { apiFetch } from "@/lib/api-fetch"
import { readQueuePaused, savedDecision, type DecisionResult } from "@/lib/approval-outcome"
import { useRealtimeEvent } from "@/hooks/use-realtime"

// usePendingApproval — resolves the approval waitpoint a SINGLE routine run is
// currently parked on, so the routine detail page can surface an inline
// "approve / reject" affordance right where the user clicked Run (instead of
// making them hunt through the workspace-wide Wait points tab or /inbox).
//
// The list endpoint (/pipelines/waitpoints) only returns *pending* waitpoints
// workspace-wide; we filter to this run client-side. Realtime events keep it
// fresh with no manual refresh: a new park (pipeline.waitpoint.created), a
// resume/finish (pipeline.run.completed/failed), or any inbox state change
// (inbox.updated — covers approve/reject landing from another surface or the
// timeout sweeper) all re-fetch.

export interface PendingWaitpoint {
  decision_form?: DecisionForm
  inbox_item_id?: string
  token: string
  pipeline_run_id: string
  step_id: string
  kind: string
  prompt: string
  /** The viewer may neither read the run nor decide, so the text is left out. */
  prompt_withheld?: boolean
  invoking_crew_id?: string
  timeout_at: string
  created_at: string
}

interface UsePendingApprovalResult {
  /** The approval this run is parked on, or null when it isn't waiting. */
  waitpoint: PendingWaitpoint | null
  loading: boolean
  error: string | null
  /** True while an approve/reject request for this run is in flight. */
  deciding: boolean
  /** Approve or reject the parked run; optional comment becomes the payload. */
  decide: (approved: boolean, comment?: string, answer?: DecisionAnswer) => Promise<DecisionResult>
  refresh: () => Promise<void>
}

export function usePendingApproval(
  workspaceId: string | null | undefined,
  runId: string | null | undefined,
): UsePendingApprovalResult {
  const [waitpoint, setWaitpoint] = useState<PendingWaitpoint | null>(null)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [deciding, setDeciding] = useState(false)
  // Guards against a stale response from a previous run overwriting the
  // current one when the user re-runs quickly.
  const reqIdRef = useRef(0)
  const scopeEpoch = useRef(0)
  const decisionsInFlight = useRef(new Set<string>())

  const refresh = useCallback(async () => {
    if (!workspaceId || !runId) {
      setWaitpoint(null)
      return
    }
    const reqId = ++reqIdRef.current
    setLoading(true)
    setError(null)
    try {
      const res = await apiFetch(`/api/v1/workspaces/${workspaceId}/pipelines/waitpoints`)
      if (reqIdRef.current !== reqId) return
      if (!res.ok) {
        // Don't collapse a 503 into "nothing pending". The list endpoint never
        // reports an empty state via 503 — it reads the waitpoints table
        // directly and returns 200 (possibly []) or 500. The only 503 that
        // reaches here is the one apiFetch synthesizes on a transient
        // session-refresh failure (X-Crewship-Refresh-Failed). Hiding a real
        // pending approval behind an auth/backend blip is worse than a
        // retryable error, so surface it like any other failure.
        throw new Error(`fetch waitpoints: ${res.status}`)
      }
      const data: PendingWaitpoint[] = await res.json()
      if (reqIdRef.current !== reqId) return
      const mine = Array.isArray(data)
        ? (data.find((w) => w.pipeline_run_id === runId && w.kind === "approval") ?? null)
        : null
      setWaitpoint(mine)
    } catch (e) {
      if (reqIdRef.current !== reqId) return
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      if (reqIdRef.current === reqId) setLoading(false)
    }
  }, [workspaceId, runId])

  // Invalidate the previous run's waitpoint the moment the tracked run (or
  // workspace) changes, BEFORE the new run's fetch resolves. Bumping reqId
  // discards any in-flight response from the prior run, and clearing the
  // waitpoint stops the inline Approve/Reject UI from briefly pointing at the
  // old run while run B's fetch is still outstanding.
  useEffect(() => {
    scopeEpoch.current++
    reqIdRef.current += 1
    setWaitpoint(null)
    setError(null)
    setLoading(false)
    setDeciding(false)
  }, [workspaceId, runId])

  useEffect(() => {
    void refresh()
  }, [refresh])

  useRealtimeEvent("pipeline.waitpoint.created", refresh)
  useRealtimeEvent("pipeline.run.completed", refresh)
  useRealtimeEvent("pipeline.run.failed", refresh)
  useRealtimeEvent("inbox.updated", refresh)

  const decide = useCallback(
    async (approved: boolean, comment?: string, answer?: DecisionAnswer): Promise<DecisionResult> => {
      if (!workspaceId || !waitpoint) return false
      const key = `${workspaceId}:${waitpoint.token}`
      if (decisionsInFlight.current.has(key)) return false
      decisionsInFlight.current.add(key)
      const epoch = scopeEpoch.current
      setDeciding(true)
      try {
        const res = await apiFetch(
          `/api/v1/workspaces/${workspaceId}/pipelines/waitpoints/${waitpoint.token}/approve`,
          {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ approved, comment: comment ?? "", ...answer }),
          },
        )
        if (!res.ok) {
          const t = await res.text().catch(() => "")
          throw new Error(`${res.status}: ${t || res.statusText}`)
        }
        // Drop the banner immediately; the inbox.updated / run events that
        // follow re-confirm against the server.
        if (scopeEpoch.current === epoch) {
          // An older list request must not restore the decision just accepted.
          reqIdRef.current++
          setLoading(false)
          setWaitpoint((current) => (current?.token === waitpoint.token ? null : current))
        }
        return savedDecision(await readQueuePaused(res))
      } catch (e) {
        if (scopeEpoch.current === epoch) setError(e instanceof Error ? e.message : String(e))
        return false
      } finally {
        decisionsInFlight.current.delete(key)
        if (scopeEpoch.current === epoch) setDeciding(false)
      }
    },
    [workspaceId, waitpoint],
  )

  return { waitpoint, loading, error, deciding, decide, refresh }
}
