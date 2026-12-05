"use client"

import * as React from "react"

import { Button } from "@/components/ui/button"
import { StatusPill } from "@/components/ui/status-pill"
import type { StatusTone } from "@/lib/format-status"
import { apiFetch } from "@/lib/api-fetch"
import { readApiError } from "@/lib/api-error"

import type { AgentBinding, CredentialApproval } from "./types"

/**
 * Credential approval of each agent binding of one MCP server (credentials v2,
 * security review High #3). A binding chooses where a credential is sent, so
 * the server serves a SEALED credential or a provider login only on a binding
 * an OWNER or ADMIN approved, any other credential only on an approved binding
 * or, while it is granted, on a host an OWNER or ADMIN approved for it (second
 * review #4); many bindings that existed before the upgrade carry no approval. This lists every binding that carries a credential
 * with its state, the credential and where it goes (server name and endpoint
 * origin), and lets an OWNER or ADMIN approve one by saving it again, after
 * confirming exactly that credential and that destination.
 */

const STATE: Record<CredentialApproval, { label: string; tone: StatusTone; hint: string }> = {
  approved: { label: "Approved", tone: "success", hint: "An owner or admin approved this credential for this server." },
  legacy: {
    label: "Legacy",
    tone: "warn",
    hint: "Bound before approvals were recorded. Sent only while the credential is granted to this agent or its crew; approve it to keep it working regardless.",
  },
  granted: {
    label: "Granted",
    tone: "blue",
    hint: "Sent while the credential is granted to this agent or its crew and an owner or admin has approved this host for it.",
  },
  needs_admin_approval: { label: "Needs admin approval", tone: "danger", hint: "A sealed credential or provider sign-in. It is not sent until an owner or admin approves it." },
  origin_not_approved: {
    label: "Host not approved",
    tone: "danger",
    hint: "Not sent: no owner or admin has approved sending this credential to this host. Approve it only if you trust whoever runs the server.",
  },
  not_granted: { label: "Not granted", tone: "danger", hint: "Not sent: the credential is not granted to this agent or its crew, and no owner or admin approved it." },
  none: { label: "No credential", tone: "muted", hint: "" },
}

function stateOf(b: AgentBinding): CredentialApproval {
  const s = b.credential_approval
  return s && s in STATE ? s : "none"
}

export interface BindingApprovalsProps {
  workspaceId: string | null
  /** Agent bindings of this server, with the agent's name. */
  bindings: (AgentBinding & { agent_name: string })[]
  /** OWNER or ADMIN: only they can approve. */
  canApprove: boolean
  onChanged: () => void
}

export function BindingApprovals({ workspaceId, bindings, canApprove, onChanged }: BindingApprovalsProps) {
  const [confirming, setConfirming] = React.useState<string | null>(null)
  const [busy, setBusy] = React.useState(false)
  const [error, setError] = React.useState<string | null>(null)

  const withCredential = bindings.filter((b) => b.credential_id && stateOf(b) !== "none")
  if (withCredential.length === 0) return null

  async function approve(b: AgentBinding & { agent_name: string }) {
    if (!workspaceId || !b.credential_id) return
    setBusy(true)
    setError(null)
    try {
      // Saving the same credential again as an OWNER/ADMIN records them as
      // the approver (PATCH agent binding, mcp_binding_authz.go); that also
      // approves this host for the credential.
      const res = await apiFetch(
        `/api/v1/agents/${encodeURIComponent(b.agent_id)}/integrations/${encodeURIComponent(b.id)}?workspace_id=${encodeURIComponent(workspaceId)}`,
        {
          method: "PATCH",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ credential_id: b.credential_id }),
        },
      )
      if (!res.ok) {
        setError(await readApiError(res, "The binding was not approved."))
        return
      }
      setConfirming(null)
      onChanged()
    } catch {
      setError("Network error")
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="space-y-2" data-testid="binding-approvals">
      <div className="text-label font-medium">Credential approvals</div>
      <ul className="divide-y divide-foreground/5 rounded-md border border-foreground/8">
        {withCredential.map((b) => {
          const state = stateOf(b)
          const meta = STATE[state]
          const server = b.server_display_name || b.server_name || b.mcp_server_id
          const origin = b.server_endpoint_origin || "no endpoint (stdio)"
          const credential = b.credential_name || b.credential_id || ""
          const approvable = canApprove && state !== "approved"
          return (
            <li key={b.id} className="space-y-1 px-3 py-2" data-testid={`binding-approval-${b.id}`}>
              <div className="flex flex-wrap items-center gap-2">
                <StatusPill tone={meta.tone} label={meta.label} />
                <span className="text-label">{b.agent_name}</span>
                <span className="text-label text-muted-foreground">sends</span>
                <span className="font-mono text-label">{credential}</span>
                <span className="text-label text-muted-foreground">to</span>
                <span className="text-label">{server}</span>
                <span className="font-mono text-label text-muted-foreground">{origin}</span>
                {approvable && confirming !== b.id && (
                  <Button variant="outline" size="sm" className="ml-auto h-7 text-label" onClick={() => { setError(null); setConfirming(b.id) }}>
                    Approve
                  </Button>
                )}
              </div>
              {meta.hint && <p className="text-micro text-muted-foreground">{meta.hint}</p>}
              {approvable && confirming === b.id && (
                <div role="group" aria-label="Confirm approval" className="space-y-2 rounded-md border border-warn/40 bg-warn/[0.06] px-3 py-2 text-label">
                  <p>
                    Allow <span className="font-mono">{credential}</span> to be sent to <span className="font-medium">{server}</span> at{" "}
                    <span className="font-mono">{origin}</span> for {b.agent_name}? Check the destination: whoever runs that server receives the credential.
                  </p>
                  <div className="flex gap-2">
                    <Button size="sm" className="h-7 text-label" disabled={busy} onClick={() => approve(b)}>
                      Confirm approval
                    </Button>
                    <Button variant="outline" size="sm" className="h-7 text-label" disabled={busy} onClick={() => setConfirming(null)}>
                      Cancel
                    </Button>
                  </div>
                </div>
              )}
            </li>
          )
        })}
      </ul>
      {error && <p role="alert" className="text-label text-destructive">{error}</p>}
    </div>
  )
}
