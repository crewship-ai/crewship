"use client"

import { useEffect, useLayoutEffect, useRef, useState } from "react"
import { Download } from "lucide-react"
import { Button } from "@/components/ui/button"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"
import { editorBrowserRequirement } from "@/lib/mooring/editor-browser"
import { createNativeDocumentClient, NativeExportError } from "@/lib/mooring/native-document-client"
import { downloadWord, saveWordDownload, wordDownloadedText, wordDownloadRefusal, WORD_DOWNLOAD_PREPARING } from "@/lib/word-download"
import { ContentPreview } from "./content-preview"

function refusal(cause: unknown): string {
  const reason = cause instanceof NativeExportError ? cause.reason : undefined
  if (reason === "forbidden") return "You can no longer read this Sheet, so it cannot be downloaded."
  if (reason === "too_large") return "This workbook is too large to download as .xlsx."
  if (reason === "busy") return "The server is preparing other downloads. Try again in a moment."
  return "The workbook could not be downloaded. The Sheet itself did not change."
}

/**
 * Stands where the Word or Sheet editor would be in a browser that can't run it (Firefox, Safari). It says where the
 * document opens, shows the prepared picture of its beginning, and gives the last saved version as a file.
 */
export function EditorBrowserNotice({ workspaceId, pageId, application, mayDownload, revision, onStatus }: {
  workspaceId: string; pageId: string; application?: string
  /** The person may open the document, so its file is theirs to take. */
  mayDownload: boolean
  revision?: string
  onStatus?: (status: NativeCraftHostStatus) => void
}) {
  const [busy, setBusy] = useState(false)
  const [note, setNote] = useState<{ text: string; alert: boolean }>()
  const lifetime = useRef<AbortController | null>(null)
  // Before the button can be pressed: an effect that runs after the paint would let a quick press do nothing.
  useLayoutEffect(() => {
    const controller = lifetime.current = new AbortController()
    return () => controller.abort()
  }, [])
  // Nothing is opening: whatever waits for the editor stops waiting.
  const report = useRef(onStatus)
  report.current = onStatus
  useEffect(() => { report.current?.({ ready: false, dirty: false, canEdit: false, editing: false, holder: null, holderIsMe: false, openProposals: 0, recoveredDrafts: 0 }) }, [])
  const download = async () => {
    const signal = lifetime.current?.signal
    if (busy || !signal) return
    setBusy(true)
    setNote({ alert: false, text: "Preparing the .xlsx… a large workbook can take a minute." })
    const client = createNativeDocumentClient({ workspaceId, pageId })
    try {
      await client.open(signal)
      const file = await client.exportXlsx(signal)
      if (signal.aborted) return
      const url = URL.createObjectURL(file.blob)
      const link = document.createElement("a")
      link.href = url
      link.download = file.filename
      link.click()
      setTimeout(() => URL.revokeObjectURL(url), 0)
      setNote({ alert: false, text: `Downloaded version ${file.version}.${file.uncalculated ? " Some totals in it may be missing or wrong." : ""}` })
    } catch (cause) {
      if (!signal.aborted) setNote({ alert: true, text: refusal(cause) })
    } finally {
      client.close()
      if (!signal.aborted) setBusy(false)
    }
  }
  const downloadDocument = async () => {
    const signal = lifetime.current?.signal
    if (busy || !signal) return
    setBusy(true)
    setNote({ alert: false, text: WORD_DOWNLOAD_PREPARING })
    try {
      const file = await downloadWord({ workspaceId, pageId, signal })
      if (signal.aborted) return
      saveWordDownload(file)
      setNote({ alert: false, text: wordDownloadedText(file) })
    } catch (cause) {
      if (!signal.aborted) setNote({ alert: true, text: wordDownloadRefusal(cause) })
    } finally {
      if (!signal.aborted) setBusy(false)
    }
  }
  const sheet = application === "gridcraft"
  const word = application === "wordcraft"
  return <div data-testid="editor-browser-notice" className="flex min-h-0 flex-1 flex-col gap-3 overflow-auto p-4">
    <p role="alert" className="text-sm">{editorBrowserRequirement()}</p>
    {sheet && mayDownload && <Button type="button" variant="outline" size="sm" disabled={busy} onClick={() => void download()} className="self-start coarse:min-h-[44px]">
      <Download className="size-4" aria-hidden />Download as Excel file
    </Button>}
    {word && mayDownload && <Button type="button" variant="outline" size="sm" disabled={busy} onClick={() => void downloadDocument()} className="self-start coarse:min-h-[44px]">
      <Download className="size-4" aria-hidden />Download as Word file
    </Button>}
    {note && <p role={note.alert ? "alert" : "status"} className="text-sm text-muted-foreground">{note.text}</p>}
    <ContentPreview workspaceId={workspaceId} pageRef={`@${pageId}`} revision={revision} waiting={null}
      fallback={<p className="p-4 text-sm text-muted-foreground">No preview of this document.</p>}
      className={sheet ? "h-80 w-full shrink-0 rounded-card border" : "aspect-[1/1.414] w-full max-w-xl shrink-0 rounded-card border"} />
  </div>
}
