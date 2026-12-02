"use client"

import { AlertTriangle, RefreshCw, Square } from "lucide-react"
import { Button } from "@/components/ui/button"
import { V5StateBlock } from "./v5-state-block"

/** "Stopped" under a partial reply (V10, state "Zastaveno"). */
export function V5StoppedLabel() {
  return (
    <span data-testid="v5-stopped" className="inline-flex items-center gap-1.5 self-start rounded-full border px-2 py-0.5 text-label text-muted-foreground">
      <Square className="size-3" aria-hidden="true" />
      Stopped
    </span>
  )
}

/**
 * A reply cut off by a restart or an outage (V11). "Everything above is
 * saved." is a claim about the server, so it appears only when the server
 * confirmed the partial reply was saved (O5) — never by default.
 */
export function V5InterruptedBlock({ agentName, partialSaved = false, onContinue }: { agentName?: string; partialSaved?: boolean; onContinue?: () => void }) {
  const who = agentName?.trim() || "the agent"
  return (
    <V5StateBlock
      icon={AlertTriangle}
      tone="warn"
      testId="v5-interrupted"
      title={`This reply was interrupted before ${who} finished.`}
      actions={onContinue ? <Button size="sm" className="coarse:min-h-[44px]" onClick={onContinue}>Continue</Button> : undefined}
    >
      {partialSaved ? "Everything above is saved." : null}
    </V5StateBlock>
  )
}

export interface ModelRetryInfo {
  /** "Claude Code", "Codex", "OpenCode". */
  runtime: string
  /** "503 · overloaded". */
  reason?: string
  /** Seconds until the next attempt. */
  retryInSeconds?: number
  attempt: number
  maxAttempts: number
}

/** "<runtime> can’t reach the model API (503 · overloaded). Retrying in 4 s · attempt 2 of 5" — from `model_retry` (B3). */
export function modelRetryText({ runtime, reason, retryInSeconds, attempt, maxAttempts }: ModelRetryInfo): string {
  const why = reason ? ` (${reason})` : ""
  const when = retryInSeconds !== undefined && retryInSeconds > 0 ? `Retrying in ${Math.ceil(retryInSeconds)} s` : "Retrying now"
  // OpenCode publishes no limit and some runtimes no attempt number: say only what is known.
  const which = attempt > 0 ? (maxAttempts > 0 ? ` · attempt ${attempt} of ${maxAttempts}` : ` · attempt ${attempt}`) : ""
  return `${runtime} can’t reach the model API${why}. ${when}${which}`
}

/** The model is unavailable and the run retries (state "Model nedostupný"). One quiet line, no action. */
export function V5ModelRetry({ retry }: { retry: ModelRetryInfo }) {
  return (
    <p role="status" data-testid="v5-model-retry" className="flex items-center gap-2 text-label text-muted-foreground">
      <RefreshCw className="size-3.5 shrink-0 motion-safe:animate-spin motion-safe:[animation-duration:2.4s]" aria-hidden="true" />
      <span>{modelRetryText(retry)}</span>
    </p>
  )
}
