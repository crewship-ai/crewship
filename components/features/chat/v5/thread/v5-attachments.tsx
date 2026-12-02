"use client"

import { useEffect, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { FileSpreadsheet, FileText, Image as ImageIcon, Lock } from "lucide-react"
import { isSheetFileName } from "../../artifact-context/sheet/sheet-icon"
import { cn } from "@/lib/utils"

export interface V5Attachment {
  /** The path the agent got (attachments/…); the card's identity. */
  path: string
  name: string
  /** Bytes, when known (a just-sent file); history carries only the name. */
  size?: number
  /** An object or data URL the browser already holds, for an image preview. */
  previewUrl?: string
  /** The saved message's record (V15): its MIME type, and the permission-checked preview route for an image. */
  contentType?: string
  previewSrc?: string
}

/**
 * The bytes behind a saved attachment's preview route, as an object URL. The
 * route needs the session (cookie or bearer), so it is read through apiFetch,
 * never put in an <img> as is; only an image answer becomes a preview.
 */
export function useAttachmentPreview(src: string | undefined): string | undefined {
  const [url, setUrl] = useState<string>()
  useEffect(() => {
    if (!src) return
    let objectUrl: string | undefined
    const abort = new AbortController()
    void (async () => {
      try {
        const response = await apiFetch(src, { signal: abort.signal })
        if (!response.ok) return
        const blob = await response.blob()
        if (abort.signal.aborted || !/^image\/(png|jpeg|gif|webp)$/.test(blob.type)) return
        objectUrl = URL.createObjectURL(blob)
        setUrl(objectUrl)
      } catch {
        // No preview: the tile with name, type and size stays.
      }
    })()
    return () => {
      abort.abort()
      if (objectUrl) URL.revokeObjectURL(objectUrl)
      setUrl(undefined)
    }
  }, [src])
  return url
}

const IMAGE = /\.(png|jpe?g|gif|webp|heic|avif)$/i

/** "XLSX", "PDF", "PNG": the type a person reads, from the name. */
export function attachmentType(name: string, contentType?: string): string {
  const ext = name.includes(".") ? name.split(".").pop() ?? "" : ""
  if (ext) return ext.slice(0, 5).toUpperCase()
  const sub = contentType?.split("/")[1]?.split(/[;+]/)[0]
  return sub && sub !== "octet-stream" ? sub.slice(0, 5).toUpperCase() : "File"
}

export function formatBytes(n: number): string {
  if (n >= 1e6) return `${(n / 1e6).toFixed(1)} MB`
  return `${Math.max(1, Math.round(n / 1e3))} KB`
}

/** One file's tile: a preview when there is one, else name, type and size. */
function Tile({ file }: { file: V5Attachment }) {
  const fetched = useAttachmentPreview(!file.previewUrl && file.previewSrc && file.contentType?.startsWith("image/") ? file.previewSrc : undefined)
  const preview = file.previewUrl ?? fetched
  const image = IMAGE.test(file.name) || !!file.contentType?.startsWith("image/")
  const type = attachmentType(file.name, file.contentType)
  const meta = [type, file.size !== undefined ? formatBytes(file.size) : ""].filter(Boolean).join(" · ")
  const Icon = image ? ImageIcon : isSheetFileName(file.name) ? FileSpreadsheet : FileText
  if (image && preview) return <span className="block overflow-hidden rounded-[var(--bubble-radius)] border"><img src={preview} alt={file.name} data-testid="v5-attachment-preview" className="block max-h-48 max-w-64 object-cover" /></span>
  return (
    <span className="flex h-28 w-30 flex-col justify-between gap-3 rounded-xl border bg-background p-3 text-left">
      <span className="line-clamp-2 break-all text-label font-medium text-foreground">{file.name}</span>
      <span className="inline-flex items-center gap-1.5 text-micro text-muted-foreground">
        <Icon className={cn("size-3.5 shrink-0", isSheetFileName(file.name) && "text-sheet")} aria-hidden="true" />
        <span className="rounded border px-1 font-medium">{meta}</span>
      </span>
    </span>
  )
}

/** Why a file does not open here, said once and plainly (V15, P13). */
export const RESTRICTED_ATTACHMENT_NOTE = "Files don’t open in the side panel in this chat. Download them from Output files."

export interface V5AttachmentsProps {
  files: V5Attachment[]
  /** trusted: a click opens the file in the right panel. restricted: no panel. */
  executionProfile: "trusted" | "restricted" | "pending"
  /** Opens the file in the right panel (trusted only). */
  onOpenAttachment?: (path: string) => void
}

/**
 * Files sent with a message (PRD V15): a card per file with name, type and
 * size, and an image preview when the browser has one. Right-aligned above
 * the person's bubble, like Claude's attachment tile.
 *
 * In a trusted chat a card opens the file in the right panel. A restricted
 * chat has no panel: the card stays readable and says why it does not open,
 * rather than looking clickable and doing nothing.
 */
export function V5Attachments({ files, executionProfile, onOpenAttachment }: V5AttachmentsProps) {
  const [explained, setExplained] = useState(false)
  if (files.length === 0) return null
  const opens = executionProfile === "trusted" && !!onOpenAttachment
  const restricted = executionProfile === "restricted"
  return (
    <div className="flex flex-col items-end gap-1.5" data-testid="v5-attachments">
      <ul aria-label="Attached files" className="flex flex-wrap justify-end gap-2">
        {files.map((file) => {
          const body = <Tile file={file} />
          const frame = "block rounded-xl"
          return (
            <li key={file.path} title={file.path}>
              {opens ? (
                <button type="button" onClick={() => onOpenAttachment(file.path)} aria-label={`Open ${file.name}`}
                  className={cn(frame, "transition-colors [&:hover>span]:border-line-strong focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50")}>
                  {body}
                </button>
              ) : restricted ? (
                <button type="button" onClick={() => setExplained(true)} aria-label={`${file.name} · can’t open here`}
                  aria-describedby={explained ? `v5-att-note` : undefined}
                  className={cn(frame, "relative cursor-help focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50")}>
                  {body}
                  <Lock className="absolute right-2 top-2 size-3 text-muted-foreground" aria-hidden="true" />
                </button>
              ) : (
                <div className={frame}>{body}</div>
              )}
            </li>
          )
        })}
      </ul>
      {restricted && explained && <p id="v5-att-note" role="status" className="text-label text-muted-foreground">{RESTRICTED_ATTACHMENT_NOTE}</p>}
    </div>
  )
}
