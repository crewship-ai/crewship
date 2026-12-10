"use client"

import { AlertCircle, RotateCw, X } from "lucide-react"

/**
 * An attachment that failed to upload (state "Attachment failed"): a chip with
 * the error, Retry and Remove. The typed text stays in the composer; this chip
 * is the one place the failure is said (no toast).
 */
export function V5AttachmentFailedChip({ name, reason, onRetry, onRemove }: {
  name: string
  /** A short reason the person can act on, when the upload said one. */
  reason?: string
  onRetry?: () => void
  onRemove: () => void
}) {
  return (
    <div role="group" aria-label={`${name} · upload failed`} data-testid="v5-attachment-failed"
      className="inline-flex max-w-full items-center gap-2 rounded-lg border border-destructive/40 bg-chip-danger-bg py-1 pl-2.5 pr-1 text-label text-chip-danger-fg">
      <AlertCircle className="size-3.5 shrink-0" aria-hidden="true" />
      <span className="min-w-0 truncate font-medium">{name}</span>
      <span className="shrink-0">{reason ? `· ${reason}` : "· Upload failed"}</span>
      {onRetry && (
        <button type="button" onClick={onRetry} aria-label={`Retry ${name}`}
          className="inline-flex size-7 items-center justify-center rounded-md hover:bg-background/60 coarse:size-[44px]">
          <RotateCw className="size-3.5" aria-hidden="true" />
        </button>
      )}
      <button type="button" onClick={onRemove} aria-label={`Remove ${name}`}
        className="inline-flex size-7 items-center justify-center rounded-md hover:bg-background/60 coarse:size-[44px]">
        <X className="size-3.5" aria-hidden="true" />
      </button>
    </div>
  )
}
