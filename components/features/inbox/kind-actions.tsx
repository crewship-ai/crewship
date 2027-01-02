"use client"

import { useRoutineStart } from "@/hooks/use-routine-start"
import { HumanDecisionForm } from "@/components/features/approvals/human-decision-form"
import { isDecisionForm } from "@/lib/decision-form"
import { useEffect, useState } from "react"
import Link from "next/link"
import { entityHref } from "@/lib/entity-links"
import {
  CheckCircle2,
  CircleDot,
  KeyRound,
  MessageSquare,
  Play,
  Send,
  Power,
  ScrollText,
  XCircle,
} from "lucide-react"
import { fourEyesNoticeId, nobodyCanApprove } from "@/components/features/escalations/four-eyes-notice"
import { toast } from "@/lib/toast"

import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Textarea } from "@/components/ui/textarea"
import { apiFetch } from "@/lib/api-fetch"
import { isAlreadyDecidedError, waitpointDecide } from "@/lib/api/waitpoints"
import { APPROVED_QUEUE_PAUSED } from "@/lib/approval-outcome"
import { escalationResolve, escalationSupplyCredential, isApprovalRefusal } from "@/lib/api/escalations"
import { decideApproval } from "@/hooks/use-approvals"
import type { InboxItem } from "@/hooks/use-inbox"

import { safeChatURL } from "./inbox-derive"
import { RoutineCredentialDestinations } from "@/components/features/routines/routine-credential-destinations"
import {
  readCredentialDestinations,
  reviewedApprovalBody,
  type RoutineCredentialDestination,
} from "@/lib/routine-credential-destinations"
import { RunNeedsHumanActions, type InboxActFn } from "./run-needs-human-actions"

// The chat_url guard lives in inbox-derive now — jumpFor needs the same rule
// and two copies of a security check drift. See safeChatURL there.

/**
 * A backup incident's link into Admin › Backups, from the server's payload.
 * Only an in-app /admin link is followed; anything else is dropped rather
 * than rendered as a navigation target.
 */
export function backupIncidentURL(item: InboxItem): string | null {
  const url = item.payload?.view_url
  if (typeof url !== "string") return null
  return /^\/admin\?[\w=&%.-]*$/.test(url) ? url : null
}

/**
 * The Harbor 2 dock row: actions sit at the right of the decision block, in
 * DOM order ghost → secondary → primary, so the primary is the right-most
 * button and the tab order reads the same way the eye does.
 */
export const DOCK_ROW = "flex flex-wrap items-center justify-end gap-2"

/**
 * A run or schedule that stopped on an authentication failure is fixed in the
 * vault, not by retrying — offer the way there. Read off the card's own text;
 * nothing is offered for any other failure.
 */
export function failedOnCredentials(item: InboxItem): boolean {
  const text = `${item.body_md ?? ""} ${typeof item.payload?.error === "string" ? item.payload.error : ""} ${typeof item.payload?.last_error === "string" ? item.payload.last_error : ""}`
  return /\b401\b|unauthori[sz]ed|invalid (api )?(token|key)|token expired/i.test(text)
}

function ReplaceToken({ item }: { item: InboxItem }) {
  if (!failedOnCredentials(item)) return null
  return (
    <Button asChild size="sm" variant="outline" className="gap-1.5">
      <Link href="/credentials">
        <KeyRound className="h-3 w-3" />
        Replace token
      </Link>
    </Button>
  )
}

// =============================================================================
// KindActions — the buttons that resolve an item, one branch per source.
//
// Lifted out of inbox-list.tsx unchanged when the surface was rebuilt: every
// branch here is a contract with a specific endpoint (which one, and whether
// the server cascades the inbox row itself), and those were learned the hard
// way — see the comments. The redesign wraps this in a card; it does not
// second-guess what it calls.
//
// New here: `disabled` is now also driven by RBAC. Skill-proposal and
// consolidation approvals are roleManage (OWNER/ADMIN) while the rows carry
// target_role=MANAGER, so a manager used to get a button and a 403. The card
// names who decides instead.
// =============================================================================

