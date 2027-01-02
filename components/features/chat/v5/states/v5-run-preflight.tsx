"use client"

import { Clock } from "lucide-react"
import { useWorkspace } from "@/hooks/use-workspace"
import { entityHref } from "@/lib/entity-links"
import { useChatRunPreflight, type ChatRunPreflight } from "../../run-preflight"
import { V5BudgetReached, V5LoginExpired, V5MissingCredential } from "./v5-run-blocked"

export type V5RunBlock = "missing_credential" | "login_expired" | "budget_reached" | "approval" | null

/** What holds the next run, in the order a person has to fix it. */
export function v5RunBlock(data: ChatRunPreflight | undefined): V5RunBlock {
  if (!data) return null
  if (data.payer.state === "missing") return "missing_credential"
  if (data.payer.state === "login_expired") return "login_expired"
  if (data.budgets.some((b) => b.mode === "hard" && b.state === "exceeded")) return "budget_reached"
  if (data.gate.blocking) return "approval"
  return null
}

export const canManageWorkspace = (role: string | null | undefined) => role === "OWNER" || role === "ADMIN"

/**
 * The v5 run preflight: the same snapshot RunPreflight reads, said as one
 * state block above the composer (missing credential, budget) or one quiet
 * line (approval). It replaces RunPreflight under v5, so the cause is said
 * once.
 */
export function V5RunPreflight({ chatId, workspaceId, userId, agentName, agentSlug, crewName, crewSlug, messageKept = false, willAnswerAfter = false, onAskAdmin }: {
  chatId: string
  workspaceId: string
  userId: string
  agentName: string
  agentSlug: string
  crewName?: string | null
  crewSlug?: string | null
  messageKept?: boolean
  willAnswerAfter?: boolean
  onAskAdmin?: () => void
}) {
  const { role } = useWorkspace()
  const { data } = useChatRunPreflight({ chatId, workspaceId, userId, enabled: true })
  const block = v5RunBlock(data)
  const canManage = canManageWorkspace(role)
  if (block === "missing_credential") {
    return <V5MissingCredential agentName={agentName} crewName={crewName} messageKept={messageKept} willAnswerAfter={willAnswerAfter} canManage={canManage} onAskAdmin={onAskAdmin}
      credentialsHref={entityHref({ kind: "agent", slug: agentSlug, tab: "credentials" })} />
  }
  if (block === "login_expired") {
    return <V5LoginExpired agentName={agentName} loginLabel={data?.payer.label} messageKept={messageKept} willAnswerAfter={willAnswerAfter} canManage={canManage} onAskAdmin={onAskAdmin} />
  }
  if (block === "budget_reached") {
    return <V5BudgetReached agentName={agentName} canManage={canManage} onAskAdmin={onAskAdmin}
      budgetHref={crewSlug ? entityHref({ kind: "crew", slug: crewSlug }) : entityHref({ kind: "agent", slug: agentSlug })} />
  }
  if (block === "approval") {
    return (
      <p role="status" data-testid="v5-approval-hold" className="flex items-center gap-2 text-label text-muted-foreground">
        <Clock className="size-3.5 shrink-0" aria-hidden="true" />
        Runs in this chat wait for approval before they start.
      </p>
    )
  }
  return null
}
