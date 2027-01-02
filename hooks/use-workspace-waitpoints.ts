"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { readQueuePaused, savedDecision, type DecisionResult } from "@/lib/approval-outcome"
import { listAnswer } from "@/lib/list-answer"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import type { PendingWaitpoint } from "@/hooks/use-pending-approval"

// The pending approval waitpoints of a workspace, for the Routines overview's
// Needs you (routines.md R02). A decision is made by run id: the token is
// looked up here and only sent to POST …/waitpoints/{token}/approve (Manager
// and above on the server), never rendered.
//
// A failed read keeps the list and sets `error`, a refused one also drops the
// list and its tokens; a decision that finds no token
// in the list reads it again before it gives up.

export function useWorkspaceWaitpoints(workspaceId: string | null | undefined) {
  const [waitpoints, setWaitpoints] = useState<PendingWaitpoint[]>([])
  const [error, setError] = useState<string | null>(null)
  const req = useRef(0)
  const active = useRef<typeof workspaceId>(null)
  const latest = useRef<Promise<PendingWaitpoint[] | null>>(Promise.resolve(null))
  const refresh = useCallback((): Promise<PendingWaitpoint[] | null> => {
    // A decision may finish after the workspace changed; its refresh is not for this list.
    if (!workspaceId || active.current !== workspaceId) return Promise.resolve(null)
    const id = ++req.current
    const read = async (): Promise<PendingWaitpoint[] | null> => {
      let list: PendingWaitpoint[] | null = null
      let failure: string | null = null
      let denied = false
      try {
        const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines/waitpoints`)
        denied = res.status === 401 || res.status === 403 || res.status === 404
        if (!res.ok) throw new Error(String(res.status))
        list = listAnswer<PendingWaitpoint>(await res.json(), "waitpoints")
      } catch (e) {
        failure = e instanceof Error ? e.message : String(e)
      }
      // Overtaken: the newer read of the same workspace answers for this one.
      if (id !== req.current) return active.current === workspaceId ? latest.current : null
      if (list || denied) setWaitpoints(list ?? [])
      setError(failure)
      return list
    }
    return (latest.current = read())
  }, [workspaceId])
  useEffect(() => {
    active.current = workspaceId
    req.current++
    setWaitpoints([])
    setError(null)
    void refresh()
  }, [refresh, workspaceId])
  useRealtimeEventSafe("pipeline.waitpoint.created", refresh)
  useRealtimeEventSafe("inbox.updated", refresh)

  const decide = useCallback(
    async (runId: string, approved: boolean): Promise<DecisionResult> => {
      const pending = (list: PendingWaitpoint[] | null) => list?.find((w) => w.pipeline_run_id === runId && w.kind === "approval")
      const wp = pending(waitpoints) ?? pending(await refresh())
      if (!workspaceId || !wp) return false
      const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines/waitpoints/${encodeURIComponent(wp.token)}/approve`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ approved, comment: "" }),
      })
      if (!res.ok) return false
      setWaitpoints((list) => list.filter((w) => w.token !== wp.token))
      void refresh()
      return savedDecision(await readQueuePaused(res))
    },
    [waitpoints, workspaceId, refresh],
  )
  return { waitpoints, error, decide, refresh }
}
