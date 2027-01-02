"use client"

import { useState } from "react"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { CheckCircle2, Clock, Lock, ShieldAlert, Users } from "lucide-react"
import { useSessionSafe } from "@/hooks/use-auth"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { StatusPill } from "@/components/ui/status-pill"
import type { StatusTone } from "@/lib/format-status"
import { apiFetch } from "@/lib/api-fetch"
import { toApiError } from "@/lib/api-error"
import { timeAgo } from "@/lib/time"
import { useLateEdits } from "@/hooks/use-late-edits"
import { cn } from "@/lib/utils"

/**
 * A network access request: an agent was refused a host and the crew's
 * approvers were asked. The server decides who may approve (`can_approve`)
 * and checks again on the click; this file only shows that answer.
 */
export interface NetworkRequest {
  id: string
  crew_id: string
  crew_name: string
  host: string
  port: number
  state: NetworkRequestState
  can_approve: boolean
  recipients: string[]
  reasons?: string[]
  agent_name?: string
  agent_slug?: string
  attempts: number
  created_at: string
  last_requested_at: string
  approved_at?: string
  approved_by_name?: string
}

export type NetworkRequestState = "pending_approval" | "pending_idle" | "active"

export const NETWORK_REQUEST_STATE: Record<NetworkRequestState, { label: string; tone: StatusTone }> = {
  pending_approval: { label: "Waiting for approval", tone: "warn" },
  pending_idle: { label: "Approved · waiting for work to finish", tone: "blue" },
  active: { label: "Site is available", tone: "success" },
}

/** An active request stays in the chat for a day, then the chat is about the work again. */
const ACTIVE_CARD_MS = 24 * 60 * 60 * 1000

type RequestScope = { workspaceId: string; chatId?: string }

function listPath({ chatId }: RequestScope) {
  return chatId ? `/api/v1/chats/${encodeURIComponent(chatId)}/network-requests` : "/api/v1/network-requests"
}

export function networkRequestsKey(actor: string, workspaceId: string, chatId?: string) {
  return ["network-access-requests", actor, workspaceId, chatId ?? "inbox"] as const
}

/** Requests the signed-in person may see: in a chat, the ones its agents raised; without one, the ones they may approve. */
export function useNetworkRequests(scope: RequestScope & { actor: string | null; enabled?: boolean }) {
  const { actor, workspaceId, chatId, enabled = true } = scope
  return useQuery<NetworkRequest[]>({
    queryKey: networkRequestsKey(actor ?? "", workspaceId, chatId),
    enabled: enabled && Boolean(actor && workspaceId),
    gcTime: 0,
    retry: false,
    refetchInterval: 5000,
    queryFn: async ({ signal }) => {
      const response = await apiFetch(`${listPath({ workspaceId, chatId })}?workspace_id=${encodeURIComponent(workspaceId)}`, { signal })
      if (!response.ok) throw await toApiError(response, "Could not read network requests")
      const data = await response.json()
      return Array.isArray(data) ? data : []
    },
  })
}