export function KindActions({
  item,
  onResolve,
  onRefresh,
  disabled,
  onDenyHire,
  crewHref,
  onAct,
  hideMessageLinks = false,
}: {
  hideMessageLinks?: boolean
  item: InboxItem
  onResolve: (action: string) => void | Promise<void>
  onRefresh: (action?: string) => void | Promise<void>
  disabled: boolean
  /**
   * The §12 act door for a run_needs_human card (#2398) — the page binds the
   * hook's mutation to its workspace and hands it down. Absent on a surface
   * without one; the card's buttons then say where to act instead.
   */
  onAct?: InboxActFn
  /**
   * Deny a staged hire. The hire lands in two places — this waitpoint and a
   * row in the approvals queue — and only the queue row has a deny. The page
   * that holds both wires the twin's deny through here; without it the card
   * still names where to go.
   */
  onDenyHire?: () => Promise<void>
  /** Where the crew this row belongs to lives, when the page could resolve it. */
  crewHref?: string | null
}) {
  const startRoutine = useRoutineStart()
  const [busy, setBusy] = useState<string | null>(null)
  // Whether a credential request can be approved is the server's answer, never
  // worked out here: either it came with the request (nobody can), or the server
  // refused this person's own attempt. Rejecting stays open in both cases.
  const [refusal, setRefusal] = useState<{ itemId: string; reason: string } | null>(null)
  const refused = refusal?.itemId === item.id ? refusal.reason : null
  const approveBlocked = refused !== null || nobodyCanApprove(item)
  const refusalId = `approve-refused-${item.id}`
  const approveReasonId = refused !== null ? refusalId : approveBlocked ? fourEyesNoticeId(item.id) : undefined
  const refusalNote = refused !== null && (
    <p id={refusalId} className="m-0 w-full text-label text-muted-foreground">{refused}</p>
  )
  const wrap = async (action: string, fn: () => Promise<void>) => {
    setBusy(action)
    try {
      await fn()
    } finally {
      setBusy(null)
    }
  }

  switch (item.kind) {
    case "waitpoint": {
      // An autonomy-gate hold is a waitpoint whose source_id is a CREW, AGENT
      // or MISSION id — never a pipeline_waitpoints token — so the generic
      // waitpointDecide() below resolved to
      // /pipelines/waitpoints/{crew_id}/approve and 404'd every single time.
      // The decision it is asking for lives in the approvals queue, and the
      // row already carries the id: writeAutonomyHold puts `approval_id` on
      // the payload beside `kind: "autonomy_gate"`. Decide it there.
      //
      // This also makes the inbox's dedupe honest: the merged feed suppresses
      // the approvals row whose decision this inbox row projects, which was
      // only defensible once this row could actually take the decision.
      const autonomyApprovalID =
        item.payload?.kind === "autonomy_gate" && typeof item.payload?.approval_id === "string"
          ? item.payload.approval_id
          : ""
      if (autonomyApprovalID) {
        const decide = (approved: boolean) =>
          wrap(approved ? "approved" : "denied", async () => {
            try {
              await decideApproval(
                autonomyApprovalID,
                approved ? "approved" : "denied",
                "",
                item.workspace_id,
              )
            } catch (error) {
              const message = error instanceof Error ? error.message : "Decision failed"
              if (isAlreadyDecidedError(409, message)) {
                toast.info("Already decided elsewhere — refreshing")
                await onRefresh("resolved")
                return
              }
              toast.error(message)
              return
            }
            toast.success(approved ? "Approved" : "Denied")
            // The decide endpoint cascades the inbox row via
            // ResolveBySourceTx, so re-read rather than PATCHing it ourselves.
            await onRefresh(approved ? "approved" : "denied")
          })
        return (
          <div className={DOCK_ROW}>
            <Button
              size="sm"
              variant="outline"
              disabled={disabled || busy !== null}
              onClick={() => decide(false)}
              className="gap-1.5"
            >
              <XCircle className="h-3.5 w-3.5" />
              {busy === "denied" ? "Denying…" : "Deny"}
            </Button>
            <Button
              size="sm"
              disabled={disabled || busy !== null}
              onClick={() => decide(true)}
              className="gap-1.5"
            >
              <CheckCircle2 className="h-3.5 w-3.5" />
              {busy === "approved" ? "Approving…" : "Approve"}
            </Button>
          </div>
        )
      }

      // PR-D hire waitpoints share the inbox kind='waitpoint' shape
      // but live on a different source: source_id is an agent_id, not
      // a pipeline_waitpoints token, and the approve endpoint is
      // /agents/{id}/approve-hire (which resolves the inbox row
      // server-side via inbox.ResolveBySource). The generic
      // waitpointDecide() helper would 404 against the pipeline
      // waitpoints route for these. Disambiguated by payload.kind,
      // which writeInboxItem sets to "hire" for both blocking and
      // non-blocking hire surfaces (blocking lands as kind=waitpoint).
      if (item.payload?.kind === "hire") {
        return (
          <div className={DOCK_ROW}>
            {crewHref && (
              <Button asChild size="sm" variant="ghost" className="gap-1.5">
                <Link href={crewHref}>Open crew</Link>
              </Button>
            )}
            {/* approve-hire has no deny of its own; the approvals-queue
                twin does, and the inbox page wires it through onDenyHire.
                Where the page cannot (an older server, or the twin has not
                arrived), the card still says where to go — and links it. */}
            {onDenyHire ? (
              <Button
                size="sm"
                variant="outline"
                disabled={disabled || busy !== null}
                onClick={() =>
                  wrap("denied", async () => {
                    try {
                      await onDenyHire()
                    } catch (e) {
                      toast.error(e instanceof Error ? `Deny failed: ${e.message}` : "Deny failed")
                      return
                    }
                    toast.success("Hire denied — the agent will not start")
                    await onRefresh("denied")
                  })
                }
                className="gap-1.5"
              >
                <XCircle className="h-3 w-3" />
                {busy === "denied" ? "Denying…" : "Deny"}
              </Button>
            ) : (
              <span className="text-[11px] text-muted-foreground">
                To deny, fire the agent from{" "}
                {crewHref ? (
                  <Link href={crewHref} className="text-primary-hover hover:underline">
                    its crew page
                  </Link>
                ) : (
                  "its crew page"
                )}
                .
              </span>
            )}
            <Button
              size="sm"
              disabled={disabled || busy !== null}
              onClick={() =>
                wrap("approved", async () => {
                  // fetch() rejects on network failure (offline, DNS,
                  // CORS preflight). Without try/catch the user sees
                  // no toast and the action looks like silent success.
                  let res: Response
                  try {
                    res = await apiFetch(
                      `/api/v1/agents/${encodeURIComponent(item.source_id)}/approve-hire`,
                      {
                        method: "POST",
                        headers: { "Content-Type": "application/json" },
                      },
                    )
                  } catch (e) {
                    toast.error(
                      e instanceof Error
                        ? `Approve failed: ${e.message}`
                        : "Approve failed (network error)",
                    )
                    return
                  }
                  if (!res.ok) {
                    const body = (await res.json().catch(() => null)) as {
                      error?: string
                      reason?: string
                    } | null
                    toast.error(body?.error ?? `Approve failed (${res.status})`)
                    return
                  }
                  toast.success("Hire approved — agent is live")
                  await onRefresh("approved")
                })
              }
              className="gap-1.5"
            >
              <CheckCircle2 className="h-3 w-3" />
              {busy === "approved" ? "Approving…" : "Approve hire"}
            </Button>
          </div>
        )
      }
      if (isDecisionForm(item.payload?.decision_form)) {
        return (
          <HumanDecisionForm
            key={item.source_id}
            form={item.payload.decision_form}
            disabled={disabled}
            onDecide={async (approved, answer) => {
              const res = await waitpointDecide(item.workspace_id, item.source_id, approved, answer)
              if (!res.ok) {
                if (isAlreadyDecidedError(res.status, res.error)) {
                  await onRefresh("resolved")
                  return true
                }
                toast.error(res.error)
                return false
              }
              if (approved && res.queuePaused) toast.success(APPROVED_QUEUE_PAUSED)
              await onRefresh(approved ? "approved" : "denied")
              return true
            }}
          />
        )
      }
      // Both Approve and Deny hit the same /approve endpoint —
      // the body's `approved` boolean is what disambiguates. An empty
      // body decoded to approved=false because Go's JSON unmarshal
      // gives bools their zero value when absent, so a "{}" body was
      // silently equivalent to denying. The earlier "already decided
      // or expired" complaint was the second click hitting the
      // already-denied row.
      return (
        <div className={DOCK_ROW}>
          <Button
            size="sm"
            variant="outline"
            disabled={disabled || busy !== null}
            onClick={() =>
              wrap("denied", async () => {
                const res = await waitpointDecide(item.workspace_id, item.source_id, false)
                if (!res.ok) {
                  if (isAlreadyDecidedError(res.status, res.error)) {
                    toast.info("Already decided elsewhere — refreshing")
                    await onRefresh("resolved")
                    return
                  }
                  toast.error(res.error)
                  return
                }
                // Same as approve: the server cascades the inbox row;
                // a self-PATCH to "resolved" would 409 (source-managed).
                await onRefresh("denied")
              })
            }
            className="gap-1.5"
          >
            <XCircle className="h-3 w-3" />
            {busy === "denied" ? "Denying…" : "Deny"}
          </Button>
          <Button
            size="sm"
            disabled={disabled || busy !== null}
            onClick={() =>
              wrap("approved", async () => {
                const res = await waitpointDecide(item.workspace_id, item.source_id, true)
                if (!res.ok) {
                  // Somebody approved it from /activity, or it timed out. That
                  // is a resolution, not an error — the trace surface has
                  // always shown it as one, and a red toast here made the same
                  // outcome look like a broken button.
                  if (isAlreadyDecidedError(res.status, res.error)) {
                    toast.info("Already decided elsewhere — refreshing")
                    await onRefresh("resolved")
                    return
                  }
                  toast.error(res.error)
                  return
                }
                if (res.queuePaused) toast.success(APPROVED_QUEUE_PAUSED)
                // Server-side CompleteApproval already cascades the
                // inbox row to resolved via inbox.ResolveBySource, so
                // we must NOT PATCH the inbox ourselves — a waitpoint
                // is a source-managed item and the inbox PATCH rejects
                // any state other than "read" with a 409 ("use the
                // source endpoint for this kind"). Re-fetch instead, to
                // match the escalation branch below.
                await onRefresh("approved")
              })
            }
            className="gap-1.5"
          >
            <CheckCircle2 className="h-3 w-3" />
            {busy === "approved" ? "Approving…" : "Approve"}
          </Button>
        </div>
      )
    }
    case "escalation": {
      // Agent-authored skill proposals ride the escalation kind (like keeper
      // skill reviews) but resolve through the proposed-skills approve/reject
      // endpoints, not the escalation lifecycle. Disambiguated by payload.kind.
      // Approving here promotes the staged SKILL.md into the crew's registry
      // (tagged GENERATED); the server resolves this inbox row via
      // ResolveBySource so it leaves the queue.
      if (item.payload?.kind === "skill_proposal") {
        const crewId =
          typeof item.payload?.crew_id === "string" ? (item.payload.crew_id as string) : ""
        const fileName =
          typeof item.payload?.file_name === "string" ? (item.payload.file_name as string) : ""
        const resolveSkill = (action: "approve" | "reject") =>
          wrap(action, async () => {
            let res: Response
            try {
              res = await apiFetch(
                `/api/v1/skills/proposed/${action}?workspace_id=${encodeURIComponent(item.workspace_id)}`,
                {
                  method: "POST",
                  headers: { "Content-Type": "application/json" },
                  body: JSON.stringify({ crew_id: crewId, file_name: fileName }),
                },
              )
            } catch (e) {
              toast.error(
                e instanceof Error ? `${action} failed: ${e.message}` : `${action} failed`,
              )
              return
            }
            if (!res.ok) {
              const b = await res.json().catch(() => null)
              toast.error(b?.error ?? `${action} failed (${res.status})`)
              return
            }
            toast.success(action === "approve" ? "Skill approved" : "Skill rejected")
            await onRefresh(action === "approve" ? "approved" : "rejected")
          })
        return (
          <div className={DOCK_ROW}>
            <Button
              size="sm"
              variant="outline"
              disabled={disabled || busy !== null}
              onClick={() => resolveSkill("reject")}
              className="gap-1.5"
            >
              <XCircle className="h-3 w-3" />
              {busy === "reject" ? "Rejecting…" : "Reject"}
            </Button>
            <Button
              size="sm"
              disabled={disabled || busy !== null}
              onClick={() => resolveSkill("approve")}
              className="gap-1.5"
            >
              <CheckCircle2 className="h-3 w-3" />
              {busy === "approve" ? "Approving…" : "Approve"}
            </Button>
          </div>
        )
      }
      // Routine proposals ride the escalation kind too, and resolve
      // through the routine's own lifecycle endpoints — approve flips it
      // to active, reject soft-deletes the proposal. Both are MANAGER+,
      // the same tier that saved it.
      //
      // Without this branch the row fell through to the "no decision to
      // make here" note at the bottom: the inbox told a reviewer there
      // was nothing to do while the routine sat at `proposed`, unable to
      // run, with both endpoints waiting on the server. The queue said
      // "your move" and the item said "not here".
      // A draft trigger waits for a manager (B8, #2359): Activate is
      // POST /workspaces/{ws}/pipeline-schedules/{id}/activate, which also
      // closes this row. There is no Dismiss: the only other exit is deleting
      // the trigger, which is not "leave it off". Below MANAGER the card names
      // who decides and offers nothing.
      if (item.payload?.kind === "routine_trigger_activation") {
        const scheduleID = typeof item.payload?.schedule_id === "string" ? (item.payload.schedule_id as string) : ""
        if (disabled || scheduleID === "") return null
        return (
          <div className={DOCK_ROW}>
            <Button
              size="sm"
              disabled={busy !== null}
              className="gap-1.5"
              onClick={() =>
                wrap("approved", async () => {
                  let res: Response
                  try {
                    res = await apiFetch(
                      `/api/v1/workspaces/${encodeURIComponent(item.workspace_id)}/pipeline-schedules/${encodeURIComponent(scheduleID)}/activate`,
                      {
                        method: "POST",
                        headers: { "Content-Type": "application/json" },
                        // What this card shows; a draft changed since is refused.
                        body: JSON.stringify({ revision: item.payload?.revision }),
                      },
                    )
                  } catch (e) {
                    toast.error(e instanceof Error ? `Activation failed: ${e.message}` : "Activation failed")
                    return
                  }
                  if (!res.ok) {
                    const body = (await res.json().catch(() => null)) as { error?: string; code?: string } | null
                    toast.error(body?.error ?? `Activation failed (${res.status})`)
                    if (body?.code === "draft_changed") await onRefresh()
                    return
                  }
                  toast.success("Trigger activated")
                  await onRefresh("approved")
                })
              }
            >
              <Play className="h-3 w-3" />
              {busy === "approved" ? "Activating…" : "Activate trigger"}
            </Button>
          </div>
        )
      }
      if (item.payload?.kind === "routine_proposal") {
        const slug = typeof item.payload?.slug === "string" ? (item.payload.slug as string) : ""
        // No slug, no endpoint. A button that cannot work is worse than
        // none — it turns a data problem into a mystery failure.
        if (slug === "") {
          return (
            <span className="text-[11px] text-muted-foreground">
              This proposal carries no routine to act on. Open the routine to decide.
            </span>
          )
        }
        return (
          <RoutineProposalActions
            item={item}
            slug={slug}
            disabled={disabled}
            busy={busy}
            wrap={wrap}
            onRefresh={onRefresh}
          />
        )
      }

      // An escalation is an agent decision request — resolving it must go
      // through the escalation lifecycle (/escalations/{id}/resolve), NOT
      // a blind inbox flip (that 409s, since escalation is source-managed).
      // Real agent escalations carry escalation_type + a source_id that IS
      // A keeper CREDENTIAL request is not an escalations row — it is a
      // keeper_requests row, which is why resolving it here used to 404 and the
      // card admitted "a keeper request has no resolve endpoint yet". It has one
      // now, and this is the branch that uses it.
      //
      // The decision the whole tier system defers to a person was, until this,
      // the one decision the product could not accept: L4 is never granted by
      // the model alone, and the human had nowhere to say yes.
      const keeperRequestID =
        typeof item.payload?.request_id === "string" ? (item.payload.request_id as string) : ""
      const keeperCommand = item.payload?.request_type === "execute"
      if ((item.payload?.request_type === "access" || keeperCommand) && keeperRequestID) {
        const resolveKeeper = (action: "approve" | "reject") =>
          wrap(action, async () => {
            // apiFetch REJECTS on a transport failure rather than resolving with
            // a non-ok Response, and the click handler discards this promise — so
            // an uncaught rejection would leave the operator staring at a button
            // that did nothing. On a decision this consequential, "no feedback"
            // is the worst possible answer: they cannot tell a refused approval
            // from an unsent one, and the honest recovery is to try again.
            let res: Response
            try {
              res = await apiFetch(
                `/api/v1/admin/keeper/requests/${encodeURIComponent(keeperRequestID)}/resolve` +
                  `?workspace_id=${encodeURIComponent(item.workspace_id)}`,
                {
                  method: "POST",
                  headers: { "Content-Type": "application/json" },
                  body: JSON.stringify({
                    decision: action === "approve" ? "ALLOW" : "DENY",
                    reason: action === "approve" ? "Approved from inbox" : "Denied from inbox",
                  }),
                },
              )
            } catch (e) {
              toast.error(
                e instanceof Error
                  ? `Could not reach the server: ${e.message}`
                  : "Could not reach the server",
              )
              return
            }
            if (!res.ok) {
              // 403 here is usually four-eyes, not a permissions mistake, and
              // the server's message says which — so it is shown rather than
              // replaced with a generic refusal.
              let detail = `Could not resolve (HTTP ${res.status})`
              let refusedApproval = false
              try {
                const body = (await res.json()) as { detail?: string; error?: string; code?: string }
                detail = body.detail ?? body.error ?? detail
                refusedApproval = action === "approve" && isApprovalRefusal(res.status, body)
              } catch {
                // Keep the status-code message.
              }
              if (refusedApproval) setRefusal({ itemId: item.id, reason: detail })
              toast.error(detail)
              return
            }
            toast.success(`${keeperCommand ? "Command" : "Credential"} ${action === "approve" ? "approved" : "denied"}`)
            await onRefresh(action === "approve" ? "approved" : "denied")
          })

        return (
          <div className={DOCK_ROW}>
            {refusalNote}
            {keeperCommand && (
              <p id="keeper-command-hidden" className="basis-full text-body text-muted-foreground">
                The command is not shown here, because it may quote a private chat. Ask the person who works with this agent what it
                runs before you approve.
              </p>
            )}
            <Button
              size="sm"
              variant="outline"
              disabled={disabled || busy !== null}
              onClick={() => void resolveKeeper("reject")}
            >
              {busy === "reject" ? "Denying…" : "Deny"}
            </Button>
            <Button
              size="sm"
              disabled={disabled || busy !== null || approveBlocked}
              aria-describedby={[approveReasonId, keeperCommand && "keeper-command-hidden"].filter(Boolean).join(" ") || undefined}
              onClick={() => void resolveKeeper("approve")}
            >
              {busy === "approve" ? "Approving…" : "Approve"}
            </Button>
          </div>
        )
      }

      // the escalations-row id. Keeper/synthetic escalations don't — for
      // those the inbox can't resolve inline, so we point at the source.
      const escType =
        typeof item.payload?.escalation_type === "string"
          ? (item.payload.escalation_type as string)
          : ""
      const resolveEsc = (action: "approve" | "reject") =>
        wrap(action, async () => {
          // A CREDENTIAL escalation takes no resolution text (#2376): the
          // server refuses it, because the only text anyone ever typed there
          // was the secret. Every other type is answered with words.
          const res = await escalationResolve(
            item.source_id,
            action,
            escType === "CREDENTIAL"
              ? ""
              : action === "approve"
                ? "Approved from inbox"
                : "Rejected from inbox",
            item.workspace_id,
          )
          if (!res.ok) {
            if (res.approvalRefused) setRefusal({ itemId: item.id, reason: res.error })
            // 404 = no escalations row behind this item (keeper/synthetic):
            // tell the user where to handle it instead of a raw error.
            toast.error(
              res.status === 404
                ? "Resolve this from its source (crew escalations / review panel)."
                : res.error,
            )
            return
          }
          // The lifecycle cascades the inbox row to resolved via
          // ResolveBySource server-side; refresh to pick that up.
          toast.success(`Escalation ${action === "approve" ? "approved" : "rejected"}`)
          if (res.note) toast.warning(res.note)
          await onRefresh(action === "approve" ? "approved" : "rejected")
        })

      // CREDENTIAL escalations: when the agent already proposed a value, it is
      // sitting in the vault as PENDING_APPROVAL, so Approve just activates it
      // (no secret to type here) and Reject discards it — one-click both ways.
      // An ASK (#2376: needs_credential_value, or a legacy free-text ask)
      // needs the masked input on the crew's escalation card, which posts the
      // value to /supply — never through this row, never through /resolve.
      if (escType === "CREDENTIAL") {
        if (item.payload?.has_pending_credential === true) {
          return (
            <div className={DOCK_ROW}>
              {refusalNote}
              <Button
                size="sm"
                variant="outline"
                disabled={disabled || busy !== null}
                onClick={() => resolveEsc("reject")}
                className="gap-1.5"
              >
                <XCircle className="h-3 w-3" />
                {busy === "reject" ? "Rejecting…" : "Reject"}
              </Button>
              <Button
                size="sm"
                disabled={disabled || busy !== null || approveBlocked}
                aria-describedby={approveReasonId}
                onClick={() => resolveEsc("approve")}
                className="gap-1.5"
              >
                <CheckCircle2 className="h-3 w-3" />
                {busy === "approve" ? "Approving…" : "Approve"}
              </Button>
            </div>
          )
        }
        if (item.payload?.needs_credential_value === true) {
          return (
            <SupplyCredential
              disabled={disabled || busy !== null}
              blocked={approveBlocked}
              reasonId={approveReasonId}
              reason={refusalNote}
              rejecting={busy === "reject"}
              onReject={() => resolveEsc("reject")}
              onSupply={(value) => wrap("approve", async () => {
                const res = await escalationSupplyCredential(item.source_id, value, item.workspace_id)
                if (!res.ok) {
                  if (res.approvalRefused) setRefusal({ itemId: item.id, reason: res.error })
                  toast.error(res.status === 404 ? "Supply this from its source (crew escalations)." : res.error)
                  return
                }
                toast.success("Credential supplied · the agent gets its name, never the value")
                await onRefresh("supplied")
              })}
            />
          )
        }
        return (
          <div className={DOCK_ROW}>
            <span className="text-[11px] text-muted-foreground">
              {item.payload?.needs_credential_value === true
                ? "The agent is asking for a value it does not have — supply it from the crew’s escalations panel. It goes into the vault; the agent gets a name, never the value."
                : "To grant the credential, supply it from the crew’s escalations panel."}
            </span>
            <Button
              size="sm"
              variant="outline"
              disabled={disabled || busy !== null}
              onClick={() => resolveEsc("reject")}
              className="gap-1.5"
            >
              <XCircle className="h-3 w-3" />
              {busy === "reject" ? "Rejecting…" : "Reject"}
            </Button>
          </div>
        )
      }
      // A question: the answer is the resolution text.
      if (escType === "TEXT") {
        return (
          <AnswerQuestion
            disabled={disabled || busy !== null}
            sending={busy === "approve"}
            rejecting={busy === "reject"}
            onReject={() => resolveEsc("reject")}
            onSend={async (text) => {
              let ok = false
              await wrap("approve", async () => {
                const res = await escalationResolve(item.source_id, "approve", text, item.workspace_id)
                if (!res.ok) {
                  toast.error(res.status === 404 ? "Resolve this from its source (crew escalations / review panel)." : res.error)
                  return
                }
                toast.success("Answer sent")
                ok = true
                await onRefresh("approved")
              })
              return ok
            }}
          />
        )
      }
      // Real agent escalation (non-credential): inline approve / reject.
      if (escType !== "") {
        return (
          <div className={DOCK_ROW}>
            <Button
              size="sm"
              variant="outline"
              disabled={disabled || busy !== null}
              onClick={() => resolveEsc("reject")}
              className="gap-1.5"
            >
              <XCircle className="h-3 w-3" />
              {busy === "reject" ? "Rejecting…" : "Reject"}
            </Button>
            <Button
              size="sm"
              disabled={disabled || busy !== null}
              onClick={() => resolveEsc("approve")}
              className="gap-1.5"
            >
              <CheckCircle2 className="h-3 w-3" />
              {busy === "approve" ? "Approving…" : "Approve"}
            </Button>
          </div>
        )
      }
      // Keeper / synthetic escalation — no inline decision to make here; the
      // source review tracks the outcome. There's no resolve endpoint behind
      // it, so the inbox row is the only handle: point at Archive (enabled
      // for these) rather than a button that 409s.
      return (
        <span className="text-[11px] text-muted-foreground">
          No decision to make here — its source review tracks the outcome. Use “Archive” to clear it
          from your inbox.
        </span>
      )
    }
    case "failed_run":
      if (item.payload?.subkind === "work_run_failure") {
        return (
          <Button size="sm" disabled={disabled || busy !== null}
            onClick={() => wrap("dismissed", async () => onResolve("dismissed"))}>
            Dismiss
          </Button>
        )
      }
      // Scheduled failures carry a run ID but no slug or replayable inputs.
      if (typeof item.payload?.pipeline_slug !== "string" || !item.payload.pipeline_slug) {
        const runId = item.payload?.run_id
        const hasRun = typeof runId === "string" && runId.length > 0
        return <div className={DOCK_ROW}>
          <Button size="sm" variant="ghost" disabled={disabled || busy !== null}
            onClick={() => wrap("dismissed", async () => onResolve("dismissed"))}>Dismiss</Button>
          <ReplaceToken item={item} />
          <Button size="sm" asChild>
            <Link href={hasRun ? entityHref({ kind: "run", runId }) : "/routines"}>
              {hasRun ? "Open run" : "Open routines"}
            </Link>
          </Button>
        </div>
      }
      return (
        <div className={DOCK_ROW}>
          <Button
            size="sm"
            variant="ghost"
            disabled={disabled || busy !== null}
            onClick={() => wrap("cancelled", async () => onResolve("cancelled"))}
            className="gap-1.5"
          >
            Cancel
          </Button>
          <ReplaceToken item={item} />
          <Button
            size="sm"
            disabled={disabled || busy !== null}
            onClick={() =>
              wrap("retried", async () => {
                const slug = item.payload?.pipeline_slug
                if (typeof slug !== "string" || !slug) return
                const inputs = (item.payload?.inputs ?? {}) as Record<string, unknown>
                try {
                  const res = await apiFetch(`/api/v1/inbox/${encodeURIComponent(item.id)}?workspace_id=${encodeURIComponent(item.workspace_id)}`, { cache: "no-store" })
                  const fresh = res.ok ? await res.json() : null
                  if (fresh?.id !== item.id || fresh.workspace_id !== item.workspace_id || fresh.kind !== "failed_run" || fresh.payload?.pipeline_slug !== slug) {
                    throw new Error("We couldn’t verify the current Inbox item. Refresh and try again.")
                  }
                  if (fresh.state === "resolved") {
                    toast.success("This item has already been resolved.")
                    await onRefresh()
                    return
                  }
                  if (fresh.state !== "read" && fresh.state !== "unread") throw new Error("Refresh the Inbox before retrying.")
                  await startRoutine(
                    `/api/v1/workspaces/${encodeURIComponent(item.workspace_id)}/pipelines/${encodeURIComponent(slug)}/run`,
                    { inputs, triggered_via: "manual" },
                    item.id,
                    () => onResolve("retried"),
                  )
                } catch (e) {
                  toast.error(e instanceof Error ? e.message : "We couldn’t confirm the start.")
                  return
                }
                toast.success(`Routine ${slug} re-queued — see /activity`)
              })
            }
            className="gap-1.5"
          >
            <ScrollText className="h-3 w-3" />
            {busy === "retried" ? "Retrying…" : "Retry"}
          </Button>
        </div>
      )
    case "memory_consolidation": {
      // /consolidate/proposed/{id}/approve and /reject have existed since the
      // consolidator shipped, and proposal_id is in the payload — the inbox
      // simply never called them, so the only offered action was Dismiss.
      const proposalID =
        typeof item.payload?.proposal_id === "string" ? item.payload.proposal_id : ""
      if (!proposalID) {
        return (
          <Button
            size="sm"
            disabled={disabled || busy !== null}
            onClick={() => wrap("dismissed", async () => onResolve("dismissed"))}
            className="gap-1.5"
          >
            Dismiss
          </Button>
        )
      }
      const decide = (action: "approve" | "reject") =>
        wrap(action, async () => {
          let res: Response
          try {
            res = await apiFetch(
              `/api/v1/consolidate/proposed/${encodeURIComponent(proposalID)}/${action}?workspace_id=${encodeURIComponent(item.workspace_id)}`,
              { method: "POST", headers: { "Content-Type": "application/json" } },
            )
          } catch (e) {
            toast.error(e instanceof Error ? `${action} failed: ${e.message}` : `${action} failed`)
            return
          }
          if (!res.ok) {
            const b = await res.json().catch(() => null)
            toast.error(b?.error ?? `${action} failed (${res.status})`)
            return
          }
          toast.success(action === "approve" ? "Consolidation accepted" : "Consolidation rejected")
          await onResolve(action === "approve" ? "approved" : "rejected")
        })
      return (
        <div className={DOCK_ROW}>
          <Button
            size="sm"
            variant="outline"
            disabled={disabled || busy !== null}
            onClick={() => decide("reject")}
            className="gap-1.5"
          >
            <XCircle className="h-3 w-3" />
            {busy === "reject" ? "Rejecting…" : "Reject"}
          </Button>
          <Button
            size="sm"
            disabled={disabled || busy !== null}
            onClick={() => decide("approve")}
            className="gap-1.5"
          >
            <CheckCircle2 className="h-3 w-3" />
            {busy === "approve" ? "Accepting…" : "Accept"}
          </Button>
        </div>
      )
    }
    case "schedule_circuit_breaker_tripped": {
      // The schedule turned itself off after N consecutive failures. Turning it
      // back on is PATCH pipeline-schedules/{id} {enabled:true} — the same call
      // `crewship routine schedules enable` makes, and OWNER/ADMIN like it.
      const scheduleID =
        typeof item.payload?.schedule_id === "string" ? item.payload.schedule_id : ""
      if (!scheduleID) {
        return (
          <Button
            size="sm"
            disabled={disabled || busy !== null}
            onClick={() => wrap("dismissed", async () => onResolve("dismissed"))}
            className="gap-1.5"
          >
            Dismiss
          </Button>
        )
      }
      return (
        <div className={DOCK_ROW}>
          <Button asChild size="sm" variant="ghost" className="gap-1.5">
            <Link href="/routines">
              <ScrollText className="h-3 w-3" />
              Open routines
            </Link>
          </Button>
          <ReplaceToken item={item} />
          <Button
            size="sm"
            disabled={disabled || busy !== null}
            onClick={() =>
              wrap("reenabled", async () => {
                let res: Response
                try {
                  res = await apiFetch(
                    `/api/v1/workspaces/${encodeURIComponent(item.workspace_id)}/pipeline-schedules/${encodeURIComponent(scheduleID)}`,
                    {
                      method: "PATCH",
                      headers: { "Content-Type": "application/json" },
                      body: JSON.stringify({ enabled: true }),
                    },
                  )
                } catch (e) {
                  toast.error(
                    e instanceof Error
                      ? `Re-enable failed: ${e.message}`
                      : "Re-enable failed (network error)",
                  )
                  return
                }
                if (!res.ok) {
                  const b = await res.json().catch(() => null)
                  toast.error(b?.error ?? `Re-enable failed (${res.status})`)
                  return
                }
                toast.success("Schedule re-enabled — it fires on the next tick")
                await onResolve("reenabled")
              })
            }
            className="gap-1.5"
          >
            <Power className="h-3 w-3" />
            {busy === "reenabled" ? "Enabling…" : "Re-enable schedule"}
          </Button>
        </div>
      )
    }
    case "schedule_missed": {
      // The occurrences are gone; what a person wants is to fire it now, which
      // is the same out-of-cycle run the CLI's `schedules now` performs.
      const scheduleID =
        typeof item.payload?.schedule_id === "string" ? item.payload.schedule_id : ""
      return (
        <div className={DOCK_ROW}>
          <Button
            size="sm"
            variant="ghost"
            disabled={disabled || busy !== null}
            onClick={() => wrap("dismissed", async () => onResolve("dismissed"))}
            className="gap-1.5"
          >
            Dismiss
          </Button>
          {scheduleID !== "" && (
            <Button
              size="sm"
              disabled={disabled || busy !== null}
              onClick={() =>
                wrap("ran", async () => {
                  let res: Response
                  try {
                    res = await apiFetch(
                      `/api/v1/workspaces/${encodeURIComponent(item.workspace_id)}/pipeline-schedules/${encodeURIComponent(scheduleID)}/run`,
                      { method: "POST", headers: { "Content-Type": "application/json" } },
                    )
                  } catch (e) {
                    toast.error(
                      e instanceof Error
                        ? `Run failed: ${e.message}`
                        : "Run failed (network error)",
                    )
                    return
                  }
                  if (!res.ok) {
                    const b = await res.json().catch(() => null)
                    toast.error(b?.error ?? `Run failed (${res.status})`)
                    return
                  }
                  toast.success("Schedule fired — see /activity")
                  await onResolve("ran")
                })
              }
              className="gap-1.5"
            >
              <Play className="h-3 w-3" />
              {busy === "ran" ? "Running…" : "Run now"}
            </Button>
          )}
        </div>
      )
    }
    case "run_needs_human":
      // The §12 contract kind: the card carries its own actions[] and the
      // server performs them (answer / take_over / dismiss, B15). Falling
      // through to the generic Dismiss below PATCHed the row and never
      // reached the session that asked — which is the whole point.
      return (
        <RunNeedsHumanActions item={item} onAct={onAct} onRefresh={onRefresh} disabled={disabled} />
      )
    case "message":
      // A backup incident, delivered to every instance admin: View failure
      // opens the run in Admin › Backups › Backup history, Retry starts the
      // plan again. The server resolves the card itself when the incident
      // clears (the next good run), so Retry does not resolve it here.
      if (item.payload?.subkind === "backup_incident") {
        const viewURL = backupIncidentURL(item)
        const planID = typeof item.payload?.plan_id === "string" ? item.payload.plan_id : ""
        return (
          <div className={DOCK_ROW}>
            <Button
              size="sm"
              variant="ghost"
              disabled={disabled || busy !== null}
              onClick={() => wrap("dismissed", async () => onResolve("dismissed"))}
              className="gap-1.5"
            >
              Dismiss
            </Button>
            {viewURL && (
              <Button asChild size="sm" variant="outline" className="gap-1.5">
                <Link href={viewURL}>
                  <ScrollText className="h-3 w-3" />
                  View failure
                </Link>
              </Button>
            )}
            {planID && (
              <Button
                size="sm"
                disabled={disabled || busy !== null}
                className="gap-1.5"
                onClick={() =>
                  wrap("retry", async () => {
                    let res: Response
                    try {
                      res = await apiFetch("/api/v1/admin/instance/backups/run", {
                        method: "POST",
                        headers: { "Content-Type": "application/json" },
                        body: JSON.stringify({ plan_id: planID }),
                      })
                    } catch (e) {
                      toast.error(e instanceof Error ? `Retry failed: ${e.message}` : "Retry failed (network error)")
                      return
                    }
                    if (!res.ok) {
                      const body = (await res.json().catch(() => null)) as { error?: string } | null
                      toast.error(body?.error ?? `Retry failed (${res.status})`)
                      return
                    }
                    toast.success("Backup started · the card clears when it succeeds")
                  })
                }
              >
                <Play className="h-3 w-3" />
                {busy === "retry" ? "Starting…" : "Retry"}
              </Button>
            )}
          </div>
        )
      }
      // Messages from the orchestrator (e.g. "ENG-1 ready for review")
      // carry the issue identifier in payload so the inbox can offer
      // a one-click jump to the issue. Without this the user reads
      // the title and has nowhere to go. "Agent replied" items carry
      // chat_url instead — deep link straight into the session.
      return (
        <div className={DOCK_ROW}>
          <Button
            size="sm"
            variant="ghost"
            disabled={disabled || busy !== null}
            onClick={() => wrap("dismissed", async () => onResolve("dismissed"))}
            className="gap-1.5"
          >
            Dismiss
          </Button>
          {!hideMessageLinks && typeof item.payload?.issue_identifier === "string" && (
            <Button asChild size="sm" className="gap-1.5">
              <Link href={`/issues/${encodeURIComponent(item.payload.issue_identifier as string)}`}>
                <CircleDot className="h-3 w-3" />
                Open {item.payload.issue_identifier}
              </Link>
            </Button>
          )}
          {!hideMessageLinks && safeChatURL(item) && (
            <Button asChild size="sm" className="gap-1.5">
              <Link href={safeChatURL(item) as string}>
                <MessageSquare className="h-3 w-3" />
                Open chat
              </Link>
            </Button>
          )}
        </div>
      )
    default:
      return (
        <Button
          size="sm"
          disabled={disabled || busy !== null}
          onClick={() => wrap("dismissed", async () => onResolve("dismissed"))}
          className="gap-1.5"
        >
          Dismiss
        </Button>
      )
  }
}

