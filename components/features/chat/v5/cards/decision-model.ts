import type { DecisionRef } from "@/lib/chat-e2-cards"

/**
 * View models for the two decision cards (K2 question, K3 approval) and the
 * session subtitle selector. All of it is derived from the authorized decision
 * snapshot (`useChatDecisions`), the same source the old cards and the Work
 * tab read, so a subtitle, a card and the Inbox can never disagree about
 * whether something is waiting.
 */

export type DecisionStatus = DecisionRef["decision"]["status"]

export interface QuestionOption { value: string; label: string; description?: string; recommended: boolean }
export interface QuestionModel {
  question: string
  /** Empty for a plain free-text question (an escalation without options). */
  options: QuestionOption[]
  allowOther: boolean
  status: DecisionStatus
  canAnswer: boolean
  inInbox: boolean
  expiresAt: string | null
  answer?: string
  answeredBy?: string
  answeredAt?: string
}

export function isQuestionDecision(ref: DecisionRef): boolean {
  return ref.decision.decision_type === "information"
}

export function isApprovalDecision(ref: DecisionRef): boolean {
  return ref.decision.decision_type === "whole_run_approval" || ref.decision.decision_type === "workflow"
}

export function questionModel(ref: DecisionRef): QuestionModel {
  const d = ref.decision
  const field = d.fields.find(f => f.id === "answer") ?? d.fields[0]
  const choice = field?.type === "choice" ? field : undefined
  const raw = d.resolution && field ? d.resolution.values[field.id] : undefined
  return {
    question: d.title,
    options: choice ? choice.options.map(o => ({ value: o.value, label: o.label, description: o.description || undefined, recommended: o.recommended === true })) : [],
    // A plain escalation is free text by nature; a choice says so explicitly.
    allowOther: choice ? choice.allow_other === true : true,
    status: d.status,
    canAnswer: d.status === "pending" && d.allowed_actions.includes("answer"),
    inInbox: d.in_inbox === true,
    expiresAt: d.expires_at,
    answer: raw === undefined ? undefined : String(raw),
    answeredBy: d.resolution?.answered_by,
    answeredAt: d.resolution?.answered_at,
  }
}

export interface ApprovalModel {
  status: DecisionStatus
  rule: string
  expiresAt: string | null
  canApprove: boolean
  canReject: boolean
  decidedBy?: string
  decidedAt?: string
  /** Waitpoint approvals name their own actions; whole-run approvals do not. */
  actions?: { id: string; label: string; approved: boolean }[]
}

const TECHNICAL_RULE = /^(?:crew-whole-run-approval|whole-run-approval|run[-_ ]approval)\s*:\s*/i

/**
 * The rule as a person reads it. Whole-run approvals carry the gate's reason,
 * which today can be engine text ("RequireWhen predicate matched"); that is
 * replaced by what it means rather than shown.
 */
export function ruleLabel(reason: string): string {
  const stripped = reason.replace(TECHNICAL_RULE, "").trim()
  if (!stripped || /predicate matched|requirewhen/i.test(stripped)) return "Runs in this crew need approval"
  return stripped
}

export function approvalModel(ref: DecisionRef): ApprovalModel {
  const d = ref.decision
  const pending = d.status === "pending"
  return {
    status: d.status,
    rule: ruleLabel(d.title),
    expiresAt: d.expires_at,
    canApprove: pending && (d.allowed_actions.includes("approve") || (d.decision_type === "workflow" && d.allowed_actions.includes("answer"))),
    canReject: pending && (d.allowed_actions.includes("reject") || (d.decision_type === "workflow" && d.allowed_actions.includes("answer"))),
    decidedBy: d.resolution?.answered_by,
    decidedAt: d.resolution?.answered_at,
    actions: d.workflow_actions,
  }
}

/** "in 23 h", "in 12 min", or null once past. */
export function expiresIn(expiresAt: string | null, now = Date.now()): string | null {
  if (!expiresAt) return null
  const at = Date.parse(expiresAt)
  if (!Number.isFinite(at)) return null
  const minutes = Math.round((at - now) / 60000)
  if (minutes <= 0) return null
  if (minutes < 60) return `in ${minutes} min`
  const hours = Math.round(minutes / 60)
  if (hours < 48) return `in ${hours} h`
  return `in ${Math.round(hours / 24)} days`
}

/** Decisions that belong to one exchange: anchored to its run, or to the user
 *  message that started it (a whole-run approval exists before the run does). */
export function decisionsForTurn(refs: readonly DecisionRef[], anchor: { runId?: string; triggerMessageId?: string }): DecisionRef[] {
  return refs.filter(ref => (anchor.runId && ref.anchor.run_id === anchor.runId) || (anchor.triggerMessageId && ref.anchor.trigger_message_id === anchor.triggerMessageId))
}

export const SESSION_ASKS = "Asks you a question"
export const SESSION_APPROVAL = "Waiting for your approval"
export type SessionAttention = typeof SESSION_ASKS | typeof SESSION_APPROVAL

/**
 * The session-list subtitle (PRD L3, ch. 7) for one chat's decisions, or null.
 * Only what THIS viewer can act on counts — "your" approval is a claim about
 * the viewer — and an approval outranks a question because the run is blocked
 * on it.
 */
export function sessionAttention(refs: readonly DecisionRef[] | null | undefined): SessionAttention | null {
  let asks = false
  for (const ref of refs ?? []) {
    if (ref.decision.status !== "pending") continue
    if (isApprovalDecision(ref) && approvalModel(ref).canApprove) return SESSION_APPROVAL
    if (isQuestionDecision(ref) && questionModel(ref).canAnswer) asks = true
  }
  return asks ? SESSION_ASKS : null
}

/** The next user turn that carries an answer to the agent. Every runtime gets
 *  it as plain text, so it restates the question it answers. */
export function askAnswerMessage(question: string, answer: string): string {
  return `${question.trim()} — ${answer.trim()}`
}
