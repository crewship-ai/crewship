"use client"

import { useEffect, useState } from "react"
import { useSessionSafe } from "@/hooks/use-auth"
import { useRealtimeDownSafe, useRealtimeEventSafe } from "@/hooks/use-realtime"
import { apiFetch } from "@/lib/api-fetch"

/**
 * Whether the server says this person may edit the document. Asked each time `asked` turns true, so a document that
 * is only read costs no request, and again when the server says access may have changed. Until each answer, and after
 * a failed one, it is no: an earlier yes is never used again. A yes belongs to the account it was given to, and does
 * not outlive the live connection, which is what would take it back.
 */
export function useMayEdit(workspaceId: string, pageId: string | undefined, asked: boolean): boolean {
  const userId = useSessionSafe().data?.user?.id
  const down = useRealtimeDownSafe()
  const key = pageId && userId && !down ? JSON.stringify([userId, workspaceId, pageId]) : ""
  const [answer, setAnswer] = useState({ key: "", may: false })
  const [checks, setChecks] = useState(0)
  useRealtimeEventSafe("page.access_recheck", event => {
    const id = event.payload.page_id
    if (id !== undefined && id !== pageId) return
    setAnswer({ key: "", may: false })
    setChecks(n => n + 1)
  })
  useEffect(() => {
    if (!asked || !key || !pageId) return
    const controller = new AbortController()
    const say = (may: boolean) => { if (!controller.signal.aborted) setAnswer({ key, may }) }
    void apiFetch(`/api/v1/pages/${encodeURIComponent(`@${pageId}`)}/craft/availability?${new URLSearchParams({ workspace_id: workspaceId })}`, { signal: controller.signal, cache: "no-store" })
      .then(async response => {
        const body = response.ok ? await response.json() as { enabled?: unknown; can_edit?: unknown } | null : null
        say(body?.enabled === true && body.can_edit === true)
      })
      .catch(() => say(false))
    return () => { controller.abort(); setAnswer({ key: "", may: false }) }
  }, [asked, key, checks]) // eslint-disable-line react-hooks/exhaustive-deps -- the key is the person, the workspace and the document
  return asked && key !== "" && answer.key === key && answer.may
}
