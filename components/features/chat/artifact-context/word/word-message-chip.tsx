"use client"

import { useId } from "react"
import { FileText, X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Switch } from "@/components/ui/switch"
import { HintTooltip } from "@/components/ui/hint-tooltip"
import { usePage } from "@/hooks/use-pages"

/**
 * The Word document open beside the chat, above the composer. It goes with the
 * next message for the agent to read; the switch also lets the agent add to it
 * in that message only. What the choice means is always visible before anything
 * is sent; the server decides again on every message.
 */
export function WordMessageChip({ workspaceId, pageId, allowed, blocked, notice = null, sending, versionKnown, onAllowedChange, onRemove }: {
  workspaceId: string
  pageId: string
  allowed: boolean
  /** Why the document cannot go with the message now, in words. */
  blocked: string | null
  /** What the person needs to know, such as a choice turned off because the document changed. */
  notice?: string | null
  sending: boolean
  /** The editor shows a saved version: the choice is bound to it, so it waits until one is known. */
  versionKnown: boolean
  onAllowedChange: (allowed: boolean) => void
  onRemove: () => void
}) {
  const id = useId()
  const { page, notFound } = usePage(workspaceId, `@${pageId}`)
  const name = page?.name
  const on = allowed && !blocked
  const explanation = blocked ?? (notFound ? "This Word document is not available to you."
    : on ? "The agent may read this document and add to it in this message only."
    : "The agent may read this document with the message. It does not change it.")
  return <div role="group" aria-label="Word document for this message" data-testid="word-message-chip"
    className="mx-auto flex w-full max-w-3xl flex-wrap items-center gap-x-3 gap-y-1 px-4 py-1 text-xs">
    <span className="flex min-w-0 flex-1 basis-40 items-center gap-2">
      <FileText className="size-4 shrink-0 text-primary" aria-hidden />
      <span className="truncate">{notFound ? "Not available" : name ?? "Word document"}</span>
    </span>
    {/* The hint opens on hover over the switch and its label, and when the switch has focus. */}
    <HintTooltip hint="The agent may add to this document in this message. You can undo its change."><span className="flex items-center gap-2">
      <Switch id={`${id}-switch`} size="sm" checked={on} disabled={Boolean(blocked) || notFound || sending || !versionKnown} aria-describedby={`${id}-about`} onCheckedChange={onAllowedChange} />
      <label htmlFor={`${id}-switch`} className="coarse:py-3">Allow agent edits</label>
    </span></HintTooltip>
    <Button type="button" variant="ghost" size="icon" className="size-7 coarse:size-[44px]" onClick={onRemove}
      aria-label={`Remove ${name ?? "Word document"} from this message`}><X className="size-4" aria-hidden /></Button>
    <p id={`${id}-about`} className="basis-full text-muted-foreground"><span>{explanation}</span>{" "}<span aria-live="polite">{notice ?? ""}</span></p>
  </div>
}
