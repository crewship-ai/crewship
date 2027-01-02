"use client"

/**
 * The delivery mode of a credential — Protected, Exception or Refused — and,
 * for an admin, the plaintext exception that turns a Refused credential into
 * one the agent may hold (credentials PRD 1.0 §1, M-02, M-04).
 *
 * The server decides the mode (creddelivery.Decide) and enforces who may
 * approve an exception (OWNER/ADMIN, a reason, never SEALED or handle-only).
 * These components only show the answer and ask for the reason; every
 * refusal message comes from the server unchanged.
 */

import * as React from "react"
import { ShieldAlert, ShieldCheck, ShieldOff } from "lucide-react"

import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { CreateSurface, CreateSurfaceBody, CreateSurfaceField, CreateSurfaceHeader } from "@/components/layout/create-surface"
import { Spinner } from "@/components/ui/spinner"
import { Textarea } from "@/components/ui/textarea"
import { apiFetch } from "@/lib/api-fetch"
import {
  DELIVERY_MODES,
  LONG_LIVED_AGENT_TOKEN_LABEL,
  MAX_EXCEPTION_REASON_LENGTH,
  approveAgentDeliveryException,
  canApproveException,
  deliveryConsumerText,
  deliveryModeLabel,
  deliveryReasonText,
  peerQueryLineText,
  crewServiceLineText,
  type CrewServiceLine,
  type PeerQueryLine,
  isDeliveryMode,
  isLongLivedTokenReason,
  withdrawAgentDeliveryException,
  type AgentDeliveryException,
  type AgentDeliveryState,
} from "@/lib/credentials/delivery-mode"
import { formatDate } from "@/lib/time"
import { cn } from "@/lib/utils"

const ICONS = { PROTECTED: ShieldCheck, EXCEPTION: ShieldAlert, REFUSED: ShieldOff } as const

export interface DeliveryModeBadgeProps {
  mode: string | null | undefined
  reason?: string | null
  className?: string
}

/** The mode as a chip. An unknown or missing mode is shown as unknown, never as Protected. */
export function DeliveryModeBadge({ mode, reason, className }: DeliveryModeBadgeProps) {
  if (!isDeliveryMode(mode)) {
    return (
      <Badge
        variant="outline"
        className={cn("h-4 shrink-0 border-dashed border-foreground/15 px-1 font-sans text-micro font-semibold text-muted-foreground-soft", className)}
        title="This server did not report how this credential reaches an agent."
      >
        Mode ?
      </Badge>
    )
  }
  const meta = DELIVERY_MODES[mode]
  const Icon = ICONS[mode]
  const why = deliveryReasonText(reason)
  const label = deliveryModeLabel(mode, reason)
  return (
    <Badge
      variant="outline"
      data-mode={mode}
      className={cn("h-4 shrink-0 gap-0.5 px-1 font-sans text-micro font-semibold", meta.badgeClass, className)}
      title={why ? `${label} — ${why}` : `${label} — ${meta.consequence}`}
    >
      <Icon className="size-2.5" aria-hidden />
      {label}
    </Badge>
  )
}

export interface DeliveryModeCredential {
  id: string
  name: string
  sensitivity?: string | null
  delivery_mode?: string | null
  delivery_reason?: string | null
  delivery_consumers?: string[] | null
  delivery_peer_query?: PeerQueryLine | null
  delivery_crew_service?: CrewServiceLine | null
  agent_delivery_exception?: AgentDeliveryException | null
}

export interface DeliveryModePanelProps {
  workspaceId: string
  credential: DeliveryModeCredential
  /** OWNER or ADMIN: may approve and withdraw an exception. */
  canManage: boolean
  /** Called with the server's answer after an approve or withdraw. */
  onChanged?: (state: AgentDeliveryState) => void
}

