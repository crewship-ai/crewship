"use client"

import { useState } from "react"
import { useQuery } from "@tanstack/react-query"
import { useAuth } from "@/hooks/use-auth"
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
  recipients: string[]
}

const labels = {
  pending_approval: "Waiting for approval",
  pending_idle: "Approved, waiting for current work to finish",
  active: "Website is available",
}

export function NetworkAccessRequests({ workspaceId, chatId }: { workspaceId: string; chatId?: string }) {
  const { session, status } = useAuth()
  const actor = session?.user.id
  const path = chatId ? `/api/v1/chats/${encodeURIComponent(chatId)}/network-requests` : "/api/v1/network-requests"
  const query = useQuery<NetworkRequest[]>({
    queryKey: ["network-access-requests", actor, workspaceId, chatId ?? "inbox"],
    enabled: status === "authenticated" && Boolean(actor && workspaceId),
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
      <strong>{request.crew_name} needs <code>{request.host}:{request.port}</code></strong>
      <p role="status">{labels[request.state]}</p>
      {request.can_approve && <Button size="sm" disabled={Boolean(busy)} onClick={() => void approve(request)}>Allow for {request.crew_name}</Button>}
      {!request.can_approve && request.state === "pending_approval" && <p data-testid="network-access-recipients">Sent to {request.recipients.join(", ")}.</p>}
    </article>)}
    {error && <p role="alert">{error}</p>}
  </section>
}
