"use client"

/**
 * What the chat says about the latest run (PRD 6.0 O5), derived only from the
 * server-confirmed run state that useChat exposes. Plain data, no rendering:
 * the v5 chat chooses where each line appears.
 */
import { useMemo } from "react"
import type { ChatRunState, ChatStopState } from "@/lib/chat-run-state"

export type RunStateView =
  | { kind: "none" }
  | { kind: "working"; label: string }
  | { kind: "held"; label: string; stopState?: ChatStopState }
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
  if (runState?.status === "running" && (runState.stopState || (runState.held && !isStreaming))) {
    return { kind: "held", label: "The agent may still be working", ...(runState.stopState ? { stopState: runState.stopState } : {}) }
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

/** React wrapper of runStateView. */
export function useRunState(input: RunStateViewInput): RunStateView {
  const { runState, isStreaming, agentName, canSend } = input
  return useMemo(() => runStateView({ runState, isStreaming, agentName, canSend }), [runState, isStreaming, agentName, canSend])
}
