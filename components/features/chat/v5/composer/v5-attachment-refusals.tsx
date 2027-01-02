"use client"

import { PROVISIONAL_ATTACHMENT_LIMITS, type AttachmentRefusal, type AttachmentLimits } from "@/lib/chat-attachment-queue"
import { V5AttachmentFailedChip } from "../states/v5-attachment-failed"

export interface RefusedFile {
  id: string
  name: string
  reason: AttachmentRefusal
}

/** The chip's short reason for a file refused before upload. */
export function refusalReason(reason: AttachmentRefusal, limits: AttachmentLimits = PROVISIONAL_ATTACHMENT_LIMITS, name = ""): string {
  switch (reason) {
    case "too_large": return `Larger than ${Math.round((limits.fileLimit?.(name) ?? limits.maxBytes) / 1024 / 1024)} MB`
    case "empty": return "The file is empty"
    case "too_many": return `At most ${limits.maxCount} files per message`
  }
}

/**
 * Files refused before upload (state "Attachment failed", PRD ch. 7): one chip
 * each over the box with the reason and Remove, instead of a toast. The text in
 * the box stays. There is no Retry: the same file would be refused again.
 */
export function V5AttachmentRefusals({ refused, onRemove }: { refused: RefusedFile[]; onRemove: (id: string) => void }) {
  if (refused.length === 0) return null
  return (
    <div data-testid="v5-attachment-refusals" className="flex flex-wrap gap-1.5">
      {refused.map((f) => (
        <V5AttachmentFailedChip key={f.id} name={f.name} reason={refusalReason(f.reason, PROVISIONAL_ATTACHMENT_LIMITS, f.name)} onRemove={() => onRemove(f.id)} />
      ))}
    </div>
  )
}