/** Approve one request. The server checks the role and grant again; a 403 here is the answer, not a glitch. */
export async function approveNetworkRequest(request: NetworkRequest, workspaceId: string, source: "chat" | "inbox") {
  const response = await apiFetch(`/api/v1/crews/${encodeURIComponent(request.crew_id)}/network-requests/${encodeURIComponent(request.id)}/approve?workspace_id=${encodeURIComponent(workspaceId)}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ source }),
  })
  if (!response.ok) throw await toApiError(response, "Could not allow this site")
}

export function requestTitle(request: NetworkRequest) {
  return `${request.agent_name || request.crew_name} needs ${request.host}`
}

/** Who the request went to, in the words the server gave. */
export function recipientsLine(request: NetworkRequest) {
  if (!request.recipients.length) return "Sent to the crew's approvers"
  return `Sent to ${request.recipients.map((group) => group.charAt(0).toLowerCase() + group.slice(1)).join(" and ")}`
}

function stateLine(request: NetworkRequest) {
  const crew = request.crew_name
  const agent = request.agent_name || "The agent"
  if (request.state === "pending_idle") {
    const who = request.approved_by_name ? `Approved by ${request.approved_by_name}` : "Approved"
    return `${who}${request.approved_at ? ` ${timeAgo(request.approved_at)}` : ""}. ${crew} is finishing its current work; ${agent} gets a new attempt once the site is live.`
  }
  if (request.state === "active") return `Open for all agents of ${crew}. ${agent} gets a new attempt.`
  return request.can_approve
    ? `Allowing opens ${request.host} for all agents of ${crew}, on every port, once their current work finishes. Nothing running is interrupted. No password or key comes with it.`
    : `Only workspace owners, admins and managers of ${crew} can allow a new site. A message in this chat does not change the network.`
}

const STATE_ICON = { pending_approval: ShieldAlert, pending_idle: Clock, active: CheckCircle2 } as const
const ICON_TONE = {
  pending_approval: "bg-chip-warn-bg text-chip-warn-fg",
  pending_idle: "bg-chip-info-bg text-chip-info-fg",
  active: "bg-chip-ok-bg text-chip-ok-fg",
} as const

/** The cards under a conversation. Only shown to someone signed in who can read the chat. */
export function NetworkAccessRequests({ workspaceId, chatId }: { workspaceId: string; chatId: string }) {
  const { data: session, status } = useSessionSafe()
  const actor = status === "authenticated" ? session?.user.id ?? null : null
  const query = useNetworkRequests({ actor, workspaceId, chatId })
  if (!actor || query.isError || !query.data?.length) return null
  const now = Date.now()
  const pending = query.data.filter(request => request.state !== "active")
  const available = query.data.filter((request) => request.state === "active" && now - Date.parse(request.approved_at || request.last_requested_at) < ACTIVE_CARD_MS)
  if (!pending.length && !available.length) return null
  const card = (request: NetworkRequest) => (
    <NetworkRequestCard key={request.id} request={request} workspaceId={workspaceId} chatId={chatId} actor={actor} />
  )
  return (
    <section aria-label="Network access requests" className="mx-auto my-3 grid w-full max-w-3xl gap-2">
      {pending.map(card)}
      {available.length > 0 && (
        <details>
          <summary className="coarse:min-h-[44px] cursor-pointer py-3 text-body text-muted-foreground">
            Available sites ({available.length})
          </summary>
          <div className="grid max-h-[40dvh] gap-2 overflow-y-auto">{available.map(card)}</div>
        </details>
      )}
    </section>
  )
}

function NetworkRequestCard({ request, workspaceId, chatId, actor }: { request: NetworkRequest; workspaceId: string; chatId: string; actor: string }) {
  const client = useQueryClient()
  const [busy, setBusy] = useState<"" | "approve" | "reason" | "remind">("")
  const [error, setError] = useState("")
  const [notice, setNotice] = useState("")
  const [reasonOpen, setReasonOpen] = useState(false)
  const [draft, setDraft] = useState("")
  const edits = useLateEdits({ draft })
  const Icon = STATE_ICON[request.state]
  const meta = NETWORK_REQUEST_STATE[request.state]
  const pending = request.state === "pending_approval"
  const refresh = () => client.invalidateQueries({ queryKey: networkRequestsKey(actor, workspaceId, chatId) })

  async function approve() {
    setBusy("approve")
    setError("")
    try {
      await approveNetworkRequest(request, workspaceId, "chat")
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : "Could not allow this site")
    } finally {
      await refresh()
      setBusy("")
    }
  }

  async function feedback(remind: boolean) {
    setBusy(remind ? "remind" : "reason")
    const { changed } = edits.sending()
    setError("")
    setNotice("")
    try {
      const response = await apiFetch(`/api/v1/chats/${encodeURIComponent(chatId)}/network-requests/${encodeURIComponent(request.id)}/feedback?workspace_id=${encodeURIComponent(workspaceId)}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(remind ? { remind: true } : { reason: draft.trim() }),
      })
      if (!response.ok) throw await toApiError(response, "Could not update this request")
      // A reason typed further meanwhile stays open, to be sent as well.
      if (!remind && changed().length === 0) {
        setDraft("")
        setReasonOpen(false)
      }
      setNotice(remind ? "Reminder sent." : "Reason added for the approvers.")
      await refresh()
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : "Could not update this request")
    } finally {
      setBusy("")
    }
  }

  return (
    <article
      data-testid="network-access-request"
      data-request-id={request.id}
      data-state={request.state}
      className="flex gap-3 rounded-card border border-border bg-card px-4 py-3"
    >
      <span className={cn("mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-md", ICON_TONE[request.state])} aria-hidden>
        <Icon className="size-4" />
      </span>
      <div className="grid min-w-0 flex-1 gap-1.5">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <b className="min-w-0 text-body font-semibold text-foreground">
            {request.state === "pending_approval" ? <>{request.agent_name || request.crew_name} needs <span className="font-mono">{request.host}</span></> : <span className="font-mono">{request.host}</span>}
          </b>
          <StatusPill role="status" tone={meta.tone} label={meta.label} />
        </div>
        <p className="m-0 text-body text-muted-foreground">{stateLine(request)}</p>
        {request.reasons && request.reasons.length > 0 && (
          <ul className="m-0 grid list-none gap-1 p-0">
            {request.reasons.map((reason, i) => (
              <li key={i} className="rounded-md bg-muted/60 px-2.5 py-1.5 text-label text-foreground/80">“{reason}”</li>
            ))}
          </ul>
        )}
        {pending && request.can_approve && (
          <div className="flex flex-wrap items-center gap-2 pt-1">
            <Button size="sm" disabled={busy !== ""} onClick={() => void approve()}>{busy === "approve" ? "Allowing…" : `Allow for ${request.crew_name}`}</Button>
          </div>
        )}
        {pending && !request.can_approve && (
          reasonOpen ? (
            <form className="flex flex-wrap items-center gap-2 pt-1" onSubmit={(event) => { event.preventDefault(); void feedback(false) }}>
              <Input
                aria-label="Reason for network access"
                autoFocus
                maxLength={2000}
                value={draft}
                placeholder={`Why ${request.agent_name || "the agent"} needs ${request.host}`}
                onChange={(event) => setDraft(event.target.value)}
                className="h-8 min-w-0 flex-1 basis-56"
              />
              <Button size="sm" type="submit" disabled={busy !== "" || !draft.trim()}>{busy === "reason" ? "Sending…" : "Send reason"}</Button>
              <Button size="sm" type="button" variant="ghost" disabled={busy !== ""} onClick={() => { setReasonOpen(false); setDraft("") }}>Cancel</Button>
            </form>
          ) : (
            <div className="flex flex-wrap items-center gap-2 pt-1">
              <Button size="sm" variant="outline" disabled={busy !== ""} onClick={() => setReasonOpen(true)}>Add a reason</Button>
              <Button size="sm" variant="ghost" disabled={busy !== ""} onClick={() => void feedback(true)}>{busy === "remind" ? "Reminding…" : "Remind them"}</Button>
            </div>
          )
        )}
        <span className="flex items-center gap-1.5 text-label text-muted-foreground">
          {pending && request.can_approve ? <Lock className="size-3 shrink-0" aria-hidden /> : <Users className="size-3 shrink-0" aria-hidden />}
          {pending && request.can_approve
            ? "Shown because you can approve sites for this crew. Checked again when you click."
            : pending
              ? <span data-testid="network-access-recipients">{recipientsLine(request)} · {timeAgo(request.last_requested_at)}</span>
              : `Requested ${timeAgo(request.created_at)}${request.attempts > 1 ? ` · ${request.attempts} attempts` : ""}`}
        </span>
        {notice && <p role="status" className="m-0 text-label text-chip-ok-fg">{notice}</p>}
        {error && <p role="alert" className="m-0 text-label text-chip-danger-fg">{error}</p>}
      </div>
    </article>
  )
}
