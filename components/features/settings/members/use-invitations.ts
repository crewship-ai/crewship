"use client"

import { useQuery } from "@tanstack/react-query"
import { z } from "zod"

import { apiFetch } from "@/lib/api-fetch"
import { invitationNextStep } from "@/components/features/members/invitation-notes"

/** What the server says about an invitation (`status` of GET …/invitations):
 *  still open, past its expiry, or withdrawn. */
export type InvitationStatus = "pending" | "expired" | "revoked"

const invitationSchema = z.object({
  id: z.string(),
  // Dropped by the schema until now, which made a revoked invitation read as
  // an expired one. An older server sends none: the date then decides.
  status: z.enum(["pending", "expired", "revoked"]).optional().catch(undefined),
  email: z.string(),
  role: z.string(),
  /** An instance administrator approved it: the person can accept. */
  approved: z.boolean().optional().catch(undefined),
  /** An upgrade of the server ended it; the person has to be invited again. */
  cancelled_by_upgrade: z.boolean().optional().catch(undefined),
  expires_at: z.string(),
  created_at: z.string(),
  inviter: z.object({ id: z.string(), email: z.string(), full_name: z.string().nullable().optional() }).nullable().optional(),
})
export type Invitation = z.infer<typeof invitationSchema>

/**
 * Pending invitations (GET /workspaces/{id}/invitations: not accepted yet,
 * expired ones included). Each can be sent again (valid 7 days)
 * or revoked — see reissueInvitation / revokeInvitation below.
 */
export function useInvitations(workspaceId: string | null, enabled: boolean) {
  return useQuery({
    queryKey: ["workspace-invitations", workspaceId],
    enabled: Boolean(workspaceId) && enabled,
    staleTime: 30_000,
    queryFn: async ({ signal }): Promise<Invitation[]> => {
      const ws = encodeURIComponent(workspaceId ?? "")
      const res = await apiFetch(`/api/v1/workspaces/${ws}/invitations?workspace_id=${ws}`, { signal })
      if (!res.ok) throw new Error("Invitations unavailable")
      const body = await res.json()
      const parsed = z.array(invitationSchema).safeParse(body)
      return parsed.success ? parsed.data : []
    },
  })
}

async function refusal(res: Response, fallback: string): Promise<Error> {
  const body = await res.json().catch(() => null) as { error?: unknown; detail?: unknown } | null
  const msg = body?.detail ?? body?.error
  return new Error(typeof msg === "string" ? msg : `${fallback} (${res.status})`)
}

/**
 * Send a pending invitation again (POST …/reissue), for another 7 days. The
 * earlier one stops working. The server never answers with its link, only with
 * where it went. An ADMIN invitation is the owner's to manage (403 otherwise).
 */
export async function reissueInvitation(workspaceId: string, invitationId: string): Promise<{ next: string; expiresAt: string }> {
  const ws = encodeURIComponent(workspaceId)
  const res = await apiFetch(`/api/v1/workspaces/${ws}/invitations/${encodeURIComponent(invitationId)}/reissue?workspace_id=${ws}`, { method: "POST" })
  if (!res.ok) throw await refusal(res, "Couldn’t reissue the invitation")
  const body = await res.json() as { delivery?: unknown; contacts?: unknown; expires_at?: unknown }
  return { next: invitationNextStep(body.delivery, body.contacts), expiresAt: typeof body.expires_at === "string" ? body.expires_at : "" }
}

/** Withdraw a pending invitation (DELETE): its link stops working at once. */
export async function revokeInvitation(workspaceId: string, invitationId: string): Promise<void> {
  const ws = encodeURIComponent(workspaceId)
  const res = await apiFetch(`/api/v1/workspaces/${ws}/invitations/${encodeURIComponent(invitationId)}?workspace_id=${ws}`, { method: "DELETE" })
  if (!res.ok) throw await refusal(res, "Couldn’t revoke the invitation")
}

/** The server's word, or — from a server that sends none — what the expiry
 *  date says. Revoked is only ever the server's word. */
export function invitationStatus(inv: Pick<Invitation, "status" | "expires_at">, now = Date.now()): InvitationStatus {
  if (inv.status) return inv.status
  return daysUntil(inv.expires_at, now) < 0 ? "expired" : "pending"
}

/** True for an invitation that is still open and ends within two days, or
 *  already ran out: the ones worth a look. A revoked one is settled. */
export function invitationNeedsLook(inv: Pick<Invitation, "status" | "expires_at">, now = Date.now()): boolean {
  const status = invitationStatus(inv, now)
  return status === "expired" || (status === "pending" && daysUntil(inv.expires_at, now) <= 2)
}

/** Whole days until `iso`, negative once past. */
export function daysUntil(iso: string, now = Date.now()): number {
  return Math.ceil((Date.parse(iso) - now) / 86_400_000)
}

/** "Expires in 3 days", "Expires today", "Expired 2 days ago". */
export function expiryText(iso: string, now = Date.now()): string {
  const d = daysUntil(iso, now)
  if (d > 1) return `Expires in ${d} days`
  if (d === 1) return "Expires tomorrow"
  if (d === 0) return "Expires today"
  return d === -1 ? "Expired yesterday" : `Expired ${-d} days ago`
}

/**
 * The workspace's reveal switch (GET /credentials/reveal-policy, MANAGER+):
 * true, false, or null while unknown. Members shows it beside the Reveal
 * grants — a grant does nothing while the switch is off.
 */
export function useRevealPolicy(workspaceId: string | null, enabled: boolean) {
  return useQuery({
    queryKey: ["reveal-policy", workspaceId],
    enabled: Boolean(workspaceId) && enabled,
    staleTime: 60_000,
    queryFn: async ({ signal }): Promise<boolean | null> => {
      const res = await apiFetch(`/api/v1/credentials/reveal-policy?workspace_id=${encodeURIComponent(workspaceId ?? "")}`, { signal })
      if (!res.ok) return null
      const body = (await res.json().catch(() => null)) as { enabled?: boolean } | null
      return typeof body?.enabled === "boolean" ? body.enabled : null
    },
  })
}
