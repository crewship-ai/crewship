import { apiFetch } from "@/lib/api-fetch"
import { announceChatAttachments } from "./live-events"
import { toChatAttachment, type ChatAttachment } from "./origins"

/**
 * Attaches a copy of an agent's file to the chat, for the chat only. The same name and bytes always give the same
 * attachment, so opening a file again opens the same document, and the original file never changes.
 */
export async function attachCopyToChat({ workspaceId, agentId, chatId, download, name, signal }: {
  workspaceId: string; agentId: string; chatId: string; download: string; name: string; signal?: AbortSignal
}): Promise<ChatAttachment> {
  const response = await apiFetch(download, { signal, cache: "no-store", redirect: "error" })
  if (response.status !== 200) throw new Error("The file could not be downloaded from Files.")
  const form = new FormData()
  form.append("file", new File([await response.blob()], name))
  form.append("share", "chat")
  const url = `/api/v1/agents/${encodeURIComponent(agentId)}/chats/${encodeURIComponent(chatId)}/attachments?${new URLSearchParams({ workspace_id: workspaceId })}`
  const stored = await apiFetch(url, { method: "POST", body: form, signal })
  const row: Record<string, unknown> = await stored.json().catch(() => ({}))
  if (!stored.ok || typeof row.id !== "string" || !row.id) throw new Error(typeof row.error === "string" ? row.error : "The copy for this chat could not be saved.")
  announceChatAttachments(chatId)
  return toChatAttachment(row, chatId)
}
