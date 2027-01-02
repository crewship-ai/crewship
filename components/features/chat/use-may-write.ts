import { useCallback, useEffect, useState } from "react"

import { apiFetch } from "@/lib/api-fetch"
import type { ChatTreeThread } from "./chat-tree-data"

/** Whether the viewer may write in the open chat. `failed` can be asked again. */
export type MayWrite = "yes" | "no" | "checking" | "failed"

const answer = (thread: ChatTreeThread): MayWrite => (thread.caller_can_write === false ? "no" : "yes")

/**
 * The right to write in the open chat, known before a message field is shown.
 *
 * The chat's own row says it. A chat opened by a link may not be on the loaded
 * page of the list, so the server is then asked for that one row. The answer is
 * kept: moving the list to another kind of chats takes the row away, not the right.
 */
export function useMayWrite({ workspaceId, agentId, sessionId, row, created, listed }: {
  workspaceId: string | null | undefined
  agentId: string | undefined
  sessionId: string | null
  row: ChatTreeThread | null
  /** Started on this page, so the server may have no row yet. */
  created: boolean
  /** The list has been read; before that the row may still arrive with it. */
  listed: boolean
}): { mayWrite: MayWrite; retry: () => void } {
  const key = workspaceId && agentId && sessionId ? `${workspaceId}:${agentId}:${sessionId}` : null
  const [known, setKnown] = useState<{ key: string; value: MayWrite } | null>(null)
  const told = row ? answer(row) : created ? "yes" : null
  if (key && told && (known?.key !== key || known.value !== told)) setKnown({ key, value: told })
  const value = told ?? (known && known.key === key ? known.value : "checking")

  const ask = key !== null && listed && value === "checking"
  useEffect(() => {
    if (!ask || !key || !workspaceId || !agentId || !sessionId) return
    let current = true
    const settle = (next: MayWrite) => { if (current) setKnown({ key, value: next }) }
    void (async () => {
      try {
        const res = await apiFetch(`/api/v1/agents/${encodeURIComponent(agentId)}/chats?${new URLSearchParams({ workspace_id: workspaceId, chat_id: sessionId })}`)
        const rows: unknown = res.ok ? await res.json() : null
        if (!Array.isArray(rows)) return settle("failed")
        const found = (rows as ChatTreeThread[]).find((t) => t.id === sessionId)
        // No such chat for this person: there is nobody else's chat to protect, and the server decides about a first message.
        settle(found ? answer(found) : "yes")
      } catch {
        settle("failed")
      }
    })()
    return () => { current = false }
  }, [ask, key, workspaceId, agentId, sessionId])

  const retry = useCallback(() => setKnown(null), [])
  return { mayWrite: value, retry }
}
