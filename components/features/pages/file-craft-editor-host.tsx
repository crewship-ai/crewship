"use client"

import * as React from "react"
import { createNativeDocumentClient, type NativeDocumentClient, type NativeDocumentSnapshot } from "@/lib/mooring/native-document-client"
import { verifyEditorHello } from "@/lib/mooring/channel"
import { craftApp, craftFileKind } from "@/lib/mooring/craft-apps"
import { NATIVE_REAUTHORIZE_INTERVAL_MS } from "@/lib/mooring/native-revocation-bounds"
import { NativeSaveError } from "@/lib/mooring/single-editor-save"
import { createEditorFrame } from "./workbook-editor-host"
import { nativeCraftFrameURL, type NativeCraftHostStatus, type NativeLeaveOutcome } from "./native-craft-editor-host"
import { useLeaveGuard } from "@/lib/editor-lifecycle/use-leave-guard"
import { confirmStopEditingUnsaved } from "@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet"
import { CraftStatusBar, type CraftStatusAction, type CraftStatusTone } from "./craft-status-bar"

/**
 * The editor of a Craft file application (PDF, CAD, FigCraft). Each version is the application's
 * own file. The editor runs in the same sandboxed frame as Word and Sheet; the bundle's
 * crewship-host.js bridges Mooring's private port to the app's craft-web-host page transport.
 *
 * One person edits at a time under the document's edit lease. A save is the person's own Save in
 * the app: the bytes go to the server, which stores them as the next version only for the lease
 * holder at the version the editor opened. Anyone else views read-only.
 *
 * It reports its save and lock state through the same `onStatus` as Sheet and Word, and fills
 * `leaveRef` with the same leave routine: a save on its way finishes first; changes the app has not
 * saved keep the editor open (the bridge cannot ask the app to save, so the person decides); a
 * clean editor gives the lease back and answers from the server.
 */
type Phase = "connecting" | "viewing" | "editing" | "saving" | "saved" | "failed"
interface Holder { display_name: string; kind: string }
interface LeaseView { canEdit: boolean; mine: boolean; canWrite: boolean; generation: string | null; holder: Holder | null }

const object = (v: unknown): v is Record<string, unknown> => Boolean(v) && typeof v === "object" && !Array.isArray(v)
function leaseView(raw: unknown): LeaseView {
  if (!object(raw)) throw Error("invalid_lease")
  const holder = object(raw.holder) && typeof raw.holder.display_name === "string" ? { display_name: raw.holder.display_name.slice(0, 128), kind: String(raw.holder.kind) } : null
  const generation = typeof raw.generation === "string" && /^[1-9]\d{0,18}$/.test(raw.generation) ? raw.generation : null
  return { canEdit: raw.can_edit === true, mine: raw.mine === true, canWrite: raw.can_write === true, generation, holder }
}
async function contentHash(bytes: Uint8Array): Promise<string> {
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", bytes.slice()))
  return "sha256:" + Array.from(digest, b => b.toString(16).padStart(2, "0")).join("")
}
/** How long leaving waits for a save or a take-over already on its way: a whole save. */
const LEAVE_SETTLE_MS = 70_000
const requestId = () => Array.from(crypto.getRandomValues(new Uint8Array(12)), b => b.toString(16).padStart(2, "0")).join("")

export function statusText(phase: Phase, holder: Holder | null, error?: string, dirty = false): string {
  switch (phase) {
    case "connecting": return "Connecting…"
    case "viewing": return holder ? `${holder.display_name} is editing · view only` : "View only"
    case "editing": return dirty ? "Unsaved changes · save in the app" : "Editing · save in the app to keep a version"
    case "saving": return "Saving…"
    case "saved": return "Saved"
    case "failed": return error ?? "Not saved"
  }
}

/** The dot of the Craft status bar for a phase: who edits and whether the last save held. */
export function statusTone(phase: Phase, holder: Holder | null): CraftStatusTone {
  if (phase === "failed") return "error"
  if (phase === "viewing" || phase === "connecting") return holder ? "other" : "off"
  return "editing"
}

