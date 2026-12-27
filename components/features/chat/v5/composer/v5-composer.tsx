"use client"

import { useCallback, useEffect, useMemo, useState } from "react"
import { Info } from "lucide-react"
import type { RejectedFile } from "@/lib/chat-attachment-queue"
import { AttachmentRefusalContext } from "../../composer/attachment-zone"
import { V5ComposerHostContext, type V5ComposerHost } from "./composer-host"
import { V5ComposerTools } from "./v5-composer-tools"
import { V5AttachmentRefusals, type RefusedFile } from "./v5-attachment-refusals"
import { useComposerModes } from "./v5-modes"
import { usePublishedHeight } from "./use-published-height"

/** The button's name while a held run keeps a message waiting. */
export const HELD_CANCEL_LABEL = "Cancel waiting message"

/** What a second message during a run does today (C9): it is not sent, and the box says so. */
export const BUSY_EXPLANATION = "is still answering. Your message stays here — send it when the reply finishes, or press Stop first."

export interface V5ComposerProps {
  agentName?: string
  /** "Sonnet 4.5": the model on the footer's right. */
  modelLabel?: string | null
  isStreaming: boolean
  /** A send during the run is queued (B4), so the "not sent" note does not apply. */
  queueing?: boolean
  /** The ChatComposer itself: multiline, Enter sends, Shift+Enter breaks, IME-safe, per-session draft, Stop while running. */
  children: React.ReactNode
  /** Above the box: the connection bar, the attachment-failed chips, a state block. */
  above?: React.ReactNode
  /** The open conversation; a new one clears refused-file chips. */
  sessionId?: string
  /** Trusted chats with a side panel: "+" offers Artifacts and crew files (P13: restricted chats have none). */
  panelAvailable?: boolean
  /** Opens the chat commands (⌘/); "/" in an empty box does the same. */
  onOpenCommands?: () => void
  /** "+" → Remember from this chat; absent where it cannot be sent. */
  onRemember?: () => void
  /** The footer row's right end, before the model (the New chat page's agent picker). */
  trailing?: React.ReactNode
  /** V14: the context meter, beside the model on the footer's right. */
  contextMeter?: React.ReactNode
  /** The run preflight holds the agent (no model credential, spent budget): nothing is "working". */
  held?: boolean
  /** While held, a kept message waits for the agent: the button cancels it. */
  heldMessageKept?: boolean
}

let refusalSeq = 0

/**
 * The v5 composer (PRD C1–C10) around the existing ChatComposer. It shares the
 * reading column's centre and width, says plainly why a second message is not
 * sent during a run, and carries one footer row: the tools ("+", mode,
 * dictation) on the left, "<agent> is AI and can make mistakes", the model on
 * the right. On a phone the sentence gives way and the row keeps the tools and
 * the model (screenshot 09).
 *
 * The tools are drawn by ChatComposer through V5ComposerHostContext so they
 * run inside its upload provider and can write into its text; they portal
 * into the footer slot here. Files refused before upload come back through
 * AttachmentRefusalContext and show as chips over the box, not as toasts.
 */
