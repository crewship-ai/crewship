"use client"

import { useState } from "react"
import { useQuery } from "@tanstack/react-query"
import { Square, Users } from "lucide-react"
import { Button } from "@/components/ui/button"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { apiFetch } from "@/lib/api-fetch"
import { V5StateBlock } from "./v5-state-block"

/** One agent still at work, or waiting to start, for this chat (GET /chats/{id}/handed-work). */
export interface HandedWork {
  id: string
  agent_name: string
  status: "PENDING" | "QUEUED" | "RUNNING"
  stopping: boolean
  /** The issue the work belongs to; it is stopped with its issue. */
  identifier?: string
  crew_id?: string
  can_stop: boolean
}

const RECHECK_MS = 5_000

function stateOf(work: HandedWork): string {
  if (work.stopping) return "stopping"
  const state = work.status === "RUNNING" ? "working" : "waiting to start"
  return work.identifier ? `${state} on ${work.identifier}` : state
}

/**
 * Who goes on after a stop. Stop ends only this chat's agent, so the agents it
 * handed work to are named here, each with its own Stop for a person who may
 * use it. Finished work is never listed and the notice goes with the last one.
 */
export function V5HandedWork({ chatId, workspaceId }: { chatId: string; workspaceId?: string | null }) {
  const [asked, setAsked] = useState<Record<string, "sending" | "failed" | undefined>>({})
  const query = useQuery({
    queryKey: ["chat-v5", "handed-work", workspaceId, chatId],
    enabled: !!workspaceId && !!chatId,
    retry: false,
    gcTime: 0,
    refetchInterval: ({ state }) => state.data && state.data.length === 0 ? false : RECHECK_MS,
    queryFn: async ({ signal }): Promise<HandedWork[]> => {
      const res = await apiFetch(`/api/v1/chats/${encodeURIComponent(chatId)}/handed-work?workspace_id=${encodeURIComponent(workspaceId ?? "")}`, { signal })
      if (res.status === 404 || res.status === 403) return []
      if (!res.ok) throw new Error(`handed work: ${res.status}`)
      const body = await res.json() as { items?: HandedWork[] }
      return Array.isArray(body.items) ? body.items : []
    },
  })
  const refetch = () => { void query.refetch() }
  useRealtimeEventSafe("assignment.updated", refetch)
  const work = query.data ?? []
  if (work.length === 0) return null

  const stop = async (item: HandedWork) => {
    setAsked((all) => ({ ...all, [item.id]: "sending" }))
    const path = item.identifier && item.crew_id
      ? `/api/v1/crews/${encodeURIComponent(item.crew_id)}/issues/${encodeURIComponent(item.identifier)}/stop`
      : `/api/v1/assignments/${encodeURIComponent(item.id)}/stop`
    const ok = await apiFetch(`${path}?workspace_id=${encodeURIComponent(workspaceId ?? "")}`, { method: "POST" }).then((res) => res.ok, () => false)
    if (ok) await query.refetch()
    setAsked((all) => ({ ...all, [item.id]: ok ? undefined : "failed" }))
  }

  return (
    <V5StateBlock icon={Users} tone="warn" testId="v5-handed-work"
      title={work.length === 1 ? "An agent this chat handed work to has not finished." : `${work.length} tasks this chat handed over have not finished.`}>
      <p>Stop ended only this chat’s agent.</p>
      <ul className="mt-2 flex flex-col gap-2">
        {work.map((item) => (
          <li key={item.id} className="flex flex-wrap items-center gap-x-3 gap-y-1">
            <span className="min-w-0 flex-1 basis-40 break-words"><span className="font-medium text-foreground">{item.agent_name}</span> · {stateOf(item)}</span>
            {item.can_stop && !item.stopping && (
              <Button size="sm" variant="outline" className="coarse:min-h-[44px]" disabled={asked[item.id] === "sending"}
                aria-label={item.identifier ? `Stop ${item.identifier}` : `Stop ${item.agent_name}`} onClick={() => { void stop(item) }}>
                <Square aria-hidden="true" />{item.identifier ? `Stop ${item.identifier}` : "Stop"}
              </Button>
            )}
            {asked[item.id] === "failed" && <span role="alert" className="basis-full text-destructive">The stop was not taken. Try again.</span>}
          </li>
        ))}
      </ul>
    </V5StateBlock>
  )
}
