"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import type { DecisionRef } from "@/lib/chat-e2-cards"
import { askAnswerMessage, questionModel } from "./decision-model"
import { useV5DecisionAnswer } from "./decision-answer"
import { V5QuestionCard, type QuestionSubmitState } from "./question-card"
import type { V5CardContext } from "./types"

const deliveredKey = (ctx: V5CardContext, ref: DecisionRef) =>
  `chat-v5-ask-delivered:${JSON.stringify([ctx.workspaceId, ctx.userId, ctx.chatId, ref.decision.source.id])}`

function readFlag(key: string): boolean {
  try { return sessionStorage.getItem(key) === "1" } catch { return false }
}
function writeFlag(key: string) {
  try { sessionStorage.setItem(key, "1") } catch { /* the in-memory latch still prevents a resend */ }
}

/**
 * K2 wired to its source (B6). The answer is saved on the decision — the same
 * escalation the Inbox shows — and then delivered to the agent as the next
 * user message, because the agent ended its turn when it asked
 * (internal/sidecar/ask_person_mcp.go). Saving and delivering are two steps:
 * the save is idempotent on the server; the delivery is latched per question
 * in this tab so a re-render, a double press or a remount cannot send the
 * answer twice.
 */
export function V5QuestionCardContainer({ reference, ctx }: { reference: DecisionRef; ctx: V5CardContext }) {
  const model = questionModel(reference)
  const answer = useV5DecisionAnswer(reference, ctx)
  const key = deliveredKey(ctx, reference)
  const delivering = useRef(false)
  const [deliveryFailed, setDeliveryFailed] = useState(false)
  const [delivered, setDelivered] = useState(() => readFlag(key))

  const deliver = useCallback(async (text: string) => {
    if (delivering.current || readFlag(key) || !ctx.sendMessage) return
    delivering.current = true
    try {
      const sent = await ctx.sendMessage(askAnswerMessage(model.question, text))
      if (sent) { writeFlag(key); setDelivered(true); setDeliveryFailed(false) } else setDeliveryFailed(true)
    } catch {
      setDeliveryFailed(true)
    } finally {
      delivering.current = false
    }
  }, [ctx, key, model.question])

  const onAnswer = useCallback(async (text: string) => {
    if (ctx.decisionsRechecking) return
    const result = await answer.submit("answer", { answer: text })
    if (result === "saved") await deliver(text)
  }, [answer, ctx.decisionsRechecking, deliver])

  const onRetry = useCallback(async () => {
    const result = await answer.retry()
    const text = answer.lastAnswer?.values.answer
    if (result === "saved" && typeof text === "string") await deliver(text)
  }, [answer, deliver])

  // A snapshot that arrives already answered by this viewer in THIS tab's
  // flow (save succeeded, delivery failed) keeps offering delivery.
  useEffect(() => { if (delivered) setDeliveryFailed(false) }, [delivered])

  const mine = reference.decision.resolution?.answered_by === ctx.userId
  const answeredByLabel = model.status === "pending" ? undefined : mine ? "you" : model.answeredBy ? ctx.userName?.(model.answeredBy) : undefined
  // "Hasn't received" is a claim about the conversation; make it only when a
  // send from here failed, or the host says no later message exists.
  const notDelivered = model.status === "answered" && mine && !delivered && (deliveryFailed || ctx.answerDelivered?.(reference) === false)
  const submitState: QuestionSubmitState = answer.state
  return <V5QuestionCard model={model} agentName={ctx.agentName} agentAvatar={ctx.agentAvatar}
    answeredByLabel={answeredByLabel} submitState={submitState}
    feedback={answer.feedback} onAnswer={ctx.decisionsRechecking ? undefined : text => void onAnswer(text)} onRetry={() => void onRetry()}
    onContinue={notDelivered && ctx.sendMessage && model.answer ? () => void deliver(model.answer!) : undefined}
    continuePending={delivering.current} />
}