export function V5Composer({ agentName, modelLabel, isStreaming, queueing = false, children, above, sessionId, panelAvailable = false, onOpenCommands, onRemember, trailing, contextMeter, held = false, heldMessageKept = false }: V5ComposerProps) {
  const [busyNote, setBusyNote] = useState(false)
  useEffect(() => { if (!isStreaming) setBusyNote(false) }, [isStreaming])
  const [footerSlot, setFooterSlot] = useState<HTMLElement | null>(null)
  const [statusSlot, setStatusSlot] = useState<HTMLElement | null>(null)
  const [refused, setRefused] = useState<RefusedFile[]>([])
  useEffect(() => { setRefused([]) }, [sessionId])
  const modesEnabled = useComposerModes()
  const box = usePublishedHeight("--composer-h")

  const onRefused = useCallback((rejected: RejectedFile[]) => {
    setRefused((current) => [...current, ...rejected.map(({ file, reason }) => ({ id: `refused-${++refusalSeq}`, name: file.name || "File", reason }))])
  }, [])

  const onKeyDownCapture = (e: React.KeyboardEvent) => {
    if (!isStreaming || queueing || held || e.key !== "Enter" || e.shiftKey || e.nativeEvent.isComposing) return
    const target = e.target as HTMLElement
    if (target instanceof HTMLTextAreaElement && target.value.trim()) setBusyNote(true)
  }
  const who = agentName?.trim() || "The agent"
  const host = useMemo<V5ComposerHost>(() => ({
    placeholder: held ? `Your message will wait until ${who} can run` : isStreaming ? `Reply while ${who} works…` : `Reply to ${who}`,
    held: held ? { cancelLabel: heldMessageKept ? HELD_CANCEL_LABEL : null } : undefined,
    renderTools: (api) => (
      <V5ComposerTools api={api} config={{ agentName: who, footerSlot, statusSlot, panelAvailable, onOpenCommands, onRemember, modesEnabled }} />
    ),
  }), [isStreaming, held, heldMessageKept, who, footerSlot, statusSlot, panelAvailable, onOpenCommands, onRemember, modesEnabled])

  return (
    // ChatComposer centres itself at max-w-3xl (48rem, = --thread-max-width)
    // with p-3 md:px-6; the lines around it use the same inset so the box,
    // the footer and the reading column share one edge.
    <div ref={box} data-testid="v5-composer" className="mx-auto flex w-full max-w-[var(--thread-max-width)] shrink-0 flex-col pb-[max(0.25rem,env(safe-area-inset-bottom))]">
      {above && <div className="flex flex-col gap-2 px-3 pt-2 md:px-6">{above}</div>}
      {refused.length > 0 && (
        <div className="px-3 pt-2 md:px-6">
          <V5AttachmentRefusals refused={refused} onRemove={(id) => setRefused((current) => current.filter((f) => f.id !== id))} />
        </div>
      )}
      {busyNote && (
        <p role="status" data-testid="v5-busy-note" className="flex items-start gap-2 px-3 pt-2 text-label text-muted-foreground md:px-6">
          <Info className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span>{who} {BUSY_EXPLANATION}</span>
        </p>
      )}
      <div ref={setStatusSlot} data-testid="v5-composer-status" className="px-3 pt-2 empty:hidden md:px-6" />
      <AttachmentRefusalContext.Provider value={onRefused}>
        <V5ComposerHostContext.Provider value={host}>
          <div onKeyDownCapture={onKeyDownCapture} className="min-w-0">{children}</div>
        </V5ComposerHostContext.Provider>
      </AttachmentRefusalContext.Provider>
      {/* C10: the sentence is never cut. The model label gives way first (it truncates), and when the
          thread is too narrow for both (the panel open on a laptop) the meter and model wrap to a second line. */}
      <div className="-mt-1.5 flex min-h-8 flex-wrap items-center gap-x-2 px-3 pb-1 text-micro text-muted-foreground md:px-6 [@media(max-height:520px)]:mt-0 [@media(max-height:520px)]:min-h-5 [@media(max-height:520px)]:pb-0 max-md:in-data-typing:mt-0 max-md:in-data-typing:min-h-5 max-md:in-data-typing:pb-0" data-testid="v5-composer-footer">
        <div ref={setFooterSlot} className="flex shrink-0 items-center empty:hidden" />
        <span data-testid="v5-ai-disclaimer" className="min-w-0 flex-[1_1_16rem] text-balance text-center max-sm:sr-only">{who} is AI and can make mistakes</span>
        <span className="ml-auto flex min-w-0 max-w-full items-center gap-2 pr-1 empty:hidden">
          {trailing}
          {contextMeter}
          {modelLabel && <span data-testid="v5-model-label" className="min-w-0 truncate" title={modelLabel}>{modelLabel}</span>}
        </span>
      </div>
    </div>
  )
}
