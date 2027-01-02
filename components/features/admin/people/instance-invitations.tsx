"use client"

import * as React from "react"
import { toast } from "@/lib/toast"

import { apiFetch } from "@/lib/api-fetch"
import { readApiError } from "@/lib/api-error"
import { Button } from "@/components/ui/button"
import { ConfirmDialog } from "@/components/ui/confirm-dialog"
import { StatusPill } from "@/components/ui/status-pill"
import { SettingsCard } from "@/components/features/settings/shared"
import type { SetupLink } from "./use-people"

interface InstanceInvitation {
  id: string
  workspace_id: string
  workspace_name: string
  email: string
  role: string
  role_meaning: string
  invited_by: string
  expires_at: string
  approved: boolean
  account: "none" | "not_set_up" | "active" | "suspended"
}

const PATH = "/api/v1/admin/instance/invitations"
const ACCOUNT: Record<InstanceInvitation["account"], string> = {
  none: "No account yet",
  not_set_up: "Account not set up",
  active: "Has an account",
  suspended: "Account suspended",
}

/**
 * Open invitations of every workspace, for an instance administrator. Whoever
 * runs a workspace cannot vouch for an address; this is where somebody who
 * checked the person does. Shown only while there are any.
 */
export function InstanceInvitations({ onLink, onApproved }: {
  onLink: (link: SetupLink & { userId?: string }) => void
  onApproved: () => void
}) {
  const [list, setList] = React.useState<InstanceInvitation[]>([])
  const [failed, setFailed] = React.useState(false)
  const [asking, setAsking] = React.useState<InstanceInvitation | null>(null)

  const load = React.useCallback(async (signal?: AbortSignal) => {
    try {
      const res = await apiFetch(PATH, { signal })
      const body = res.ok ? await res.json() : null
      if (signal?.aborted) return
      setFailed(!res.ok)
      if (Array.isArray(body)) setList(body as InstanceInvitation[])
    } catch {
      if (!signal?.aborted) setFailed(true)
    }
  }, [])
  React.useEffect(() => {
    const controller = new AbortController()
    void load(controller.signal)
    return () => controller.abort()
  }, [load])

  async function approve() {
    if (!asking) return
    const fallback = "The invitation could not be approved"
    const res = await apiFetch(`${PATH}/${encodeURIComponent(asking.id)}/approve`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ workspace_id: asking.workspace_id, email: asking.email, role: asking.role }),
    }).catch(() => null)
    if (!res?.ok) {
      const message = res ? await readApiError(res, fallback) : fallback
      toast.error(message)
      void load()
      throw new Error(message)
    }
    const out = (await res.json()) as { user_id: string; email: string; setup_url: string; expires_at: string }
    toast.success(`Approved ${out.email}`, { description: "They join by signing in and accepting." })
    if (out.setup_url) onLink({ url: out.setup_url, expires_at: out.expires_at, email: out.email, userId: out.user_id })
    void load()
    onApproved()
  }

  if (failed) return <p role="alert" className="text-label text-destructive">Open invitations could not be read.</p>
  if (list.length === 0) return null
  return (
    <SettingsCard title="Open invitations">
      <ul data-slot="instance-invitations">
        {list.map((inv) => (
          <li key={inv.id} className="flex flex-wrap items-center gap-x-3 gap-y-2 border-b border-border/60 px-4 py-2.5 last:border-b-0">
            <span className="min-w-0 flex-1 basis-56">
              <span className="block truncate text-control">{inv.email}</span>
              <span className="block text-micro text-muted-foreground">{inv.workspace_name} · {inv.role_meaning} · invited by {inv.invited_by}</span>
            </span>
            <StatusPill tone={inv.account === "suspended" ? "danger" : "muted"} label={ACCOUNT[inv.account] ?? inv.account} />
            {inv.approved ? (
              <StatusPill tone="muted" label="Approved, waiting for them" />
            ) : (
              <Button size="sm" variant="outline" disabled={inv.account === "suspended"} aria-label={`Approve ${inv.email}`} onClick={() => setAsking(inv)}>Approve</Button>
            )}
          </li>
        ))}
      </ul>
      <ConfirmDialog
        open={asking !== null}
        onOpenChange={(o) => { if (!o) setAsking(null) }}
        title={`Approve ${asking?.email ?? ""}?`}
        description={`They would join ${asking?.workspace_name ?? ""}: ${asking?.role_meaning ?? ""}. Check first, outside Crewship, that the address belongs to the right person.`}
        consequences={[
          { tone: "kept", text: "They join only by signing in and accepting. An existing sign-in stays as it is." },
        ]}
        confirmLabel="I checked, approve"
        onConfirm={approve}
      />
    </SettingsCard>
  )
}
