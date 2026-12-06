"use client"

import { useState } from "react"
import { useQuery } from "@tanstack/react-query"
import { useSessionSafe } from "@/hooks/use-auth"
import { Button } from "@/components/ui/button"
import { apiFetch } from "@/lib/api-fetch"
import { toApiError } from "@/lib/api-error"

interface NetworkRequest {
  id: string
  crew_id: string
  crew_name: string
  host: string
  port: number
  state: "pending_approval" | "pending_idle" | "active"
  can_approve: boolean
  agent_name?: string
  reasons?: string[]
  recipients: string[]
}

const labels = {
  pending_approval: "Waiting for approval",
  pending_idle: "Approved, waiting for current work to finish",
  active: "Website is available",
}

type RequestLocation = { workspaceId: string; chatId?: string }

export function NetworkAccessRequests(location: RequestLocation) {
  const { data: session, status } = useSessionSafe()
  if (status !== "authenticated" || !session?.user.id || !location.workspaceId) return null
  return <RequestCards key={JSON.stringify([session.user.id, location.workspaceId, location.chatId])} {...location} actor={session.user.id} />
}

function RequestCards({ workspaceId, chatId, actor }: RequestLocation & { actor: string }) {
  const path = chatId ? `/api/v1/chats/${encodeURIComponent(chatId)}/network-requests` : "/api/v1/network-requests"
  const query = useQuery<NetworkRequest[]>({
    queryKey: ["network-access-requests", actor, workspaceId, chatId ?? "inbox"],
    gcTime: 0,
    retry: false,
    refetchInterval: 5000,
    queryFn: async ({ signal }) => {
      const response = await apiFetch(`${path}?workspace_id=${encodeURIComponent(workspaceId)}`, { signal })
      if (!response.ok) throw await toApiError(response, "Could not read network requests")
      return response.json()
    },
  })
  const [busy, setBusy] = useState("")
  const [error, setError] = useState("")
  const [drafts, setDrafts] = useState<Record<string, string>>({})
  const [notice, setNotice] = useState("")
  async function sendFeedback(id: string, remind: boolean) {
    if (!chatId) return
    setBusy(id)
    setError("")
    setNotice("")
    try {
      const response = await apiFetch(`${path}/${encodeURIComponent(id)}/feedback?workspace_id=${encodeURIComponent(workspaceId)}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(remind ? { remind: true } : { reason: drafts[id]?.trim() }),
      })
      if (!response.ok) throw await toApiError(response, "Could not update this request")
      if (!remind) setDrafts(previous => ({ ...previous, [id]: "" }))
      setNotice(remind ? "Reminder sent to approvers." : "Reason shared with approvers.")
      await query.refetch()
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : "Could not update this request")
    } finally { setBusy("") }
  }
  async function approve(request: NetworkRequest) {
    setBusy(request.id)
    setError("")
    try {
      const response = await apiFetch(`/api/v1/crews/${encodeURIComponent(request.crew_id)}/network-requests/${encodeURIComponent(request.id)}/approve?workspace_id=${encodeURIComponent(workspaceId)}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ source: chatId ? "chat" : "inbox" }),
      })
      if (!response.ok) throw await toApiError(response, "Could not approve this host")
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : "Could not approve this host")
    } finally {
      await query.refetch()
      setBusy("")
    }
  }

  if (!actor || status !== "authenticated" || query.isError || !query.data?.length) return null
  return <section aria-label="Network access requests" className="max-h-64 overflow-auto">
    {query.data.map(request => <article key={request.id} data-testid="network-access-request" data-request-id={request.id} data-state={request.state} className="m-2 rounded-md border bg-background p-3">
      <strong>{request.agent_name || request.crew_name} needs <code>{request.host}:{request.port}</code></strong>
      <p role="status">{labels[request.state]}</p>
      {request.can_approve && <p>Approval allows connections to {request.host} on all ports.</p>}
      {request.can_approve && <Button size="sm" disabled={Boolean(busy)} onClick={() => void approve(request)}>Allow for {request.crew_name}</Button>}
      {!request.can_approve && request.state === "pending_approval" && <p data-testid="network-access-recipients">Sent to {request.recipients.join(", ")}.</p>}
      {request.reasons?.map((reason, i) => <p key={i}>{reason}</p>)}
      {chatId && !request.can_approve && request.state === "pending_approval" && <div className="flex flex-wrap gap-2">
        <input aria-label="Reason for network access" maxLength={2000} value={drafts[request.id] ?? ""} onChange={event => setDrafts(previous => ({ ...previous, [request.id]: event.target.value }))} />
        <Button size="sm" variant="outline" disabled={Boolean(busy) || !drafts[request.id]?.trim()} onClick={() => void sendFeedback(request.id, false)}>Send reason</Button>
        <Button size="sm" variant="ghost" disabled={Boolean(busy)} onClick={() => void sendFeedback(request.id, true)}>Remind approvers</Button>
      </div>}
    </article>)}
    {notice && <p role="status">{notice}</p>}
    {error && <p role="alert">{error}</p>}
  </section>
}
