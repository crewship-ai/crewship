"use client"

import { useEffect, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { sheetFidelityDetails } from "@/lib/mooring/sheet-fidelity"
import type { SheetApplyActivity } from "./sheet-tool-result"

interface SheetAuditActivity extends SheetApplyActivity {
  auditId: string
  requestKey: string
}

export function useSheetRunAudit(workspaceId?: string, chatId?: string, runId?: string) {
  const lookup = workspaceId && chatId && runId
    ? `/api/v1/chats/${encodeURIComponent(chatId)}/runs/${encodeURIComponent(runId)}/audit?sheet_only=1&workspace_id=${encodeURIComponent(workspaceId)}`
    : undefined
  const [loaded, setLoaded] = useState<{ lookup: string; activities: SheetAuditActivity[] }>()
  useEffect(() => {
    if (!lookup) return
    const controller = new AbortController()
    void apiFetch(lookup, { signal: controller.signal, cache: "no-store" }).then(async response => {
      if (!response.ok) return
      const body: unknown = await response.json()
      if (controller.signal.aborted || !body || typeof body !== "object" ||
        !("sheet_apply" in body) || !Array.isArray(body.sheet_apply)) return
      const activities = body.sheet_apply.slice(0, 256).flatMap((entry): SheetAuditActivity[] => {
        if (!entry || typeof entry !== "object" || typeof entry.id !== "string" || !/^[a-zA-Z0-9_-]{1,128}$/.test(entry.id) ||
          typeof entry.request_key !== "string" || !/^[0-9a-f]{64}$/.test(entry.request_key)) return []
        const identity = { auditId: entry.id as string, requestKey: entry.request_key as string }
        if (entry.state === "refused" && entry.reason === "fidelity_loss") {
          return [{ ...identity, state: "failed", reason: "fidelity_loss", refusalDetails: sheetFidelityDetails(entry.parts) }]
        }
        if (entry.state === "pending") return [{ ...identity, state: "failed", reason: "engine_failed" }]
        return []
      })
      setLoaded({ lookup, activities })
    }).catch(() => {})
    return () => controller.abort()
  }, [lookup])
  return loaded && loaded.lookup === lookup ? loaded.activities : []
}
