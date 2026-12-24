"use client"

import * as React from "react"
import { apiFetch } from "@/lib/api-fetch"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { registerDocumentDraftWriter } from "@/lib/document-queue"
import { createNativeDocumentClient } from "@/lib/mooring/native-document-client"
import { CRAFT_VERSION_HISTORY_FLAG, NATIVE_HISTORY_OFF, nativeFlagEnabled } from "@/lib/mooring/native-versions"
import { NativeCraftVersionHistory } from "./native-craft-version-history"

type Place = (history: React.ReactNode) => React.ReactNode

/**
 * The history for a person who reads the document without the editor (the
 * Artifacts preview or read-only detail): the workspace OWNER/ADMIN read rule.
 * A Read or Comment grantee is refused, and retires it without showing anything:
 * `place`, the History tab, is used only once the server has allowed this person.
 * It checks the workspace flag first. While the flag is off it asks the server
 * once, so that only a person who may read the history is told it is turned off.
 * Its own native admission is read-only: it never acquires
 * the lease and offers no restore. Preview and comparison of a saved version
 * are read-only reads under that same admission.
 *
 * Access follows the sibling shared preview: the privacy retirement registered
 * for this person (sign-out, another person signing in, read revoked), the
 * `page.access_recheck` push, a realtime reconnect and a 30 s poll all re-ask
 * the authorized listing. Any refusal or failure retires the history: the list,
 * times and names leave the DOM and the admission is dropped.
 */
export function NativeCraftReaderHistory({ humanId, workspaceId, pageId, embedded, place }: { humanId: string; workspaceId: string; pageId: string; /** In a drawer tab: always open, plain-language entries. */ embedded?: boolean; place?: Place }) {
  return <ReaderHistorySession key={JSON.stringify([humanId, workspaceId, pageId])} humanId={humanId} workspaceId={workspaceId} pageId={pageId} embedded={embedded} place={place} />
}
function ReaderHistorySession({ humanId, workspaceId, pageId, embedded, place }: { humanId: string; workspaceId: string; pageId: string; embedded?: boolean; place?: Place }) {
  const client = React.useMemo(() => createNativeDocumentClient({ workspaceId, pageId }), [workspaceId, pageId])
  const [retired, setRetired] = React.useState(false), [tick, setTick] = React.useState(0)
  const dead = React.useRef(false), opened = React.useRef<Promise<unknown>>(undefined), toldOff = React.useRef(false)
  const retire = React.useCallback(() => { dead.current = true; opened.current = undefined; client.close(); setRetired(true) }, [client])
  React.useEffect(() => {
    const unregister = registerDocumentDraftWriter(humanId, async () => retire())
    const poll = setInterval(() => setTick(n => n + 1), 30000)
    return () => { clearInterval(poll); unregister(); dead.current = true; client.close() }
  }, [humanId, client, retire])
  useRealtimeEventSafe("page.access_recheck", event => { const id = event.payload.page_id; if (id === undefined || id === pageId) setTick(n => n + 1) })
  useRealtimeEventSafe("realtime.reconnected", () => setTick(n => n + 1))
  const load = React.useCallback(async (signal: AbortSignal) => {
    if (dead.current) return null
    const response = await apiFetch(`/api/v1/feature-flags?${new URLSearchParams({ workspace_id: workspaceId })}`, { cache: "no-store", signal })
    const flags: unknown = response.ok ? await response.json() : null
    if (!Array.isArray(flags)) { if (!signal.aborted) retire(); return null }
    if (nativeFlagEnabled(flags, CRAFT_VERSION_HISTORY_FLAG)) toldOff.current = false
    else if (toldOff.current) return NATIVE_HISTORY_OFF
    try {
      opened.current ??= client.open(signal)
      await opened.current
      const list = await client.versions(signal)
      if (dead.current) return null
      if (list === NATIVE_HISTORY_OFF) toldOff.current = true
      return list
    } catch (cause) {
      // No private read right (Read or Comment only, revoked, outside the
      // workspace) or no confirmation: nothing private stays on screen.
      if (!signal.aborted) retire()
      throw cause
    }
  }, [client, workspaceId, retire])
  // A version read is the same authorized read; a refusal or failure retires
  // the whole history, preview and comparison included.
  const loadVersion = React.useCallback(async (version: string, signal: AbortSignal) => {
    if (dead.current) throw new Error("native_history_retired")
    try {
      opened.current ??= client.open(signal)
      await opened.current
      const document = await client.version(version, signal)
      if (dead.current) throw new Error("native_history_retired")
      return document
    } catch (cause) {
      if (!signal.aborted) retire()
      throw cause
    }
  }, [client, retire])
  const scope = React.useMemo(() => ({ humanId, workspaceId, pageId }), [humanId, workspaceId, pageId])
  if (retired) return null
  return <NativeCraftVersionHistory load={load} loadVersion={loadVersion} scope={scope} refreshKey={tick} canRestore={false} restoreHint="Only the person editing the document now can restore a version." embedded={embedded} place={place} />
}
