"use client"

import { transferProof } from "@/lib/mooring/transfer-proof"
import { AgentActivityLine } from "./agent-activity-line"
import * as React from "react"
import type { EarlyOpen } from "./native-early-open"
import { createNativeDocumentClient, NativeMetadataTransportError, type NativeDocumentClient, type NativeDocumentSnapshot } from "@/lib/mooring/native-document-client"
import { nativeDraftRead } from "@/lib/local-draft-seal"
import { tryRefresh } from "@/lib/api-fetch"
import { getAuthMode } from "@/lib/server-base"
import { FileNeedsEdit } from "./file-needs-edit"
import { verifyEditorHello } from "@/lib/mooring/channel"
import { craftApp, craftFileKind } from "@/lib/mooring/craft-apps"
import { NATIVE_DETECTION_BOUND_MS, NATIVE_REAUTHORIZE_DEADLINE_MS, NATIVE_REAUTHORIZE_INTERVAL_MS } from "@/lib/mooring/native-revocation-bounds"
import { laterConfirmation, readLimitPassed, RENEW_RETRY_MS, watchReadLimit, type ReadLimit } from "@/lib/mooring/read-limit"
import { MAX_PROGRESS_DEADLINE_MS, NativeSaveError, type NativeSaveRequest } from "@/lib/mooring/single-editor-save"
import { createAgentVersionPace } from "./agent-version-pace"
import { craftActivitySaved, useCraftAgentLabel } from "@/lib/craft-agent-activity"
import { craftAgentShownNote } from "@/lib/craft-agent-change"
import type { CraftAgentVersionEvent } from "@/lib/mooring/craft-agent-tools"
import { createEditorFrame, editorFrameSupported } from "./workbook-editor-host"
import { nativeCraftFrameURL, type NativeCraftHostStatus, type NativeLeave, type NativeLeaveOutcome } from "./native-craft-editor-host"
import { STORAGE_HEADROOM_MESSAGE } from "@/lib/api-error"
import { useLeaveGuard } from "@/lib/editor-lifecycle/use-leave-guard"
import { confirmFirstFileSave, confirmStopEditingUnsaved, confirmTakeOverUnsaved } from "@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet"
import { CraftStatusBar, type CraftStatusAction, type CraftStatusTone } from "./craft-status-bar"
import { Button } from "@/components/ui/button"
import { subscribeAgentVersions } from "@/lib/mooring/native-agent-version"
import { fileCraftAgentStep } from "@/lib/mooring/file-craft-agent-handoff"
import { NativeCraftVersionHistory } from "./native-craft-version-history"
import { AGENT_LEASE_HOLD_OFF_MS, decideCraftAgentLeaseWanted, subscribeCraftAgentLeaseWanted, type CraftAgentLeaseKept, type CraftAgentLeaseWanted } from "@/lib/mooring/craft-agent-tools"
import { needsSecureAddress, secureAddressMissing } from "@/lib/secure-address"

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
/** An agent asked for the edit lease this person holds (the lease's hand-over requests of kind agent). */
interface AgentAsk { requestId: string; name: string }
interface LeaseView { canEdit: boolean; mine: boolean; canWrite: boolean; generation: string | null; holder: Holder | null; agentAsks: AgentAsk[] }

/** The words of the hand-over an agent asks for, as in the Word editor. A file app saves only from its own menu. */
export const FILE_HANDOVER = {
  wants: (name: string) => `${name} wants to edit`,
  detail: "Save in the app first. The agent then edits, and its version opens here.",
  agentWaiting: "The agent saved a new version. It opens here after your changes are saved.",
  agentShown: (version: string) => `Showing the agent's version ${version}`,
  shown: (version: string) => `Showing version ${version}`,
  waiting: "Save in the app to hand over",
  handOver: "Save and hand over",
  keepEditing: "Keep editing",
}

/** Why a save did not become a version. Without an answer from the server that is not known, so it is not claimed. */
export const FILE_SAVE_FAILED = {
  conflict: "Not saved: the document changed since you opened it. Your changes are only in this window, and Reload discards them.",
  unconfirmed: "Crewship couldn't confirm the save. Check Version history before you save again.",
  revoked: "Not saved: your edit access ended. Take over editing, then save again.",
  quota: "Not saved: the document's version history is full.",
  tooLarge: "Not saved: the file is too large.",
  refused: "Not saved. Try saving again.",
}
function saveFailedText(cause: unknown): string {
  if (!(cause instanceof NativeSaveError)) return FILE_SAVE_FAILED.unconfirmed
  switch (cause.reason) {
    case "conflict": case "moved": return FILE_SAVE_FAILED.conflict
    case "write_revoked": case "read_revoked": return FILE_SAVE_FAILED.revoked
    case "quota": return FILE_SAVE_FAILED.quota
    case "too_large": return FILE_SAVE_FAILED.tooLarge
    case "storage_headroom": return STORAGE_HEADROOM_MESSAGE
    default: return FILE_SAVE_FAILED.refused
  }
}

/** The connection ended while the app holds changes no version has. `problem`: why the app gave no file. */
export function connectionEndedText(reason: string, file: boolean, problem?: string): string {
  return `${reason} You are working locally: new changes stay only in this window and are not saved to the server. ${problem ?? (file ? "Download your version before you leave." : "Save in the app, then download your version.")}`
}

