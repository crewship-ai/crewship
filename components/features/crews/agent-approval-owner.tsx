"use client"

import { useId, useState } from "react"
import { useQuery, useQueryClient } from "@tanstack/react-query"

import { fetchWorkspaceMembers } from "@/components/features/settings/members/use-members"
import { Button } from "@/components/ui/button"
import { toApiError } from "@/lib/api-error"
import { apiFetch } from "@/lib/api-fetch"
import { toast } from "@/lib/toast"
import { CrCard } from "./cr-card"

interface ApprovalOwner {
  creator_known: boolean
  user_id: string | null
  user_name: string | null
  user_email: string | null
}

/**
 * Agent Settings › Approvals: who answers for an agent nobody is recorded as
 * having created. That person cannot approve the credentials it asks for, so
 * that somebody else can, and gets no other right to the agent. An agent with
 * a creator needs nobody else, and shows no card.
 */
export function AgentApprovalOwner({ agentId, agentName, workspaceId }: { agentId: string; agentName: string; workspaceId: string }) {
  const id = useId()
  const queryClient = useQueryClient()
  const url = `/api/v1/agents/${agentId}/approval-owner?workspace_id=${encodeURIComponent(workspaceId)}`
  const key = ["agent-approval-owner", workspaceId, agentId]
  const owner = useQuery({
    queryKey: key,
    queryFn: async ({ signal }) => {
      const res = await apiFetch(url, { signal })
      if (!res.ok) throw await toApiError(res, "Could not load who is responsible for approvals")
      return (await res.json()) as ApprovalOwner
    },
  })
  const needed = owner.data?.creator_known === false
  const members = useQuery({
    queryKey: ["workspace-members", workspaceId],
    enabled: needed,
    queryFn: ({ signal }) => fetchWorkspaceMembers(workspaceId, signal),
  })
  const [picked, setPicked] = useState<string | null>(null)
  const [saving, setSaving] = useState(false)

  if (owner.isPending || owner.data?.creator_known) return null

  const current = owner.data?.user_id ?? ""
  const value = picked ?? current
  const people = (members.data ?? []).map((m) => ({ id: m.user.id, name: m.user.full_name || m.user.email }))
  if (current && !people.some((p) => p.id === current)) {
    people.push({ id: current, name: owner.data?.user_name || owner.data?.user_email || current })
  }

  const save = async () => {
    setSaving(true)
    try {
      const res = await apiFetch(url, value
        ? { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ user_id: value }) }
        : { method: "DELETE" })
      if (!res.ok) throw await toApiError(res, "Could not save who is responsible for approvals")
      queryClient.setQueryData(key, await res.json())
      setPicked(null)
      toast.success(value ? "Person responsible for approvals set" : "Person responsible for approvals removed")
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "Could not save who is responsible for approvals")
    } finally {
      setSaving(false)
    }
  }

  return (
    <CrCard title="Approvals" concept="settings">
      <div className="space-y-2 px-4 pb-4" data-testid="agent-approval-owner">
        <p className="text-label text-muted-foreground">
          Nobody is recorded as having created {agentName}. Choose who answers for it. That person can’t approve the
          credentials it asks for, so somebody else can. It gives them no other right to the agent, and it counts for
          requests made from now on.
        </p>
        {owner.isError || members.isError ? (
          <p role="alert" className="text-label text-destructive">Could not load who is responsible for approvals.</p>
        ) : (
          <div className="flex flex-wrap items-center gap-2">
            <label htmlFor={id} className="text-label font-medium">Person responsible for approvals</label>
            <select
              id={id}
              value={value}
              disabled={saving || members.isPending}
              onChange={(e) => setPicked(e.target.value)}
              className="h-8 min-w-48 rounded-md border border-border bg-background px-2 text-label"
            >
              <option value="">Nobody</option>
              {people.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}
            </select>
            <Button size="sm" disabled={saving || value === current} onClick={() => void save()}>Save</Button>
          </div>
        )}
      </div>
    </CrCard>
  )
}
