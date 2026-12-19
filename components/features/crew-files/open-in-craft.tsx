"use client"

import { useEffect, useRef, useState } from "react"
import { useRouter } from "next/navigation"
import { Folder } from "lucide-react"
import { Spinner } from "@/components/ui/spinner"
import { apiFetch } from "@/lib/api-fetch"
import { useWorkbookImporter } from "@/components/features/chat/artifact-context/sheet/use-workbook-importer"
import { workbookUploadLimitBytes, WORKBOOK_REFUSAL } from "@/components/features/chat/artifact-context/sheet/workbook-upload"

/** The source stays in Files. A new Sheet starts with the exact downloaded workbook. */
export default function OpenInGridCraft({ workspaceId, chatId, download, name, className, fail }: {
  workspaceId: string
  chatId?: string
  download: string
  name: string
  className: string
  fail: (error: unknown, prefix: string) => void
}) {
  const importWorkbook = useWorkbookImporter(workspaceId)
  const router = useRouter()
  const [opening, setOpening] = useState(false)
  const pending = useRef<AbortController | null>(null)
  useEffect(() => () => pending.current?.abort(), [])
  if (!importWorkbook) return null

  const open = async () => {
    if (pending.current) return
    const controller = pending.current = new AbortController()
    setOpening(true)
    try {
      const response = await apiFetch(download, { signal: controller.signal, cache: "no-store", redirect: "error" })
      if (response.status !== 200) throw new Error("The workbook could not be downloaded from Files.")
      if (Number(response.headers.get("Content-Length")) > workbookUploadLimitBytes()) {
        await response.body?.cancel()
        throw new Error(WORKBOOK_REFUSAL.too_large)
      }
      const file = new File([await response.blob()], name)
      // Stop an obsolete download before creating anything. Once the write
      // starts, let creation finish confirming and releasing its own lease.
      if (controller.signal.aborted) return
      const pageId = await importWorkbook(chatId, file)
      if (controller.signal.aborted) return
      // Stay in this tab so the editor can finish an unanswered lease release.
      router.push(`/pages/craft/editor?${new URLSearchParams({ page_id: pageId, workspace_id: workspaceId })}`)
    } catch (error) {
      if (controller.signal.aborted) return
      pending.current = null
      setOpening(false)
      fail(error, "It couldn’t be opened in GridCraft: ")
    }
  }
  return <button type="button" onClick={() => void open()} disabled={opening} className={className}>
    {opening ? <Spinner className="size-3" /> : <Folder className="size-3" aria-hidden />}Open in GridCraft
  </button>
}
