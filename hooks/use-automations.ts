"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { listAnswer } from "@/lib/list-answer"
import type { Automation } from "@/lib/automations"

// The workspace's automation rules, read-only.
//
// `GET /api/v1/automations` is workspace-scoped from the request context and
// takes no filters, so this hook fetches the whole set once and both callers
// (the routine detail, the issue detail) narrow it client-side with the
// predicates in lib/automations.ts. At the scale the table is designed for —
// tens of rules, capped by an ADMIN-only write path — that is cheaper than two
// bespoke server-side filters and keeps the two pages agreeing about what a
// rule means.
//
// Read-only on purpose: there is no automation management UI, and inventing
// half of one behind a routine page is worse than pointing at the CLI, which
// is the whole write surface. See docs/guides/automations.
//
// A failure returns an error string rather than throwing, and keeps the rules
// already read. Both surfaces treat automations as a secondary fact: a page that
// cannot say what can start a routine must still render the routine. `failed` is
// what they show; a refusal (403) is not a fault to report, there is just no
// section for that reader.
export function useAutomations(workspaceId: string | null | undefined) {
  const [automations, setAutomations] = useState<Automation[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [failed, setFailed] = useState(false)
  const abortRef = useRef<AbortController | null>(null)
  const activeWorkspaceRef = useRef<typeof workspaceId>(null)

  const refresh = useCallback(async () => {
    if (activeWorkspaceRef.current !== workspaceId) return
    if (!workspaceId) {
      setAutomations([])
      setLoading(false)
      setError(null)
      setFailed(false)
      return
    }
    abortRef.current?.abort()
    const controller = new AbortController()
    abortRef.current = controller
    setLoading(true)
    setError(null)
    try {
      // The endpoint sits behind wsCtx: without the workspace it answers 400
      // and every routine page logged one, so no rule ever reached the UI.
      const res = await apiFetch(
        `/api/v1/automations?workspace_id=${encodeURIComponent(workspaceId)}`,
        { signal: controller.signal },
      )
      if (controller.signal.aborted) return
      if (!res.ok) {
        setError(`automations: ${res.status}`)
        setFailed(res.status !== 403)
        if (res.status === 401 || res.status === 403 || res.status === 404) setAutomations([])
        return
      }
      const data = await res.json()
      if (controller.signal.aborted) return
      setAutomations(listAnswer<Automation>(data, "automations", "automations"))
      setFailed(false)
    } catch (e) {
      if (controller.signal.aborted) return
      setError(e instanceof Error ? e.message : String(e))
      setFailed(true)
    } finally {
      if (!controller.signal.aborted) setLoading(false)
    }
  }, [workspaceId])

  useEffect(() => {
    activeWorkspaceRef.current = workspaceId
    setAutomations([])
    setFailed(false)
    refresh()
    return () => {
      activeWorkspaceRef.current = null
      abortRef.current?.abort()
    }
  }, [refresh, workspaceId])

  return { automations, loading, error, failed, refresh }
}