/** Question from an agent: a written answer, sent as the resolution. */
function AnswerQuestion({ disabled, sending, rejecting, onReject, onSend }: {
  disabled: boolean
  sending: boolean
  rejecting: boolean
  onReject: () => void
  onSend: (text: string) => Promise<boolean>
}) {
  const [text, setText] = useState("")
  const answer = text.trim()
  return (
    <div className="flex w-full flex-col gap-2">
      <Textarea
        aria-label="Your answer"
        rows={3}
        value={text}
        disabled={disabled}
        placeholder="Write your answer…"
        onChange={(e) => setText(e.target.value)}
      />
      <div className={DOCK_ROW}>
        <Button size="sm" variant="outline" disabled={disabled} onClick={onReject} className="gap-1.5">
          <XCircle className="h-3 w-3" />
          {rejecting ? "Rejecting…" : "Reject"}
        </Button>
        <Button size="sm" disabled={disabled || answer === ""} onClick={() => void onSend(answer)} className="gap-1.5">
          <Send className="h-3 w-3" />
          {sending ? "Sending…" : "Send answer"}
        </Button>
      </div>
    </div>
  )
}

/**
 * Credential request: the value goes to the vault through /supply and nowhere
 * else. The field is masked, never prefilled, and is emptied as soon as it is
 * sent, whatever the answer; the value is not put in a toast, a log or state
 * beyond this field.
 */
