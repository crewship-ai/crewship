"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { useRealtimeEvent } from "@/hooks/use-realtime"
import { apiFetch } from "@/lib/api-fetch"
import { listAnswer } from "@/lib/list-answer"

// useActiveRuns — the agent runs (chats, issue "Start", assignments) in flight
// across the workspace, for the toolbar bell and the phone More sheet. Routine
// runs are not here: both surfaces read them from useActiveRoutineRuns, which
// also knows the queued, waiting and interrupted ones.
//
// Server is the source of truth: we poll the running-agents view of /runs and
// treat every relevant workspace WS event as an invalidation that triggers an
// immediate refetch. This mirrors usePipelineRuns / use-dashboard-data and is
// far more robust than accumulating WS deltas — agent runs broadcast
// `assignment.updated` (not a workspace `run.started`), runs can finish before
// a delta is processed, and a dropped frame would otherwise leave the bar
// wrong until reload. Polling + WS-as-accelerator can't drift.
//
// A failed read is not "nothing runs": it sets `error` and leaves the runs
// already known, unless the server says they are not ours to see.

export interface ActiveRunItem {
  id: string
  kind: "agent"
  /** Display name — the agent's name. */
  label: string
  /** Optional second line (the trigger). */
  sublabel?: string
  /** ISO start time for ordering + elapsed display. */
  startedAt?: string
  /** Where clicking the row should navigate. */
  href: string
}

// Clicking a run jumps to where its live output actually lives.
// Agent (chat) runs have NO pipeline trace — /activity?run=<id> would 404
// ("Trace unavailable"). They deep-link to the agent's chat instead, keyed
// by slug.
//
// With no slug we can't target one agent, and this fallback used to be
// /crews: the export only ever built chat/_.html for the [agentSlug] child,
// so a bare /chat fell through to the SPA index and the roster was the
// nearest thing that actually resolved.
//
// app/(dashboard)/chat/page.tsx now exists — the export emits out/chat.html
// and internal/api/static.go resolves it by its `path + ".html"` lookup,
// ahead of the one-level dynamic rewrite, so /chat and /chat/<slug> stay
// distinct (internal/api/static_chat_index_test.go pins that). The slug-less
// case therefore lands on the conversation index: the same surface the row
// was headed for, listing every agent and every recent thread, instead of a
// sideways jump to the agent roster.
const agentChatHref = (slug: string | undefined) =>
  slug ? `/chat/${encodeURIComponent(slug)}` : "/chat"
// Steady safety poll. WS events make updates near-instant; this only backstops
// dropped frames / runs whose start event we never saw.
const POLL_MS = 6000

function str(o: Record<string, unknown> | undefined, ...keys: string[]): string | undefined {
  if (!o) return undefined
  for (const k of keys) {
    const v = o[k]
    if (typeof v === "string" && v) return v
  }
  return undefined
}

export function useActiveRuns(workspaceId: string | null | undefined) {
  const [runs, setRuns] = useState<ActiveRunItem[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  // The newest request. A switch of workspace takes a number too, so whatever
  // was on its way neither paints its runs nor frees the guard of a newer one.
  const req = useRef(0)
  const inFlight = useRef(false)
  const debounce = useRef<ReturnType<typeof setTimeout> | null>(null)

  const fetchActive = useCallback(async () => {
    if (!workspaceId || inFlight.current) return
    const id = ++req.current
    inFlight.current = true
    setLoading(true)
    try {
      const res = await apiFetch(
        `/api/v1/runs?workspace_id=${encodeURIComponent(workspaceId)}&view=running_agents&limit=50`,
      )
      if (id !== req.current) return
      if (!res.ok) {
        if (res.status === 401 || res.status === 403 || res.status === 404) setRuns([])
        throw new Error(`active runs: ${res.status}`)
      }
      const rows = listAnswer<unknown>(await res.json(), "active runs", "data")
      const next: ActiveRunItem[] = []
      for (const raw of rows) {
        const row = raw as Record<string, unknown>
        // Defensive: only keep genuinely-running agent rows even if the
        // server ignored the view.
        const status = (str(row, "status") ?? "").toUpperCase()
        if (status && status !== "RUNNING" && status !== "QUEUED") continue
        if (str(row, "kind") === "pipeline") continue
        const id = str(row, "id")
        if (!id) continue
        next.push({
          id,
          kind: "agent",
          label: str(row, "agent_name", "agent_slug", "agent_id") ?? "Agent run",
          sublabel: str(row, "trigger_type"),
          startedAt: str(row, "started_at", "created_at"),
          href: agentChatHref(str(row, "agent_slug")),
        })
      }

      next.sort((a, b) => (b.startedAt ?? "").localeCompare(a.startedAt ?? ""))
      if (id !== req.current) return
      setRuns(next)
      setError(null)
    } catch (e) {
      if (id === req.current) setError(e instanceof Error ? e.message : String(e))
    } finally {
      if (id === req.current) {
        inFlight.current = false
        setLoading(false)
      }
    }
  }, [workspaceId])

  // Coalesce bursts of WS events into one refetch shortly after.
  const invalidate = useCallback(() => {
    if (debounce.current) clearTimeout(debounce.current)
    debounce.current = setTimeout(() => {
      void fetchActive()
    }, 400)
  }, [fetchActive])

  // Initial load + steady safety poll.
  useEffect(() => {
    // Clear any prior run list + in-flight guard so the new workspace's first
    // fetch isn't blocked or polluted.
    req.current++
    inFlight.current = false
    setRuns([])
    setError(null)
    setLoading(false)
    if (!workspaceId) return
    void fetchActive()
    const t = setInterval(() => void fetchActive(), POLL_MS)
    return () => {
      clearInterval(t)
      if (debounce.current) clearTimeout(debounce.current)
    }
  }, [workspaceId, fetchActive])

  // WS events that imply a run started/changed/ended — each just nudges a
  // refetch. Agent runs surface via assignment.updated (workspace channel).
  useRealtimeEvent("assignment.updated", invalidate)
  useRealtimeEvent("run.started", invalidate)
  useRealtimeEvent("run.completed", invalidate)
  useRealtimeEvent("run.failed", invalidate)
  useRealtimeEvent("mission.updated", invalidate)

  return { runs, count: runs.length, loading, error, refresh: fetchActive }
}
