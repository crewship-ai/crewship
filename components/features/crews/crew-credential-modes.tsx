"use client"

/**
 * What every credential of this crew would be at the next run: Protected,
 * Exception or Refused (credentials PRD 1.0 §1, §3, M-02). Refused items come
 * first and are called out, because a run that needs one fails before it
 * starts. An admin approves an exception from the same row.
 *
 * Backed by GET /api/v1/crews/{crewId}/credential-modes; the server computes
 * each mode with creddelivery.Decide.
 */

import * as React from "react"
import Link from "next/link"
import { ShieldOff } from "lucide-react"

import { Spinner } from "@/components/ui/spinner"
import { apiFetch } from "@/lib/api-fetch"
import {
  deliveryReasonText,
  peerQueryLineText,
  crewServiceLineText,
  type AgentDeliveryException,
  type CrewServiceLine,
  type DeliveryMode,
  type PeerQueryLine,
} from "@/lib/credentials/delivery-mode"
import { DeliveryModeBadge, DeliveryModePanel } from "@/components/features/credentials/credential-delivery-mode"

export interface CrewCredentialModeItem {
  credential_id: string
  name: string
  type: string
  provider: string
  sensitivity: string
  delivery_mode: DeliveryMode | ""
  delivery_reason: string
  delivery_consumers: string[]
  delivery_peer_query?: PeerQueryLine | null
  delivery_crew_service?: CrewServiceLine | null
  agent_delivery_exception: AgentDeliveryException | null
}

export interface CrewCredentialModesResponse {
  crew_id: string
  mcp_gateway_v1: boolean
  summary: Partial<Record<DeliveryMode, number>>
  credentials: CrewCredentialModeItem[]
}

export interface CrewCredentialModesProps {
  workspaceId: string
  crewId: string
  /** OWNER or ADMIN: offered the exception controls. */
  canManage: boolean
}

export function CrewCredentialModes({ workspaceId, crewId, canManage }: CrewCredentialModesProps) {
  const [data, setData] = React.useState<CrewCredentialModesResponse | null>(null)
  const [error, setError] = React.useState<string | null>(null)
  const [reload, setReload] = React.useState(0)
  const [expanded, setExpanded] = React.useState<string | null>(null)

  React.useEffect(() => {
    let cancelled = false
    setError(null)
    apiFetch(`/api/v1/crews/${encodeURIComponent(crewId)}/credential-modes?workspace_id=${encodeURIComponent(workspaceId)}`)
      .then(async (res) => {
        const body = await res.json().catch(() => ({}))
        if (cancelled) return
        if (!res.ok) {
          setError(typeof body.error === "string" ? body.error : `Could not load credential modes (HTTP ${res.status}).`)
          return
        }
        if (!body || !Array.isArray(body.credentials) || typeof body.summary !== "object" || body.summary === null) {
          setError("Unexpected response: credential modes are unknown.")
          return
        }
        setData(body as CrewCredentialModesResponse)
      })
      .catch(() => { if (!cancelled) setError("Network error: credential modes are unknown.") })
    return () => { cancelled = true }
  }, [workspaceId, crewId, reload])

  if (error) return <p role="alert" className="text-xs text-destructive">{error}</p>
  if (!data) return <div className="flex items-center gap-2 text-xs text-muted-foreground"><Spinner className="h-3 w-3" />Loading credential modes…</div>

  const refused = data.credentials.filter((c) => c.delivery_mode === "REFUSED")
  const count = (m: DeliveryMode) => data.summary[m] ?? 0

  return (
    <div className="space-y-3" data-testid="crew-credential-modes">
      <p className="text-xs text-muted-foreground" aria-label="Credential mode summary">
        {count("PROTECTED")} protected · {count("EXCEPTION")} exception{count("EXCEPTION") === 1 ? "" : "s"} · {count("REFUSED")} refused
      </p>
      {refused.length > 0 && (
        <div role="alert" className="rounded-md border border-destructive/40 bg-chip-danger-bg px-3 py-2 text-label text-foreground">
          <ShieldOff className="mr-1 inline size-3.5 text-destructive" aria-hidden />
          {refused.length === 1 ? "1 credential is" : `${refused.length} credentials are`} refused: a run that needs{" "}
          {refused.length === 1 ? "it" : "one of them"} fails before it starts ({refused.map((c) => c.name).join(", ")}).
        </div>
      )}
      {data.credentials.length === 0 ? (
        <p className="text-xs text-muted-foreground">No credentials reach this crew&rsquo;s agents.</p>
      ) : (
        <ul className="rounded-xl border border-foreground/8 bg-card divide-y divide-foreground/5">
          {data.credentials.map((c) => (
            <li key={c.credential_id} className="px-3 py-2">
              <div className="flex items-center gap-2">
                <DeliveryModeBadge mode={c.delivery_mode} reason={c.delivery_reason} />
                <Link
                  href={`/credentials?id=${encodeURIComponent(c.credential_id)}`}
                  className="min-w-0 truncate font-mono text-xs hover:underline"
                >
                  {c.name}
                </Link>
                <span className="min-w-0 flex-1 truncate text-label text-muted-foreground">{deliveryReasonText(c.delivery_reason)}</span>
                {canManage && (
                  <button
                    type="button"
                    className="text-micro text-primary hover:underline"
                    aria-expanded={expanded === c.credential_id}
                    onClick={() => setExpanded(expanded === c.credential_id ? null : c.credential_id)}
                  >
                    {expanded === c.credential_id ? "Close" : "Manage"}
                  </button>
                )}
              </div>
              {c.delivery_peer_query && c.delivery_peer_query.outcome !== "exception" && (
                <p className="mt-1 pl-1 text-micro text-muted-foreground" data-testid="crew-peer-query-line">
                  {peerQueryLineText(c.delivery_peer_query)}
                </p>
              )}
              {c.delivery_crew_service && c.delivery_crew_service.outcome !== "exception" && (
                <p className="mt-1 pl-1 text-micro text-muted-foreground" data-testid="crew-service-line">
                  {crewServiceLineText(c.delivery_crew_service)}
                </p>
              )}
              {canManage && expanded === c.credential_id && (
                <div className="mt-2 pl-1">
                  <DeliveryModePanel
                    workspaceId={workspaceId}
                    credential={{
                      id: c.credential_id,
                      name: c.name,
                      sensitivity: c.sensitivity,
                      delivery_mode: c.delivery_mode,
                      delivery_reason: c.delivery_reason,
                      delivery_consumers: c.delivery_consumers,
                      delivery_peer_query: c.delivery_peer_query,
                      delivery_crew_service: c.delivery_crew_service,
                      agent_delivery_exception: c.agent_delivery_exception,
                    }}
                    canManage
                    onChanged={() => setReload((n) => n + 1)}
                  />
                </div>
              )}
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}
