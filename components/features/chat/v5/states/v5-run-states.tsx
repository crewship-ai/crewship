"use client"

import { AlertTriangle, RefreshCw, Square } from "lucide-react"
import { Button } from "@/components/ui/button"
import type { ChatStopState, ChatSurvivedRestart } from "@/lib/chat-run-state"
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

/** One sentence for a stop whose outcome a person has to know (hooks/use-run-state.ts "held" and "stopped"). */
export function stopStateText(stopState?: ChatStopState): { title: string; body: string } {
  switch (stopState) {
    case "not_allowed": return { title: "You can’t stop this run.", body: "Only the person who sent the message, or a workspace owner or admin, can stop it. Until then the chat cannot take new messages." }
    case "refused": return { title: "The stop did not reach the agent.", body: "The agent and a command it started may still be running. Press Stop to try again. Routines the reply was waiting for are cancelled separately; their own pages show the result." }
    case "unsupported": return { title: "Stopping this agent is not verified on this server.", body: "The agent and a command it started may still be running. Routines the reply was waiting for are cancelled separately; their own pages show the result." }
    case "command_may_finish": return { title: "The agent has stopped.", body: "A command or routine step it had started could not be stopped and may still finish, with its effects." }
    case "unconfirmed": return { title: "The stop could not be confirmed.", body: "The agent or a command it started may still be running. Check the status before sending again." }
    default: return { title: "Crewship lost track of this run.", body: "The agent may still be running. Check the status before sending again." }
  }
}

/** An agent, or a command it started, that was found at work after the server had restarted. */
export function survivedRestartText(survived: ChatSurvivedRestart): { title: string; body: string } {
  return survived === "reply_unknown"
    ? { title: "Crewship restarted. The agent is still working.", body: "Its reply may be incomplete or lost. The chat takes new messages again once it has ended." }
    : { title: "Crewship restarted. The agent, or a command it started, is still working.", body: "The reply will be lost, and changes to documents may not be saved. You can wait until it ends, or stop it. Then check what was done." }
}

/** A run that a stop did not certainly end. The box below keeps its Stop, to ask again. */
export function V5StopNotice({ stopState, survivedRestart, actions }: { stopState?: ChatStopState; survivedRestart?: ChatSurvivedRestart; actions?: React.ReactNode }) {
  const { title, body } = survivedRestart && !stopState ? survivedRestartText(survivedRestart) : stopStateText(stopState)
  return <V5StateBlock icon={AlertTriangle} tone="warn" actions={actions} testId="v5-stop-notice" title={title}>{body}</V5StateBlock>
}

/** "10:14" today, "2 Dec, 10:14" on another day; null for no or a bad time. */
export function interruptedClock(at: string | undefined, now: Date = new Date()): string | null {
  if (!at) return null
  const when = new Date(at)
  if (Number.isNaN(when.getTime())) return null
  const time = when.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" })
  if (when.toDateString() === now.toDateString()) return time
  return `${when.toLocaleDateString("en-GB", { day: "numeric", month: "short" })}, ${time}`
}

/**
 * What happened to an interrupted reply (V11, reference 04), from the server's
 * cause and time when it reports them; null when it reports neither, and the
 * block keeps its one generic sentence.
 */
export function interruptedCauseText({ cause, at, agentName, now }: { cause?: string; at?: string; agentName?: string; now?: Date }): string | null {
  const name = agentName?.trim()
  const who = name || "the agent"
  const clock = interruptedClock(at, now)
  const when = clock ? ` at ${clock}` : ""
  switch (cause) {
    case "server_restart": return `Crewship restarted${when} before ${who} finished.`
    case "runtime_lost": return `The connection to ${name ? `${name}'s` : "the agent's"} runtime was lost${when}.`
    case "container_stopped": return `${name ? `${name}'s` : "The agent's"} workspace stopped${when}.`
    case "timeout": return `The run reached its time limit${when}.`
    default: return clock ? `The run stopped${when} before ${who} finished.` : null
  }
}

/**
 * A reply cut off by a restart or an outage (V11). It says what happened and
 * when, when the server reports it. "Everything above is saved." is a claim
 * about the server, so it appears only when the server confirmed the partial
 * reply was saved (O5) — never by default.
 */
export function V5InterruptedBlock({ agentName, partialSaved = false, onContinue, cause, at }: { agentName?: string; partialSaved?: boolean; onContinue?: () => void; cause?: string; at?: string }) {
  const who = agentName?.trim() || "the agent"
  const what = interruptedCauseText({ cause, at, agentName })
  const body = [what, partialSaved ? "Everything above is saved." : null].filter(Boolean).join(" ")
  return (
    <V5StateBlock
      icon={AlertTriangle}
      tone="warn"
      testId="v5-interrupted"
      title={what ? "This reply was interrupted." : `This reply was interrupted before ${who} finished.`}
      actions={onContinue ? <Button size="sm" className="coarse:min-h-[44px]" onClick={onContinue}>Continue</Button> : undefined}
    >
      {body || null}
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

/** The model is unavailable and the run retries (state "Model unavailable"). One quiet line, no action. */
export function V5ModelRetry({ retry }: { retry: ModelRetryInfo }) {
  return (
    <p role="status" data-testid="v5-model-retry" className="flex items-center gap-2 text-label text-muted-foreground">
      <RefreshCw className="size-3.5 shrink-0 motion-safe:animate-spin motion-safe:[animation-duration:2.4s]" aria-hidden="true" />
      <span>{modelRetryText(retry)}</span>
    </p>
  )
}
