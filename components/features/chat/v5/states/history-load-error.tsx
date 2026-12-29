"use client"

import { writeClipboard } from "@/lib/clipboard"
import { useState } from "react"
import { CloudOff } from "lucide-react"

import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"

export interface HistoryLoadErrorProps {
  /** Reload the conversation. */
  onRetry: () => void
  /** The request id the server logged with the failure, when it sent one. */
  requestId?: string
  /** When the read failed. */
  at: Date
  /**
   * "Your messages are safe." is shown only for a failed READ: the messages
   * are on the server, this screen just could not fetch them (PRD ch. 7).
   * Never pass true for a failed write.
   */
  readError?: boolean
  /** True while a retry is in flight. */
  retrying?: boolean
  className?: string
}

/** The text Copy details puts on the clipboard: request id and time, never message text. */
export function historyLoadErrorDetails(requestId: string | undefined, at: Date): string {
  return [`Request ID: ${requestId ?? "unavailable"}`, `Time: ${at.toISOString()}`].join("\n")
}

/**
 * "Couldn't load this conversation." (PRD 6.0 O1, ch. 7 "Loading failed").
 *
 * Shown instead of the empty-chat screen when the history read failed on a
 * fresh mount. It never claims the conversation is empty and never shows
 * internal identifiers on screen; the request id goes only to the clipboard.
 */
export function HistoryLoadError({ onRetry, requestId, at, readError = true, retrying = false, className }: HistoryLoadErrorProps) {
  const [copied, setCopied] = useState(false)
  const copy = async () => {
    try {
      await writeClipboard(historyLoadErrorDetails(requestId, at))
      setCopied(true)
    } catch {
      setCopied(false)
    }
  }
  return (
    <div
      role="alert"
      data-slot="history-load-error"
      className={cn("flex size-full flex-col items-center justify-center gap-3 p-8 text-center", className)}
    >
      <CloudOff className="size-8 text-muted-foreground" aria-hidden />
      <div className="space-y-1">
        <h3 className="text-sm font-medium text-foreground">Couldn&rsquo;t load this conversation.</h3>
        {readError && <p className="text-sm text-muted-foreground">Your messages are safe.</p>}
      </div>
      <div className="flex flex-wrap items-center justify-center gap-2">
        <Button tap size="sm" onClick={onRetry} disabled={retrying}>
          {retrying ? "Trying again…" : "Try again"}
        </Button>
        <Button tap size="sm" variant="outline" onClick={() => void copy()}>
          {copied ? "Copied" : "Copy details"}
        </Button>
      </div>
      <span className="sr-only" aria-live="polite">{copied ? "Details copied" : ""}</span>
    </div>
  )
}
