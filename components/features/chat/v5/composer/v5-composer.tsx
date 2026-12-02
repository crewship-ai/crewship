"use client"

import { useEffect, useState } from "react"
import { Info } from "lucide-react"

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
  /** V14: the context meter, beside the model on the footer's right. */
  contextMeter?: React.ReactNode
}

/**
 * The v5 composer chrome (PRD C1, C9, C10) around the existing ChatComposer:
 * it shares the reading column's centre and width, says plainly why a second
 * message is not sent during a run, and carries the footer
 * "<agent> is AI and can make mistakes" with the model on the right.
 *
 * ChatComposer already refuses a send while the agent answers (it keeps the
 * text). Before, that refusal was silent; here Enter during a run with text
 * in the box shows one sentence until the run ends.
 */
export function V5Composer({ agentName, modelLabel, isStreaming, queueing = false, children, above, contextMeter }: V5ComposerProps) {
  const [busyNote, setBusyNote] = useState(false)
  useEffect(() => { if (!isStreaming) setBusyNote(false) }, [isStreaming])

  const onKeyDownCapture = (e: React.KeyboardEvent) => {
    if (!isStreaming || queueing || e.key !== "Enter" || e.shiftKey || e.nativeEvent.isComposing) return
    const target = e.target as HTMLElement
    if (target instanceof HTMLTextAreaElement && target.value.trim()) setBusyNote(true)
  }
  const who = agentName?.trim() || "The agent"
  return (
    // ChatComposer centres itself at max-w-3xl (48rem, = --thread-max-width)
    // with p-3 md:px-6; the lines around it use the same inset so the box,
    // the footer and the reading column share one edge.
    <div data-testid="v5-composer" className="mx-auto flex w-full max-w-[var(--thread-max-width)] shrink-0 flex-col pb-[max(0.25rem,env(safe-area-inset-bottom))]">
      {above && <div className="flex flex-col gap-2 px-3 pt-2 md:px-6">{above}</div>}
      {busyNote && (
        <p role="status" data-testid="v5-busy-note" className="flex items-start gap-2 px-3 pt-2 text-label text-muted-foreground md:px-6">
          <Info className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span>{who} {BUSY_EXPLANATION}</span>
        </p>
      )}
      <div onKeyDownCapture={onKeyDownCapture} className="min-w-0">{children}</div>
      <p className="-mt-1.5 flex items-center justify-between gap-3 px-4 pb-1 text-micro text-muted-foreground md:px-7" data-testid="v5-composer-footer">
        <span className="min-w-0 truncate">{who} is AI and can make mistakes</span>
        {(modelLabel || contextMeter) && (
          <span className="flex shrink-0 items-center gap-2">{contextMeter}{modelLabel && <span>{modelLabel}</span>}</span>
        )}
      </p>
    </div>
  )
}
