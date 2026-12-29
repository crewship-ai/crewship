"use client"

import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { bareOrKeyedListAnswer } from "@/lib/list-answer"
import { usePipelineSchedules } from "@/hooks/use-pipeline-schedules"
import { usePipelineWebhooks } from "@/hooks/use-pipeline-webhooks"
import { useBudgetSummary } from "@/hooks/use-routine-budget"
import type { Pipeline } from "@/hooks/use-pipelines"
import { buildRoutinePanelIndex, type RoutinePanelIndex } from "@/lib/routine-panel-index"

/** Ids of the slash-command catalog (`routine.run:<slug>` for a routine's
 *  chat command). Fetched directly: the panel must not depend on a query
 *  client being mounted. A failed read keeps the list and sets `failed`, a
 *  refused one also drops the list. */
function useChatCommandIds(workspaceId: string | null | undefined) {
  const [ids, setIds] = useState<string[]>([])
  const [failed, setFailed] = useState(false)
  const latest = useRef<AbortController | null>(null)
  const refresh = useCallback(async () => {
    latest.current?.abort()
    if (!workspaceId) return
    const controller = new AbortController()
    latest.current = controller
    try {
      const res = await apiFetch(`/api/v1/slash-commands?workspace_id=${encodeURIComponent(workspaceId)}`, { signal: controller.signal })
      if (controller.signal.aborted) return
      if (!res.ok) {
        if (res.status === 401 || res.status === 403 || res.status === 404) setIds([])
        throw new Error(`chat commands: ${res.status}`)
      }
      const list = bareOrKeyedListAnswer<{ id?: unknown } | null>(await res.json(), "chat commands", "data")
      if (controller.signal.aborted) return
      setIds(list.map((c) => (typeof c?.id === "string" ? c.id : "")).filter(Boolean))
      setFailed(false)
    } catch {
      if (!controller.signal.aborted) setFailed(true)
    }
  }, [workspaceId])
  useEffect(() => {
    setIds([])
    setFailed(false)
    void refresh()
    return () => latest.current?.abort()
  }, [refresh])
  return { ids, failed, refresh }
}

/** Triggers, next start and spend for the Routines panel, composed from the
 *  schedule, webhook, budget and chat command lists (lib/routine-panel-index). */
export function useRoutinePanelIndex(workspaceId: string, routines: Pipeline[]): RoutinePanelIndex {
  const { schedules, error: schedulesError, refresh: refreshSchedules } = usePipelineSchedules(workspaceId)
  const { webhooks, error: webhooksError, refresh: refreshWebhooks } = usePipelineWebhooks(workspaceId)
  const { summary } = useBudgetSummary(workspaceId)
  const { ids: chatCommandIds, failed: chatFailed, refresh: refreshChat } = useChatCommandIds(workspaceId)
  const index = useMemo(
    () => buildRoutinePanelIndex({ routines, schedules, webhooks, chatCommandIds, spend: summary }),
    [routines, schedules, webhooks, chatCommandIds, summary],
  )
  const unread = Boolean(schedulesError || webhooksError || chatFailed)
  return useMemo(
    () => (unread ? { ...index, retryTriggers: () => { void refreshSchedules(); void refreshWebhooks(); void refreshChat() } } : index),
    [index, unread, refreshSchedules, refreshWebhooks, refreshChat],
  )
}