export function FileCraftEditorHost({ workspaceId, pageId, applicationId, onSaved, onStatus, leaveRef }: { workspaceId: string; pageId: string; applicationId: string
  /** Runs once the server confirmed a save, with the new version. */
  onSaved?: (version: string) => void
  /** The save and lock state, in the shape Sheet and Word report it. */
  onStatus?: (status: NativeCraftHostStatus) => void
  /** Filled with the leave routine, answering what leaving came to (released, kept…). */
  leaveRef?: React.MutableRefObject<(() => Promise<NativeLeaveOutcome>) | null> }) {
  const app = craftApp(applicationId)
  const savedSink = React.useRef(onSaved)
  React.useEffect(() => { savedSink.current = onSaved }, [onSaved])
  const statusSink = React.useRef(onStatus)
  React.useEffect(() => { statusSink.current = onStatus }, [onStatus])
  const host = React.useRef<HTMLDivElement>(null)
  const [phase, setPhase] = React.useState<Phase>("connecting")
  const [holder, setHolder] = React.useState<Holder | null>(null)
  const [error, setError] = React.useState<string>()
  const [fatal, setFatal] = React.useState<string>()
  const [canTake, setCanTake] = React.useState(false)
  const [extension, setExtension] = React.useState<string>()
  // Changes the app reported and no confirmed save holds yet.
  const [dirty, setDirty] = React.useState(false)
  const [mine, setMine] = React.useState(false)
  const [canEdit, setCanEdit] = React.useState(false)
  const [version, setVersion] = React.useState<string>()
  const [savedVersion, setSavedVersion] = React.useState<string>()
  // Stop editing is on its way: waiting for a save, asking, or releasing.
  const [stopping, setStopping] = React.useState(false)
  const control = React.useRef<{ take: () => void; release: () => void; download: () => void } | null>(null)
  const leave = React.useRef<() => Promise<NativeLeaveOutcome>>(async () => ({ state: "left" }))
  React.useEffect(() => {
    if (!leaveRef) return
    const ask = () => leave.current()
    leaveRef.current = ask
    return () => { if (leaveRef.current === ask) leaveRef.current = null }
  }, [leaveRef])
  // Reload and tab close ask while a change exists only in the app, or a save is on its way.
  useLeaveGuard(dirty || phase === "saving")

  React.useEffect(() => {
    if (!app || app.format !== "file" || !host.current) { setFatal("This application cannot be opened here."); return }
    const lifetime = new AbortController()
    const signal = lifetime.signal
    const client: NativeDocumentClient = createNativeDocumentClient({ workspaceId, pageId })
    let dead = false, snapshot: NativeDocumentSnapshot | undefined, sessionId = "", lease: LeaseView | undefined
    let port: MessagePort | undefined, frame: HTMLIFrameElement | null = null, loads = 0, editorReady = false, revision = 0
    let reauthorize: ReturnType<typeof setInterval> | undefined
    // `edits` counts the app's dirty reports, so a confirmed save clears only what it carried.
    let unsaved = false, edits = 0, saving = false, taking = false, releasedGeneration: string | null = null
    const markDirty = (value: boolean) => { unsaved = value; setDirty(value) }
    // A save or a take-over already on its way finishes before leaving or stopping decides; false when it did not in time.
    const settled = async () => {
      const settleBy = Date.now() + LEAVE_SETTLE_MS
      while (!dead && (saving || taking) && Date.now() < settleBy) await new Promise(resolve => setTimeout(resolve, 100))
      return !saving && !taking
    }
    let stoppingNow = false
    const stop = (message: string) => { if (dead) return; dead = true; setFatal(message); lifetime.abort() }
    const post = (message: Record<string, unknown>, transfer: Transferable[] = []) => port?.postMessage({ ...message, protocol: 1 }, transfer)
    const writable = () => Boolean(lease && lease.mine && lease.canWrite && lease.generation)
    const showLease = (view: LeaseView) => {
      lease = view
      setHolder(view.holder)
      setCanTake(view.canEdit && !view.mine)
      setMine(view.mine); setCanEdit(view.canEdit)
      post({ type: "set-access", requestId: requestId(), readOnly: !writable() })
      setPhase(p => p === "saving" || p === "connecting" && !editorReady ? p : writable() ? (p === "saved" ? "saved" : "editing") : "viewing")
    }
    const sendOpen = () => {
      if (!snapshot || !port || !editorReady) return
      const kind = craftFileKind(app, snapshot.bytes)
      const bytes = snapshot.bytes.slice()
      post({ type: "open", requestId: requestId(), name: `document.${snapshot.fileFormat ?? kind?.extension ?? "bin"}`, bytes: bytes.buffer }, [bytes.buffer])
      post({ type: "set-access", requestId: requestId(), readOnly: !writable() })
      setPhase(writable() ? "editing" : "viewing")
    }
    const save = async (bytes: Uint8Array, id?: string) => {
      if (!snapshot || !lease?.generation || !writable()) { post({ type: "save-refused", ...(id ? { id } : {}) }); return }
      if (!craftFileKind(app, bytes)) { setPhase("failed"); setError(`Not saved: the app did not produce a ${app.label} file.`); return }
      setPhase("saving"); setError(undefined)
      saving = true
      const carried = edits
      try {
        const value = await client.save({ workspaceId, pageId, applicationId, enginePin: snapshot.enginePin, baseVersion: snapshot.version, generation: lease.generation, sessionId, editorRevision: String(++revision), bytes, contentHash: await contentHash(bytes) }, signal)
        if (!object(value) || typeof value.version !== "string" || !/^[1-9]\d{0,18}$/.test(value.version)) throw Error("invalid_receipt")
        snapshot = { ...snapshot, version: value.version, bytes }
        if (id) post({ type: "saved", id })
        setPhase("saved")
        setVersion(value.version); setSavedVersion(value.version)
        if (edits === carried) markDirty(false)
        savedSink.current?.(value.version)
      } catch (cause) {
        if (dead) return
        const reason = cause instanceof NativeSaveError ? cause.message : ""
        setPhase("failed")
        markDirty(true)
        setError(/conflict|moved/.test(reason) ? "Not saved: the document changed since you opened it. Reload to continue." : /revoked/.test(reason) ? "Not saved: your edit access ended." : /quota|too_large|headroom/.test(reason) ? "Not saved: the file is too large for the space left." : "Not saved. Try saving again.")
      } finally { saving = false }
    }
    const onPort = (event: MessageEvent) => {
      const m = event.data
      if (!object(m) || m.protocol !== 1 || typeof m.type !== "string") return
      if (m.type === "ready") { editorReady = true; sendOpen(); return }
      if (m.type === "save" && m.bytes instanceof ArrayBuffer) { void save(new Uint8Array(m.bytes), typeof m.id === "string" ? m.id : undefined); return }
      if (m.type === "save-refused") { setPhase("viewing"); return }
      // Only the lease holder's changes can be saved; a viewer's pointer changes never count as unsaved work.
      if (m.type === "dirty" && m.dirty === true && writable()) { edits++; markDirty(true); setPhase(p => p === "saving" ? p : "editing") }
      if (m.type === "dirty" && m.dirty === false && !saving) markDirty(false)
      if (m.type === "failed" && typeof m.error === "string" && !m.error.startsWith("fonts:")) { setPhase("failed"); setError(`The editor reported: ${m.error.slice(0, 200)}`) }
    }
    const onWindow = (event: MessageEvent) => {
      if (!frame || !snapshot) return
      const verdict = verifyEditorHello({ source: event.source, origin: event.origin, data: event.data }, frame.contentWindow, { namespace: applicationId, bundle: snapshot.editorBundle, waiting: !port, loads })
      if (verdict === null) return
      if (verdict !== "accept") { stop("The editor could not be verified. Reload the page."); return }
      const channel = new MessageChannel()
      port = channel.port1
      port.onmessage = onPort
      port.start()
      frame.contentWindow!.postMessage({ type: `${applicationId}:connect`, protocol: 1 }, "*", [channel.port2])
    }
    window.addEventListener("message", onWindow)

    void (async () => {
      try {
        const admission = await client.open(signal)
        if (admission.applicationId !== applicationId) throw Error("application_mismatch")
        sessionId = admission.sessionId
        snapshot = await client.read(signal)
        setVersion(snapshot.version)
        setExtension(snapshot.fileFormat ?? craftFileKind(app, snapshot.bytes)?.extension)
        let view = leaseView(await client.lease(signal))
        if (view.canEdit && !view.holder) view = leaseView(await client.leaseAction("acquire", {}, signal).catch(() => client.lease(signal)))
        lease = view
        setHolder(view.holder); setCanTake(view.canEdit && !view.mine); setMine(view.mine); setCanEdit(view.canEdit)
        void client.events(signal, (event) => {
          if (dead) return
          if (event === "lease") void client.lease(signal).then(raw => showLease(leaseView(raw))).catch(() => {})
          if (event === "session_retired") stop("The editing session ended. Reload the page to continue.")
        }).catch(() => { if (!dead) stop(typeof navigator !== "undefined" && navigator.onLine === false ? "Offline · the connection was lost. Reload the page when the network is back." : "The connection was closed. Reload the page to continue.") })
        reauthorize = setInterval(() => { void client.reauthorize(signal).catch(() => stop("Editor access was not confirmed.")) }, NATIVE_REAUTHORIZE_INTERVAL_MS)
        const src = nativeCraftFrameURL(snapshot, window.location.origin)
        if (!src || !host.current) throw Error("editor_url")
        frame = createEditorFrame(document, src, () => { loads++ })
        if (!frame) throw Error("editor_frame")
        frame.title = `${app.label} editor`
        host.current.replaceChildren(frame)
      } catch {
        stop(`The ${app.label} document could not be opened.`)
      }
    })()

    control.current = {
      take: () => {
        taking = true
        void client.leaseAction("acquire", {}, signal).then(async raw => { const view = leaseView(raw); snapshot = await client.read(signal); setVersion(snapshot.version); lease = view; markDirty(false); sendOpen(); showLease(view) })
          .catch(() => setError("Taking over editing did not finish.")).finally(() => { taking = false })
      },
      // Stop editing follows the rules of Back: a save on its way finishes first, and changes not saved in the app
      // are given up only after the person said so. The editor then shows the saved version again.
      release: () => {
        if (stoppingNow) return
        stoppingNow = true; setStopping(true)
        void (async () => {
          if (!await settled()) { if (!dead) setError("Still finishing a save. Try Stop editing again."); return }
          if (dead) return
          if (unsaved && !await confirmStopEditingUnsaved()) return
          const generation = lease?.mine ? lease.generation : null
          if (dead || !generation) return
          const discarded = unsaved
          const view = leaseView(await client.leaseAction("release", { generation }, signal))
          if (dead) return
          if (discarded) { markDirty(false); lease = view; sendOpen() }
          showLease(view)
        })().catch(() => { if (!dead) setError("Stopping editing did not finish.") }).finally(() => { stoppingNow = false; if (!dead) setStopping(false) })
      },
      download: () => {
        if (!snapshot) return
        const kind = craftFileKind(app, snapshot.bytes)
        const url = URL.createObjectURL(new Blob([snapshot.bytes.slice()], { type: kind?.mediaType ?? "application/octet-stream" }))
        const a = document.createElement("a"); a.href = url; a.download = `document.${snapshot.fileFormat ?? kind?.extension ?? "bin"}`; a.click()
        setTimeout(() => URL.revokeObjectURL(url), 1000)
      },
    }
    // Back inside Crewship: a save on its way finishes first. Changes the app has not saved keep the editor open,
    // since the app can't be asked to save from here; leaving anyway is the person's choice, and the lease then
    // goes back as the editor unmounts. A clean editor gives the lease back and closes once the server confirmed it.
    leave.current = async () => {
      const done = await settled()
      if (dead) return { state: "left" }
      if (!done) return { state: "busy" }
      if (unsaved) return { state: "unsaved", reason: "not-saved-in-app" }
      const generation = lease?.mine ? lease.generation : null
      if (!generation) return { state: "left" }
      for (let attempt = 0; attempt < 2; attempt++) {
        try {
          const view = leaseView(await client.leaseAction("release", { generation }, signal))
          releasedGeneration = generation
          if (!dead) showLease(view)
          return { state: "released" }
        } catch { if (dead) return { state: "left" } }
      }
      // Not confirmed: ask once more as the editor goes (keepalive); otherwise the lease lapses at its expiry.
      if (client.releaseOnExit(generation)) releasedGeneration = generation
      return { state: "release-unconfirmed" }
    }
    // The tab closes without the back arrow: the lease goes back with a keepalive, only while nothing is unsaved.
    const releaseOnExit = () => {
      const generation = lease?.mine ? lease.generation : null
      if (dead || !generation || unsaved || saving || releasedGeneration === generation) return
      if (client.releaseOnExit(generation)) releasedGeneration = generation
    }
    window.addEventListener("pagehide", releaseOnExit)
    return () => {
      window.removeEventListener("pagehide", releaseOnExit)
      const held = lease?.mine && lease.generation && releasedGeneration !== lease.generation
      if (held) void client.leaseAction("release", { generation: lease!.generation! }, new AbortController().signal).catch(() => {}).finally(() => client.close())
      dead = true
      if (reauthorize) clearInterval(reauthorize)
      window.removeEventListener("message", onWindow)
      port?.close()
      lifetime.abort()
      if (!held) client.close()
      control.current = null
    }
  }, [workspaceId, pageId, applicationId]) // eslint-disable-line react-hooks/exhaustive-deps -- app derives from applicationId

  React.useEffect(() => {
    statusSink.current?.({ ready: phase !== "connecting" && !fatal, phase, savedVersion, dirty, canEdit, editing: mine && phase !== "viewing" && phase !== "connecting",
      holder: holder ? { kind: holder.kind === "agent" ? "agent" : "human", name: holder.display_name } : null, holderIsMe: mine, openProposals: 0, recoveredDrafts: 0, version })
  }, [phase, fatal, savedVersion, dirty, canEdit, mine, holder, version])

  const actions: CraftStatusAction[] = []
  if (canTake) actions.push({ key: "take", label: holder ? "Take over" : "Edit", variant: "primary", onClick: () => control.current?.take() })
  if (phase !== "viewing" && phase !== "connecting") actions.push({ key: "release", label: "Stop editing", variant: "outline", disabled: stopping, onClick: () => control.current?.release() })
  if (phase === "failed" && /Reload/.test(error ?? "")) actions.push({ key: "reload", label: "Reload", variant: "outline", onClick: () => window.location.reload() })
  if (fatal) return <p role="alert" className="p-4 text-sm text-muted-foreground">{fatal}</p>
  return <div className="flex min-h-[520px] flex-1 flex-col overflow-hidden" data-testid="file-craft-editor">
    <CraftStatusBar tone={statusTone(phase, holder)} text={statusText(phase, holder, error, dirty)} actions={actions} busy={phase === "saving"} statusRole
      menu={[{ key: "download", label: extension ? `Download as .${extension}` : "Download the saved file", onSelect: () => control.current?.download() }]} />
    <div ref={host} className="relative flex-1" />
  </div>
}
