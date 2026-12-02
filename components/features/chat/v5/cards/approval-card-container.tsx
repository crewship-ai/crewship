"use client"

import { useCallback } from "react"
import type { DecisionRef } from "@/lib/chat-e2-cards"
import { approvalModel } from "./decision-model"
import { useV5DecisionAnswer } from "./decision-answer"
import { V5ApprovalCard, type ApprovalChoice } from "./approval-card"
import type { V5CardContext } from "./types"

/**
 * K3 wired to its source: a whole-run approval answered through the decision
 * route (`approve` / `reject`, idempotency key per intent). The source keeps
 * origin, scope, permission and validity — the card only offers what
 * `allowed_actions` says this viewer may do now, and an expired or already
 * decided source renders its receipt, never buttons.
 */
export function V5ApprovalCardContainer({ reference, ctx }: { reference: DecisionRef; ctx: V5CardContext }) {
  const model = approvalModel(reference)
  const answer = useV5DecisionAnswer(reference, ctx)
  const offer = model.status === "pending" && model.canApprove ? ctx.alwaysAllow?.(reference) ?? null : null

  const onDecide = useCallback(async (choice: ApprovalChoice) => {
    if (ctx.decisionsRechecking) return
    if (choice === "always") {
      if (!offer || !(await offer.allow().catch(() => false))) return
    }
    await answer.submit(choice === "deny" ? "reject" : "approve", {})
  }, [answer, ctx.decisionsRechecking, offer])

  const decidedBy = reference.decision.resolution?.answered_by
  const decidedByLabel = !decidedBy ? undefined : decidedBy === ctx.userId ? "you" : ctx.userName?.(decidedBy)
  return <V5ApprovalCard model={model} agentName={ctx.agentName}
    preview={ctx.messageText?.(reference.anchor.trigger_message_id)}
    decidedByLabel={decidedByLabel} alwaysAllowPlace={offer?.place}
    submitState={answer.state} feedback={answer.feedback}
    onDecide={ctx.decisionsRechecking ? undefined : choice => void onDecide(choice)}
    onRetry={() => void answer.retry()} />
}