/** The mode, why, through which path, and the exception controls for an admin. */
export function DeliveryModePanel({ workspaceId, credential, canManage, onChanged }: DeliveryModePanelProps) {
  const [state, setState] = React.useState<AgentDeliveryState | null>(null)
  const [dialogOpen, setDialogOpen] = React.useState(false)
  const [withdrawing, setWithdrawing] = React.useState(false)
  const [error, setError] = React.useState<string | null>(null)

  // A change made here wins over the payload until the credential changes.
  const current = state && state.credential_id === credential.id ? state : null
  const mode = current?.delivery_mode ?? credential.delivery_mode ?? null
  const reason = current?.delivery_reason ?? credential.delivery_reason ?? null
  const exception: AgentDeliveryException | null = current
    ? (current.agent_delivery === "exception" ? { reason: current.reason, approved_by: current.approved_by, approved_at: current.approved_at } : null)
    : credential.agent_delivery_exception ?? null
  const consumers = credential.delivery_consumers ?? []
  const approvable = canApproveException({ sensitivity: credential.sensitivity, delivery_reason: reason })
  const longLivedToken = isLongLivedTokenReason(reason)

  function applied(next: AgentDeliveryState) {
    setState(next)
    onChanged?.(next)
  }

  async function withdraw() {
    setWithdrawing(true)
    setError(null)
    try {
      applied(await withdrawAgentDeliveryException(apiFetch, workspaceId, credential.id))
    } catch (e) {
      setError(e instanceof Error ? e.message : "The exception was not withdrawn.")
    } finally {
      setWithdrawing(false)
    }
  }

  return (
    <div className="space-y-2" data-testid="delivery-mode-panel">
      <div className="flex flex-wrap items-center gap-2">
        <DeliveryModeBadge mode={mode} reason={reason} />
        {isDeliveryMode(mode) && <span className="text-label text-muted-foreground">{DELIVERY_MODES[mode].consequence}</span>}
      </div>
      {reason && <p className="text-label text-foreground/80">{deliveryReasonText(reason)}</p>}
      {consumers.length > 0 && (
        <p className="text-label text-muted-foreground">Delivered to: {consumers.map(deliveryConsumerText).join(", ")}</p>
      )}
      {credential.delivery_peer_query && (
        <p className="text-label text-muted-foreground" data-testid="delivery-peer-query">
          {peerQueryLineText(credential.delivery_peer_query)}
        </p>
      )}
      {credential.delivery_crew_service && (
        <p className="text-label text-muted-foreground" data-testid="delivery-crew-service">
          {crewServiceLineText(credential.delivery_crew_service)}
        </p>
      )}
      {exception && (
        <div className="rounded-md border border-warn/40 bg-warn/[0.06] px-3 py-2 text-label" data-testid="delivery-exception">
          <div className="font-medium">
            {longLivedToken ? `${LONG_LIVED_AGENT_TOKEN_LABEL}: exception approved` : "Exception approved"}
            {exception.approved_at ? ` on ${formatDate(exception.approved_at)}` : ""}
          </div>
          <div className="text-foreground/80">Reason: {exception.reason}</div>
        </div>
      )}
      {canManage && (
        <div className="flex flex-wrap items-center gap-2 pt-1">
          {exception ? (
            <Button variant="outline" size="sm" onClick={withdraw} disabled={withdrawing}>
              {withdrawing && <Spinner className="h-3 w-3" />}
              Withdraw exception
            </Button>
          ) : mode === "REFUSED" && approvable ? (
            <Button variant="outline" size="sm" onClick={() => setDialogOpen(true)}>
              <ShieldAlert className="h-3 w-3" aria-hidden />
              Allow exception
            </Button>
          ) : mode === "REFUSED" ? (
            <span className="text-label text-muted-foreground">No exception is possible for a sealed or handle-only credential.</span>
          ) : null}
        </div>
      )}
      {error && <p role="alert" className="text-xs text-destructive">{error}</p>}
      {dialogOpen && (
        <AllowExceptionDialog
          workspaceId={workspaceId}
          credentialId={credential.id}
          credentialName={credential.name}
          longLivedToken={longLivedToken}
          open={dialogOpen}
          onOpenChange={setDialogOpen}
          onApproved={(next) => { applied(next); setDialogOpen(false) }}
        />
      )}
    </div>
  )
}

export interface AllowExceptionDialogProps {
  workspaceId: string
  credentialId: string
  credentialName: string
  /** A Claude setup-token: the exception is named with the D6 label. */
  longLivedToken?: boolean
  open: boolean
  onOpenChange: (open: boolean) => void
  onApproved: (state: AgentDeliveryState) => void
}

/** Asks for the reason and states plainly what an exception gives away. */
export function AllowExceptionDialog({ workspaceId, credentialId, credentialName, longLivedToken, open, onOpenChange, onApproved }: AllowExceptionDialogProps) {
  const [reason, setReason] = React.useState("")
  const [submitting, setSubmitting] = React.useState(false)
  const [error, setError] = React.useState<string | null>(null)
  const trimmed = reason.trim()
  const tooLong = trimmed.length > MAX_EXCEPTION_REASON_LENGTH

  async function submit() {
    if (!trimmed || tooLong) {
      setError(trimmed ? `Keep the reason under ${MAX_EXCEPTION_REASON_LENGTH} characters.` : "A reason is required.")
      return
    }
    setSubmitting(true)
    setError(null)
    try {
      onApproved(await approveAgentDeliveryException(apiFetch, workspaceId, credentialId, trimmed))
    } catch (e) {
      setError(e instanceof Error ? e.message : "The exception was not approved.")
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <CreateSurface open={open} onOpenChange={onOpenChange} size="sm">
      <CreateSurfaceHeader
        icon={ShieldAlert}
        accent="amber"
        context={credentialName}
        title={longLivedToken ? `${LONG_LIVED_AGENT_TOKEN_LABEL}?` : "Allow plaintext delivery to agents?"}
        description={
          longLivedToken
            ? "This Claude subscription token is long-lived and has no protected path. An exception lets it run, at a cost."
            : "This credential has no protected path. An exception lets it run, at a cost."
        }
        onClose={() => onOpenChange(false)}
      />
      <CreateSurfaceBody>
        <div className="space-y-3">
          <p role="note" className="rounded-md border border-destructive/30 bg-chip-danger-bg px-3 py-2 text-label text-foreground">
            <ShieldAlert className="mr-1 inline size-3.5 text-destructive" aria-hidden />
            Every agent in a crew that receives this credential can read the value, print it and send it anywhere the crew
            can reach. The approval, your name and the reason go to the credential&rsquo;s audit timeline, and so does every delivery.
          </p>
          <CreateSurfaceField label="Reason (required)" htmlFor="exception-reason" error={error}
            hint="Say why this integration cannot work through the sidecar. Whoever reviews exceptions later reads this.">
            <Textarea
              id="exception-reason"
              rows={3}
              autoFocus
              value={reason}
              onChange={(e) => { setReason(e.target.value); setError(null) }}
              placeholder="Why must the agent hold this value?"
              aria-invalid={error ? true : undefined}
              className="text-control"
            />
          </CreateSurfaceField>
          <div className="flex items-center justify-end gap-2 pt-1">
            <Button variant="ghost" size="sm" onClick={() => onOpenChange(false)} disabled={submitting}>
              Cancel
            </Button>
            <Button size="sm" onClick={submit} disabled={submitting || trimmed === ""}>
              {submitting && <Spinner className="h-3 w-3" />}
              Allow exception
            </Button>
          </div>
        </div>
      </CreateSurfaceBody>
    </CreateSurface>
  )
}
