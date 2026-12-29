"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { listAnswer } from "@/lib/list-answer"
import { toApiError } from "@/lib/api-error"
import { createdUnseen, readAnswer, savedUnseen } from "@/lib/uncertain-write"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"

// PipelineWebhook mirrors the wire shape returned by /pipeline-webhooks.
// SigningSecret only surfaces on the create response (mirroring how
// Stripe / GitHub reveal secrets once); subsequent fetches return
// SigningSecretSet boolean only.
export interface PipelineWebhook {
  /** Set while a rotation's grace window is open: the old secret still works until then. */
  previous_secret_expires_at?: string | null
  ingress_profile?: "crewship" | "github"
  id: string
  workspace_id: string
  name: string
  target_pipeline_id: string
  target_pipeline_slug?: string
  target_pipeline_version?: number
  token: string
  signing_secret_set: boolean
  signing_secret?: string // only present on create response
  inputs_template: Record<string, unknown>
  enabled: boolean
  rate_limit_per_min: number
  last_fired_at?: string
  last_status?: string
  last_run_id?: string
  fire_count: number
  created_at: string
  updated_at: string
}

/** The answer to "what would this sample call do". */
export interface WebhookDryRun {
  inputs: Record<string, unknown>
  /** Template keys dropped because they collide with event, raw or headers. */
  ignored_template_keys: string[]
  valid: boolean
  problem?: string
}

export interface WebhookSaveBody {
  ingress_profile?: "crewship" | "github"
  name: string
  target_pipeline_slug?: string
  target_pipeline_id?: string
  target_pipeline_version?: number
  signing_secret?: string
  inputs_template?: Record<string, unknown>
  enabled?: boolean
  rate_limit_per_min?: number
}

// WebhookUpdateBody is PATCH /pipeline-webhooks/{id} (F21, B9 #2362).
// Every field absent-keeps-existing; rotate_secret is the one explicit,
// opt-in escape hatch — there is deliberately no field here that can
// change the token/URL.
export interface WebhookUpdateBody {
  name?: string
  target_pipeline_slug?: string
  target_pipeline_id?: string
  target_pipeline_version?: number | null
  inputs_template?: Record<string, unknown>
  enabled?: boolean
  rate_limit_per_min?: number
  rotate_secret?: boolean
  /** With rotate_secret: keep the replaced secret valid this long (0, 3600, 86400 or 604800). */
  rotate_grace_seconds?: number
}

export function usePipelineWebhooks(workspaceId: string | null | undefined) {
  const [webhooks, setWebhooks] = useState<PipelineWebhook[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const abortRef = useRef<AbortController | null>(null)
  const activeWorkspaceRef = useRef(workspaceId)

  const refresh = useCallback(async () => {
    // A mutation may finish after a workspace switch or unmount. Its
    // captured refresh must not replace the currently selected workspace.
    if (activeWorkspaceRef.current !== workspaceId) return
    if (!workspaceId) {
      setWebhooks([])
      setLoading(false)
      setError(null)
      return
    }
    abortRef.current?.abort()
    const ctrl = new AbortController()
    abortRef.current = ctrl
    setLoading(true)
    setError(null)
    try {
      const res = await apiFetch(`/api/v1/workspaces/${workspaceId}/pipeline-webhooks`, {
        signal: ctrl.signal,
      })
      if (ctrl.signal.aborted) return
      if (!res.ok) {
        setError(`pipeline webhooks: ${res.status}`)
        setLoading(false)
        return
      }
      const data: unknown = await res.json()
      if (ctrl.signal.aborted) return
      setWebhooks(listAnswer<PipelineWebhook>(data, "pipeline webhooks"))
    } catch (e) {
      if (ctrl.signal.aborted) return
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      if (!ctrl.signal.aborted) setLoading(false)
    }
  }, [workspaceId])

  useEffect(() => {
    activeWorkspaceRef.current = workspaceId
    refresh()
    return () => {
      activeWorkspaceRef.current = null
      abortRef.current?.abort()
    }
  }, [refresh, workspaceId])

  // Liveness: fire_count / last_fired_at / last_status previously refreshed
  // only on mount or after a create/delete — an inbound webhook firing while
  // the tab was open never showed. Refresh (debounced 1.5s) on
  // pipeline.run.started; when the broadcast carries triggered_via, skip
  // non-webhook starts (today's broadcast omits the field — see
  // internal/pipeline/journal.go emitRunStarted — so we refresh on all
  // starts; the tab is only mounted while the user is looking at it).
  const liveTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  useEffect(() => () => {
    if (liveTimerRef.current) clearTimeout(liveTimerRef.current)
    liveTimerRef.current = null
  }, [workspaceId])
  useRealtimeEventSafe(
    "pipeline.run.started",
    useCallback((event) => {
      const via = event.payload.triggered_via
      if (typeof via === "string" && via !== "webhook") return
      if (liveTimerRef.current) return
      liveTimerRef.current = setTimeout(() => {
        liveTimerRef.current = null
        refresh()
      }, 1500)
    }, [refresh]),
  )

  const create = useCallback(
    async (body: WebhookSaveBody): Promise<PipelineWebhook | null> => {
      if (!workspaceId) return null
      const res = await apiFetch(`/api/v1/workspaces/${workspaceId}/pipeline-webhooks`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify(body),
      })
      if (!res.ok) {
        throw await toApiError(res, `create webhook: HTTP ${res.status}`)
      }
      const out = await readAnswer<PipelineWebhook>(res)
      await refresh()
      if (!out) throw createdUnseen("webhook", "the list of triggers")
      return out
    },
    [workspaceId, refresh],
  )

  const update = useCallback(
    async (id: string, body: WebhookUpdateBody): Promise<PipelineWebhook | null> => {
      if (!workspaceId) return null
      const res = await apiFetch(`/api/v1/workspaces/${workspaceId}/pipeline-webhooks/${id}`, {
        method: "PATCH",
        headers: { "content-type": "application/json" },
        body: JSON.stringify(body),
      })
      if (!res.ok) {
        throw await toApiError(res, `update webhook: HTTP ${res.status}`)
      }
      const out = await readAnswer<PipelineWebhook>(res)
      await refresh()
      if (!out) throw savedUnseen()
      return out
    },
    [workspaceId, refresh],
  )

  /** Dry run (ODCH-INT-09): what a sample call would hand the routine. Starts nothing. */
  const test = useCallback(
    async (id: string, sample: unknown): Promise<WebhookDryRun> => {
      if (!workspaceId) throw new Error("No workspace")
      const res = await apiFetch(`/api/v1/workspaces/${workspaceId}/pipeline-webhooks/${id}/test`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ sample }),
      })
      if (!res.ok) throw await toApiError(res, `test webhook: HTTP ${res.status}`)
      return (await res.json()) as WebhookDryRun
    },
    [workspaceId],
  )

  const remove = useCallback(
    async (id: string): Promise<void> => {
      if (!workspaceId) return
      const res = await apiFetch(`/api/v1/workspaces/${workspaceId}/pipeline-webhooks/${id}`, {
        method: "DELETE",
      })
      if (!res.ok && res.status !== 404) {
        throw new Error(`delete webhook: ${res.status}`)
      }
      await refresh()
    },
    [workspaceId, refresh],
  )

  return { webhooks, loading, error, refresh, create, update, test, remove }
}
