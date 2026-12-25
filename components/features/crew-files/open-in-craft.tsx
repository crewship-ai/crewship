"use client"

import { useEffect, useRef, useState, type ReactNode } from "react"
import { useGuardedRouter as useRouter } from "@/hooks/use-navigation-guard"
import { FileSpreadsheet, Folder, type LucideIcon } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Spinner } from "@/components/ui/spinner"
import { apiFetch } from "@/lib/api-fetch"
import { chatCraftApp, craftAppReady } from "@/lib/crew-files/chat-document"
import { attachCopyToChat } from "@/lib/crew-files/attach-copy"
import { type ChatAttachment } from "@/lib/crew-files/origins"
import { useDocumentsAvailability } from "@/hooks/use-documents-availability"
import { fileKindIcon } from "./file-kind"
import { useWorkbookImporter } from "@/components/features/chat/artifact-context/sheet/use-workbook-importer"
import { workbookUploadLimitBytes, WORKBOOK_REFUSAL } from "@/components/features/chat/artifact-context/sheet/workbook-upload"

interface Source {
  workspaceId: string
  chatId?: string
  download: string
  name: string
  fail: (error: unknown, prefix: string) => void
  /** Shows the new Sheet where the person is (beside the chat); absent, its editor page opens. */
  onOpen?: (pageId: string) => void
}

/** The source stays in Files. A new Sheet starts with the exact downloaded workbook. */
function useOpenWorkbook({ workspaceId, chatId, download, name, fail, onOpen }: Source) {
  const importWorkbook = useWorkbookImporter(workspaceId)
  const router = useRouter()
  const [opening, setOpening] = useState(false)
  const pending = useRef<AbortController | null>(null)
  useEffect(() => () => pending.current?.abort(), [])
  const open = async () => {
    if (pending.current || !importWorkbook) return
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
      if (onOpen) {
        pending.current = null
        setOpening(false)
        onOpen(pageId)
        return
      }
      // Stay in this tab so the editor can finish an unanswered lease release.
      router.push(`/pages/craft/editor?${new URLSearchParams({ page_id: pageId, workspace_id: workspaceId })}`)
    } catch (error) {
      if (controller.signal.aborted) return
      pending.current = null
      setOpening(false)
      fail(error, "It couldn’t be opened in GridCraft: ")
    }
  }
  return { available: importWorkbook !== null, opening, open }
}

export default function OpenInGridCraft({ className, ...source }: Source & { className: string }) {
  const { available, opening, open } = useOpenWorkbook(source)
  if (!available) return null
  return <button type="button" onClick={() => void open()} disabled={opening} className={className}>
    {opening ? <Spinner className="size-3" /> : <Folder className="size-3" aria-hidden />}Open in GridCraft
  </button>
}

/** In place of a preview: what the file can be opened as, one button, and why it did not open. */
function Opener({ icon: Icon, text, label, opening, failed, open }: { icon: LucideIcon; text: string; label: string; opening: boolean; failed: string | null; open: () => void }) {
  return <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 p-6 text-center">
    <Icon className="size-8 text-muted-foreground" aria-hidden />
    <p className="max-w-xs text-sm text-muted-foreground">{text}</p>
    <Button type="button" size="sm" className="coarse:min-h-[44px]" disabled={opening} onClick={open}>
      {opening && <Spinner className="size-3.5" />}{opening ? "Opening…" : label}
    </Button>
    {failed && <p role="alert" className="max-w-xs text-sm text-destructive">{failed}</p>}
  </div>
}

const sentence = (error: unknown) => error instanceof Error && error.message ? error.message : "Try again."

/** A workbook opens as a Sheet. Where no Sheet can be made, the fallback says what else to do. */
export function WorkbookOpener({ fallback, ...source }: Omit<Source, "fail"> & { fallback: ReactNode }) {
  const [failed, setFailed] = useState<string | null>(null)
  const { available, opening, open } = useOpenWorkbook({ ...source, fail: (error, prefix) => setFailed(prefix + sentence(error)) })
  if (!available) return fallback
  return <Opener icon={FileSpreadsheet} text="Open this workbook as a Sheet to see and edit it. The original file stays as it is." label="Open as a Sheet"
    opening={opening} failed={failed} open={() => { setFailed(null); void open() }} />
}

/**
 * A Word, CAD, FigCraft or presentation file the agent made. A copy is attached to this chat, for the chat only,
 * and opens there as the chat's own document; the same file always opens the same document.
 */
export function ChatDocumentOpener({ workspaceId, agentId, chatId, download, name, onAttached, fallback }: {
  workspaceId: string; agentId: string; chatId?: string; download: string; name: string; onAttached: (att: ChatAttachment) => void; fallback: ReactNode
}) {
  const app = chatCraftApp(name)
  const availability = useDocumentsAvailability(workspaceId)
  const [opening, setOpening] = useState(false)
  const [failed, setFailed] = useState<string | null>(null)
  const pending = useRef<AbortController | null>(null)
  useEffect(() => () => pending.current?.abort(), [])
  if (!app || !chatId || !craftAppReady(app, availability)) return fallback

  const open = async () => {
    if (pending.current) return
    const controller = pending.current = new AbortController()
    setOpening(true); setFailed(null)
    try {
      const att = await attachCopyToChat({ workspaceId, agentId, chatId, download, name, signal: controller.signal })
      if (!controller.signal.aborted) onAttached(att)
    } catch (error) {
      if (!controller.signal.aborted) setFailed(`It couldn’t be opened: ${sentence(error)}`)
    } finally {
      if (pending.current === controller) { pending.current = null; if (!controller.signal.aborted) setOpening(false) }
    }
  }
  return <Opener icon={fileKindIcon(name)} text={`Open this file in ${app.label} to see and edit a copy in this chat. The original file stays as it is.`} label={`Open in ${app.label}`}
    opening={opening} failed={failed} open={() => void open()} />
}
