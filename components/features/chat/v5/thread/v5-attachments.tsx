"use client"

import { useEffect, useRef, useState, type ReactNode } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { FileSpreadsheet, FileText, Image as ImageIcon, Lock } from "lucide-react"
import { isSheetFileName } from "../../artifact-context/sheet/sheet-icon"
import { cn } from "@/lib/utils"
import { renderPdfThumbnail } from "./v5-pdf-thumb"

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

/** A PDF tile's thumbnail width in CSS pixels (w-30). */
const PDF_THUMB_WIDTH = 120

/**
 * The bytes behind a saved attachment's preview route, as an object URL. The
 * route needs the session (cookie or bearer), so it is read through apiFetch,
 * never put in an <img> as is. An image answer becomes the preview; a PDF
 * becomes a picture of its first page (`kind: "pdf"`).
 */
export function useAttachmentPreview(src: string | undefined, kind: "image" | "pdf" = "image"): string | undefined {
  const [url, setUrl] = useState<string>()
  useEffect(() => {
    if (!src) return
    let objectUrl: string | undefined
    const abort = new AbortController()
    void (async () => {
      try {
        const response = await apiFetch(src, { signal: abort.signal })
        if (!response.ok) return
        let blob: Blob | null = await response.blob()
        if (kind === "pdf") blob = abort.signal.aborted ? null : await renderPdfThumbnail(await blob.arrayBuffer(), PDF_THUMB_WIDTH)
        else if (!/^image\/(png|jpeg|gif|webp)$/.test(blob.type)) blob = null
        if (abort.signal.aborted || !blob) return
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
  }, [src, kind])
  return url
}

/** True once the element has come near the viewport (at once where IntersectionObserver is missing). */
function useNearViewport<T extends Element>(): [React.RefObject<T | null>, boolean] {
  const ref = useRef<T>(null)
  const [near, setNear] = useState(false)
  useEffect(() => {
    if (near) return
    if (typeof IntersectionObserver === "undefined") { setNear(true); return }
    const el = ref.current
    if (!el) return
    const observer = new IntersectionObserver((entries) => { if (entries.some((e) => e.isIntersecting)) setNear(true) }, { rootMargin: "200px" })
    observer.observe(el)
    return () => observer.disconnect()
  }, [near])
  return [ref, near]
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
  if (n < 1e3) return `${Math.max(0, Math.round(n))} B`
  return `${Math.round(n / 1e3)} KB`
}

/**
 * A file name on one line: a long name is cut in the middle and keeps its
 * extension ("quarterly-rep….xlsx"). The full name is the title and what a
 * screen reader hears.
 */
export function FileName({ name, className }: { name: string; className?: string }) {
  const dot = name.lastIndexOf(".")
  const ext = dot > 0 && name.length - dot <= 8 ? name.slice(dot) : ""
  const stem = ext ? name.slice(0, dot) : name
  return (
    <span title={name} data-testid="v5-attachment-name" className={cn("flex min-w-0 max-w-full whitespace-nowrap text-label font-medium text-foreground", className)}>
      <span aria-hidden="true" className="min-w-0 truncate">{stem}</span>
      {ext && <span aria-hidden="true" className="shrink-0">{ext}</span>}
      <span className="sr-only">{name}</span>
    </span>
  )
}

/** Type and size: one chip that never wraps. */
function MetaChip({ icon, meta }: { icon: ReactNode; meta: string }) {
  return (
    <span className="inline-flex shrink-0 items-center gap-1.5 whitespace-nowrap text-micro text-muted-foreground">
      {icon}
      <span data-testid="v5-attachment-meta" className="whitespace-nowrap rounded border px-1 font-medium">{meta}</span>
    </span>
  )
}

/** Type and size, as the tile's chip says them: "PNG · 179 B". */
export function fileMeta(file: Pick<V5Attachment, "name" | "contentType" | "size">): string {
  return [attachmentType(file.name, file.contentType), file.size !== undefined ? formatBytes(file.size) : ""].filter(Boolean).join(" · ")
}

/** One file's tile: a preview when there is one, else name, type and size. */
function Tile({ file }: { file: V5Attachment }) {
  const fetched = useAttachmentPreview(!file.previewUrl && file.previewSrc && file.contentType?.startsWith("image/") ? file.previewSrc : undefined)
  // A PDF's first page is drawn only when its tile comes near the screen: pdf.js and the bytes load lazily.
  const pdf = file.contentType === "application/pdf" && !!file.previewSrc
  const [tileRef, near] = useNearViewport<HTMLSpanElement>()
  const pdfThumb = useAttachmentPreview(pdf && near ? file.previewSrc : undefined, "pdf")
  const preview = file.previewUrl ?? fetched
  const image = IMAGE.test(file.name) || !!file.contentType?.startsWith("image/")
  const meta = fileMeta(file)
  const Icon = image ? ImageIcon : isSheetFileName(file.name) ? FileSpreadsheet : FileText
  if (image && preview) return <span className="block overflow-hidden rounded-[var(--bubble-radius)] border"><img src={preview} alt={file.name} data-testid="v5-attachment-preview" className="block max-h-48 max-w-64 object-cover" /></span>
  if (pdfThumb) return (
    <span className="flex w-40 max-w-full flex-col overflow-hidden rounded-xl border bg-background text-left">
      <img src={pdfThumb} alt={`First page of ${file.name}`} data-testid="v5-attachment-pdf-thumb" className="block h-24 w-full border-b bg-white object-cover object-top" />
      <span className="flex min-w-0 flex-col gap-1 p-2">
        <FileName name={file.name} />
        <MetaChip icon={<FileText className="size-3.5 shrink-0" aria-hidden="true" />} meta={meta} />
      </span>
    </span>
  )
  return (
    <span ref={tileRef} data-testid="v5-attachment-tile" className="flex h-28 w-max min-w-30 max-w-60 flex-col justify-between gap-3 rounded-xl border bg-background p-3 text-left">
      <FileName name={file.name} />
      <MetaChip icon={<Icon className={cn("size-3.5 shrink-0", isSheetFileName(file.name) && "text-sheet")} aria-hidden="true" />} meta={meta} />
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
            // Named by the file, never by its stored path (an internal id).
            <li key={file.path} title={file.name} aria-label={`${file.name} · ${fileMeta(file)}`} className="min-w-0 max-w-full">
              {opens ? (
                <button type="button" onClick={() => onOpenAttachment(file.path)} aria-label={`Open ${file.name} · ${fileMeta(file)}`}
                  className={cn(frame, "transition-colors [&:hover>span]:border-line-strong focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50")}>
                  {body}
                </button>
              ) : restricted ? (
                <button type="button" onClick={() => setExplained(true)} aria-label={`${file.name} · ${fileMeta(file)} · can’t open here`}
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
