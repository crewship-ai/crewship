"use client"

import { useRef } from "react"
import { Check, ShieldCheck, X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { V5CardFrame } from "./card-frame"
import { expiresIn, type ApprovalModel } from "./decision-model"

/**
 * K3 · an approval (Harbor 4 `.c5-appr`, screenshot 05). Replaces the
 * technical `crew-whole-run-approval` card under v5: a question a person can
 * answer, who asks and under which rule, when it expires, what will happen,
 * and the buttons the source allows. "Always allow" is shown only when the
 * caller passes an offer, which comes from the source's own policy.
 */

export type ApprovalSubmitState = "idle" | "submitting" | "saved" | "unknown" | "conflict" | "refused" | "invalid"
export type ApprovalChoice = "once" | "always" | "deny"

export interface V5ApprovalCardProps {
  model: ApprovalModel
  agentName: string
  /** What will run if allowed: the source's action_preview, else the request that started this run. */
  preview?: string
  /** decision.action_summary: completes "Allow <agent> to …?". */
  actionSummary?: string
  /** decision.audience: who the action reaches. */
  audience?: string
  /** "you" when the viewer decided, a display name otherwise. */
  decidedByLabel?: string
  alwaysAllowPlace?: string
  submitState?: ApprovalSubmitState
  feedback?: string
  onDecide?: (choice: ApprovalChoice) => void
  onRetry?: () => void
}

export function V5ApprovalCard({ model, agentName, preview, actionSummary, audience, decidedByLabel, alwaysAllowPlace, submitState = "idle", feedback, onDecide, onRetry }: V5ApprovalCardProps) {
  const latch = useRef(false)
  if (submitState !== "submitting") latch.current = false
  const busy = submitState === "submitting"
  const locked = busy || submitState === "saved" || submitState === "unknown" || submitState === "refused"
  const decide = (choice: ApprovalChoice) => {
    if (locked || latch.current || !onDecide) return
    latch.current = true
    onDecide(choice)
  }

  if (model.status !== "pending") return <DecidedApproval model={model} agentName={agentName} decidedByLabel={decidedByLabel} />

  const expiry = expiresIn(model.expiresAt)
  const canAct = model.canApprove || model.canReject
  const subtitle = [audience || null, `rule “${model.rule}”`, expiry ? `expires ${expiry}` : null].filter(Boolean).join(" · ").replace(/^rule/, "Rule")
  return <V5CardFrame label="Approval" tone="approval" icon={<ShieldCheck />} testId="v5-approval-card" busy={busy}
    title={`Allow ${agentName} to ${actionSummary || "run this"}?`} subtitle={subtitle}
    footer={canAct ? <>
      {model.canApprove && <Button type="button" size="sm" disabled={locked} onClick={() => decide("once")} className="coarse:min-h-[44px]">Allow once</Button>}
      {model.canApprove && alwaysAllowPlace && <Button type="button" size="sm" variant="outline" disabled={locked} onClick={() => decide("always")} className="coarse:min-h-[44px]">Always allow in {alwaysAllowPlace}</Button>}
      {model.canReject && <Button type="button" size="sm" variant="ghost" disabled={locked} onClick={() => decide("deny")} className="coarse:min-h-[44px]">Deny</Button>}
    </> : undefined}>
    {preview && <pre aria-label="What will run" className="mt-3 max-h-40 overflow-auto whitespace-pre-wrap rounded-lg bg-muted px-3 py-2.5 font-mono text-xs leading-relaxed text-foreground [overflow-wrap:anywhere]">{preview}</pre>}
    {!canAct && <p className="mt-3 text-body text-muted-foreground">Waiting for an owner or admin to decide.</p>}
    <ApprovalFeedback state={submitState} feedback={feedback} onRetry={onRetry} />
  </V5CardFrame>
}

function ApprovalFeedback({ state, feedback, onRetry }: { state: ApprovalSubmitState; feedback?: string; onRetry?: () => void }) {
  if (state === "submitting") return <p role="status" className="mt-2 text-xs text-muted-foreground">Sending your decision…</p>
  if (state === "unknown") return <div role="alert" className="mt-2 flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
    <span>We couldn’t confirm your decision was saved.</span>
    {onRetry && <Button type="button" size="xs" variant="outline" onClick={onRetry} className="coarse:min-h-[44px]">Send the same decision again</Button>}
  </div>
  if (state === "conflict") return <p role="alert" className="mt-2 text-xs text-muted-foreground">This approval changed or was decided somewhere else. Showing the current state…</p>
  if (state === "refused") return <p role="alert" className="mt-2 text-xs text-muted-foreground">You can no longer decide this approval.</p>
  if (state === "invalid") return <p role="alert" className="mt-2 text-xs text-destructive">{feedback || "The decision wasn’t accepted."}</p>
  return null
}

function DecidedApproval({ model, agentName, decidedByLabel }: { model: ApprovalModel; agentName: string; decidedByLabel?: string }) {
  const mine = decidedByLabel === "you"
  const by = decidedByLabel && !mine ? ` by ${decidedByLabel}` : ""
  const view = model.status === "approved" || model.status === "answered"
    ? { title: mine ? "You allowed this" : `Allowed${by}`, icon: <Check />, tone: "done" as const }
    : model.status === "rejected"
      ? { title: mine ? "You denied this" : `Denied${by}`, icon: <X />, tone: "neutral" as const, line: `${agentName} did not get approval for this run.` }
      : model.status === "expired"
        ? { title: "This approval expired", icon: <ShieldCheck />, tone: "neutral" as const, line: "Nobody decided before the deadline." }
        : { title: "This approval was withdrawn", icon: <ShieldCheck />, tone: "neutral" as const }
  return <V5CardFrame label="Approval" tone={view.tone} icon={view.icon} testId="v5-approval-card" title={view.title}
    subtitle={"line" in view ? view.line : undefined} className="py-3" />
}
