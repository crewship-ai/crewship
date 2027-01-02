"use client"

import { useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { ShareDialog } from "@/components/features/artifacts-library/sharing/share-dialog"
import { libraryItems } from "@/components/features/artifacts-library/library-items"
import { usePage } from "@/hooks/use-pages"

/** Opens Share for a document the person owns, where they can give this chat's agent Edit. */
export function ShareWithAgent({ workspaceId, pageId }: { workspaceId: string; pageId: string }) {
  const [open, setOpen] = useState(false)
  const { page } = usePage(workspaceId, `@${pageId}`)
  const client = useQueryClient()
  if (!page) return null
  const change = (next: boolean) => {
    setOpen(next)
    // What was just shared shows on the switch at once.
    if (!next) void client.invalidateQueries({ queryKey: ["sheet-agent-access", workspaceId, pageId] })
  }
  return <>
    <Button type="button" variant="link" size="sm" className="h-auto p-0 text-xs coarse:min-h-[44px]" onClick={() => setOpen(true)}>Share</Button>
    {open && <ShareDialog workspaceId={workspaceId} item={libraryItems([page])[0]} open onOpenChange={change} />}
  </>
}
