"use client"

import { useEffect, useRef, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { parsePresenceReply, presenceTabId, type PresencePeer } from "@/lib/documents/presence"

export interface CraftPresence {
  peers: PresencePeer[]
  /** Changes when a version this person may see changes, or when their access ends: read the document again. */
  revision: string
}

const NOBODY: CraftPresence = { peers: [], revision: "" }

/**
 * Who has a native Word or Sheet open and who edits it: one heartbeat per open
 * tab, authorized by the server as a live read every time. A refusal clears
 * everybody and stops. The editor's own session reports lost access by itself.
 */
export function useCraftPresence({ workspaceId, pageId, enabled }: { workspaceId: string; pageId: string; enabled: boolean }): CraftPresence {
  const [presence, setPresence] = useState<CraftPresence>(NOBODY)
  const client = useRef("")
  if (!client.current) client.current = presenceTabId()
  useEffect(() => {
    if (!enabled || !workspaceId || !pageId) { setPresence(NOBODY); return }
    const url = `/api/v1/pages/${encodeURIComponent("@" + pageId)}/craft/presence?workspace_id=${encodeURIComponent(workspaceId)}`
    const post = (body: object, keepalive = false) => apiFetch(url, { method: "POST", keepalive, headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) })
    const leave = () => post({ client: client.current, leave: true }, true).catch(() => {})
    let stopped = false, listed = "", interval = 2000
    let timer: ReturnType<typeof setTimeout> | undefined, sending: Promise<unknown> | undefined
    const show = (next: CraftPresence) => {
      const key = JSON.stringify(next)
      if (stopped || key === listed) return
      listed = key
      setPresence(next)
    }
    const beat = async () => {
      try {
        const request = post({ client: client.current })
        sending = request
        const response = await request
        if (stopped) return
        if ([401, 403, 404, 503].includes(response.status)) { show({ peers: [], revision: "refused" }); stopped = true; return }
        if (response.ok) {
          const body: unknown = await response.json().catch(() => null)
          const reply = parsePresenceReply(body), versions = (body && typeof body === "object" ? body : {}) as Record<string, unknown>
          interval = reply.intervalMs
          show({ peers: reply.peers, revision: `${String(versions.version ?? "")}/${String(versions.shared_version ?? "")}` })
        }
      } catch { /* offline: keep the last view until the next heartbeat answers */ }
      finally {
        sending = undefined
        if (!stopped) timer = setTimeout(() => void beat(), interval)
      }
    }
    const hidden = () => { void leave() }
    window.addEventListener("pagehide", hidden)
    void beat()
    return () => {
      window.removeEventListener("pagehide", hidden)
      stopped = true
      clearTimeout(timer)
      setPresence(NOBODY)
      void leave()
      // A heartbeat still in flight could reach the server after that leave and list this tab again.
      if (sending) void sending.catch(() => {}).finally(() => void leave())
    }
  }, [enabled, workspaceId, pageId])
  return presence
}