function SupplyCredential({ disabled, blocked, reasonId, reason, rejecting, onReject, onSupply }: {
  disabled: boolean
  /** The server does not take a value here; rejecting stays open. */
  blocked: boolean
  reasonId?: string
  reason?: React.ReactNode
  rejecting: boolean
  onReject: () => void
  onSupply: (value: string) => Promise<void>
}) {
  const [value, setValue] = useState("")
  const send = () => {
    const v = value
    setValue("")
    void onSupply(v)
  }
  return (
    <div className="flex w-full flex-col gap-2">
      <label className="flex flex-col gap-1 text-label text-muted-foreground">
        Value
        <Input
          type="password"
          autoComplete="off"
          spellCheck={false}
          value={value}
          disabled={disabled || blocked}
          placeholder="secret_…"
          onChange={(e) => setValue(e.target.value)}
        />
      </label>
      <p className="m-0 text-label text-muted-foreground">It goes into the vault. The agent gets the credential’s name, never the value.</p>
      {reason}
      <div className={DOCK_ROW}>
        <Button size="sm" variant="outline" disabled={disabled} onClick={onReject} className="gap-1.5">
          <XCircle className="h-3 w-3" />
          {rejecting ? "Rejecting…" : "Reject"}
        </Button>
        <Button size="sm" disabled={disabled || blocked || value === ""} aria-describedby={reasonId} onClick={send} className="gap-1.5">
          <KeyRound className="h-3 w-3" />
          Supply credential
        </Button>
      </div>
    </div>
  )
}