const object = (v: unknown): v is Record<string, unknown> => Boolean(v) && typeof v === "object" && !Array.isArray(v)
function leaseView(raw: unknown): LeaseView {
  if (!object(raw)) throw Error("invalid_lease")
  const holder = object(raw.holder) && typeof raw.holder.display_name === "string" ? { display_name: raw.holder.display_name.slice(0, 128), kind: String(raw.holder.kind) } : null
  const generation = typeof raw.generation === "string" && /^[1-9]\d{0,18}$/.test(raw.generation) ? raw.generation : null
  const asks = Array.isArray(raw.handoff_requested_by) ? raw.handoff_requested_by : []
  const agentAsks = asks.flatMap((r): AgentAsk[] => object(r) && r.kind === "agent" && typeof r.request_id === "string" && /^[A-Za-z0-9_.:-]{1,128}$/.test(r.request_id)
    ? [{ requestId: r.request_id, name: (typeof r.display_name === "string" ? r.display_name.trim().slice(0, 128) : "") || "The agent" }] : [])
  return { canEdit: raw.can_edit === true, mine: raw.mine === true, canWrite: raw.can_write === true, generation, holder, agentAsks }
}
// A display fallback (for example an empty object) is not evidence that
// the server released the file. Apply the same checks to both responses.
function transferView(raw: unknown): LeaseView | undefined {
  if (!object(raw) || typeof raw.mine !== "boolean" || typeof raw.can_edit !== "boolean" || typeof raw.can_write !== "boolean") return
  const view = leaseView(raw)
  if (raw.generation !== view.generation || raw.holder !== null && !view.holder) return
  if (view.mine && (!view.generation || !view.holder) || !view.mine && view.canWrite) return
  return view
}
async function contentHash(bytes: Uint8Array): Promise<string> {
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", bytes.slice()))
  return "sha256:" + Array.from(digest, b => b.toString(16).padStart(2, "0")).join("")
}
/** Hands bytes to the person as a file; the name is the app's, so only its last part and safe characters stay. */
const DOWNLOAD_STOPPED = "Nothing was downloaded, because your access had to be checked again. Try again."
function downloadFile(name: string, bytes: Uint8Array, mediaType = "application/octet-stream") {
  const url = URL.createObjectURL(new Blob([bytes.slice()], { type: mediaType }))
  const a = document.createElement("a"); a.href = url; a.download = name.replace(/^.*[\\/]/, "").replace(/[\u0000-\u001f:*?"<>|]/g, "_") || "document"; a.click()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}
/** A download's file name: the document's own name with the file's extension once. A name can hold a slash; a file name can't. */
export function craftDownloadName(name: string | undefined, extension: string, suffix = ""): string {
  const clean = (name ?? "").replace(/[\\/:*?"<>|\u0000-\u001f]/g, "_").trim()
  const stem = clean.toLowerCase().endsWith(`.${extension}`) ? clean.slice(0, -extension.length - 1).trim() : clean
  return `${Array.from(stem).slice(0, 120).join("") || "document"}${suffix}.${extension}`
}
/** Opening takes this long before the page says what it waits for, and then before it offers a reload. */
const OPEN_SLOW_MS = 4_000
const OPEN_STUCK_MS = 60_000
/** The app says it took a document, not that it drew it: the view before stays this much longer. */
const DRAW_MS = 300
/** An app that never says it took the document is shown after this long all the same. */
const OPENED_WAIT_MS = 10_000
/** The same for the first document, where the wait would only hide an app that is already there. */
const FIRST_DRAW_MS = 1_500
/** A larger file is closed before its next version opens, so the browser never holds it twice. */
const KEEP_VIEW_MAX_BYTES = 8 * 1024 * 1024
/** How long the editor has to start a slide show. */
const SHOW_START_MS = 10_000
/** A save without an answer is asked about after each of these pauses; an ask without an answer ends after its own time. */
const SAVE_CHECK_PAUSES_MS = [0, 1_500, 4_000, 10_000]
const SAVE_CHECK_MS = 10_000
/** One save has this long for its answer, and with its checks and the second sending this long in all. Both count
 * from the last bytes sent, so a large file on a slow uplink gets the time it needs. SAVE_UPLOAD_MS ends it all. */
export const SAVE_ANSWER_MS = 25_000
export const SAVE_LIMIT_MS = 45_000
export const SAVE_UPLOAD_MS = MAX_PROGRESS_DEADLINE_MS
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

/** The connection ended and the server did not say, or last said too long ago, whether the person may still read the document. */
export function accessCheckText(reason: string): string {
  return `${reason} New changes are not saved to the server. Your changes are kept in this window, and Crewship is checking your access before it shows them.`
}

/** How soon an unclear answer about the person's access is asked for again, as in Word and Sheet. */
export const ACCESS_CHECK_MS = 5_000

/** The dot of the Craft status bar for a phase: who edits and whether the last save held. */
export function statusTone(phase: Phase, holder: Holder | null): CraftStatusTone {
  if (phase === "failed") return "error"
  if (phase === "viewing" || phase === "connecting") return holder ? "other" : "off"
  return "editing"
}

export function FileCraftEditorHost({ workspaceId, pageId, humanId, applicationId, fileName, onSaved, onStatus, leaveRef, placeHistory, earlyOpen, openingShown = false }: { workspaceId: string; pageId: string; applicationId: string
  /** The signed-in person, whose read of the document is asked for once the connection is over. */
  humanId: string
  /** The opening the surroundings already started for this document; the first start continues it. */
  earlyOpen?: EarlyOpen
  /** The surroundings show the opening, so this host does not say "Connecting…" under it. */
  openingShown?: boolean
  /** The document's name, or the chat file's: what a download is called. */
  fileName?: string
  /** Runs once the server confirmed a save, with the new version. */
  onSaved?: (version: string) => void
  /** The save and lock state, in the shape Sheet and Word report it. */
  onStatus?: (status: NativeCraftHostStatus) => void
  /** Filled with the leave routine, answering what leaving came to (released, kept…). */
  leaveRef?: React.MutableRefObject<NativeLeave | null>
  /** Puts the version history in its place, e.g. a drawer tab. Without it the history opens above the editor. */
  placeHistory?: (history: React.ReactNode) => React.ReactNode }) {
  const app = craftApp(applicationId)
  // A rename reaches the next download without opening the document again.
  const nameRef = React.useRef(fileName)
  React.useEffect(() => { nameRef.current = fileName }, [fileName])
  const savedSink = React.useRef(onSaved)
  React.useEffect(() => { savedSink.current = onSaved }, [onSaved])
  const statusSink = React.useRef(onStatus)
  React.useEffect(() => { statusSink.current = onStatus }, [onStatus])
  const host = React.useRef<HTMLDivElement>(null)
  const [phase, setPhase] = React.useState<Phase>("connecting")
  const [holder, setHolder] = React.useState<Holder | null>(null)
  const [error, setError] = React.useState<string>()
  const [fatal, setFatal] = React.useState<string>()
  // Read or Comment only: the server does not give this person the file.
  // Opening takes long: the browser downloads the application, some 10 to 20 MB the first time.
  const [slow, setSlow] = React.useState<"slow" | "stuck">()
  const [drawn, setDrawn] = React.useState(false)
  React.useEffect(() => {
    if (phase !== "connecting" || fatal) return
    const timers = [setTimeout(() => setSlow("slow"), OPEN_SLOW_MS), setTimeout(() => setSlow("stuck"), OPEN_STUCK_MS)]
    return () => { timers.forEach(clearTimeout); setSlow(undefined) }
  }, [phase, fatal])
  const [needsEdit, setNeedsEdit] = React.useState(false)
  const [canTake, setCanTake] = React.useState(false)
  const [extension, setExtension] = React.useState<string>()
  // Changes the app reported and no confirmed save holds yet.
  const [dirty, setDirty] = React.useState(false)
  // The file of the last save that is not known to be a version, while it holds everything the person did.
  const [unsavedFile, setUnsavedFile] = React.useState<Uint8Array>()
  // A save got no answer and the server is asked what became of it.
  const [checking, setChecking] = React.useState(false)
  // Saves and restores the server did not confirm: the version list is read again after each.
  const [unconfirmed, setUnconfirmed] = React.useState(0)
  // Why the connection ended, while the editor stays only for the changes it holds.
  const [ended, setEnded] = React.useState<string>()
  // The connection ended without saying whether the person may still read the document: the editor is covered and
  // gives nothing out until the server says so.
  const [checkingAccess, setCheckingAccess] = React.useState(false)
  const [mine, setMine] = React.useState(false)
  const [canEdit, setCanEdit] = React.useState(false)
  const [version, setVersion] = React.useState<string>()
  const [savedVersion, setSavedVersion] = React.useState<string>()
  // A slide show runs in the editor; `canPresent` once the document is open in it.
  const stage = React.useRef<HTMLDivElement>(null)
  const [presenting, setPresenting] = React.useState(false)
  const [canPresent, setCanPresent] = React.useState(false)
  // Stop editing is on its way: waiting for a save, asking, or releasing.
  const [stopping, setStopping] = React.useState(false)
  const [restoring, setRestoring] = React.useState(false)
  // An agent waits for the lease this person edits under; `waiting`: hand over once the app's save is in.
  const [handover, setHandover] = React.useState<{ name: string; waiting: boolean }>()
  // The version the editor frame was given (an agent's version shows here once its fresh frame opened it),
  // and a line about an agent's version waiting for the person's save. A show or a
  // download that failed says so there too: the document's own state did not change.
  const [shownVersion, setShownVersion] = React.useState<string>()
  const [transferNote, setTransferNote] = React.useState<string>()
  const [agentNote, setAgentNote] = React.useState<string>()
  // What the agent changed in the version that is on its way here.
  const [agentSaved, setAgentSaved] = React.useState<string>()
  // What the agent changed in the version now in view. It stays until the person edits or another version opens.
  const [agentChanged, setAgentChanged] = React.useState<string>()
  const agentLabel = useCraftAgentLabel(pageId, applicationId, agentSaved, workspaceId, agentChanged)
  const control = React.useRef<{ take: () => void; release: () => void; download: () => void; original: () => void; mine: (file: Uint8Array) => void; present: () => void; endShow: () => void; handOver: () => void; keepEditing: () => void
    versions: (signal: AbortSignal) => ReturnType<NativeDocumentClient["versions"]>; restore: (version: string) => void; downloadVersion: (version: string) => void } | null>(null)
  const leave = React.useRef<NativeLeave>(async () => ({ state: "left" }))
  React.useEffect(() => {
    if (!leaveRef) return
    const ask: NativeLeave = (kept, staying) => leave.current(kept, staying)
    leaveRef.current = ask
    return () => { if (leaveRef.current === ask) leaveRef.current = null }
  }, [leaveRef])
  // Reload and tab close ask while a change exists only in the app, or a save is on its way.
  useLeaveGuard(dirty || phase === "saving")

  React.useEffect(() => {
    if (!app || app.format !== "file" || !host.current) { setFatal("This application cannot be opened here."); return }
    if (secureAddressMissing()) { setFatal(needsSecureAddress(`${app.label} documents`)); return }
    // Without such a frame the server refuses the editor and the page would connect forever.
    if (!editorFrameSupported()) { setFatal(`${app.label} documents open in Chrome or Edge on a computer. Open this page there.`); return }
    setTransferNote(undefined); setAgentChanged(undefined)
    const lifetime = new AbortController()
    const signal = lifetime.signal
    const started = earlyOpen?.take({ workspaceId, pageId }, signal)
    const client: NativeDocumentClient = started?.client ?? createNativeDocumentClient({ workspaceId, pageId })
    let dead = false, snapshot: NativeDocumentSnapshot | undefined, sessionId = "", lease: LeaseView | undefined
    let port: MessagePort | undefined, frame: HTMLIFrameElement | null = null, loads = 0, editorReady = false, revision = 0
    let reauthorize: ReturnType<typeof setInterval> | undefined
    // `edits` counts the app's dirty reports, so a confirmed save clears only what it carried.
    // `refused`: the app counts its last save as done, but no version holds it, so its "clean" is not believed.
    let refused = false
    let unsaved = false, edits = 0, saving = false, taking = false, releasedGeneration: string | null = null
    // A version an agent saved while the person had unsaved work: shown once that work is saved or given up.
    let agentPending: string | undefined
    const markDirty = (value: boolean) => { unsaved = value; if (!value) { refused = false; setUnsavedFile(undefined) } setDirty(value) }
    const keepUnsaved = () => { refused = true; markDirty(true) }
    // A save or a take-over already on its way finishes before leaving or stopping decides; false when it did not in time.
    const settled = async (staying?: AbortSignal) => {
      const settleBy = Date.now() + LEAVE_SETTLE_MS
      while (!dead && !staying?.aborted && (saving || taking) && Date.now() < settleBy) await new Promise(resolve => setTimeout(resolve, 100))
      return !saving && !taking
    }
    let stoppingNow = false
    const stop = (reason: string, hint = "") => { if (dead) return; dead = true; setFatal(`${reason}${hint && ` ${hint}`}`); lifetime.abort(); stream.abort(); watch.abort() }
    // The connection is over. An editor with changes no version holds stays, cut off from the server: nothing is read
    // or saved any more, and the person can take out only what the app holds. Any other editor goes.
    // `retained`: the server said the person may still read the document. `network`: only the transport failed, which
    // leaves their access as it was. `unclear`: nobody said, so the changes stay protected but covered, and nothing
    // is given out before the server confirms the read.
    let cutOff = false, unclear = false, gone = false
    // Outlives the cut-off: a loss of read that comes later still closes the editor.
    const watch = new AbortController()
    // The document stream: it also keeps this editor's lease alive, so it ends once the access is known.
    const stream = new AbortController()
    // The last proof that the person may read the document. After a cut-off the content stays in view and goes out only
    // so long after it, as in Word and Sheet; an answer that never comes, or says nothing, does not extend that.
    let lastReadAt = Date.now(), hideTimer: ReturnType<typeof setTimeout> | undefined
    // Counted from when the confirming request was sent, never from when its answer arrived.
    const readConfirmed = (at = client.confirmedAt?.() ?? Date.now()) => { lastReadAt = laterConfirmation(lastReadAt, at); if (covered && readProven()) { covered = false; setCheckingAccess(false) } }
    const readProven = () => !readLimitPassed(lastReadAt)
    // The same limit while the connection stands: the content goes unseen until a fresh yes, and the editor stays.
    let covered = false, limit: ReadLimit | undefined, renew = () => {}, renewRetry: ReturnType<typeof setTimeout> | undefined
    const hideWhenDue = () => {
      clearTimeout(hideTimer)
      if (!cutOff || unclear) return
      if (readProven()) { hideTimer = setTimeout(hideWhenDue, lastReadAt + NATIVE_DETECTION_BOUND_MS - Date.now()); return }
      unclear = true
      setCheckingAccess(true)
      post({ type: "set-access", requestId: requestId(), readOnly: true })
      checkNow()
    }
    const mayGiveOut = () => { hideWhenDue(); limit?.check(); return !gone && !unclear && !covered }
    // Ends the pause between two checks.
    let checkNow = () => {}
    const onReturn = () => { limit?.check(); if (!cutOff || document.visibilityState === "hidden") return; hideWhenDue(); checkNow() }
    window.addEventListener("online", onReturn)
    window.addEventListener("focus", onReturn)
    window.addEventListener("pageshow", onReturn)
    document.addEventListener("visibilitychange", onReturn)
    const giveOut = () => {
      if (!cutOff || !readProven()) return
      hideWhenDue()
      if (!unclear) return
      unclear = false
      hideWhenDue()
      stream.abort()
      setCheckingAccess(false)
      post({ type: "set-access", requestId: requestId(), readOnly: false })
    }
    // The person may not read the document any more: nothing of it stays here, whatever state the editor is in.
    const purge = () => {
      if (gone || dead && !cutOff) return
      const lost = unsaved || saving || asking
      gone = dead = true
      clearTimeout(hideTimer)
      cutOff = unclear = false
      waiting = current = snapshot = undefined
      closeShow()
      port?.close()
      host.current?.replaceChildren()
      markDirty(false)
      setPhase("failed"); setMine(false); setCanTake(false); setEnded(undefined); setCheckingAccess(false)
      setFatal(lost ? "You can no longer open this document. The editor is closed, and the changes that were not saved are gone." : "The editing session ended. Reload the page to continue.")
      lifetime.abort(); stream.abort(); watch.abort()
    }
    const watchAccess = async () => {
      let refresh = false
      while (!watch.signal.aborted) {
        const ask = new AbortController(), abort = () => ask.abort()
        watch.signal.addEventListener("abort", abort, { once: true })
        const deadline = setTimeout(abort, NATIVE_REAUTHORIZE_DEADLINE_MS)
        // The check itself never renews an expired sign-in, so an unclear answer renews it before the next one.
        if (refresh && getAuthMode() !== "bearer") await tryRefresh().catch(() => {})
        const asked = Date.now()
        const read = await nativeDraftRead({ human: humanId, workspace: workspaceId, page: pageId }, ask.signal).catch(() => "unknown" as const)
        clearTimeout(deadline)
        watch.signal.removeEventListener("abort", abort)
        if (watch.signal.aborted) return
        if (read === "revoked") { purge(); return }
        if (read === "readable") { readConfirmed(asked); giveOut() }
        refresh = read === "unknown"
        await new Promise<void>(resolve => {
          const go = () => { clearTimeout(timer); watch.signal.removeEventListener("abort", go); checkNow = () => {}; resolve() }
          const timer = setTimeout(go, unclear ? ACCESS_CHECK_MS : NATIVE_REAUTHORIZE_INTERVAL_MS)
          watch.signal.addEventListener("abort", go, { once: true })
          checkNow = go
        })
      }
    }
    const end = (reason: string, hint: string, access: "retained" | "network" | "unclear") => {
      if (access === "retained") readConfirmed()
      if (dead) { if (access === "retained") giveOut(); return }
      if (!unsaved && !saving && !asking) { stop(reason, hint); return }
      const file = [waiting, saving || asking ? current : undefined].find(f => f?.from === frame)
      cutOff = dead = true; covered = false
      unclear = access === "unclear" || !readProven()
      keepUnsaved()
      if (file) setUnsavedFile(file.carried === edits ? file.bytes : undefined)
      setEnded(saving ? `${reason} The last save is not confirmed.` : reason); setCheckingAccess(unclear)
      setError(undefined); setPhase("failed"); setMine(false); setCanTake(false); setHandover(undefined); setAgentNote(undefined); setAgentSaved(undefined); setAgentChanged(undefined)
      closeShow()
      // The app hands its file over only while it may be edited. It goes to this window, not to the server.
      post({ type: "set-access", requestId: requestId(), readOnly: unclear })
      if (reauthorize) clearInterval(reauthorize)
      lifetime.abort()
      if (!unclear) stream.abort()
      hideWhenDue()
      void watchAccess()
    }
    // Only a failed network leaves the person's access as it was; any other failure says nothing about it.
    const networkFailed = (cause: unknown) => cause instanceof NativeMetadataTransportError || typeof navigator !== "undefined" && navigator.onLine === false
    const onCutOffPort = (m: Record<string, unknown>) => {
      if (m.type === "dirty" && m.dirty === true) { edits++; setUnsavedFile(undefined); setError(undefined) }
      if (m.type === "save" && m.bytes instanceof ArrayBuffer) {
        const bytes = new Uint8Array(m.bytes), usable = Boolean(craftFileKind(app, bytes))
        setUnsavedFile(usable ? bytes : undefined)
        setError(usable ? undefined : `The app did not produce a ${app.label} file.`)
      }
      if (m.type === "save-refused" && m.reason === "too_large") { setUnsavedFile(undefined); setError("The file is over 32 MiB and cannot be downloaded here.") }
    }
    const post = (message: Record<string, unknown>, transfer: Transferable[] = []) => port?.postMessage({ ...message, protocol: 1 }, transfer)
    const writable = () => Boolean(lease && lease.mine && lease.canWrite && lease.generation)
    // Agents waiting for the lease this person holds, from either source: the document stream's
    // agent_waiting_for_lease (core, KONTRAKT 7a) or the lease's hand-over requests of kind agent. Both
    // name the run, so one request has one key; the lease generation in it makes the run's next request a new one
    // once this editor has the lease again. `kept` are the answered ones.
    type Ask = { key: string; name: string; requestId?: string; generation?: string; until?: number }
    const askKey = (requestId: string, generation: string | null) => `${requestId}@${generation}`
    const streamAsks = new Map<string, Ask>()
    const kept = new Set<string>()
    // Asks the person was shown: those go to the agent only on Save and hand over, never by themselves.
    const asked = new Set<string>()
    let handingOver: string | undefined
    // The lease was handed to an agent by this editor: it takes the lease again after the agent's version or the hold-off.
    let retakeTimer: ReturnType<typeof setTimeout> | undefined, retakeWanted = false, retakeDue = false, retaking = false
    const currentAsk = (): Ask | undefined => {
      if (!lease || !writable()) return undefined
      const now = Date.now()
      const asks: Ask[] = [...streamAsks.values(), ...lease.agentAsks.map(a => ({ key: askKey(a.requestId, lease!.generation), name: a.name, requestId: a.requestId }))]
      return asks.find(a => !kept.has(a.key) && (a.until === undefined || a.until > now) && (a.generation === undefined || a.generation === lease!.generation))
    }
    // The clean-editor rule (KONTRAKT 7a): with nothing unsaved and no save on its way the lease goes to the agent at
    // once; with unsaved work the person is asked, and nothing of theirs is given up.
    // Tells the server's log why the agent does not get the lease. Nothing depends on it.
    const tellKept = (answer: CraftAgentLeaseKept) => {
      if (lease?.mine && lease.generation) void client.leaseAction("renew", { generation: lease.generation, agent_answer: answer }, signal).catch(() => {})
    }
    const showAsk = () => {
      const ask = currentAsk()
      if (handingOver && ask?.key !== handingOver) handingOver = undefined
      if (ask && !unsaved && !saving && !asked.has(ask.key)) { handOverNow(ask); return }
      if (ask && !asked.has(ask.key)) { asked.add(ask.key); tellKept(unsaved ? "unsaved" : "saving") }
      setHandover(ask ? { name: ask.name, waiting: handingOver === ask.key } : undefined)
    }
    const transfer = (generation: string, requestId?: string) => {
      const active = () => !dead && !signal.aborted && lease?.generation === generation && lease.mine
      return transferProof(
        () => requestId ? client.leaseAction("handoff", { generation, request_id: requestId }, signal) : client.leaseAction("release", { generation }, signal),
        async () => {
          const view = transferView(await client.lease(signal))
          if (!view) throw Error("invalid_lease")
          return view
        }, active, generation, transferView,
      )
    }
    const handOverNow = (ask: Ask) => {
      const generation = lease?.mine ? lease.generation : null
      if (dead || !generation || unsaved || saving) return
      handingOver = undefined
      setTransferNote(undefined)
      kept.add(ask.key) // answered: not asked again for this request
      const requestId = ask.requestId ?? lease?.agentAsks[0]?.requestId
      setHandover(undefined)
      void transfer(generation, requestId).then(({ kind, view }) => {
        if (dead) return
        showLease(view)
        if (kind === "reacquired") {
          retakeWanted = false
          clearTimeout(retakeTimer)
          setAgentNote("You have editing access again.")
          return
        }
        // The person typed while the hand-over was on its way: those changes are not saved, and the editor is now
        // read-only. Take the lease back at once if the agent has not yet; otherwise say so, nothing is dropped.
        if (unsaved) {
          void client.leaseAction("acquire", {}, signal).then(r => { if (!dead) showLease(leaseView(r)) }).catch(() => {})
            .finally(() => { if (!dead && !writable()) setAgentNote("Changes made during the hand-over are not saved yet. Take over editing to save them.") })
          return
        }
        retakeWanted = true
        retakeDue = false
        clearTimeout(retakeTimer)
        retakeTimer = setTimeout(() => { retakeDue = true; retake() }, AGENT_LEASE_HOLD_OFF_MS)
      }).catch(() => {
        if (dead) return
        if (!lease?.mine || lease.generation !== generation) {
          setTransferNote("Editing access changed while the handover was being checked.")
          return
        }
        asked.add(ask.key)
        kept.delete(ask.key)
        setError("Handing over did not finish. Try again.")
        showAsk()
      })
    }
    // After a hand-over the person keeps editing here: the lease comes back once it is free, with the newest version.
    // While the agent still holds it the wish stays, and the lease's next change tries again.
    const retake = () => {
      clearTimeout(retakeTimer)
      if (dead || !retakeWanted || lease?.mine || unsaved || saving || taking || retaking) return
      retaking = true
      void client.leaseAction("acquire", {}, signal).then(async raw => {
        const view = leaseView(raw)
        if (dead) return
        if (view.mine) {
          retakeWanted = false
          const next = await client.read(signal)
          if (dead) return
          if (snapshot && BigInt(next.version) > BigInt(snapshot.version) && !unsaved) { snapshot = next; setVersion(next.version); setSavedVersion(next.version); sendOpen() }
        }
        showLease(view)
      }).catch(() => {}).finally(() => { retaking = false })
    }
    const onLeaseWanted = (event: CraftAgentLeaseWanted) => {
      if (dead) return
      const key = askKey(`agent:${event.runId}`, event.generation)
      if (decideCraftAgentLeaseWanted(event, { generation: lease?.generation ?? undefined, dirty: unsaved, saving }) === "stale") return
      streamAsks.set(key, { key, name: event.agentName, generation: event.generation, until: event.until })
      // The agent stops waiting at `until`: the prompt goes then.
      setTimeout(() => { streamAsks.delete(key); if (!dead) showAsk() }, Math.max(0, event.until - Date.now()) + 50)
      showAsk()
    }
    const showLease = (view: LeaseView) => {
      const same = Boolean(lease?.mine && view.mine && lease.generation === view.generation)
      lease = view
      showAsk()
      setHolder(view.holder)
      setCanTake(view.canEdit && !view.mine)
      setMine(view.mine); setCanEdit(view.canEdit)
      post({ type: "set-access", requestId: requestId(), readOnly: !writable() })
      // A failed save stays said while the same lease goes on: its way to keep the changes is offered beside it.
      setPhase(p => p === "saving" || p === "connecting" && !editorReady || p === "failed" && same && writable() ? p : writable() ? (p === "saved" ? "saved" : "editing") : "viewing")
    }
    // An app opens a document once per instance: CAD adds a second drawing on a second open, so a later
    // version (take over, stop editing, an agent's version) goes to a fresh instance of the editor instead.
    let opened = false
    // The frame shown until the next one has drawn its version. It has no port any more and takes no input.
    let outgoing: HTMLIFrameElement | undefined, openRequest: string | undefined, swapTimer: ReturnType<typeof setTimeout> | undefined
    let shownBytes = 0
    // The first document: whoever covers the opening uncovers it once the app has drawn it.
    let drawnOnce = false, firstRequest: string | undefined, drawnTimer: ReturnType<typeof setTimeout> | undefined
    // The newest version that waits for a pause.
    let paused: string | undefined
    const pace = createAgentVersionPace()
    // The agent's version that opens now: what it changed is said once it is in view.
    let agentOpens: string | undefined
    // The version last in view, and what the agent said about those saved since.
    let inView: string | undefined
    const told = new Map<string, CraftAgentVersionEvent>()
    // Each version an agent is known to have saved. What is read may be newer, and somebody else's.
    const byAgent = new Set<string>()
    const showFrame = () => {
      clearTimeout(swapTimer)
      openRequest = undefined
      if (dead || !frame || !snapshot) return
      const replaced = outgoing !== undefined
      if (outgoing) {
        const focused = document.activeElement === outgoing
        outgoing.remove()
        outgoing = undefined
        frame.style.opacity = ""
        frame.removeAttribute("inert")
        if (focused) frame.focus({ preventScroll: true })
      }
      shownBytes = snapshot.bytes.byteLength
      if (paused === undefined || BigInt(paused) <= BigInt(snapshot.version)) setAgentSaved(undefined)
      if (replaced) pace.opened()
      setShownVersion(snapshot.version)
      const now = snapshot.version, seen = inView
      const news = [...told.values()].filter(event => (seen === undefined || BigInt(event.version) > BigInt(seen)) && BigInt(event.version) <= BigInt(now))
      for (const version of told.keys()) if (BigInt(version) <= BigInt(now)) told.delete(version)
      inView = now
      setAgentChanged(agentOpens === now ? craftAgentShownNote(news, now) ?? (byAgent.has(now) ? FILE_HANDOVER.agentShown(now) : FILE_HANDOVER.shown(now)) : undefined)
      for (const version of byAgent) if (BigInt(version) <= BigInt(now)) byAgent.delete(version)
      if (agentOpens === now) setAgentNote(undefined)
      agentOpens = undefined
      connectShow()
    }
    // The slide show has a port of its own, so nothing on it can reach the document.
    let showPort: MessagePort | undefined, showTimer: ReturnType<typeof setTimeout> | undefined
    const showOver = () => {
      clearTimeout(showTimer)
      setPresenting(false)
      if (document.fullscreenElement && document.fullscreenElement === stage.current) void document.exitFullscreen().catch(() => {})
    }
    const closeShow = () => { showPort?.close(); showPort = undefined; setCanPresent(false); showOver() }
    const connectShow = () => {
      if (!app.presents || showPort || !frame?.contentWindow) return
      const channel = new MessageChannel()
      showPort = channel.port1
      showPort.onmessage = event => {
        const m = event.data
        if (!object(m) || m.protocol !== 1) return
        if (m.type === "started") clearTimeout(showTimer)
        if (m.type === "ended") showOver()
        if (m.type === "failed") { showOver(); setAgentNote("The slide show could not start. Try again.") }
      }
      showPort.start()
      frame.contentWindow.postMessage({ type: `${applicationId}:show-connect`, protocol: 1 }, "*", [channel.port2])
      setCanPresent(true)
    }
    // Esc in full screen belongs to the browser: leaving full screen ends the show.
    const onFullscreen = () => { if (!document.fullscreenElement) showPort?.postMessage({ type: "end", protocol: 1 }) }
    if (app.presents) document.addEventListener("fullscreenchange", onFullscreen)
    const mountFrame = (): boolean => {
      if (!snapshot || !host.current) return false
      const src = nativeCraftFrameURL(snapshot, window.location.origin)
      const next = src ? createEditorFrame(document, src, () => { if (frame === next) loads++ }) : null
      if (!next) return false
      port?.close()
      closeShow()
      port = undefined; editorReady = false; loads = 0; opened = false
      next.title = `${app.label} editor`
      clearTimeout(swapTimer)
      // A frame that is itself still hidden goes; the one the person sees stays until the newest is drawn.
      if (frame && !outgoing && shownBytes > 0 && Math.max(shownBytes, snapshot.bytes.byteLength) <= KEEP_VIEW_MAX_BYTES) outgoing = frame
      frame = next
      if (outgoing) {
        outgoing.setAttribute("inert", "")
        // Opacity, not visibility: a hidden frame stops rendering (#5060).
        next.style.opacity = "0"
        next.setAttribute("inert", "")
        // The shown frame is never moved: one that moves in the document loads again.
        for (const child of [...host.current.children]) if (child !== outgoing) child.remove()
        host.current.append(next)
      } else {
        setShownVersion(undefined)
        host.current.replaceChildren(next)
      }
      return true
    }
    const sendOpen = () => {
      if (!snapshot || !port || !editorReady) return
      // The fresh instance asks for the document with its own ready.
      if (opened) { if (!mountFrame()) stop("The editor could not be reopened. Reload the page."); return }
      opened = true
      const kind = craftFileKind(app, snapshot.bytes)
      const bytes = snapshot.bytes.slice()
      const request = requestId()
      post({ type: "open", requestId: request, name: craftDownloadName(nameRef.current, snapshot.fileFormat ?? kind?.extension ?? "bin"), bytes: bytes.buffer }, [bytes.buffer])
      if (!drawnOnce) { drawnOnce = true; firstRequest = request; drawnTimer = setTimeout(() => setDrawn(true), FIRST_DRAW_MS) }
      if (outgoing) { openRequest = request; clearTimeout(swapTimer); swapTimer = setTimeout(showFrame, OPENED_WAIT_MS) } else showFrame()
      post({ type: "set-access", requestId: requestId(), readOnly: !writable() })
      setPhase(writable() ? "editing" : "viewing")
    }
    // One save at a time: a save that arrives while the person is asked or an earlier one is on its way
    // waits here, the newest replacing an older one.
    let asking = false
    // `from`: the editor instance that made the file. A file belongs to the version that instance opened.
    type WaitingSave = { bytes: Uint8Array; id?: string; carried: number; from: HTMLIFrameElement | null }
    let waiting: WaitingSave | undefined, current: WaitingSave | undefined
    const takeWaiting = () => { const next = waiting; waiting = undefined; return next?.from === frame ? next : undefined }
    const failSave = (message: string, file?: WaitingSave) => {
      setPhase("failed"); setError(message)
      setUnsavedFile(file && file.carried === edits ? file.bytes : undefined)
    }
    const same = (a: Uint8Array, b: Uint8Array) => a.length === b.length && a.every((x, i) => x === b[i])
    const savedAs = (value: unknown): string => {
      if (!object(value) || typeof value.version !== "string" || !/^[1-9]\d{0,18}$/.test(value.version)) throw Error("invalid_receipt")
      return value.version
    }
    // Until when the running save may go on, with all its checks and the second sending.
    let saveUntil = 0
    const timeLeft = () => saveUntil - Date.now()
    /** Runs one request, at most `ms` long; the request may ask for more. A request that never settles ends here too. */
    const limited = <T,>(ms: number, run: (ask: AbortSignal, more: (ms: number) => void) => Promise<T>) => new Promise<T>((resolve, reject) => {
      const ask = new AbortController()
      let over = false, timer: ReturnType<typeof setTimeout> | undefined
      const finish = (done: () => void) => { if (over) return; over = true; clearTimeout(timer); signal.removeEventListener("abort", giveUp); done() }
      const giveUp = () => finish(() => { ask.abort(); reject(Error("native_save_unanswered")) })
      const more = (next: number) => { if (over) return; clearTimeout(timer); timer = setTimeout(giveUp, Math.max(0, next)) }
      // Without any time left nothing is asked or sent at all.
      if (signal.aborted || ms <= 0) { giveUp(); return }
      signal.addEventListener("abort", giveUp, { once: true })
      more(ms)
      run(ask.signal, more).then(value => finish(() => resolve(value)), cause => finish(() => reject(cause)))
    })
    // What became of a save that got no answer: its version, or "absent" when the server ruled it out for good.
    // Undefined when the server answered that it cannot tell. Throws when it does not answer in time.
    const check = async (request: NativeSaveRequest): Promise<string | undefined> => {
      setChecking(true)
      try {
        for (const pause of SAVE_CHECK_PAUSES_MS) {
          if (pause >= timeLeft()) break
          if (pause) await new Promise(resolve => setTimeout(resolve, pause))
          if (dead) break
          try { return savedAs(await limited(Math.min(SAVE_CHECK_MS, timeLeft()), ask => client.reconcile(request, ask))) } catch (cause) {
            if (cause instanceof NativeSaveError) {
              if (cause.reason === "absent") return "absent"
              // attempt_limit: not stored so far, but its request may still arrive; this can't tell either.
              if (cause.reason === "conflict" || cause.reason === "attempt_limit") return undefined
              break
            }
          }
        }
        throw Error("native_save_unconfirmed")
      } finally { if (!dead) setChecking(false) }
    }
    // The last save whose outcome stayed unknown. It is asked about again before the next one, which would
    // otherwise be refused for a newer version that is this person's own.
    let unknown: NativeSaveRequest | undefined
    // The unknown save turned out stored: its version is this person's own, and later changes go on top of it.
    const adopt = (request: NativeSaveRequest, version: string) => {
      snapshot = { ...snapshot!, version, bytes: request.bytes }
      setVersion(version); setSavedVersion(version)
      if (!outgoing) setShownVersion(version)
      savedSink.current?.(version)
    }
    // Before taking over opens a newer version: is it this person's own save whose answer was lost? Then nobody else
    // changed the document and the changes stay. Throws when the server does not answer, so nothing is replaced on a guess.
    const ownSave = async (version: string): Promise<boolean> => {
      const request = unknown
      if (!request || request.baseVersion !== snapshot?.version) return false
      let found: string
      try { found = savedAs(await limited(SAVE_CHECK_MS, ask => client.reconcile(request, ask))) } catch (cause) {
        if (cause instanceof NativeSaveError) return false
        throw cause
      }
      if (dead) return false
      // A save still on its way settles this itself.
      if (!saving && unknown === request && snapshot?.version === request.baseVersion) { unknown = undefined; adopt(request, found) }
      return found === version
    }
    // Sends the newest file and answers its version. A save the server ruled out is sent once more, only over the
    // same version and under the same lease. Undefined: the editor shows a newer version since, opened by the
    // person's own choice (Take over), so whatever became of the file says nothing about what is on screen.
    const send = async (generation: string): Promise<string | undefined> => {
      const { from } = current!
      const ends = Date.now() + SAVE_UPLOAD_MS
      saveUntil = Date.now() + SAVE_LIMIT_MS
      for (let again = false; ; again = true) {
        if (unknown && unknown.baseVersion === snapshot!.version) {
          const found = await check(unknown)
          if (dead) throw Error("ended")
          if (frame !== from) return undefined
          // A save of an edit access that ended can't be stored any more, so it does not hold up this one. If it was
          // stored after all, the server refuses this one for the newer version and replaces nothing.
          if (found === undefined && unknown.generation === generation) throw Error("native_save_unconfirmed")
          if (found !== undefined && found !== "absent") {
            if (same(unknown.bytes, current!.bytes)) { unknown = undefined; return found }
            adopt(unknown, found)
          }
        }
        unknown = undefined
        const { bytes } = current!
        const hash = await contentHash(bytes)
        // The connection, the version on screen or the lease may change while the file is read: then nothing is sent.
        if (dead) throw Error("ended")
        if (frame !== from) return undefined
        if (!lease?.generation || !writable()) throw new NativeSaveError("write_revoked")
        if (lease.generation !== generation || timeLeft() <= 0) throw new NativeSaveError("absent")
        const request: NativeSaveRequest = { workspaceId, pageId, applicationId, enginePin: snapshot!.enginePin, baseVersion: snapshot!.version, generation, sessionId, editorRevision: String(++revision), bytes, contentHash: hash, attemptId: requestId() }
        let found: string
        // Only more bytes of this very sending give it more time, never past the end of the whole save.
        let sent = 0, sending = true
        try {
          found = savedAs(await limited(Math.min(SAVE_ANSWER_MS, timeLeft()), (ask, more) => client.save(request, ask, bytesSent => {
            if (!sending || ask.aborted || bytesSent <= sent) return
            sent = bytesSent
            saveUntil = Math.min(Date.now() + SAVE_LIMIT_MS, ends)
            more(Math.min(SAVE_ANSWER_MS, timeLeft()))
          })))
        } catch (cause) {
          sending = false
          if (dead || cause instanceof NativeSaveError) throw cause
          unknown = request
          const answer = await check(request)
          if (answer === undefined) throw Error("native_save_unconfirmed")
          found = answer
          unknown = undefined
        }
        sending = false
        if (dead) throw Error("ended")
        if (frame !== from) return undefined
        if (found !== "absent") return found
        if (again) throw new NativeSaveError("absent")
        current = takeWaiting() ?? current
      }
    }
    const save = async (bytes: Uint8Array, id?: string, carried = edits) => {
      if (dead || !snapshot || !lease?.generation || !writable()) { post({ type: "save-refused", ...(id ? { id } : {}) }); return }
      if (!craftFileKind(app, bytes)) { keepUnsaved(); failSave(app.refusedKind ?? `Not saved: the app did not produce a ${app.label} file.`); return }
      const from = frame
      if (asking || saving) { waiting = { bytes, id, carried, from }; return }
      current = { bytes, id, carried, from }
      if (app.firstSave && snapshot.version === "1") {
        const base = snapshot.version
        // Before the first wait: the app reports itself saved right after it hands the file over.
        keepUnsaved()
        asking = true
        const yes = await contentHash(snapshot.bytes) === app.firstSave.blank || await confirmFirstFileSave(app.label, app.firstSave, signal)
        asking = false
        // Yes is about the presentation as it is now, so the newest file goes; Not now drops them all.
        const newer = takeWaiting()
        if (dead || !yes) return
        if (newer) { ({ bytes, id, carried } = newer); current = newer }
        if (snapshot.version !== base) { failSave(FILE_SAVE_FAILED.conflict, { bytes, id, carried, from }); return }
        if (!writable()) { failSave(FILE_SAVE_FAILED.revoked, { bytes, id, carried, from }); return }
      }
      setPhase("saving"); setError(undefined); setUnsavedFile(undefined)
      saving = true
      try {
        const version = await send(lease.generation)
        if (dead || version === undefined) return
        ;({ bytes, id, carried } = current!)
        snapshot = { ...snapshot, version, bytes }
        if (id) post({ type: "saved", id })
        setPhase("saved")
        setVersion(version); setSavedVersion(version)
        if (!outgoing) setShownVersion(version)
        refused = false
        if (edits === carried) markDirty(false)
        savedSink.current?.(version)
      } catch (cause) {
        if (dead || frame !== from) return
        keepUnsaved()
        if (!(cause instanceof NativeSaveError)) setUnconfirmed(n => n + 1)
        failSave(saveFailedText(cause), takeWaiting() ?? current)
      } finally {
        saving = false
        const next = dead ? undefined : takeWaiting()
        const replaced = frame !== from
        const more = next && (replaced || !same(next.bytes, bytes)) ? next : undefined
        // Another version is on screen: the bar speaks about that one again, and the history says what became of the file.
        if (!dead && replaced) { setUnconfirmed(n => n + 1); setPhase(p => p === "saving" ? writable() ? "editing" : "viewing" : p) }
        if (more) void save(more.bytes, more.id, more.carried)
        // A version an agent saved meanwhile is shown once the person's work is saved; the save a hand-over
        // waited for is in, so the lease goes to the agent (a failed save leaves the work unsaved, nothing moves).
        if (!dead && !more && agentPending && !unsaved) void takeAgentVersion(agentPending)
        if (!dead && !more && handingOver && !unsaved) { const ask = currentAsk(); if (ask?.key === handingOver) handOverNow(ask) }
      }
    }
    // An agent saved a version (lease hand-off): a clean editor opens it whole, the way taking over
    // editing does; unsaved work in the app is never replaced, the version waits for it.
    const takeAgentVersion = async (version: string, afterPause = false): Promise<void> => {
      const step = fileCraftAgentStep(version, { shownVersion: snapshot?.version, dirty: unsaved, saving })
      if (step !== "reload" && paused === undefined && !outgoing) setAgentSaved(undefined)
      if (step === "ignore") { if (agentPending === version) agentPending = undefined; return }
      if (step === "defer") { agentPending = version; setAgentNote(FILE_HANDOVER.agentWaiting); return }
      agentPending = undefined
      // Versions one right after another open together, as the newest; a person who waits to edit again does not wait.
      if (!afterPause && !retakeWanted && pace.recent()) {
        const waiting = paused !== undefined
        if (!waiting || BigInt(version) > BigInt(paused!)) paused = version
        if (waiting) return
        await pace.settled(signal)
        const newest = paused!
        paused = undefined
        if (!dead) await takeAgentVersion(newest, true)
        return
      }
      pace.opened()
      try {
        const next = await client.read(signal)
        if (dead || !snapshot || unsaved || saving || BigInt(next.version) <= BigInt(snapshot.version)) { if (!dead) setAgentSaved(undefined); return }
        snapshot = next
        setVersion(next.version); setSavedVersion(next.version)
        agentOpens = next.version
        sendOpen()
        // The agent's version is in: the person takes the lease back (after a hand-over from this editor).
        if (retakeWanted) { retakeDue = true; retake() }
      } catch { if (!dead) { setAgentSaved(undefined); setError("The agent's change could not be opened here. Reload the page to see it.") } }
    }
    const onPort = (event: MessageEvent) => {
      const m = event.data
      if (gone || !object(m) || m.protocol !== 1 || typeof m.type !== "string") return
      if (m.type === "ready") { editorReady = true; sendOpen(); return }
      if (m.type === "opened" && firstRequest !== undefined && m.requestId === firstRequest) { firstRequest = undefined; clearTimeout(drawnTimer); drawnTimer = setTimeout(() => setDrawn(true), DRAW_MS); return }
      if (m.type === "opened" && openRequest !== undefined && m.requestId === openRequest) { openRequest = undefined; clearTimeout(swapTimer); swapTimer = setTimeout(showFrame, DRAW_MS); return }
      if (m.type === "save" && m.bytes instanceof ArrayBuffer && app.copies && m.saveAs === true) { if (mayGiveOut()) downloadFile(typeof m.name === "string" ? m.name : "document", new Uint8Array(m.bytes)); return }
      if (cutOff) { onCutOffPort(m); return }
      if (m.type === "save" && m.bytes instanceof ArrayBuffer) { void save(new Uint8Array(m.bytes), typeof m.id === "string" ? m.id : undefined); return }
      if (m.type === "save-refused" && m.reason === "too_large" && writable()) { keepUnsaved(); failSave("Not saved: the file is over 32 MiB."); return }
      if (m.type === "save-refused") { setPhase("viewing"); return }
      // Only the lease holder's changes can be saved; a viewer's pointer changes never count as unsaved work.
      if (m.type === "dirty" && m.dirty === true && writable()) { edits++; setUnsavedFile(undefined); markDirty(true); setAgentChanged(undefined); setPhase(p => p === "saving" ? p : "editing"); if (!agentPending) setAgentNote(undefined) }
      if (m.type === "dirty" && m.dirty === false && !saving && !refused) { markDirty(false); if (agentPending) void takeAgentVersion(agentPending) }
      if (m.type === "failed" && typeof m.error === "string" && !m.error.startsWith("fonts:")) failSave(`The editor reported: ${m.error.slice(0, 200)}`)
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
    const unsubscribeAgent = subscribeAgentVersions(pageId, event => {
      if (dead) return
      pace.saved()
      if (/^[1-9][0-9]*$/.test(event.version)) byAgent.add(event.version)
      if (byAgent.size > 64) byAgent.delete(byAgent.values().next().value!)
      if (event.craft && event.craft.app === applicationId && /^[1-9][0-9]*$/.test(event.version) && !(inView && BigInt(event.version) <= BigInt(inView))) told.set(event.version, event.craft)
      if (told.size > 64) told.delete(told.keys().next().value!)
      if (event.craft && !unsaved && !saving && (!snapshot || BigInt(event.version) > BigInt(snapshot.version))) setAgentSaved(craftActivitySaved(event.craft))
      void takeAgentVersion(event.version)
    })
    const unsubscribeLeaseWanted = subscribeCraftAgentLeaseWanted(pageId, onLeaseWanted)

    void (async () => {
      try {
        const admission = await (started?.admission ?? client.open(signal))
        if (admission.applicationId !== applicationId) throw Error("application_mismatch")
        readConfirmed()
        sessionId = admission.sessionId
        renew = () => {
          clearTimeout(renewRetry)
          const asked = Date.now()
          void client.reauthorize(signal).then(() => {
            const sent = client.confirmedAt?.() ?? asked
            readConfirmed(sent)
            // The answer belonged to a request that was already on its way: ask for this moment too.
            if (sent < asked && !dead) renew()
          }).catch(cause => {
            // Covered or not yet open, it waits for an answer a moment longer: the network may just be waking up.
            if (!dead && (limit?.asking() || !frame) && cause instanceof NativeMetadataTransportError) { renewRetry = setTimeout(() => { if (!dead) renew() }, RENEW_RETRY_MS); return }
            end("Editor access was not confirmed.", "", networkFailed(cause) ? "network" : "unclear")
          })
        }
        // From the first yes on, so a slow opening counts too.
        reauthorize = setInterval(() => renew(), NATIVE_REAUTHORIZE_INTERVAL_MS)
        limit = watchReadLimit({ confirmedAt: () => lastReadAt, active: () => !dead && !signal.aborted,
          ask: () => { covered = true; setCheckingAccess(true); closeShow(); renew(); return true },
          end: () => end("Editor access was not confirmed.", "", "unclear") })
        // Asked together; a refused read is what the person is told, whichever answer comes first.
        const asked = client.lease(signal)
        asked.catch(() => {})
        snapshot = await (started?.snapshot ?? client.read(signal))
        setVersion(snapshot.version)
        setExtension(snapshot.fileFormat ?? craftFileKind(app, snapshot.bytes)?.extension)
        let view = leaseView(await asked)
        if (view.canEdit && !view.holder) view = leaseView(await client.leaseAction("acquire", {}, signal).catch(() => client.lease(signal)))
        lease = view
        showAsk()
        setHolder(view.holder); setCanTake(view.canEdit && !view.mine); setMine(view.mine); setCanEdit(view.canEdit)
        // It outlives a cut-off that left the access unclear: a loss of read must still arrive.
        void client.events(stream.signal, (event, value) => {
          // "purge": the person may not read the document any more, so nothing of it stays here, as in Word and Sheet.
          if (event === "session_retired") { if (object(value) && value.draft === "purge") purge(); else end("The editing session ended.", "Reload the page to continue.", "retained"); return }
          if (dead) return
          if (event === "lease") readConfirmed()
          if (event === "lease") void client.lease(signal).then(raw => {
            if (dead) return
            const view = leaseView(raw)
            showLease(view)
            // Another person took over since: this editor stops waiting for the lease.
            if (view.holder && !view.mine && view.holder.kind !== "agent") retakeWanted = false
            if (retakeWanted && retakeDue && !view.holder) retake()
          }).catch(() => {})
        }).catch(cause => { if (typeof navigator !== "undefined" && navigator.onLine === false) end("Offline · the connection was lost.", "Reload the page when the network is back.", "network")
          else end("The connection was closed.", "Reload the page to continue.", networkFailed(cause) ? "network" : "unclear") })
        limit.check()
        if (!mountFrame()) throw Error("editor_frame")
      } catch (cause) {
        if (!dead && cause instanceof Error && cause.message === "native_private_read_refused") setNeedsEdit(true)
        stop(`The ${app.label} document could not be opened.`)
      }
    })()

    control.current = {
      // One at a time: a late end of an earlier one would drop what was typed since.
      take: () => {
        if (taking) return
        retakeWanted = false; clearTimeout(retakeTimer)
        taking = true
        let agreed: { version: string; edits: number } | undefined, returned = false
        // The generation this take over got. When another one or another holder follows, its result no longer counts.
        let got: string | null = null
        // Holding it is enough to give it back; to use the result the person must also still be allowed to write.
        const holds = () => Boolean(lease?.mine && lease.generation === got)
        const over = () => dead || got !== null && !(holds() && writable())
        const newer = (view: LeaseView | undefined, than: string | null) => Boolean(view?.generation && than && BigInt(view.generation) > BigInt(than))
        // Changes the app holds and no save does (typed while the edit access went to an agent) are never dropped
        // silently: with the document unchanged they stay and become savable; a newer version replaces them only
        // after the person said so, to that version and those changes. A save may end, a version may open and the
        // person may type during every wait, so each one is followed by a fresh look.
        const decide = async (version: string): Promise<"open" | "keep" | "declined" | "lost"> => {
          while (!over()) {
            const shown = snapshot, work = edits
            if (shown && BigInt(version) <= BigInt(shown.version)) return "keep"
            if (!unsaved && !saving) return "open"
            if (agreed?.version === version && agreed.edits === work) return "open"
            const own = await ownSave(version)
            if (over()) break
            if (snapshot !== shown || edits !== work || !unsaved && !saving) continue
            if (own) return "keep"
            if (!await confirmTakeOverUnsaved(version)) return "declined"
            agreed = { version, edits: work }
          }
          return "lost"
        }
        // Asks the server who may write now. News that came during the question counts, unless it is older than the answer.
        const askAgain = async () => {
          const heard = lease, now = leaseView(await client.lease(signal))
          if (!dead && (lease === heard || newer(now, lease?.generation ?? null))) showLease(now)
        }
        // Gives back only what this take over got, once. A late answer never replaces a newer state.
        const giveBack = async () => {
          if (dead || got === null || returned || lease?.mine && !holds() || newer(lease, got)) return
          returned = true
          const held = lease
          const current = () => !dead && (lease === held || holds())
          try {
            const view = leaseView(await client.leaseAction("release", { generation: got }, signal))
            if (current()) showLease(view)
          } catch { if (current() && lease) showLease(lease) }
        }
        void (async () => {
          const before = await client.read(signal)
          const first = await decide(before.version)
          if (first === "declined" || first === "lost" || dead) return
          const asked = lease
          const view = leaseView(await client.leaseAction("acquire", {}, signal))
          if (dead) return
          got = view.mine ? view.generation : null
          if (got === null) { showLease(view); return }
          // This answer may come after the news of a later generation, whoever holds that one.
          if (!newer(lease, got)) {
            // News without a generation, or of this one without the right to write: which came first is not known.
            if (lease !== asked && !(holds() && writable()) && (!lease?.generation || lease.generation === got)) await askAgain()
            else lease = view
          }
          if (over()) { await giveBack(); return }
          // Read again: only from now on nobody else can save.
          const next = await client.read(signal)
          let choice = await decide(next.version)
          // Still held, but reported without the right to write: only the server's word lets the result count.
          if (choice === "lost" && !dead && holds()) { await askAgain(); choice = await decide(next.version) }
          if (over() || choice === "declined" || choice === "lost") { await giveBack(); return }
          if (choice === "open" || !unsaved && !saving && next.version === snapshot?.version) { snapshot = next; setVersion(next.version); setSavedVersion(next.version); markDirty(false); sendOpen() }
          showLease(lease!)
        })().catch(async () => {
          await giveBack()
          if (!dead) setError("Taking over editing did not finish.")
        }).finally(() => { taking = false })
      },
      // Stop editing follows the rules of Back: a save on its way finishes first, and changes not saved in the app
      // are given up only after the person said so. The editor then shows the saved version again.
      release: () => {
        if (stoppingNow) return
        stoppingNow = true; setStopping(true)
        void (async () => {
          if (!await settled()) { if (!dead) setError("Still finishing a save. Try Stop editing again."); return }
          if (dead) return
          if (unsaved && !await confirmStopEditingUnsaved(signal)) return
          const generation = lease?.mine ? lease.generation : null
          if (dead || !generation) return
          const discarded = unsaved
          const { kind, view } = await transfer(generation)
          if (dead) return
          if (kind === "reacquired") {
            showLease(view)
            setAgentNote("You have editing access again.")
            return
          }
          if (discarded) { markDirty(false); lease = view; sendOpen() }
          showLease(view)
        })().catch(() => { if (!dead) setAgentNote(unsaved ? "Stopping editing could not be confirmed. Your changes are still here." : "Stopping editing did not finish.") }).finally(() => { stoppingNow = false; if (!dead) setStopping(false) })
      },
      // Save and hand over: a file app saves only from its own menu, so with unsaved changes the hand-over waits
      // for that save; the person's work is never given up for the agent.
      handOver: () => {
        const ask = currentAsk()
        if (!ask) return
        if (unsaved || saving) { handingOver = ask.key; tellKept("save_first"); showAsk(); return }
        handOverNow(ask)
      },
      keepEditing: () => {
        const ask = currentAsk()
        if (ask) { kept.add(ask.key); tellKept("keep_editing") }
        handingOver = undefined
        showAsk()
      },
      download: () => {
        if (!snapshot || !mayGiveOut()) return
        const kind = craftFileKind(app, snapshot.bytes)
        downloadFile(craftDownloadName(nameRef.current, snapshot.fileFormat ?? kind?.extension ?? "bin"), snapshot.bytes, kind?.mediaType)
      },
      mine: file => {
        if (!mayGiveOut()) return
        const kind = craftFileKind(app, file)
        downloadFile(craftDownloadName(nameRef.current, kind?.extension ?? "bin", " (my version)"), file, kind?.mediaType)
      },
      original: () => {
        if (!mayGiveOut()) return
        void client.version("1", signal).then(first => {
          const kind = craftFileKind(app, first.bytes)
          if (dead) return
          // The answer may have been on its way since before the computer slept.
          if (!mayGiveOut()) { setAgentNote(DOWNLOAD_STOPPED); return }
          downloadFile(craftDownloadName(nameRef.current, kind?.extension ?? "bin", " (original)"), first.bytes, kind?.mediaType)
        }).catch(() => { if (!dead) setAgentNote("Version 1 could not be downloaded. Version history may be turned off in this workspace.") })
      },
      versions: asked => client.versions(asked).then(list => { mayGiveOut(); return list }),
      downloadVersion: target => {
        if (!mayGiveOut()) return
        void client.version(target, signal).then(old => {
          const kind = craftFileKind(app, old.bytes)
          if (dead) return
          if (!mayGiveOut()) { setAgentNote(DOWNLOAD_STOPPED); return }
          downloadFile(craftDownloadName(nameRef.current, kind?.extension ?? "bin", ` (version ${target})`), old.bytes, kind?.mediaType)
        }).catch(() => { if (!dead) setAgentNote(`Version ${target} could not be downloaded. Try again.`) })
      },
      // Brings an old version back as a new one, then opens it. Never over changes the app has not saved.
      restore: target => {
        const generation = lease?.generation
        if (!snapshot || !generation || !writable() || unsaved || saving || taking || asking) return
        const from = snapshot
        taking = true; setRestoring(true); setAgentNote(undefined)
        post({ type: "set-access", requestId: requestId(), readOnly: true })
        void (async () => {
          let restored: string
          try {
            restored = (await client.restore({ workspaceId, pageId, applicationId, enginePin: from.enginePin, sessionId, generation, baseVersion: from.version, targetVersion: target }, signal)).version
          } catch (cause) {
            if (dead) return
            if (cause instanceof NativeSaveError) { setAgentNote(`Version ${target} was not restored. Nothing changed. Reload the page and try again.`); return }
            setUnconfirmed(n => n + 1)
            setAgentNote(`Crewship couldn't confirm that version ${target} was restored. Check Version history before you try again.`)
            return
          }
          if (dead) return
          savedSink.current?.(restored)
          const changed = `Version ${target} is restored as version ${restored}.`
          try {
            const next = await client.read(signal)
            if (dead) return
            if (unsaved) { failSave(`${changed} Changes made meanwhile are not part of it. Reload to see it.`); return }
            snapshot = next
            setVersion(next.version); setSavedVersion(next.version); setError(undefined)
            sendOpen()
            setAgentNote(changed)
          } catch { if (!dead) { setPhase("failed"); setError(`${changed} Reload to see it.`) } }
        })().finally(() => {
          taking = false
          if (dead) return
          setRestoring(false)
          if (lease) showLease(lease)
        })
      },
      present: () => {
        if (!showPort) return
        setAgentNote(undefined); setPresenting(true)
        // A phone may have no full screen for a part of a page; the stage then covers the window.
        void stage.current?.requestFullscreen?.().catch(() => {})
        frame?.focus()
        showPort.postMessage({ type: "start", protocol: 1 })
        clearTimeout(showTimer)
        showTimer = setTimeout(() => { showOver(); setAgentNote("The slide show could not start. Try again.") }, SHOW_START_MS)
      },
      endShow: () => { showPort?.postMessage({ type: "end", protocol: 1 }); showOver() },
    }
    // Back inside Crewship: a save on its way finishes first. Changes the app has not saved keep the editor open,
    // since the app can't be asked to save from here; leaving anyway is the person's choice, and the lease then
    // goes back as the editor unmounts. A clean editor gives the lease back and closes once the server confirmed it.
    leave.current = async (kept, staying) => {
      const done = await settled(staying)
      if (cutOff) return { state: "unsaved", reason: "not-saved-in-app" }
      if (dead) return { state: "left" }
      // Leaving was given up on while the save went on: the person keeps editing, and the lease.
      if (staying?.aborted) return { state: "unsaved", reason: "save-unconfirmed" }
      if (!done) return { state: "busy" }
      if (unsaved) return { state: "unsaved", reason: "not-saved-in-app" }
      const generation = lease?.mine ? lease.generation : null
      if (!generation) return { state: "left" }
      kept?.()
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
      unsubscribeAgent()
      unsubscribeLeaseWanted()
      window.removeEventListener("online", onReturn)
      window.removeEventListener("focus", onReturn)
      window.removeEventListener("pageshow", onReturn)
      document.removeEventListener("visibilitychange", onReturn)
      clearTimeout(hideTimer)
      clearTimeout(renewRetry)
      limit?.stop()
      clearTimeout(retakeTimer)
      clearTimeout(swapTimer)
      clearTimeout(drawnTimer)
      document.removeEventListener("fullscreenchange", onFullscreen)
      closeShow()
      port?.close()
      lifetime.abort(); stream.abort(); watch.abort()
      if (!held) client.close()
      control.current = null
    }
  }, [workspaceId, pageId, humanId, applicationId]) // eslint-disable-line react-hooks/exhaustive-deps -- app derives from applicationId

  React.useEffect(() => {
    statusSink.current?.({ ready: phase !== "connecting" && !fatal, ...(!fatal && !drawn ? { opening: phase === "connecting" && slow ? "noted" as const : true } : {}), phase, savedVersion, dirty, canEdit, editing: mine && phase !== "viewing" && phase !== "connecting",
      holder: holder ? { kind: holder.kind === "agent" ? "agent" : "human", name: holder.display_name } : null, holderIsMe: mine, openProposals: 0, recoveredDrafts: 0, version: fatal ? undefined : shownVersion })
  }, [phase, fatal, drawn, slow, savedVersion, dirty, canEdit, mine, holder, shownVersion])

  const actions: CraftStatusAction[] = []
  const cut = ended !== undefined
  if (canTake) actions.push({ key: "take", label: holder ? "Take over" : "Edit", variant: "primary", onClick: () => control.current?.take() })
  if (!cut && phase !== "viewing" && phase !== "connecting") actions.push({ key: "release", label: "Stop editing", variant: "outline", disabled: stopping, onClick: () => control.current?.release() })
  if (canPresent) actions.push({ key: "present", label: "Present", variant: "outline", disabled: presenting, onClick: () => control.current?.present() })
  if (phase === "failed" && dirty && unsavedFile && !checkingAccess) actions.push({ key: "mine", label: "Download my version", variant: "outline", onClick: () => control.current?.mine(unsavedFile) })
  if (phase === "failed" && (cut || /Reload/.test(error ?? ""))) actions.push({ key: "reload", label: "Reload", variant: "outline", onClick: () => window.location.reload() })
  const history = version && !fatal && !cut ? <NativeCraftVersionHistory embedded={Boolean(placeHistory)} place={placeHistory} refreshKey={`${version}:${unconfirmed}`}
    load={async signal => control.current?.versions(signal) ?? null} pending={restoring || phase === "saving"} covered={checkingAccess}
    canRestore={mine && canEdit && !dirty && phase !== "viewing" && phase !== "connecting"}
    restoreHint={dirty ? "Save your changes in the app before you restore a version." : !canEdit ? "You need permission to edit this document to restore a version." : phase === "connecting" ? "You can restore a version when the document is open." : "Choose Edit to restore a version."}
    onRestore={target => control.current?.restore(target)} onDownload={target => control.current?.downloadVersion(target)} /> : null
  if (fatal && needsEdit && app) return <FileNeedsEdit label={app.label} />
  if (fatal) return <p role="alert" className="p-4 text-sm text-muted-foreground">{fatal}</p>
  return <div className="flex min-h-[520px] flex-1 flex-col overflow-hidden" data-testid="file-craft-editor" data-version={version} data-shown-version={shownVersion}>
    {handover && <div role="status" aria-live="polite" data-testid="craft-agent-handover" className="flex flex-wrap items-center gap-2 border-b px-3 py-2 text-sm">
      <span className="font-medium">{FILE_HANDOVER.wants(handover.name)}</span>
      <span className="text-muted-foreground">{handover.waiting ? FILE_HANDOVER.waiting : FILE_HANDOVER.detail}</span>
      <span className="ml-auto flex gap-2">
        <Button size="sm" disabled={handover.waiting} onClick={() => control.current?.handOver()}>{FILE_HANDOVER.handOver}</Button>
        <Button size="sm" variant="outline" onClick={() => control.current?.keepEditing()}>{FILE_HANDOVER.keepEditing}</Button>
      </span>
    </div>}
    {phase === "connecting" && slow && <div role="status" aria-live="polite" data-testid="file-craft-slow" className="relative z-20 bg-background flex flex-wrap items-center gap-2 border-b px-3 py-1.5 text-sm text-muted-foreground">
      <span>{slow === "slow" ? `Downloading ${app?.label}. This is needed only the first time.` : `${app?.label} is still loading. Check your connection, or try again.`}</span>
      {slow === "stuck" && <Button size="sm" variant="outline" className="ml-auto" onClick={() => window.location.reload()}>Reload</Button>}
    </div>}
    {transferNote && !cut && <div role="status" className="flex items-center justify-between border-b px-3 py-1.5 text-sm">
      <span>{transferNote}</span>
      <Button size="sm" variant="ghost" onClick={() => setTransferNote(undefined)}>Dismiss</Button>
    </div>}
    {canEdit && agentNote && !handover && <p role="status" aria-live="polite" data-testid="craft-agent-version-note" className="border-b px-3 py-1.5 text-sm text-muted-foreground">{agentNote}</p>}
    <CraftStatusBar tone={statusTone(phase, holder)} text={openingShown && phase === "connecting" ? "" : cut ? checkingAccess ? accessCheckText(ended) : connectionEndedText(ended, unsavedFile !== undefined, error) : checkingAccess ? "Checking your access…" : checking && phase === "saving" ? "Checking the save…" : statusText(phase, holder, error, dirty)} actions={actions} busy={phase === "saving"} statusRole
      className={phase === "failed" ? "[&_[data-slot=craft-status-text]]:whitespace-normal" : undefined}
      menu={cut || checkingAccess ? [] : [{ key: "download", label: dirty ? `Download saved version ${version}, without your unsaved changes` : extension ? `Download as .${extension}` : "Download the saved file", onSelect: () => control.current?.download() },
        ...(app?.firstSave && version && version !== "1" ? [{ key: "original", label: "Download the original (version 1)", onSelect: () => control.current?.original() }] : [])]} />
    {history}
    <div ref={stage} data-testid="file-craft-stage" className={presenting ? "fixed inset-0 z-50 flex flex-col bg-black" : "relative flex flex-1 flex-col"}>
      {/* Opacity, not visibility: a hidden frame stops rendering (#5060). */}
      <div ref={host} className={checkingAccess ? "relative flex-1 opacity-0" : "relative flex-1"} inert={checkingAccess} aria-hidden={checkingAccess || undefined} />
      {presenting && <Button size="sm" variant="secondary" className="absolute right-3 top-3 opacity-60 hover:opacity-100 focus-visible:opacity-100" onClick={() => control.current?.endShow()}>End show</Button>}
    </div>
    {/* What the agent does, below the document and never over it. Always there at the same height, so the document does not move. */}
    <div data-testid="agent-line" className="h-7 shrink-0 truncate border-t px-3 text-xs leading-7 text-muted-foreground">
      <AgentActivityLine key={pageId} text={phase !== "connecting" && !presenting && !cut && !checkingAccess && !fatal
        ? canEdit ? agentLabel : drawn && shownVersion ? `Showing version ${shownVersion}` : undefined
        : undefined} />
    </div>
  </div>
}
