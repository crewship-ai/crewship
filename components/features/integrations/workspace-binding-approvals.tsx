"use client"

import * as React from "react"
import Link from "next/link"
import { ShieldAlert } from "lucide-react"

import { PageBanner } from "@/components/layout/app-banners"
import { apiFetch } from "@/lib/api-fetch"
import { readApiError } from "@/lib/api-error"
import { entityHref } from "@/lib/entity-links"

import { BindingApprovals } from "./binding-approvals"
import type { AgentBinding } from "./types"

/**
 * The workspace's MCP binding approvals, for OWNER/ADMIN (credentials v2,
 * security review High #3 and the second review's #4/#8). After the upgrade
 * a binding of a SEALED credential or a provider login, and a crew-server
 * binding whose host no owner or admin approved, sends nothing until an owner
 * or admin saves it again; GET /api/v1/integrations/binding-approvals lists every binding
 * that carries a credential, the ones needing approval first, so they can be
 * found and approved without opening each agent.
 */

export type ApprovalRow = AgentBinding & { agent_name: string }

export const BINDING_APPROVALS_SECTION = "binding-approvals"

/** The Crew tools view of /integrations, where the approval list sits on top. */
export function bindingApprovalsHref(): string {
  return entityHref({ kind: "integrations", tab: "tools", section: "crew-tools" })
}

/** Refused until an OWNER/ADMIN approves (saves) the binding again. */
const WAITING = new Set(["needs_admin_approval", "origin_not_approved", "not_granted"])

export function needsAdminApproval(rows: ApprovalRow[]): ApprovalRow[] {
  return rows.filter((r) => WAITING.has(r.credential_approval ?? ""))
}

/** Loads the list when enabled (OWNER/ADMIN); null while loading or disabled. */
export function useBindingApprovals(workspaceId: string | null, enabled: boolean) {
  const [rows, setRows] = React.useState<ApprovalRow[] | null>(null)
  const [error, setError] = React.useState<string | null>(null)
  const [revision, setRevision] = React.useState(0)

  React.useEffect(() => {
    if (!enabled || !workspaceId) {
      setRows(null)
      return
    }
    let cancelled = false
    setError(null)
    apiFetch(`/api/v1/integrations/binding-approvals?workspace_id=${encodeURIComponent(workspaceId)}`)
      .then(async (res) => {
        if (!res.ok) throw new Error(await readApiError(res, "Could not load MCP binding approvals"))
        const body: unknown = await res.json()
        if (!cancelled) setRows(Array.isArray(body) ? (body as ApprovalRow[]) : [])
      })
      .catch((e: unknown) => {
        if (!cancelled) setError(e instanceof Error ? e.message : "Could not load MCP binding approvals")
      })
    return () => {
      cancelled = true
    }
  }, [workspaceId, enabled, revision])

  const reload = React.useCallback(() => setRevision((n) => n + 1), [])
  return { rows, error, reload }
}

function needsText(n: number): string {
  return `${n} MCP ${n === 1 ? "binding needs" : "bindings need"} an owner or admin to approve its credential`
}

/**
 * A workspace-level hint for OWNER/ADMIN: shown only while some binding is
 * refused until approved (needs_admin_approval, origin_not_approved,
 * not_granted), linking to the approval list. Renders nothing for
 * other roles, while loading, on an error, or when nothing is waiting.
 */
export function BindingApprovalHint({ workspaceId, canApprove }: { workspaceId: string | null; canApprove: boolean }) {
  const { rows } = useBindingApprovals(workspaceId, canApprove)
  const waiting = rows ? needsAdminApproval(rows).length : 0
  if (!canApprove || waiting === 0) return null
  return (
    <PageBanner
      tone="warn"
      icon={ShieldAlert}
      data-testid="binding-approval-hint"
      action={<Link href={bindingApprovalsHref()} className="text-label font-medium hover:underline">Review</Link>}
    >
      {needsText(waiting)}. Until then they send nothing to their MCP server.
    </PageBanner>
  )
}

/**
 * The approval section of the integrations Tools tab: every binding that
 * carries a credential, with an Approve that confirms credential and
 * destination. OWNER/ADMIN only.
 */
export function WorkspaceBindingApprovals({ workspaceId, canApprove, search = "" }: { workspaceId: string; canApprove: boolean; search?: string }) {
  const { rows, error, reload } = useBindingApprovals(workspaceId, canApprove)
  if (!canApprove) return null
  if (error) {
    return (
      <PageBanner tone="bad" icon={ShieldAlert}>
        {error}
      </PageBanner>
    )
  }
  if (!rows || rows.length === 0) return null
  const q = search.trim().toLowerCase()
  const visible = rows.filter(
    (r) =>
      !q ||
      [r.agent_name, r.credential_name, r.server_name, r.server_display_name, r.server_endpoint_origin].some((f) => f?.toLowerCase().includes(q)),
  )
  const waiting = needsAdminApproval(rows).length
  return (
    <section id={`section-${BINDING_APPROVALS_SECTION}`} className="space-y-2" data-testid="workspace-binding-approvals">
      <div className="flex flex-wrap items-baseline gap-x-2 gap-y-1">
        <h2 className="text-sm font-medium text-foreground/90">MCP credential approvals</h2>
        <span className="text-xs text-muted-foreground">
          Which credential each agent sends to which MCP server
          {waiting > 0 ? ` · ${waiting} waiting for approval` : ""}
        </span>
      </div>
      {waiting > 0 && (
        <PageBanner tone="warn" icon={ShieldAlert}>
          {needsText(waiting)}. Check the credential and where it goes before you approve.
        </PageBanner>
      )}
      <BindingApprovals workspaceId={workspaceId} bindings={visible} canApprove={canApprove} onChanged={reload} />
    </section>
  )
}
