"use client"

import { V5NewChatPage, type V5NewChatPageProps } from "./new-chat/v5-new-chat-page"
import { useWorkbookImporter } from "../artifact-context/sheet/use-workbook-importer"
import { handOffFiles } from "./composer/handed-off-files"

/**
 * The New chat page as the chat page mounts it: with the workbook importer
 * (N5a), which only exists while the page is open, so nothing about it is
 * read on a page that never opens New chat.
 */
export function V5NewChatHost(props: Omit<V5NewChatPageProps, "importWorkbook">) {
  const importWorkbook = useWorkbookImporter(props.workspaceId)
  return (
    <div className="h-full overflow-y-auto" data-testid="v5-new-chat-host">
      <V5NewChatPage {...props} importWorkbook={importWorkbook}
        onRestrictedMember={props.onRestrictedMember && ((draft) => {
          // N5a: the draft chat's composer picks these up and uploads them there.
          handOffFiles(draft.agentId, draft.files)
          props.onRestrictedMember?.(draft)
        })} />
    </div>
  )
}

/** `/chat?new=1&agent=<slug|id>` (or `/chat/<slug>?new=1`): the New chat page, with that agent preselected. */
export function readNewChatRoute(search: string, pathSlug: string | null): { agent: string | null } | null {
  const q = new URLSearchParams(search)
  if (q.get("new") !== "1") return null
  // Existing deep links can carry a prompt, Page context, or a proposal
  // into a new agent thread. Its composer owns that handoff.
  if (q.get("prompt") || q.get("page") || q.get("propose")) return null
  return { agent: q.get("agent") || pathSlug || null }
}

/** The address of the New chat page, keeping the workspace parameter. */
export function newChatHref(agent: string | null | undefined, currentSearch: string): string {
  const q = new URLSearchParams({ new: "1" })
  if (agent) q.set("agent", agent)
  const ws = new URLSearchParams(currentSearch).get("workspace_id")
  if (ws) q.set("workspace_id", ws)
  return `/chat?${q}`
}
