"use client"

import { useEffect, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { sheetFidelityDetails } from "@/lib/mooring/sheet-fidelity"
import { SheetChatCard } from "./sheet-chat-card"
import type { SheetApplyActivity } from "./sheet-tool-result"

interface Props {
  workspaceId: string
  chatId: string
  runId: string
  knownRefusals: string[]
}

export function SheetRunAuditFallback({ workspaceId, chatId, runId, knownRefusals }: Props) {
  const lookup = `/api/v1/chats/${encodeURIComponent(chatId)}/runs/${encodeURIComponent(runId)}/audit?sheet_only=1&workspace_id=${encodeURIComponent(workspaceId)}`
  const [loaded, setLoaded] = useState<{ lookup: string; activities: SheetApplyActivity[] }>()
  useEffect(() => {
    const controller = new AbortController()
    void apiFetch(lookup, { signal: controller.signal, cache: "no-store" }).then(async response => {
      if (!response.ok) return
      const body: unknown = await response.json()
      if (controller.signal.aborted || !body || typeof body !== "object" ||
        !("sheet_apply" in body) || !Array.isArray(body.sheet_apply)) return
      const activities: SheetApplyActivity[] = body.sheet_apply.slice(0, 256).flatMap(entry => {
        if (!entry || typeof entry !== "object" || typeof entry.id !== "string" || !/^[a-zA-Z0-9_-]{1,128}$/.test(entry.id)) return []
        if (entry.state === "refused" && entry.reason === "fidelity_loss") {
          return [{ state: "failed", reason: "fidelity_loss", auditId: entry.id, refusalDetails: sheetFidelityDetails(entry.parts) }]
        }
        if (entry.state === "pending") return [{ state: "failed", reason: "engine_failed", auditId: entry.id }]
        return []
      })
      setLoaded({ lookup, activities })
    }).catch(() => {})
    return () => controller.abort()
  }, [lookup])
  if (loaded?.lookup !== lookup) return null
  return loaded.activities.filter(activity => activity.auditId && !knownRefusals.includes(activity.auditId))
    .map(activity => <SheetChatCard key={activity.auditId} activity={activity} turnStreaming={false} />)
}
