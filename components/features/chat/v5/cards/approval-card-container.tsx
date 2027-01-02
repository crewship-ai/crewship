"use client"

import { useCallback } from "react"
import { toast } from "@/lib/toast"
import type { DecisionRef } from "@/lib/chat-e2-cards"
import { recordAlwaysAllow } from "@/lib/chat-v5-api"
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
/**
 * The standing offer the source itself states: a waitpoint card carries
 * `can_always_allow` and its rule scope only when the routine gate may be
 * trusted for this viewer. Recording it goes to the routine trust route.
 */
export function sourceAlwaysAllow(reference: DecisionRef, workspaceId: string): { place: string; allow: () => Promise<boolean> } | null {
  const offer = reference.decision.always_allow
  if (!reference.decision.can_always_allow || !offer) return null
  return {
    place: offer.scope_label,
    allow: async () => {
      const result = await recordAlwaysAllow(workspaceId, offer)
      if (result.ok || result.reason === "exists") return true
      toast.error(result.message)
      return false
    },
  }
}

export function V5ApprovalCardContainer({ reference, ctx }: { reference: DecisionRef; ctx: V5CardContext }) {
  const model = approvalModel(reference)
  const answer = useV5DecisionAnswer(reference, ctx)
  const offer = model.status === "pending" && model.canApprove ? (ctx.alwaysAllow ? ctx.alwaysAllow(reference) : sourceAlwaysAllow(reference, ctx.workspaceId)) : null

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
    preview={reference.decision.action_preview ?? (reference.decision.decision_type === "whole_run_approval" ? ctx.messageText?.(reference.anchor.trigger_message_id) : undefined)}
    actionSummary={reference.decision.action_summary} audience={reference.decision.audience}
    decidedByLabel={decidedByLabel} alwaysAllowPlace={offer?.place}
    submitState={answer.state} feedback={answer.feedback}
    onDecide={ctx.decisionsRechecking ? undefined : choice => void onDecide(choice)}
    onRetry={() => void answer.retry()} />
}
