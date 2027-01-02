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

interface AccountReview {
  user_id: string
  email: string
  full_name: string
  result: "suspended" | "listed"
  evidence: "workspace_link" | "administrator_link" | "unrecorded"
  instance_administrator: boolean
  workspaces: string[]
  /** An administrator suspended it too. Renewing does not lift that. */
  otherwise_suspended: boolean
  suspended_reason: string
}

const PATH = "/api/v1/admin/instance/account-reviews"
const EVIDENCE: Record<AccountReview["evidence"], string> = {
  workspace_link: "a workspace received their first sign-in link",
  administrator_link: "an instance administrator received their first sign-in link",
  unrecorded: "cannot be verified",
}

/**
 * Accounts to check after the upgrade: their first sign-in link may have
 * reached somebody else. The suspended ones wait for it, the others keep their
 * access. Shown only while there are any.
 */
export function AccountReviews({ onLink, onSettled }: {
  onLink: (link: SetupLink & { userId?: string }) => void
  onSettled: () => void
}) {
  const [list, setList] = React.useState<AccountReview[]>([])
  const [failed, setFailed] = React.useState(false)
  const [asking, setAsking] = React.useState<{ review: AccountReview; decision: "renew" | "keep" } | null>(null)

  const load = React.useCallback(async (signal?: AbortSignal) => {
    try {
      const res = await apiFetch(PATH, { signal })
      const body = res.ok ? await res.json() : null
      if (signal?.aborted) return
      setFailed(!res.ok)
      if (Array.isArray(body)) setList(body as AccountReview[])
    } catch {
      if (!signal?.aborted) setFailed(true)
    }
  }, [])
  React.useEffect(() => {
    const controller = new AbortController()
    void load(controller.signal)
    return () => controller.abort()
  }, [load])

  async function settle() {
    if (!asking) return
    const { review, decision } = asking
    const fallback = "The account could not be changed"
    const res = await apiFetch(`${PATH}/${encodeURIComponent(review.user_id)}`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ email: review.email, decision }),
    }).catch(() => null)
    if (!res?.ok) {
      const message = res ? await readApiError(res, fallback) : fallback
      toast.error(message)
      void load()
      throw new Error(message)
    }
    const out = (await res.json()) as { user_id: string; email: string; setup_url: string; expires_at: string; suspended: boolean }
    toast.success(out.suspended ? `${out.email} is checked and stays suspended` : decision === "renew" ? `Renewed access for ${out.email}` : `${out.email} keeps their access`)
    if (out.setup_url) onLink({ url: out.setup_url, expires_at: out.expires_at, email: out.email, userId: out.user_id })
    void load()
    onSettled()
  }

  if (failed) return <p role="alert" className="text-label text-destructive">Accounts to check could not be read.</p>
  if (list.length === 0) return null
  const renewing = asking?.decision === "renew"
  const stays = asking?.review.otherwise_suspended
  return (
    <SettingsCard title="Accounts to check after the upgrade">
      <p className="px-4 py-2.5 text-label text-muted-foreground">
        Earlier versions handed the link that sets a first password to whoever added the person to a workspace. Check each person outside Crewship.
      </p>
      <ul data-slot="account-reviews">
        {list.map((review) => (
          <li key={review.user_id} className="flex flex-wrap items-center gap-x-3 gap-y-2 border-t border-border/60 px-4 py-2.5">
            <span className="min-w-0 flex-1 basis-56">
              <span className="block truncate text-control">{review.email}</span>
              <span className="block text-micro text-muted-foreground">
                {[review.workspaces.join(", "), EVIDENCE[review.evidence] ?? review.evidence, review.instance_administrator && "instance administrator",
                  review.otherwise_suspended && `suspended by an administrator: ${review.suspended_reason || "no reason given"}`].filter(Boolean).join(" · ")}
              </span>
            </span>
            {review.result === "suspended"
              ? <StatusPill tone="danger" label="Suspended" />
              : <Button size="sm" variant="outline" aria-label={`Keep access of ${review.email}`} onClick={() => setAsking({ review, decision: "keep" })}>Keep</Button>}
            <Button size="sm" variant="outline" aria-label={`Renew access of ${review.email}`} onClick={() => setAsking({ review, decision: "renew" })}>Renew access</Button>
          </li>
        ))}
      </ul>
      <ConfirmDialog
        open={asking !== null}
        onOpenChange={(o) => { if (!o) setAsking(null) }}
        title={renewing ? `Renew access of ${asking?.review.email ?? ""}?` : `Keep access of ${asking?.review.email ?? ""}?`}
        description={renewing && stays
          ? "An administrator suspended this account, so it stays suspended. To let the person in, reactivate it on their page afterwards and create a setup link there."
          : renewing
            ? "You get a new setup link. Hand it to the person yourself, after you check who they are."
            : "Do this only when you know that this person set their own password."}
        consequences={renewing ? [
          { tone: "lost", text: "Their password, sessions and CLI tokens end now." },
          { tone: "kept", text: "Their workspaces and their work stay." },
        ] : [{ tone: "kept", text: "Nothing changes for them. The account leaves this list." }]}
        confirmLabel={renewing ? "I checked, renew" : "I checked, keep"}
        onConfirm={settle}
      />
    </SettingsCard>
  )
}
