"use client"

/**
 * What the chat says about the latest run (PRD 6.0 O5), derived only from the
 * server-confirmed run state that useChat exposes. Plain data, no rendering:
 * the v5 chat chooses where each line appears.
 */
import { useMemo } from "react"
import type { ChatRunState, ChatStopState, ChatSurvivedRestart } from "@/lib/chat-run-state"

export type RunStateView =
  | { kind: "none" }
  | { kind: "working"; label: string }
  | { kind: "held"; label: string; stopState?: ChatStopState; survivedRestart?: ChatSurvivedRestart }
  | { kind: "stopped"; label: string; stopState?: ChatStopState }
  | { kind: "interrupted"; label: string; savedNote?: string; canContinue: boolean; cause?: string; at?: string }

export interface RunStateViewInput {
  runState: ChatRunState | null
  /** The live stream is open (useChat.isStreaming). */
  isStreaming?: boolean
  /** Name of the agent for "…before <agent> finished." */
  agentName?: string
  /** Continue is offered only when the person may send in this chat. */
  canSend?: boolean
}

export function runStateView({ runState, isStreaming = false, agentName, canSend = true }: RunStateViewInput): RunStateView {
  // A run the server holds without a stream: working is not certain, so it is not claimed.
  if (runState?.status === "running" && (runState.stopState || (runState.held && !runState.survivedRestart && !isStreaming))) {
    return { kind: "held", label: "The agent may still be working", ...(runState.stopState ? { stopState: runState.stopState } : {}) }
  }
  if (runState?.status === "running" && runState.survivedRestart && !isStreaming) {
    return { kind: "held", label: "The agent or its command is still working", survivedRestart: runState.survivedRestart }
  }
  if (isStreaming || runState?.status === "running") return { kind: "working", label: "Agent is working" }
  switch (runState?.status) {
    case "stopped":
      return { kind: "stopped", label: "Stopped", ...(runState.stopState ? { stopState: runState.stopState } : {}) }
    case "interrupted":
      return {
        kind: "interrupted",
        label: `This reply was interrupted before ${agentName?.trim() || "the agent"} finished.`,
        // Only a server-confirmed saved partial may claim it is saved.
        savedNote: runState.partialSaved ? "Everything above is saved." : undefined,
        canContinue: canSend,
        ...(runState.interruptCause ? { cause: runState.interruptCause } : {}),
        ...(runState.interruptedAt ? { at: runState.interruptedAt } : {}),
      }
    default:
      return { kind: "none" }
  }
}

/**
 * Whether a run has started and may still be going. "running" alone does not
 * say so: a message refused for a missing login or a spent budget opens the
 * stream too (run_begin). The server names a started run, says that it holds
 * one or what became of its stop; a reply being written is one as well.
 */
export function runHasStarted(
  runState: ChatRunState | null | undefined,
  turns: readonly { role: string; isStreaming?: boolean; parts: readonly { type: string }[] }[],
): boolean {
  if (runState?.status === "running" && (runState.runId || runState.held || runState.stopState)) return true
  const last = turns[turns.length - 1]
  return last?.role === "assistant" && !!last.isStreaming && last.parts.some((part) => part.type !== "status" && part.type !== "error")
}

/** React wrapper of runStateView. */
export function useRunState(input: RunStateViewInput): RunStateView {
  const { runState, isStreaming, agentName, canSend } = input
  return useMemo(() => runStateView({ runState, isStreaming, agentName, canSend }), [runState, isStreaming, agentName, canSend])
}
