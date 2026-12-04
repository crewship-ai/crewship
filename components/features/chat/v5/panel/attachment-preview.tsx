"use client"

import { useEffect, useState } from "react"
import { Download, FileText, X } from "lucide-react"

import { Button } from "@/components/ui/button"
import { FilePreview } from "../../files/file-preview"
import { apiFetch } from "@/lib/api-fetch"
import { withWorkspace } from "@/lib/admin-api"
import { parseMessageAttachments, type MessageAttachment } from "@/lib/chat-v5-api"
import type { ChatTurn } from "@/hooks/use-chat"

/** A file the person sent, opened from its tile in the thread (V15). */
export interface V5AttachmentTarget {
  path: string
  name: string
  contentType: string
  /** The permission-checked preview route of the saved message (`preview_url`), with the workspace. */
  src: string
}

/**
 * The saved attachment behind a tile's path, newest message first. Null when no
 * saved message records it (an upload still in flight): the caller falls back
 * to the Files tab.
 */
export function findAttachmentTarget(turns: readonly ChatTurn[], path: string, workspaceId?: string | null): V5AttachmentTarget | null {
  for (let i = turns.length - 1; i >= 0; i--) {
    const turn = turns[i]
    if (turn.role !== "user") continue
    const hit: MessageAttachment | undefined = parseMessageAttachments(turn.metadata).find((a) => a.path === path)
    if (hit) {
      return {
        path,
        name: hit.filename || path.split("/").at(-1) || "File",
        contentType: hit.content_type,
        src: workspaceId ? withWorkspace(hit.preview_url, workspaceId) : hit.preview_url,
      }
    }
  }
  return null
}

type Loaded = { src: string; url: string; type: string; bytes: Uint8Array<ArrayBuffer> } | { src: string; failed: true }

const INLINE_IMAGE = /^image\/(png|jpeg|gif|webp)$/
/** Only types shown inline are fetched when the preview opens; anything else downloads on request. */
export function previewableType(contentType: string): boolean {
  const type = contentType.split(";")[0].trim().toLowerCase()
  return INLINE_IMAGE.test(type) || type === "application/pdf"
}

/** Fetches the attachment through the permission-checked route and hands it to the browser as a download. */
async function downloadAttachment(target: V5AttachmentTarget): Promise<void> {
  const response = await apiFetch(target.src)
  if (!response.ok) throw new Error(String(response.status))
  const url = URL.createObjectURL(await response.blob())
  try {
    const link = document.createElement("a")
    link.href = url
    link.download = target.name
    document.body.appendChild(link)
    link.click()
    link.remove()
  } finally {
    setTimeout(() => URL.revokeObjectURL(url), 0)
  }
}

/**
 * V15: the attachment in the right panel's document host. Images and PDFs show
 * inline; anything else offers Download. The bytes come through the same
 * permission-checked route the tile's thumbnail uses, never a raw file path.
 * Close carries `aria-label="Close preview"`, so Escape in the panel closes it
 * through ChatPanel's viewer close.
 */
export function V5AttachmentPreview({ target, onClose }: { target: V5AttachmentTarget; onClose: () => void }) {
  const [loaded, setLoaded] = useState<Loaded | null>(null)
  const [downloadFailed, setDownloadFailed] = useState(false)
  const inline = previewableType(target.contentType)
  useEffect(() => {
    if (!inline) return
    let objectUrl: string | undefined
    const abort = new AbortController()
    void (async () => {
      try {
        const response = await apiFetch(target.src, { signal: abort.signal })
        if (!response.ok) throw new Error(String(response.status))
        const blob = await response.blob()
        const bytes = new Uint8Array(await blob.arrayBuffer())
        if (abort.signal.aborted) return
        objectUrl = URL.createObjectURL(blob)
        setLoaded({ src: target.src, url: objectUrl, type: blob.type || target.contentType, bytes })
      } catch {
        if (!abort.signal.aborted) setLoaded({ src: target.src, failed: true })
      }
    })()
    return () => {
      abort.abort()
      if (objectUrl) URL.revokeObjectURL(objectUrl)
    }
  }, [target.src, target.contentType, inline])

  const current = loaded?.src === target.src ? loaded : null
  const ready = current && "url" in current ? current : null
  const image = ready && INLINE_IMAGE.test(ready.type)
  const pdf = ready && ready.type === "application/pdf"

  return <div data-testid="v5-attachment-preview" className="flex min-h-0 flex-1 flex-col bg-sidebar">
    <header className="flex h-12 shrink-0 items-center gap-2 border-b px-3">
      <FileText className="size-4 shrink-0 text-muted-foreground" aria-hidden />
      <h2 className="min-w-0 flex-1 truncate text-sm font-semibold" title={target.name}>{target.name}</h2>
      {ready && <Button asChild size="sm" variant="ghost" className="coarse:min-h-[44px]">
        <a href={ready.url} download={target.name}><Download className="size-3.5" aria-hidden />Download</a>
      </Button>}
      {!inline && <Button type="button" size="sm" variant="ghost" className="coarse:min-h-[44px]"
        onClick={() => { setDownloadFailed(false); downloadAttachment(target).catch(() => setDownloadFailed(true)) }}>
        <Download className="size-3.5" aria-hidden />Download
      </Button>}
      <Button type="button" size="icon" variant="ghost" aria-label="Close preview" onClick={onClose} className="size-8 coarse:size-[44px]">
        <X className="size-4" aria-hidden />
      </Button>
    </header>
    <div className="flex min-h-0 flex-1 items-center justify-center overflow-auto p-3">
      {!inline ? <p role={downloadFailed ? "alert" : undefined} className="text-center text-xs text-muted-foreground">
          {downloadFailed ? "This file couldn’t be downloaded. You may no longer have access to it." : "No preview for this file type. Use Download to open it."}
        </p>
        : !current ? <p role="status" className="text-xs text-muted-foreground">Loading…</p>
        : !ready ? <p role="alert" className="text-xs text-muted-foreground">This file couldn’t be opened. You may no longer have access to it.</p>
        : image ? <img src={ready.url} alt={target.name} className="max-h-full max-w-full rounded-md object-contain shadow-[0_0_0_0.5px_var(--border)]" />
        // pdf.js on a canvas, as the Files tab does: the CSP's frame-src admits no blob: frame, so the browser's
        // own viewer in an iframe showed a blocked page. The bytes are the ones already read for Download.
        : pdf ? <div className="size-full min-h-[60vh] self-stretch"><FilePreview url={target.src} name={target.name} onClose={onClose} showHeader={false} bytes={ready.bytes} /></div>
        : <p className="text-center text-xs text-muted-foreground">No preview for this file type. Use Download to open it.</p>}
    </div>
  </div>
}
