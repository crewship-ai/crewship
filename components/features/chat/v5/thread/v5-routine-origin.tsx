"use client"

import { useQuery } from "@tanstack/react-query"
import { Workflow } from "lucide-react"
import { apiFetch } from "@/lib/api-fetch"
import type { ChatTreeThread } from "../../chat-tree-data"

/** The routine that started a session, as the chat list's source read reports it. */
export interface V5RoutineOriginInfo {
  name: string
  startedAt?: string
}

/**
 * The routine behind a session, from its list row: the persisted source
 * (`source.kind === "routine"`), or the server's `routine_name` /
 * `routine_started_at`. Never guessed from the session's editable title.
 */
export function routineOriginOf(row: (ChatTreeThread & { routine_name?: unknown; routine_started_at?: unknown }) | undefined): V5RoutineOriginInfo | null {
  if (!row) return null
  const fromSource = row.source?.kind === "routine" ? row.source.name : undefined
  const name = typeof row.routine_name === "string" && row.routine_name.trim() ? row.routine_name.trim() : fromSource?.trim()
  if (!name) return null
  const startedAt = typeof row.routine_started_at === "string" && row.routine_started_at ? row.routine_started_at : row.started_at
  return { name, ...(startedAt && !Number.isNaN(Date.parse(startedAt)) ? { startedAt } : {}) }
}

/** "8:00" today, "Mon 8:00" this week, "2 Dec, 8:00" before that. */
export function routineStartLabel(at: string, now: Date = new Date()): string {
  const when = new Date(at)
  const time = when.toLocaleTimeString("en-GB", { hour: "numeric", minute: "2-digit" })
  if (when.toDateString() === now.toDateString()) return time
  const days = (now.getTime() - when.getTime()) / 86_400_000
  if (days >= 0 && days < 6) return `${when.toLocaleDateString("en-GB", { weekday: "short" })} ${time}`
  return `${when.toLocaleDateString("en-GB", { day: "numeric", month: "short" })}, ${time}`
}

/** The quiet first line of a routine's session (reference 05): "Started by the routine Weekly scan · Mon 8:00". */
export function V5RoutineOriginLine({ origin, now }: { origin: V5RoutineOriginInfo; now?: Date }) {
  return (
    <p data-testid="v5-routine-origin" className="flex items-center justify-center gap-1.5 text-label text-muted-foreground">
      <Workflow className="size-3.5 shrink-0" aria-hidden="true" />
      <span className="min-w-0 truncate">
        Started by the routine <span className="font-semibold text-foreground">{origin.name}</span>
        {origin.startedAt && <> · {routineStartLabel(origin.startedAt, now)}</>}
      </span>
    </p>
  )
}

/** Reads the session's source once and draws the line when a routine started it. */
export function V5RoutineOrigin({ workspaceId, agentId, sessionId }: { workspaceId?: string | null; agentId: string; sessionId: string }) {
  const query = useQuery({
    queryKey: ["chat-v5", "session-source", workspaceId, agentId, sessionId],
    enabled: !!workspaceId && !!agentId && !!sessionId,
    staleTime: 5 * 60_000,
    retry: false,
    queryFn: async ({ signal }) => {
      const res = await apiFetch(`/api/v1/agents/${encodeURIComponent(agentId)}/chats?workspace_id=${encodeURIComponent(workspaceId ?? "")}&chat_id=${encodeURIComponent(sessionId)}&source=1`, { signal })
      if (!res.ok) return null
      const rows: unknown = await res.json()
      return Array.isArray(rows) ? routineOriginOf((rows as ChatTreeThread[]).find((row) => row.id === sessionId)) : null
    },
  })
  return query.data ? <V5RoutineOriginLine origin={query.data} /> : null
}
