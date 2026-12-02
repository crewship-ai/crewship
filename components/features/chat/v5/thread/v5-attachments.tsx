"use client"

import { useState } from "react"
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
}

const IMAGE = /\.(png|jpe?g|gif|webp|heic|avif)$/i

/** "XLSX", "PDF", "PNG": the type a person reads, from the name. */
export function attachmentType(name: string): string {
  const ext = name.includes(".") ? name.split(".").pop() ?? "" : ""
  return ext ? ext.slice(0, 5).toUpperCase() : "File"
}

export function formatBytes(n: number): string {
  if (n >= 1e6) return `${(n / 1e6).toFixed(1)} MB`
  return `${Math.max(1, Math.round(n / 1e3))} KB`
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
          const image = IMAGE.test(file.name)
          const type = attachmentType(file.name)
          const meta = [type, file.size !== undefined ? formatBytes(file.size) : ""].filter(Boolean).join(" · ")
          const Icon = image ? ImageIcon : isSheetFileName(file.name) ? FileSpreadsheet : FileText
          const body = image && file.previewUrl ? (
            <img src={file.previewUrl} alt={file.name} className="block max-h-48 max-w-64 rounded-[var(--bubble-radius)] object-cover" />
          ) : (
            <span className="flex h-full w-full flex-col justify-between gap-3 text-left">
              <span className="line-clamp-2 break-all text-label font-medium text-foreground">{file.name}</span>
              <span className="inline-flex items-center gap-1.5 text-micro text-muted-foreground">
                <Icon className={cn("size-3.5 shrink-0", isSheetFileName(file.name) && "text-sheet")} aria-hidden="true" />
                <span className="rounded border px-1 font-medium">{meta}</span>
              </span>
            </span>
          )
          const frame = image && file.previewUrl ? "overflow-hidden rounded-[var(--bubble-radius)] border" : "h-28 w-30 rounded-xl border bg-background p-3"
          return (
            <li key={file.path} title={file.path}>
              {opens ? (
                <button type="button" onClick={() => onOpenAttachment(file.path)} aria-label={`Open ${file.name}`}
                  className={cn(frame, "transition-colors hover:border-line-strong focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50")}>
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
