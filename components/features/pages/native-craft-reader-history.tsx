"use client"

import * as React from "react"
import { apiFetch } from "@/lib/api-fetch"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { registerDocumentDraftWriter } from "@/lib/document-queue"
import { createNativeDocumentClient, NativeMetadataTransportError } from "@/lib/mooring/native-document-client"
import { laterConfirmation, readLimitPassed, watchReadLimit } from "@/lib/mooring/read-limit"
import { NativeSaveError } from "@/lib/mooring/single-editor-save"
import { CRAFT_VERSION_HISTORY_FLAG, NATIVE_HISTORY_OFF, nativeFlagEnabled } from "@/lib/mooring/native-versions"
import { NativeCraftVersionHistory } from "./native-craft-version-history"
import { editorFrameSupported } from "./workbook-editor-host"

type Place = (history: React.ReactNode) => React.ReactNode

/**
 * The history for a person who reads the document without the editor (the
 * Artifacts preview or read-only detail): the workspace OWNER/ADMIN read rule.
 * A Read or Comment grantee is refused, and retires it without showing anything:
 * `place`, the History tab, is used only once the server has allowed this person.
 * It checks the workspace flag first. While the flag is off it asks the server
 * once, so that only a person who may read the history is told it is turned off.
 * Its own native admission is read-only: it never acquires
 * the lease and offers no restore, unless `mayRestore` says that this person may
 * edit the document but this browser cannot run its editor (Firefox, Safari).
 * Then the lease is taken only for the restore itself and given back. Preview and comparison of a saved version
 * are read-only reads under that same admission.
 *
 * Access follows the sibling shared preview: the privacy retirement registered
 * for this person (sign-out, another person signing in, read revoked), the
 * `page.access_recheck` push, a realtime reconnect and a 30 s poll all re-ask
 * the authorized listing, and renew the admission first: the server ends it with
 * the access token it was opened under. A refusal retires the history: the list,
 * times and names leave the DOM and the admission is dropped. While the server
 * answers with a failure the list leaves the DOM too, but is asked for again.
 * When nothing answers at all, the list is hidden NATIVE_DETECTION_BOUND_MS after
 * the last listing the server allowed was asked for, and returns with the next
 * one. Only a listing counts: it has a read rule of its own, stricter than the
 * session's. A person who saw the history is told that it is gone; how a restore
 * ended stays on screen, as it says nothing private. After sign-out nothing stays.
 */
export interface NativeCraftReaderHistoryProps {
  humanId: string
  workspaceId: string
  pageId: string
  /** In a drawer tab: always open, plain-language entries. */
  embedded?: boolean
  place?: Place
  /** The person may edit the document, but no editor runs in this browser: a version can be restored from here. */
  mayRestore?: boolean
  /** A restore the server confirmed, with the new version. */
  onRestored?: (version: string) => void
}
export function NativeCraftReaderHistory(props: NativeCraftReaderHistoryProps) {
  return <ReaderHistorySession key={JSON.stringify([props.humanId, props.workspaceId, props.pageId])} {...props} />
}

/** The lease this session holds after acquire, or null when it does not. */
function heldGeneration(raw: unknown): string | null {
  const view = raw && typeof raw === "object" ? raw as Record<string, unknown> : {}
  return view.mine === true && typeof view.generation === "string" ? view.generation : null
}