/**
 * Approve or reject a routine proposal. Approving also approves the
 * routine's http credential steps, so the card lists each destination and
 * the credential it would send (read from the routine detail, which shows
 * them to OWNER/ADMIN) and sends those credential ids with the reviewed
 * definition hash: the server binds exactly the credentials shown, and
 * answers 409 with the current list when a step would now send another one
 * (security review 5, #4).
 */
function RoutineProposalActions({ item, slug, disabled, busy, wrap, onRefresh }: {
  item: InboxItem
  slug: string
  disabled: boolean
  busy: string | null
  wrap: (action: string, fn: () => Promise<void>) => Promise<void>
  onRefresh: (action?: string) => void | Promise<void>
}) {
  const reviewedHash = typeof item.payload?.definition_hash === "string" ? (item.payload.definition_hash as string) : ""
  const routinePath = `/api/v1/workspaces/${encodeURIComponent(item.workspace_id)}/pipelines/${encodeURIComponent(slug)}`
  const [destinations, setDestinations] = useState<RoutineCredentialDestination[]>([])
  // Without a reviewed hash nothing is approved but the status, so there
  // is nothing to list.
  const [loading, setLoading] = useState(reviewedHash !== "")
  useEffect(() => {
    if (!reviewedHash) return
    let live = true
    void (async () => {
      try {
        const res = await apiFetch(routinePath)
        const body = res.ok ? await res.json().catch(() => null) : null
        if (live) setDestinations(readCredentialDestinations(body))
      } catch {
        // Unreadable: approve sends no credential ids and approves no
        // credential destination.
      } finally {
        if (live) setLoading(false)
      }
    })()
    return () => {
      live = false
    }
  }, [routinePath, reviewedHash])

  const resolveRoutine = (action: "approve" | "reject") =>
    wrap(action, async () => {
      let res: Response
      try {
        // Approve covers the version this proposal was raised for and the
        // credentials listed: the server refuses (409) if either changed.
        res = await apiFetch(
          `${routinePath}/${action}`,
          action === "approve" && reviewedHash
            ? { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(reviewedApprovalBody(reviewedHash, destinations)) }
            : { method: "POST" },
        )
      } catch (e) {
        toast.error(
          e instanceof Error ? `${action} failed: ${e.message}` : `${action} failed`,
        )
        return
      }
      if (!res.ok) {
        const b = await res.json().catch(() => null)
        if (res.status === 409 && Array.isArray(b?.credential_destinations)) {
          // A step would now send a credential the reviewer was not shown.
          // Show the current list and let them approve again.
          setDestinations(readCredentialDestinations(b))
          toast.error("A credential this routine sends changed since you reviewed it. Check the updated list and approve again.")
          return
        }
        // 409 is the other reviewer having got there first. That is
        // the queue working, not a failure, so it must not read as
        // one.
        toast.error(
          res.status === 409 && b?.definition_hash
            ? "The routine changed since this request. Open the routine and review the current version."
            : res.status === 409
            ? `Already decided — this routine is ${b?.status ?? "no longer awaiting approval"}.`
            : (b?.error ?? `${action} failed (${res.status})`),
        )
        await onRefresh("resolved")
        return
      }
      toast.success(action === "approve" ? "Routine approved" : "Routine rejected")
      await onRefresh(action === "approve" ? "approved" : "rejected")
    })

  return (
    <div className="flex flex-col gap-2">
      <RoutineCredentialDestinations destinations={destinations} />
      <div className={DOCK_ROW}>
        <Button
          size="sm"
          variant="outline"
          disabled={disabled || busy !== null}
          onClick={() => resolveRoutine("reject")}
          className="gap-1.5"
        >
          <XCircle className="h-3 w-3" />
          {busy === "reject" ? "Rejecting…" : "Reject"}
        </Button>
        <Button
          size="sm"
          disabled={disabled || busy !== null || loading}
          onClick={() => resolveRoutine("approve")}
          className="gap-1.5"
        >
          <CheckCircle2 className="h-3 w-3" />
          {busy === "approve" ? "Approving…" : "Approve"}
        </Button>
      </div>
    </div>
  )
}
