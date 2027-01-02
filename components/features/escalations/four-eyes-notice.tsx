"use client"

import { AlertTriangle } from "lucide-react"
import Link from "next/link"

/**
 * Why a second approver is required for THIS credential escalation.
 *
 * Lives on its own (#1574) because two surfaces render it: the crew escalations
 * panel, where the rule was first made visible (#1559), and the inbox, which
 * offers the same one-click Approve on the same escalation and was left saying
 * nothing — so an operator approving from there still met the 403 cold. One
 * component means the two cannot end up describing one rule differently.
 *
 * The rule has two independent sources and they are worth naming separately:
 * the workspace toggle is something an OWNER/ADMIN can turn off, and the
 * credential's tier is not — it can only tighten the toggle, never loosen it,
 * so "turn the setting off" is not a fix for the tier case.
 *
 * Every value here is the SERVER's read-time answer, computed against the live
 * governance row and the credential's current tier. This component never
 * re-derives it, and callers must not pass anything stored at raise time: both
 * inputs change afterwards, and a stale "no second approver needed" is exactly
 * the promise that turns into a refusal. It also says when nobody can approve
 * the request: when it asked, nobody answered for the agent, or it was not
 * recorded who asked. Rejecting is always left.
 */
export interface FourEyesFacts {
  /** From fourEyesNoticeId, where a button points here. */
  id?: string
  /** The answer: does resolving this need someone other than the agent's owner. */
  required: boolean
  /** Because the workspace requires a second approver on every credential escalation. */
  byWorkspace: boolean
  /** Because the credential's tier forces it, whatever the workspace setting says. */
  byTier: boolean
  /** The credential's tier, e.g. "L4 · critical". Null when there is no credential. */
  securityLevelLabel: string | null
  /** Name or slug of the agent that asked. */
  agentSlug?: string | null
  /** Where the agent's settings are, for setting who answers for it. */
  agentHref?: string | null
  /** Nobody answered for the agent when it asked, so nobody can approve this. */
  ownerUnknown?: boolean
  /** It is not recorded who asked, so nobody can approve this. */
  requesterUnknown?: boolean
  /** A Keeper request takes an Owner or Admin, an escalation a Manager as well. */
  keeperRequest?: boolean
}

/** Links the closed Approve button to the reason, for a screen reader. */
export const fourEyesNoticeId = (requestId: string) => `four-eyes-${requestId}`

/** The server's answer that no person can approve the request, only reject it. */
export function nobodyCanApprove(facts: {
  second_approver_required?: boolean
  second_approver_owner_unknown?: boolean
  second_approver_requester_unknown?: boolean
}): boolean {
  return facts.second_approver_required === true &&
    (facts.second_approver_owner_unknown === true || facts.second_approver_requester_unknown === true)
}

export function FourEyesNotice({
  id,
  required,
  byWorkspace,
  byTier,
  securityLevelLabel,
  agentSlug,
  agentHref,
  ownerUnknown = false,
  requesterUnknown = false,
  keeperRequest = false,
}: FourEyesFacts) {
  if (!required) return null

  const tier = securityLevelLabel
  let why: string
  if (byTier && byWorkspace) {
    why = `This workspace requires a second approver, and ${tier ?? "this credential's"} credentials require one regardless of that setting.`
  } else if (byTier) {
    why = `This workspace's second-approver setting is off, but ${tier ?? "this credential's tier"} credentials require one anyway — a credential's tier can only tighten this rule, never loosen it.`
  } else {
    why = "This workspace requires a second approver on every credential escalation."
  }

  const roles = keeperRequest ? "Owner or Admin" : "Owner, Admin or Manager"
  const reject = keeperRequest ? "deny" : "reject"
  const nobody = ownerUnknown || requesterUnknown
  const agent = agentSlug ? `@${agentSlug}` : "the agent"

  return (
    <div
      id={id}
      className="rounded-md border border-warn/30 bg-warn/5 dark:bg-warn/20 p-2.5 space-y-1"
      data-testid="escalation-four-eyes"
    >
      <div className="flex items-start gap-2">
        <AlertTriangle className="h-3.5 w-3.5 text-warn mt-0.5 shrink-0" />
        <span className="text-body font-medium">{nobody ? "Nobody can approve this" : "Needs a second approver"}</span>
      </div>
      <p className="text-body text-muted-foreground">
        {requesterUnknown ? (
          `It is not recorded who asked for this. You can ${reject} it and let ${agent} ask again. If a schedule, a webhook or an automation started the run, save it again first.`
        ) : ownerUnknown ? (
          <>
            Nobody answered for {agent} when it asked. An Owner or Admin can set the person responsible for approvals in{" "}
            {agentHref ? <Link href={agentHref} className="text-foreground underline underline-offset-2">the agent’s settings</Link> : "the agent’s settings"}.
            Then {reject} this request and let {agent} ask again.
          </>
        ) : (
          `Whoever started the run, set up what started it or answers for ${agent} can ${reject} this request, but can’t approve it. Another ${roles} has to approve it.`
        )}
      </p>
      <p className="text-label text-muted-foreground">{why}</p>
      {!nobody && (
        <p className="text-label text-muted-foreground">Nobody else here? Invite another {roles} to the workspace.</p>
      )}
    </div>
  )
}