function ReaderHistorySession({ humanId, workspaceId, pageId, embedded, place, mayRestore = false, onRestored }: NativeCraftReaderHistoryProps) {
  const client = React.useMemo(() => createNativeDocumentClient({ workspaceId, pageId }), [workspaceId, pageId])
  const [retired, setRetired] = React.useState(false), [tick, setTick] = React.useState(0)
  const dead = React.useRef(false), opened = React.useRef<Promise<unknown>>(undefined), toldOff = React.useRef(false)
  const [busy, setBusy] = React.useState(false), [note, setNote] = React.useState<{ text: string; alert: boolean }>()
  const application = React.useRef<string>(undefined), current = React.useRef<string>(undefined), restoring = React.useRef(false)
  // `held`: a list is on screen, or hidden until the next answer.
  const [withheld, setWithheld] = React.useState(false), held = React.useRef(false), confirmed = React.useRef(0)
  const shown = React.useRef(false), silent = React.useRef(false)
  const retire = React.useCallback(() => { dead.current = true; opened.current = undefined; client.close(); setRetired(true) }, [client])
  React.useEffect(() => {
    silent.current = false
    const unregister = registerDocumentDraftWriter(humanId, async () => { silent.current = true; setNote(undefined); retire() })
    const poll = setInterval(() => setTick(n => n + 1), 30000)
    return () => { clearInterval(poll); unregister(); silent.current = true; dead.current = true; client.close() }
  }, [humanId, client, retire])
  useRealtimeEventSafe("page.access_recheck", event => { const id = event.payload.page_id; if (id === undefined || id === pageId) setTick(n => n + 1) })
  useRealtimeEventSafe("realtime.reconnected", () => setTick(n => n + 1))
  React.useEffect(() => {
    // The poll goes on asking, so there is no end to wait for: what is hidden stays hidden.
    const limit = watchReadLimit({ confirmedAt: () => confirmed.current, active: () => held.current && !dead.current, ask: () => { setWithheld(true); setTick(n => n + 1); return true }, end: () => {} })
    return () => limit.stop()
  }, [client])
  const load = React.useCallback(async (signal: AbortSignal) => {
    if (dead.current) return null
    const response = await apiFetch(`/api/v1/feature-flags?${new URLSearchParams({ workspace_id: workspaceId })}`, { cache: "no-store", signal })
    // The server is only not answering right now: the next question may bring the list back.
    if (response.status >= 500 && shown.current && !signal.aborted) { held.current = false; throw new NativeMetadataTransportError("native_history_flags_unavailable") }
    const flags: unknown = response.ok ? await response.json() : null
    if (!Array.isArray(flags)) { if (!signal.aborted) retire(); return null }
    if (nativeFlagEnabled(flags, CRAFT_VERSION_HISTORY_FLAG)) toldOff.current = false
    else if (toldOff.current) { held.current = false; return NATIVE_HISTORY_OFF }
    try {
      const renews = opened.current !== undefined
      opened.current ??= client.open(signal).then(admission => { application.current = admission.applicationId; return admission })
      await opened.current
      if (renews) await client.reauthorize(signal)
      const asked = Date.now()
      const list = await client.versions(signal)
      if (dead.current || signal.aborted) return null
      confirmed.current = laterConfirmation(confirmed.current, asked)
      held.current = list !== NATIVE_HISTORY_OFF
      // An answer from before the computer slept says nothing about now: what is hidden stays so, and the server is asked again.
      const stale = readLimitPassed(confirmed.current)
      setWithheld(stale)
      if (stale) setTick(n => n + 1)
      current.current = list === NATIVE_HISTORY_OFF ? undefined : list.currentVersion
      if (list === NATIVE_HISTORY_OFF) toldOff.current = true
      shown.current = true
      return list
    } catch (cause) {
      if (shown.current && cause instanceof NativeMetadataTransportError) { if (!signal.aborted) held.current = false; throw cause }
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
  const restore = async (target: string) => {
    const base = current.current, app = application.current
    if (restoring.current || dead.current || !mayRestore || !base || !app) return
    restoring.current = true
    setBusy(true)
    setNote({ alert: false, text: `Restoring version ${target}…` })
    const signal = new AbortController().signal
    let generation: string | null = null, sent = false
    try {
      const { sessionId } = await opened.current as { sessionId: string }
      const { enginePin } = await client.version(target, signal)
      generation = heldGeneration(await client.leaseAction("acquire", app === "gridcraft" ? { purpose: "restore" } : {}, signal))
      if (!generation) throw new NativeSaveError("conflict")
      sent = true
      // The version on screen is the base: whatever was saved since then refuses the restore.
      const receipt = await client.restore({ workspaceId, pageId, applicationId: app, enginePin, sessionId, generation, baseVersion: base, targetVersion: target }, signal)
      if (silent.current) return
      setNote({ alert: false, text: `Version ${target} was restored as version ${receipt.version}.` })
      onRestored?.(receipt.version)
    } catch (cause) {
      if (silent.current) return
      const reason = cause instanceof NativeSaveError ? cause.reason : undefined
      setNote({ alert: true, text: reason === "write_revoked" ? "You can no longer edit this document, so nothing was restored."
        : reason === "conflict" ? sent ? "The document changed meanwhile, so nothing was restored. Check the newest version and try again."
          : "Someone is editing this document now, or it is still open in another window. Nothing was restored. Try again when it is closed."
          : sent ? "Restoring the version was not confirmed. Check the newest version before you try again."
            : "The version could not be restored. Nothing changed." })
    } finally {
      // The server may have taken it back already (a Sheet that is calculated first); otherwise it lapses by itself.
      if (generation && !dead.current) await client.leaseAction("release", { generation }, signal).catch(() => undefined)
      restoring.current = false
      if (!silent.current) { setBusy(false); setTick(n => n + 1) }
    }
  }
  const scope = React.useMemo(() => ({ humanId, workspaceId, pageId }), [humanId, workspaceId, pageId])
  const said = (history: React.ReactNode) => {
    const all = note ? <>{history}<p role={note.alert ? "alert" : "status"} className="px-3.5 pb-3.5 text-sm text-muted-foreground">{note.text}</p></> : history
    return place ? place(all) : all
  }
  if (retired) return shown.current && !silent.current ? said(<p role="status" className="p-3.5 text-sm text-muted-foreground">The version history is not available any more. Reload the page to ask for it again.</p>) : null
  return <NativeCraftVersionHistory load={load} loadVersion={loadVersion} scope={scope} refreshKey={tick} canPreview={editorFrameSupported()} canRestore={mayRestore} restoreHint="Only the person editing the document now can restore a version." pending={busy} withheld={withheld} onRestore={version => void restore(version)} embedded={embedded} place={said} />
}
