"use client"

import { useEffect, useRef, useState } from "react"
import { Check, Copy, RefreshCw, ThumbsDown, ThumbsUp } from "lucide-react"
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip"
import { feedbackTurnKey, useFeedbackStore } from "@/stores/feedback-store"
import { useSession } from "@/hooks/use-auth"
import { useCurrentWorkspaceId } from "@/hooks/use-workspace"
import { TurnPreferenceFeedback } from "../../turn-preference-feedback"
import type { ChatTurn } from "@/hooks/use-chat"
import { cn } from "@/lib/utils"
import { V5VersionSwitch, type V5VersionSwitchProps } from "./v5-version-switch"

/** The tooltip PRD V7 fixes word for word: it says what Answer again does, and not that the agent forgets. */
export const ANSWER_AGAIN_TOOLTIP = "Runs your last message again. Files or actions from the previous answer stay as they are."

const ICON_BUTTON = "inline-flex size-8 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 coarse:size-[44px] aria-pressed:text-foreground"

function ActionButton({ label, tooltip, onClick, pressed, children }: { label: string; tooltip?: string; onClick: () => void; pressed?: boolean; children: React.ReactNode }) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <button type="button" aria-label={label} aria-pressed={pressed} onClick={onClick} className={ICON_BUTTON}>{children}</button>
      </TooltipTrigger>
      <TooltipContent className="max-w-64">{tooltip ?? label}</TooltipContent>
    </Tooltip>
  )
}

export interface V5TurnActionsProps {
  turn: ChatTurn
  /** The reply as text, for Copy. */
  text: string
  /** Resolves true once the clipboard confirmed the copy. */
  onCopy: (text: string) => Promise<boolean>
  /** Only on the last finished turn (V7). Runs through ChatPanel's one answer-again function. */
  onAnswerAgain?: () => void
  /** The muted end-of-turn line (V6), drawn at the end of the row. */
  meta?: string | null
  chatId?: string
  workspaceId?: string
  preferenceAgentId?: string
  /** ‹ 2 / 2 › (V8). `turn` is the version on screen, so feedback goes to that version's message. */
  versions?: V5VersionSwitchProps
  /** The run failed before any answer: there is nothing to rate, only Answer again. */
  failed?: boolean
}

/**
 * Actions on a finished answer (PRD V7, R14): Copy, thumbs up and down (the
 * existing feedback store and `/api/v1/feedback`), and Answer again on the
 * last finished turn only. Always visible, quiet: muted icons that a pointer,
 * a keyboard and a finger reach the same way.
 */
export function V5TurnActions({ turn, text, onCopy, onAnswerAgain, meta, chatId, workspaceId: chatWorkspaceId, preferenceAgentId, versions, failed = false }: V5TurnActionsProps) {
  // Bind votes to the signed-in person (the store clears on a user switch).
  const session = useSession()
  const setUser = useFeedbackStore((s) => s.setUser)
  const boundUserId = useFeedbackStore((s) => s.userId)
  useEffect(() => {
    const currentId = session.data?.user.id ?? null
    if (boundUserId !== currentId) setUser(currentId)
  }, [session.data?.user.id, boundUserId, setUser])

  const selectedWorkspaceId = useCurrentWorkspaceId()
  const workspaceId = chatWorkspaceId ?? selectedWorkspaceId ?? undefined
  const userId = session.data?.user.id
  const submitted = useFeedbackStore((s) => s.byTurn[feedbackTurnKey(turn.id, workspaceId)]) ?? {}
  const submit = useFeedbackStore((s) => s.submit)
  const reset = useFeedbackStore((s) => s.reset)
  const vote = (signal: "helpful" | "not_helpful") => {
    if (submitted[signal]) void reset(turn.id, signal, { workspaceId })
    else void submit(turn.id, signal, { workspaceId, chatId, traceId: turn.metadata?.trace_id })
  }

  const [copy, setCopy] = useState<"idle" | "copied" | "failed">("idle")
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined)
  const mounted = useRef(true)
  useEffect(() => { mounted.current = true; return () => { mounted.current = false; clearTimeout(timer.current) } }, [])
  const copyReply = async () => {
    const ok = await onCopy(text)
    if (!mounted.current) return
    clearTimeout(timer.current)
    setCopy(ok ? "copied" : "failed")
    timer.current = setTimeout(() => setCopy("idle"), ok ? 2000 : 6000)
  }

  return (
    <TooltipProvider delayDuration={300}>
    <div role="toolbar" aria-label="Reply actions" className="-ml-2 flex flex-wrap items-center gap-0.5" data-testid="v5-turn-actions">
      {versions && <V5VersionSwitch {...versions} />}
      {text && (
        <ActionButton label={copy === "copied" ? "Copied" : "Copy"} onClick={() => void copyReply()}>
          {copy === "copied" ? <Check className="size-4 text-success" aria-hidden="true" /> : <Copy className="size-4" aria-hidden="true" />}
        </ActionButton>
      )}
      {!failed && <>
      <ActionButton label="Good response" tooltip={submitted.helpful ? "Marked good · click to undo" : "Good response"} pressed={!!submitted.helpful} onClick={() => vote("helpful")}>
        <ThumbsUp className={cn("size-4", submitted.helpful && "text-success")} aria-hidden="true" />
      </ActionButton>
      <ActionButton label="Bad response" tooltip={submitted.not_helpful ? "Marked bad · click to undo" : "Bad response"} pressed={!!submitted.not_helpful} onClick={() => vote("not_helpful")}>
        <ThumbsDown className={cn("size-4", submitted.not_helpful && "text-destructive")} aria-hidden="true" />
      </ActionButton>
      </>}
      {onAnswerAgain && (
        <ActionButton label="Answer again" tooltip={ANSWER_AGAIN_TOOLTIP} onClick={onAnswerAgain}>
          <RefreshCw className="size-4" aria-hidden="true" />
        </ActionButton>
      )}
      {meta && <span className="ml-1.5 text-label text-muted-foreground tabular-nums" data-testid="v5-turn-meta">{meta}</span>}
      {!failed && preferenceAgentId && workspaceId && userId && (submitted.helpful || submitted.not_helpful) && <TurnPreferenceFeedback
        key={JSON.stringify([userId, workspaceId, turn.id, !!submitted.not_helpful])}
        agentId={preferenceAgentId} workspaceId={workspaceId} userId={userId} messageId={turn.id}
        signal={submitted.not_helpful ? "not_helpful" : "helpful"} chatId={chatId} traceId={turn.metadata?.trace_id} />}
      {copy !== "idle" && (
        <span role="status" className={copy === "failed" ? "basis-full text-label text-muted-foreground" : "sr-only"}>
          {copy === "copied" ? "Copied to clipboard" : "Copy failed. Select the text and copy it with your keyboard."}
        </span>
      )}
    </div>
    </TooltipProvider>
  )
}
