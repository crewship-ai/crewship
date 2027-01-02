"use client"

import { useEffect, useRef, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { parsePresenceReply, presenceTabId, type PresencePeer } from "@/lib/documents/presence"

export interface CraftPresence {
  peers: PresencePeer[]
  /** Changes when a version this person may see changes, or when their access ends: read the document again. */
  revision: string
}

/** The latest and the shared version a revision names (0: nothing shared); null until the server named them. */
export function presenceVersions(revision: string): { latest: number; shared: number } | null {
  const match = /^([1-9]\d*)\/(\d*)$/.exec(revision)
  return match ? { latest: Number(match[1]), shared: Number(match[2]) } : null
}

const NOBODY: CraftPresence = { peers: [], revision: "" }
/** The longest pause between attempts while the server cannot answer. */
const LONGEST_PAUSE_MS = 60_000

/**
 * Who has a native Word or Sheet open and who edits it: one heartbeat per open
 * tab, authorized by the server as a live read every time. A refusal (401, 403,
 * 404) clears everybody and stops. A 503 clears everybody too, but the server may
 * only be restarting, so it is asked again. After any other failure the last list
 * stays until its TTL runs out. A server that answers 429 or 5xx is asked after a
 * growing pause. The editor's own session reports lost access by itself.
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
    let stopped = false, listed = "", revision = "", interval = 2000, pause = 0
    let timer: ReturnType<typeof setTimeout> | undefined, expiry: ReturnType<typeof setTimeout> | undefined, sending: Promise<unknown> | undefined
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
        if ([401, 403, 404].includes(response.status)) { clearTimeout(expiry); show({ peers: [], revision: "refused" }); stopped = true; return }
        pause = response.status === 429 || response.status >= 500 ? Math.min(Math.max(pause, interval) * 2, LONGEST_PAUSE_MS) : 0
        // Nobody can be vouched for now, but no version changed and no access ended.
        if (response.status === 503) show({ peers: [], revision })
        if (response.ok) {
          const body: unknown = await response.json().catch(() => null)
          const reply = parsePresenceReply(body), versions = (body && typeof body === "object" ? body : {}) as Record<string, unknown>
          interval = reply.intervalMs
          revision = `${String(versions.version ?? "")}/${String(versions.shared_version ?? "")}`
          show({ peers: reply.peers, revision })
          clearTimeout(expiry)
          expiry = setTimeout(() => show({ peers: [], revision }), reply.ttlMs)
        }
      } catch { /* offline: the last list stays until its TTL runs out */ }
      finally {
        sending = undefined
        if (!stopped) timer = setTimeout(() => void beat(), Math.max(interval, pause))
      }
    }
    const hidden = () => { void leave() }
    window.addEventListener("pagehide", hidden)
    void beat()
    return () => {
      window.removeEventListener("pagehide", hidden)
      stopped = true
      clearTimeout(timer)
      clearTimeout(expiry)
      setPresence(NOBODY)
      void leave()
      // A heartbeat still in flight could reach the server after that leave and list this tab again.
      if (sending) void sending.catch(() => {}).finally(() => void leave())
    }
  }, [enabled, workspaceId, pageId])
  return presence
}
