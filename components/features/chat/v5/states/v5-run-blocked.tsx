"use client"

import Link from "next/link"
import { KeyRound, Wallet } from "lucide-react"
import { Button } from "@/components/ui/button"
import { V5StateBlock } from "./v5-state-block"

/** The neutral sentence: true whenever the message was kept, with or without a re-run mechanism. */
export const CREDENTIAL_KEPT_SEND_AGAIN = "Your message is kept. Send it again after the credential is added and assigned to this agent."
/** Only with B9 (a kept message runs once the credential exists). */
export const CREDENTIAL_KEPT_WILL_ANSWER = "Your message is kept and will be answered after that."

interface RoleActions {
  /** Workspace OWNER or ADMIN: may fix it. Everyone else asks. */
  canManage: boolean
  /** Sends the request to admins, when the product has a way to. Without it the block says whom to ask. */
  onAskAdmin?: () => void
}

function AskAdmin({ onAskAdmin }: Pick<RoleActions, "onAskAdmin">) {
  return onAskAdmin
    ? <Button size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={onAskAdmin}>Ask an admin</Button>
    : null
}

/**
 * The agent has no model credential (state "Missing model credential").
 * One block in the thread instead of today's Error badge, bar, toast and card.
 * "will be answered" only when the server re-runs kept messages (B9) — the
 * caller says so with `willAnswerAfter`; by default the neutral sentence.
 */
export function V5MissingCredential({ agentName, crewName, messageKept = false, willAnswerAfter = false, canManage, onAskAdmin, credentialsHref = "/credentials" }: RoleActions & {
  agentName: string
  crewName?: string | null
  /** The server kept the person's message. Without that signal the block says nothing about it. */
  messageKept?: boolean
  willAnswerAfter?: boolean
  credentialsHref?: string
}) {
  const crew = crewName?.trim() || "This crew"
  const kept = messageKept ? (willAnswerAfter ? CREDENTIAL_KEPT_WILL_ANSWER : CREDENTIAL_KEPT_SEND_AGAIN) : null
  return (
    <V5StateBlock
      icon={KeyRound}
      testId="v5-missing-credential"
      sharesLine
      title={`${agentName} can’t run yet`}
      actions={canManage
        ? <Button size="sm" asChild className="coarse:min-h-[44px]"><Link href={credentialsHref}>Add credential</Link></Button>
        : <AskAdmin onAskAdmin={onAskAdmin} />}
    >
      <span className="block">{crew} has no model credential. {canManage ? "Add one, or ask an admin." : onAskAdmin ? "Ask an admin to add one." : "Ask a workspace admin to add one."}</span>
      {kept && <span className="block">{kept}</span>}
    </V5StateBlock>
  )
}

/** The kept message runs once the login is renewed (B9). */
export const LOGIN_KEPT_WILL_ANSWER = "Your message is kept and will be answered after that."
export const LOGIN_KEPT_SEND_AGAIN = "Your message is kept. Send it again after that."

/**
 * The provider login the agent pays with has expired and cannot be renewed:
 * a person has to log in to the provider again. Named by the login's label,
 * never by an internal ID.
 */
export function V5LoginExpired({ agentName, loginLabel, messageKept = false, willAnswerAfter = false, canManage, onAskAdmin, providersHref = "/credentials?tab=providers" }: RoleActions & {
  agentName: string
  loginLabel?: string | null
  messageKept?: boolean
  willAnswerAfter?: boolean
  providersHref?: string
}) {
  const login = loginLabel?.trim() ? `“${loginLabel.trim()}”` : "The provider login"
  const kept = messageKept ? (willAnswerAfter ? LOGIN_KEPT_WILL_ANSWER : LOGIN_KEPT_SEND_AGAIN) : null
  return (
    <V5StateBlock
      icon={KeyRound}
      testId="v5-login-expired"
      sharesLine
      title={`${agentName} can’t run: the provider login expired`}
      actions={canManage
        ? <Button size="sm" asChild className="coarse:min-h-[44px]"><Link href={providersHref}>Log in again</Link></Button>
        : <AskAdmin onAskAdmin={onAskAdmin} />}
    >
      <span className="block">{login} expired and can no longer be renewed. {canManage ? "Log in to the provider again." : onAskAdmin ? "Ask an admin to log in again." : "Ask a workspace admin to log in again."}</span>
      {kept && <span className="block">{kept}</span>}
    </V5StateBlock>
  )
}

/** The agent reached its budget (state "Budget exhausted"). */
export function V5BudgetReached({ agentName, canManage, onAskAdmin, budgetHref = "/crews" }: RoleActions & { agentName: string; budgetHref?: string }) {
  return (
    <V5StateBlock
      icon={Wallet}
      testId="v5-budget-reached"
      sharesLine
      title={`${agentName} reached its budget.`}
      actions={canManage
        ? <Button size="sm" asChild className="coarse:min-h-[44px]"><Link href={budgetHref}>Raise budget</Link></Button>
        : <AskAdmin onAskAdmin={onAskAdmin} />}
    >
      {!canManage && !onAskAdmin ? "Ask a workspace admin to raise it." : null}
    </V5StateBlock>
  )
}
