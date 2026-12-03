"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { useChatDecisionAnswer } from "@/hooks/use-chat-decision-answer"
import { E2CommandSchemas, type DecisionRef } from "@/lib/chat-e2-cards"
import { randomUUIDv4 } from "@/lib/random-id"
import type { DecisionSubmitResult } from "../../decision-entity-card"
import type { V5CardContext } from "./types"

type Answer = ReturnType<typeof E2CommandSchemas.decision_answer.parse>
export type DecisionAction = Answer["action"]
export type DecisionSubmitState = "idle" | "submitting" | "saved" | Exclude<DecisionSubmitResult, "saved">

/**
 * One answer to one decision, for the v5 cards.
 *
 * The transport is the existing `useChatDecisionAnswer`: idempotency key per
 * intent, the intent kept in sessionStorage across a reload, 409 → conflict,
 * 401/403/404 → refused. This adds the double-press guard the cards need — a
 * ref latch, so two clicks in the same frame produce ONE request with ONE key
 * — and a retry that resends exactly the captured intent.
 */
export function useV5DecisionAnswer(reference: DecisionRef, ctx: Pick<V5CardContext, "workspaceId" | "userId" | "chatId" | "reconcileDecisions" | "evictDecision">) {
  const source = reference.decision.source
  const reply = useChatDecisionAnswer({
    workspaceId: ctx.workspaceId, userId: ctx.userId, chatId: ctx.chatId, reference,
    onChanged: ctx.reconcileDecisions,
    onUnauthorized: () => ctx.evictDecision(source.type, source.id),
  })
  const [state, setState] = useState<DecisionSubmitState>(reply.handoff === "waiting" ? "submitting" : reply.recovery ? "unknown" : "idle")
  const inFlight = useRef(false)
  const last = useRef<{ answer: Answer; key: string } | null>(reply.recovery ? { answer: reply.recovery.answer, key: reply.recovery.key } : null)
  // This card remounted while its answer was on the wire: show that request's outcome.
  const handoff = reply.handoff
  useEffect(() => {
    if (!handoff || handoff === "waiting") return
    if (handoff === "saved" || handoff === "refused" || handoff === "conflict") last.current = null
    if (handoff === "conflict") { reply.reviewConflict(); ctx.reconcileDecisions() }
    setState(handoff === "saved" || handoff === "refused" || handoff === "conflict" ? handoff : "unknown")
    // Once, when the earlier request settles.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [handoff])

  const send = useCallback(async (intent: { answer: Answer; key: string }): Promise<DecisionSubmitState> => {
    if (inFlight.current) return "submitting"
    inFlight.current = true
    setState("submitting")
    let result: DecisionSubmitState
    try {
      result = await reply.answer(intent.answer, intent.key)
    } catch {
      result = "unknown"
    } finally {
      inFlight.current = false
    }
    setState(result)
    // A conflict means the source moved on; drop the stored intent so the card
    // re-renders from the fresh snapshot instead of replaying a stale answer.
    if (result === "conflict") { reply.reviewConflict(); last.current = null }
    if (result === "conflict" || result === "refused") ctx.reconcileDecisions()
    return result
  }, [reply, ctx])

  const submit = useCallback((action: DecisionAction, values: Answer["values"], actionId?: string) => {
    if (inFlight.current || reference.decision.status !== "pending") return Promise.resolve<DecisionSubmitState>("submitting")
    const answer = E2CommandSchemas.decision_answer.parse({ source_id: source.id, expected_version: source.version, action, ...(actionId ? { action_id: actionId } : {}), values })
    last.current = { answer, key: randomUUIDv4() }
    return send(last.current)
  }, [reference.decision.status, source.id, source.version, send])

  const retry = useCallback(() => last.current ? send(last.current) : Promise.resolve<DecisionSubmitState>("idle"), [send])
  return { state, submit, retry, feedback: reply.message, lastAnswer: last.current?.answer }
}
