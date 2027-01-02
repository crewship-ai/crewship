import { useCallback, useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api-fetch"
import { sheetAgentAccessKey } from "../sheet/use-sheet-agent-access"

/**
 * Turns the agent's edits of a document it created in this chat off or on. The
 * server keeps the choice for every message and device, and applies it at once,
 * also to a change the agent has already started.
 */
export function useSetAgentEdits(workspaceId: string | null | undefined, chatId: string | null | undefined) {
  const client = useQueryClient()
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const set = useCallback(async (pageId: string, allowed: boolean) => {
    if (!workspaceId || !chatId) return
    setSaving(true); setError(null)
    try {
      const response = await apiFetch(`/api/v1/pages/${encodeURIComponent("@" + pageId)}/craft/agent-access?${new URLSearchParams({ workspace_id: workspaceId })}`, {
        method: "PUT", cache: "no-store", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ chat_id: chatId, allowed }),
      })
      if (!response.ok) throw Error("agent_edits_not_saved")
    } catch {
      setError(allowed ? "Agent edits could not be turned on. Try again." : "Agent edits could not be turned off. Try again.")
    } finally {
      // The switch shows what the server says, whatever became of the request.
      await client.invalidateQueries({ queryKey: sheetAgentAccessKey(workspaceId, pageId, chatId) })
      setSaving(false)
    }
  }, [client, workspaceId, chatId])
  return { set, saving, error }
}
