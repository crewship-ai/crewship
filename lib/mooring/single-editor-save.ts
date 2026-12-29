import { drawnTimeout } from "./drawn-timeout"
import { randomUUIDv4 } from "../random-id"
import { readMergedSheetSave, sheetRecord, type MergedSheetSave } from "./sheet-realtime"
import { compactNativeJson } from "./native-compact"
import { SaveTraceRun, saveTraceEnabled, traceRequest } from "./save-trace"
import { MAX_NATIVE_BYTES, MAX_WORKBOOK_BYTES, type NativeDraft, type NativeRecoveryEntry, type NativeDraftJournal, type NativeFileFormat, unionTouched, validNativeDraft, validNativeVersion, validWorkbookFormat } from "./native-draft"

/** `attemptId` is a fresh nonce per transmitted save; reconcile sends the same
 * one so the server can retire an attempt that did not commit (#4899). */
export interface NativeSaveRequest extends NativeDraft { workspaceId: string; pageId: string; contentHash: string; attemptId?: string; /** Keep mine: the person's work saved on top of the head without the other change (audit only). */ rebase?: "keep-local"; /** The cells the person changed, from the snapshot it was captured with; unknown for Keep mine; absent: the server takes it as unknown. Never kept in the journal. */ touched?: string[] | "unknown" }
export interface NativeSaveReceipt extends Omit<NativeSaveRequest, "bytes" | "attemptId"> {
  version: string
  durability: "node"
  issuedBy: "crewship"
  phase: "committed"
  candidateHash: string
  /** No new version: `version` is `baseVersion`, which already holds this capture (#5075). */
  unchanged?: true
}
/** `absent` (reconcile only): the server retired the attempt; it did not commit and never will. */
/** `attempt_limit` (reconcile only): not stored so far, and the server can retire no more attempts, so it may still be. */
/** `unsupported`: the server refused the file itself (not a workbook, encrypted, another format). */
/** moved: refused because the Sheet has a newer version (409 code "moved"); answered by a rebase.
 *  fidelity_loss: the file would lose or change macros, signatures or customXml (422); nothing was stored. */
/** preparing: the server's engine is still being prepared after a start or an install; nothing was
 *  judged or stored. Not a refusal: the same save is sent again after `retryAfterMs`. */
export type NativeSaveFailure = "conflict" | "moved" | "fidelity_loss" | "storage_headroom" | "quota" | "too_large" | "write_revoked" | "read_revoked" | "absent" | "unsupported" | "too_many_ranges" | "busy" | "preparing" | "attempt_limit"
/** Documents above this are exported rarely: 3 s of quiet before an autosave. */
const LARGE_DOCUMENT_BYTES = 8 << 20
const LARGE_DOCUMENT_IDLE_MS = 3000
/** A full quota and a body the server refuses as too large both refuse one save; neither is a fence for a press. */
// Refusals of the file itself: autosave does not send it again; the person's own save asks the server again (the draft keeps the work meanwhile).
const recoverableSaveRefusal = (reason: string | undefined) => reason === "server_timeout" || reason === "storage_headroom" || reason === "quota" || reason === "too_large" || reason === "unsupported" || reason === "fidelity_loss" || reason === "busy"
/** The server said that nothing was stored, for a reason that passes by itself: only these are tried again without the
 * person. Not a list of what a press may send again (`recoverableSaveRefusal`), which is longer. */
const passingRefusal = (reason: string | undefined) => reason === "server_timeout" || reason === "busy" || reason === "storage_headroom"
/** Waits before such a save is tried again, from the end of the try before; the last one repeats. */
export const SAVE_RETRY_MS = [5_000, 15_000, 30_000, 60_000]
/** A server without room, and a large document, always wait this long: nothing but the person shortens it. */
export const SLOW_SAVE_RETRY_MS = 60_000
/** Each try comes up to this much later, so that many windows do not ask a server at once. */
export const SAVE_RETRY_SPREAD_MS = 2_000
/** A due try waits this long at most for a pause in the typing. */
const SAVE_RETRY_TYPING_MS = 30_000
/** Quiet before an autosave: a native document at most 5 s; a workbook Sheet, whose every save is a whole file, up to 30 s. */
const MAX_IDLE_MS = 5000, MAX_WORKBOOK_IDLE_MS = 30_000
/** A part of the workbook a refused save (fidelity_loss) would lose or change, as the server names it. */
export interface NativeRefusedPart { code: string; count: number; part?: string; element?: string; check?: string }
export class NativeSaveError extends Error {
  /** `parts`: with fidelity_loss, what the server said the save would lose or change. */
  /** `retryAfterMs`: with preparing, how long the server asked to wait (Retry-After). */
  constructor(readonly reason: NativeSaveFailure, readonly parts?: NativeRefusedPart[], readonly retryAfterMs?: number) { super(reason) }
}
/** After an edit that cannot be saved soon (offline, a save still on its way, a refused save), the
 * draft is written to this browser this long after the last change, not only when a save is tried. */
export const LOCAL_CAPTURE_MS = 1000
/** With a healthy server the draft is copied to this browser as well, as often as the document is cheap to
 * export: the editor stands still meanwhile. An export up to QUICK_EXPORT_MS is copied LOCAL_CAPTURE_MS after
 * the last change, one up to SLOW_EXPORT_MS later. A slower one waits for the save, up to its limit below. */
const QUICK_EXPORT_MS = 150, SLOW_EXPORT_MS = 1000
export const SLOWER_CAPTURE_MS = 3000
/** Somebody who types without a pause gets a copy this long after the first change that has none. */
export const MAX_UNCOPIED_MS = 5000, SLOWER_MAX_UNCOPIED_MS = 10_000
/** The save of a slow export waits for a pause that may never come. Its limit grows with the export, so copying
 * takes at most one twentieth of the time somebody types. */
export const SLOW_MAX_UNCOPIED_MS = 30_000
const SLOW_EXPORT_SHARE = 20
/** A small Word document typed in without a pause: its first copy is due this long after the first change that has none.
 * The next ones aim at the same twentieth of the time. These copies only add to those due by the limits above and never
 * put one of them off, however slow the export. This is when a copy starts: the export and the write to this browser
 * come on top. */
export const WORD_COPY_MS = 1000
/** An editor that gives out copies beside its saves: the first change is copied after this, and a small workbook
 * again while typing goes on, as long as exporting takes no more than one part in COPY_SHARE of the time. */
export const COPY_MS = 250
const COPY_SHARE = 6
/** Until an export was timed, the size of the opened document says how often. */
const QUICK_DOCUMENT_BYTES = 1 << 20
/** An agent's version waits this long for a copy being made, then goes first: a large workbook may take minutes to export. */
export const COPY_WAIT_MS = 3000
export interface NativeSaveState {
  /** `revoked` is terminal: read access was removed and a journal purge was requested (best effort, not awaited). */
  phase: "idle" | "dirty" | "saving" | "saved" | "draft" | "uncertain" | "read-only" | "stopped" | "revoked"
  dirty: boolean
  reason?: string
  /** With reason fidelity_loss: what the server said the save would lose or change. */
  parts?: NativeRefusedPart[]
  /** The server did not store the last save, for this reason, and the work is still not saved. It stays through the
   * tries that follow, whatever `phase` says about them, so that what the person reads stands still. */
  standing?: string
  /** With `standing`: it is tried again without the person. */
  retrying?: true
  /** The outcome of a save is unknown, and the server refused, for good, to take the same save again. It is not sent
   * again without the person. Until the outcome is known, also while a press is on its way. */
  refused?: { reason: string; parts?: NativeRefusedPart[] }
}
export interface SingleEditorSaveOptions {
  workspaceId: string
  pageId: string
  applicationId: string
  enginePin: string
  baseVersion: string
  /** The bytes the server confirmed as `baseVersion`, exactly as loaded. Seeds
   * the unchanged-content baseline for a freshly opened editor. Never a local
   * draft. Word's per-RPC nativeState is unknown at load, so it is not compared.
   * `mountedState` is the engine's nativeState right after it was bootstrapped
   * from exactly these bytes. An export captured before the first edit whose
   * nativeState still equals it is the engine's rendition of this version
   * (Word normalizes it) and is never saved as a new version, so accepting a
   * proposal or handing the editor over stays on `baseVersion` (#4699). The
   * engine's own revision is compared, so a `changed` event that arrives late
   * cannot hide an edit. Without it a differing export is saved, as for a
   * restored draft; an engine without nativeState (Sheet) is unaffected. */
  loaded?: { bytes: Uint8Array; mountedState?: string }
  generation: string
  sessionId: string
  journal: NativeDraftJournal
  engine: {
    /** `format`: a workbook editor names the file it wrote (an xlsx stays an xlsx unless it holds macros). */
    snapshot(signal: AbortSignal, requestId?: string): Promise<{ bytes: Uint8Array; editorRevision: string; nativeState?: string; revision?: string; captureId?: string; format?: NativeFileFormat; /** The cells the person changed since the saved version, or unknown. */ touched?: string[] | "unknown" }>
    /** The editor gives out copies between saves: at once, also while a save waits for typed input. */
    copies?(): boolean
    copy?(signal: AbortSignal): Promise<{ bytes: Uint8Array; editorRevision: string; revision?: string; format?: NativeFileFormat; touched?: string[] | "unknown"; complete: boolean }>
    /** Required for a native document; a workbook Sheet's file is checked by the server. */
    validate?(draft: NativeDraft, signal: AbortSignal): Promise<void>
  }
  transport: {
    /** `progress`, when the transport can report it: bytes of the request body sent so far and in all.
     * A save whose bytes keep moving is given more time; once sent, the server is given time for its size. */
    save(request: NativeSaveRequest, signal: AbortSignal, progress?: SaveProgress): Promise<unknown>
    reconcile?(request: NativeSaveRequest, signal: AbortSignal): Promise<unknown>
  }
  onState(state: NativeSaveState): void
  adoptMerged?(save: MergedSheetSave, captureId: string): Promise<{ nativeState: string; dirty: boolean }>
  onConflict?(recovery: NativeRecoveryEntry): void
  onReceipt?(receipt: NativeSaveReceipt, captureId?: string): void | Promise<unknown>
  /** The server stored this capture; `replaced`: the ranges where another change was kept instead. Reporting only: it cannot change or delay the save. */
  onStored?(draft: NativeDraft, replaced: MergedSheetSave["overlap"]): void
  onTransportSettled?(): void
  onRetiredTicket?(requestId: string): void
  onDiscardCapture?(captureId: string): void
  idleMs?: number
  /** {@link LOCAL_CAPTURE_MS} unless set. */
  localCaptureMs?: number
  /** A workbook Sheet opened on a kept draft: the cells that draft changed since `base` (D11). The
   * editor starts with nothing changed, so every save until the first receipt names these as well. */
  carried?: { touched: string[] | "unknown"; base: string }
  /** Whether every edit so far is in this browser's draft journal (or saved): only then is the work kept
   * here when the page closes. Called when that changes. */
  onKept?(kept: boolean): void
  /** Unsaved work this browser refused to keep, for want of room or otherwise; undefined once it keeps it or it
   * is saved. Called when that changes, so not with every edit in between. */
  onCopyRefused?(why: "full" | "failed" | undefined): void
  /** A workbook Sheet (the file is the document): its format as opened. */
  format?: NativeFileFormat
  /** Local steps (draft journal, write retirement) and each status poll of an unconfirmed save. */
  timeoutMs?: number
  /** Whether the browser draws the editor now: only then can it answer the final capture. */
  drawn?(): boolean
  /** The deadline of one save request. Unset: `timeoutMs` when that is set, a realtime save's 60 s, or
   * {@link publicationDeadlineMs} of the document's size. */
  publicationTimeoutMs?: number
  /** Waits before asking the server about an unconfirmed save; the last one repeats. */
  reconcileBackoffMs?: number[]
  /** Waits while the server prepares its engine (tests shorten them); the server's Retry-After still applies. */
  enginePreparingBackoffMs?: number[]
}
/** Upload progress of one save request: body bytes sent so far, and the body's size. */
export type SaveProgress = (sent: number, total: number) => void
/** When a copy was asked for from the editor, and what had been reported by then. `said`: its editor answered that it lacks no typed input. */
interface Capture { at: number; edits: number; inputs: number; rebases: number; writable: boolean; held: boolean; said: boolean; /** The same at its answer. */ after?: { edits: number; typed: number } }
interface Prepared { /** Sent by the timer of a passing refusal: one request, whatever comes of it. */ automatic?: boolean; from?: Capture; /** Browser storage had no room for this capture: it is sent from memory. */ unkept?: boolean; longBudget?: boolean; slowRetry?: boolean; timedOut?: boolean; draft: NativeSaveRequest; epoch: number; sequence: number; nativeState?: string; captureId?: string; requestId?: string; /** rebaseBase calls seen when the snapshot was asked for. */ rebases?: number; /** Phase timings, only while save tracing is turned on. */ trace?: SaveTraceRun }

const REALTIME_PUBLICATION_TIMEOUT_MS = 60_000
const MIN_PUBLICATION_TIMEOUT_MS = 15_000
const MAX_PUBLICATION_TIMEOUT_MS = 60_000
const RETRY_SERVER_MS = 60_000
/** The slowest upload a single-editor save is given time for: 256 KB per second. */
const PUBLICATION_BYTES_PER_SECOND = 256 * 1024

/** The server's own work on a saved document: 5 µs per byte (measured 1.1–1.4 µs, up to ~4 s for a 2.7 MB sheet). */
const SERVER_MICROSECONDS_PER_BYTE = 5
const serverWorkMs = (bytes: number) => Number.isFinite(bytes) && bytes > 0 ? Math.ceil(bytes * SERVER_MICROSECONDS_PER_BYTE / 1000) : 0
/** How long one single-editor save request may take when the transport reports no progress: the upload at
 * 256 KB/s plus the server's work for that size, at least 15 s, never more than 60 s. A large workbook stays
 * a single-editor save; it is only given time. */
export function publicationDeadlineMs(bytes: number): number {
  const upload = Number.isFinite(bytes) && bytes > 0 ? Math.ceil(bytes / PUBLICATION_BYTES_PER_SECOND * 1000) : 0
  return Math.min(MAX_PUBLICATION_TIMEOUT_MS, Math.max(MIN_PUBLICATION_TIMEOUT_MS, upload + serverWorkMs(bytes)))
}
/** With upload progress: how long a save may go without another body byte sent. */
export const UPLOAD_STALL_MS = 15_000
/** With upload progress: the server's time once the whole body is sent, 15 s plus its work for the document's size. */
export function serverDeadlineMs(bytes: number): number { return MIN_PUBLICATION_TIMEOUT_MS + serverWorkMs(bytes) }
/** With upload progress: moving bytes extend a save, never past this. */
export const MAX_PROGRESS_DEADLINE_MS = 10 * 60_000
const MAX_WORKBOOK_TRANSFER_MS = 15 * 60_000
const WORKBOOK_STALL_MS = 2 * 60_000
/** Browser storage refused the draft and its work is still not saved: tried again after these waits, the last
 * one repeating, until it takes the draft or the server has the work. Each try exports the document. */
export const STORAGE_RETRY_MS = [15_000, 30_000, 60_000]
/** The browser answered that it has no room: this draft is not written, also not later. */
const noRoom = (error: unknown) => error instanceof Error && error.name === "QuotaExceededError"
const WORKER_BUSY_BACKOFF_MS = [250, 500, 1_000, 2_000, 2_000, 2_000, 2_000, 2_000]
const RECONCILE_BACKOFF_MS = [2_000, 10_000, 30_000, 60_000]
/** The same attempt goes again no sooner than this after its last request ended, when something else than the wait
 * above asks for it (the network is back); a document over 8 MiB, a whole transfer each time, always waits a minute. */
const RESEND_SOON_MS = 5_000, RESEND_LARGE_MS = 60_000
/** Waits while the server prepares its engine: at least its Retry-After, growing to a minute, never a storm. */
const ENGINE_PREPARING_BACKOFF_MS = [15_000, 15_000, 30_000, 60_000]
const MAX_ENGINE_PREPARING_WAIT_MS = 60_000
export const enginePreparingDelay = (attempt: number, retryAfterMs?: number, backoff = ENGINE_PREPARING_BACKOFF_MS) =>
  Math.min(MAX_ENGINE_PREPARING_WAIT_MS, Math.max(retryAfterMs ?? 0, backoff[Math.min(attempt, backoff.length - 1)]))

/** One immutable editor/lease lifecycle. A new generation needs a new editor
 * loaded from its confirmed version, never an automatic replay of recovery. */
export function createSingleEditorSave(options: SingleEditorSaveOptions) {
  options = { ...options }
  if (![options.workspaceId, options.pageId].every(value => typeof value === "string" && value.length > 0 && value.length <= 256 && !value.includes("\0")) || !validNativeDraft({ ...options, editorRevision: "initial", bytes: new Uint8Array() })) throw new Error("invalid_native_session")
  const workbook = options.format !== undefined
  const word = options.applicationId === "wordcraft"
  if (workbook ? options.applicationId !== "gridcraft" || !validWorkbookFormat(options.format) : typeof options.engine.validate !== "function") throw new Error("invalid_native_session")
  const idleMs = options.idleMs ?? 300, timeoutMs = options.timeoutMs ?? 10_000
  // A realtime save can import several workbooks to prove and apply a merge, and a large single-editor
  // document takes time to upload. Give the publication that time while keeping local journal and
  // status-poll deadlines short.
  const publicationTimeoutMs = (bytes: number) => options.publicationTimeoutMs ?? options.timeoutMs ?? (options.adoptMerged ? REALTIME_PUBLICATION_TIMEOUT_MS : publicationDeadlineMs(bytes))
  if (!Number.isFinite(idleMs) || idleMs < 1 || idleMs > (workbook ? MAX_WORKBOOK_IDLE_MS : MAX_IDLE_MS) || !Number.isFinite(timeoutMs) || timeoutMs < 1 || timeoutMs > 60_000) throw new Error("invalid_save_deadline")
  if (options.publicationTimeoutMs !== undefined && (!Number.isFinite(options.publicationTimeoutMs) || options.publicationTimeoutMs < 1 || options.publicationTimeoutMs > MAX_PUBLICATION_TIMEOUT_MS)) throw new Error("invalid_save_deadline")
  let active = true, writable = true, dirty = false, edits = 0, baseVersion = options.baseVersion
  // What a restored draft changed before this editor opened it; gone with the first receipt.
  let carried = workbook && options.carried && validNativeVersion(options.carried.base) && BigInt(options.carried.base) <= BigInt(options.baseVersion) ? { ...options.carried } : undefined
  // The browser says it is offline: no save can go out, so the draft is kept at once.
  let offline = false, localTimer: ReturnType<typeof setTimeout> | undefined, slowTimer: ReturnType<typeof setTimeout> | undefined, keptReported: boolean | undefined
  // What the last fidelity refusal named.
  let refusedParts: NativeRefusedPart[] | undefined
  // While access is being confirmed, input cannot be seen by whoever types it, so it
  // is not work to keep yet. A hold asks for one capture of what came before, sends
  // nothing, and a snapshot reaches the row only if it is proven older than held input.
  let held = false, heldAt = 0, preReturn: Promise<unknown> = Promise.resolve()
  // The engine's own order, as arrival does not show it: a Word answer overtakes nothing,
  // a Sheet export is answered before its change notice and can raise the revision itself.
  let lastRevision: string | undefined, heldRevision: string | undefined, firstHeldRevision: string | undefined
  // Every edit up to this count is in a durable row, or was clean at a hold.
  let keptEdits = 0
  let retrySlowSave = false, learnedSlowServer = false
  // A passing refusal still stands (see passingRefusal): how often it was met since the last save, when the last try
  // ended, when the next one is due, and since when one is due and waits for a pause in the typing.
  let standing: string | undefined, retries = 0, triedAt = 0, retryAt = 0, dueSince: number | undefined
  let retryTimer: ReturnType<typeof setTimeout> | undefined, editedAt = 0
  // The try of the timer that is under way: from its export to its answer, the question about a lost one included.
  let trying: { done: Promise<void>; sent: boolean } | undefined
  // However often the person presses meanwhile, one save goes on after it.
  let pressed: Promise<void> | undefined
  let blocked: string | undefined, latest: Prepared | undefined, unconfirmed: Prepared | undefined
  let confirmed: { nativeState: string | undefined; contentHash: string; version: string; seeded?: boolean; mountedState?: string } | undefined
  let pending: { attempt: Prepared; abort: AbortController; done: Promise<void>; retryingBusy: boolean; waitingForWorker: boolean } | undefined
  let timer: ReturnType<typeof setTimeout> | undefined
  let reconcileTimer: ReturnType<typeof setTimeout> | undefined, reconcileAsks = 0
  // The unconfirmed attempt the server neither has nor could retire when it was last asked, and when the last save
  // request ended. Only that very attempt may go again: the server stores it once, however often it arrives.
  let resendable: Prepared | undefined, requestEndedAt = 0
  // What the server said to the repeat of that attempt. The request before it may still arrive, so its outcome stays
  // open; but a refusal that does not pass by itself (a full history, a file too large) ends the tries nobody asked for.
  let repeatRefused: { attempt: Prepared; error: NativeSaveError } | undefined
  // The server asked for this much time: no repeat goes by itself before it.
  let resendAfter = 0
  let preparations = Promise.resolve(), draftWrites = Promise.resolve()
  let mergedPublications = Promise.resolve()
  let lastPersistedSequence = 0, manualCount = 0
  // Sequences whose journal write has not settled, including ones past the deadline.
  const unsettledWrites = new Set<number>()
  let preparingCount = 0
  // rebaseBase calls so far: a snapshot asked for before one holds the editor without the other author's change.
  let rebases = 0
  let replaying = false
  // Keep mine: the first save on top of this version says so (X-Craft-Rebase: keep-local).
  let keepLocalFor: string | undefined
  let nextPreparation = 0, lastFailedPreparation = 0, nextAutosave = 0
  let writeRetirement: Promise<boolean> | undefined
  // A validated receipt whose local row retirement failed. It is delivered to
  // the receipt observer (the native ACK) once that row is retired, or
  // superseded by a newer receipt; it is never sent again (#4852).
  let owedReceipt: { receipt: NativeSaveReceipt; captureId?: string; requestId?: string } | undefined
  // After a retired attempt the confirmed baseline is no longer proof of the
  // server head (another holder may have committed meanwhile). Until a new
  // receipt, every capture is sent with the base-version fence (#4900 review).
  let baselineStale = false
  // The server said a save never happened. Until everything is saved, unsaved work keeps being
  // copied to this browser: the next try may be ten seconds away and may be refused as well.
  let notStored = false
  // The editor moved on to a merged version with work still unsaved. A copy made on the version before
  // lacks the other author's change: it does not count as kept until one on the merged version replaces it.
  let copyOutdated = false
  // How long the last finished exports took, oldest first, and what a copy given up since then had taken by that time.
  let exportTimes: number[] = [], givenUpMs = 0
  // No copy of its own accord starts before this: a long export is followed by a moment for the typing it held up.
  // `putOff`: the copy that was due meanwhile starts right after it. It counts for the `uncopiedSince` it names.
  let restUntil = 0, putOff: number | undefined
  // When the first change without a copy was made (or its copy last tried).
  let uncopiedSince = 0
  // When a copy was due by the usual limit at the time a sooner one was made: it stays due then.
  let usualDue: number | undefined
  // The size of the document as last exported: it can grow large after it was opened small, and export quickly once.
  let documentBytes = options.loaded?.bytes.byteLength
  // The last capture handed to the journal, written, refused or still waiting for either, and how many edits it held.
  let capturedRevision: string | undefined, capturedEdits = 0
  let copyRefused: "full" | "failed" | undefined, refusedReported: typeof copyRefused
  // The last row written. A save sent without a copy leaves an older row behind, whose work the server then has too.
  let row: { draft: NativeDraft; sequence: number } | undefined
  let storageTimer: ReturnType<typeof setTimeout> | undefined, storageRetries = 0
  // Typed input the editor has not put into the document yet. It is no edit (it may turn out to change nothing), but
  // until it is in, nothing is saved and nothing may be closed.
  let waiting = false
  const copies = () => options.engine.copy !== undefined && options.engine.copies?.() === true
  // A copy is written without a word on what it holds. It is marked complete only when its editor said that no typed
  // input is missing and nothing at all was reported between asking for it and the end of its write; a key or a change
  // that follows marks it as lacking that. An editor that does not count typed input can never say so.
  let inputs = 0, typed = 0, lastCopy: string | undefined, proofDue = false
  const captureFrom = (at: number): Capture => ({ at, edits, inputs, rebases, writable, held, said: false })
  /** The editor answered: what was typed before this is in the copy, or the editor says that it is not. */
  const answered = (from: Capture, said: boolean) => { from.said = said; from.after = { edits, typed } }
  const stands = (from: Capture) => active && !replaying && !waiting && from.edits === edits && from.inputs === inputs && from.rebases === rebases && from.writable === writable && from.held === held
  function outdated() {
    const copy = lastCopy
    lastCopy = undefined
    if (copy !== undefined) void options.journal.disprove?.(copy).catch(() => { /* Every offer says when it was made. */ })
  }
  function prove(copy: string | void, draft: NativeDraft, from: Capture) {
    lastCopy = typeof copy === "string" ? copy : undefined
    if (lastCopy === undefined || from.rebases !== rebases) return
    if (from.after && (from.after.edits !== edits || from.after.typed !== typed)) outdated()
    if (!from.said || draft.incomplete || !options.journal.prove) return
    if (!stands(from)) { proofDue = true; keepSoon(); return }
    void options.journal.prove(copy as string, () => stands(from)).catch(() => { /* Nobody knows, then. */ })
  }
  let copying: Promise<void> | undefined, dropCopy: (() => void) | undefined, copyAgain = false
  // One automatic retry per failed row retirement (#4852); reset by any
  // retirement that succeeds. A retry that fails again stays visible.
  let retirementRetried = false
  const lifetime = new AbortController()
  let lastState: NativeSaveState = { phase: "idle", dirty: false }
  let emitted: [NativeSaveState["phase"], string?] = ["idle"]
  const stateWaiters = new Set<() => void>()
  const notifyStateWaiters = () => { for (const check of [...stateWaiters]) check() }
  // A big document is exported and compacted in full each time: wait longer after the last edit.
  let largeDocument = false
  const emit = (phase: NativeSaveState["phase"], reason?: string) => {
    if (!active && phase !== "stopped" && phase !== "revoked") return
    if (phase === "saved" && !dirty) { notStored = copyOutdated = false; keptEdits = edits }
    // Anything but unsaved work, or a save of it, has words of its own.
    if (phase !== "dirty" && phase !== "saving" && phase !== "draft") endStanding()
    emitted = [phase, reason]
    if (waiting && (phase === "saved" || phase === "idle")) phase = "dirty"
    lastState = { phase, dirty: dirty || waiting && phase !== "stopped" && phase !== "revoked", ...(reason ? { reason } : {}), ...(reason === "fidelity_loss" && refusedParts ? { parts: refusedParts.map(p => ({ ...p })) } : {}), ...(standing ? { standing, ...(offline ? {} : { retrying: true as const }) } : {}), ...(unconfirmed && repeatRefused?.attempt === unconfirmed ? { refused: { reason: repeatRefused.error.reason, ...(repeatRefused.error.parts ? { parts: repeatRefused.error.parts.map(p => ({ ...p })) } : {}) } } : {}) }
    try { options.onState({ ...lastState }) } catch { /* UI observers cannot alter persistence or privacy fences. */ }
    notifyStateWaiters()
    reportKept()
  }
  // Called only when it changes: every edit is saved, or in a durable row of the journal.
  function reportKept() {
    const kept = !waiting && (!dirty || keptEdits >= edits && !copyOutdated && !row?.draft.incomplete)
    const refused = kept ? undefined : copyRefused
    if (active && refused !== refusedReported) {
      refusedReported = refused
      try { options.onCopyRefused?.(refused) } catch { /* As below. */ }
    }
    if (kept === keptReported || !active) return
    keptReported = kept
    try { options.onKept?.(kept) } catch { /* A display observer cannot change persistence. */ }
  }
  // D12: an edit no save will carry soon (offline, refused, a save still on its way).
  // Only publication waits for the preceding package checkpoint. Keep
  // the original ticket live while later edits get their own local copy.
  // Worker backoff already uses the idle timer for local capture.
  const noSaveSoon = () => offline || notStored || copyOutdated || (options.adoptMerged
    ? !pending?.waitingForWorker && Boolean(pending || unconfirmed || blocked === "merge_adoption" || blocked === "head_range_conflict")
    : Boolean(pending || unconfirmed || blocked && blocked !== "storage"))
  const needsCopy = () => active && writable && !held && !replaying && dirty && (keptEdits < edits || copyOutdated || !waiting && (row?.draft.incomplete === true || proofDue && copies()))
  function exportTook(ms: number) {
    exportTimes = [...exportTimes, ms].slice(word ? -3 : -1)
    givenUpMs = 0
    if (word && ms > SLOW_EXPORT_MS) restUntil = Date.now() + COPY_MS
  }
  /** What an export takes, for the pace of the copies. A Sheet goes by its last one. A busy computer can make a single
   * export of a Word document take many times as long as the ones around it, so Word goes by the median of the last
   * three (the shorter of two). `doubt`: a slow one is among them and proves no slow document yet. That is no reason
   * to hurry either: until it is out of the three, the copies keep a middle pace. */
  function exportCost(): { ms?: number; doubt?: true } {
    if (!exportTimes.length) return givenUpMs ? { ms: givenUpMs } : {}
    const sorted = [...exportTimes].sort((a, b) => a - b), usual = sorted[(sorted.length - 1) >> 1]!
    if (word && givenUpMs <= SLOW_EXPORT_MS && sorted.at(-1)! > SLOW_EXPORT_MS) {
      if (usual <= SLOW_EXPORT_MS) return { ms: Math.max(usual, givenUpMs), doubt: true }
      // The only one so far. A small document opened on a busy computer is measured again soon.
      if (exportTimes.length === 1 && smallDocument()) return { ms: SLOW_EXPORT_MS, doubt: true }
    }
    return { ms: Math.max(usual, givenUpMs) }
  }
  const smallDocument = () => documentBytes !== undefined && documentBytes < QUICK_DOCUMENT_BYTES
  function exportPace(): "quick" | "slower" | "slow" {
    const { ms } = exportCost()
    if (ms !== undefined) return ms <= QUICK_EXPORT_MS ? "quick" : ms <= SLOW_EXPORT_MS ? "slower" : "slow"
    const bytes = options.loaded?.bytes.byteLength
    return bytes === undefined ? "slower" : bytes < QUICK_DOCUMENT_BYTES ? "quick" : bytes <= LARGE_DOCUMENT_BYTES ? "slower" : "slow"
  }
  // An edit is written to the journal shortly after it, so a closed, crashed or reloaded page still
  // offers it. Only a capture: nothing is sent from here.
  function keepSoon(delay?: number) {
    const urgent = delay !== undefined
    stopCopyTimers()
    if (!needsCopy()) return
    const pace = exportPace()
    if (pace === "slow" && (copies() || !noSaveSoon())) {
      slowTimer = setTimeout(() => {
        slowTimer = undefined
        if (!needsCopy()) return
        // Saving stopped working, or an export meanwhile took longer than the ones before.
        if (!copies() && noSaveSoon() || uncopiedLeft() > 0) { keepSoon(); return }
        copyDue(false)
        copyAside()
      }, uncopiedLeft())
      return
    }
    let early = false
    if (delay === undefined) {
      delay = options.localCaptureMs ?? (copies() ? COPY_MS : LOCAL_CAPTURE_MS)
      if ((pace === "slower" || exportCost().doubt) && !noSaveSoon()) delay = Math.max(delay, SLOWER_CAPTURE_MS)
      // Every change puts the copy off, so typing without a pause needs a limit.
      const left = uncopiedLeft()
      early = left < delay
      delay = Math.min(delay, left)
    }
    localTimer = setTimeout(() => {
      localTimer = undefined
      if (!needsCopy()) return
      if ((copies() || !noSaveSoon()) && exportPace() === "slow") { keepSoon(); return }
      // This timer may be older than the long export that ended a moment ago.
      if (!urgent && resting()) { keepSoon(); return }
      copyDue(early)
      if (noSaveSoon() && !copies()) void save(undefined, undefined, false, true).catch(() => {})
      else copyAside(urgent)
    }, delay)
  }
  function resting(): boolean {
    if (Date.now() >= restUntil) return false
    putOff = uncopiedSince
    return true
  }
  function stopCopyTimers() { clearTimeout(localTimer); clearTimeout(slowTimer); localTimer = slowTimer = undefined }
  /** A copy starts, or its try. `early`: because of a limit, not of a pause. */
  function copyDue(early: boolean) {
    const now = Date.now(), usual = usualDue ?? uncopiedSince + usualLimit()
    // One still being made lacks what was typed since: the usual one then follows it at once.
    usualDue = early && (now < usual || copying) ? usual : undefined
    // Counted from this try: storage that refuses is not asked again at every key.
    uncopiedSince = now; putOff = undefined
  }
  function usualLimit(): number {
    const pace = exportPace(), exportMs = exportCost().ms
    return pace === "quick" ? copies() ? Math.max(COPY_MS, (exportMs ?? 0) * COPY_SHARE) : MAX_UNCOPIED_MS : pace === "slower" ? SLOWER_MAX_UNCOPIED_MS : Math.max(SLOW_MAX_UNCOPIED_MS, (exportMs ?? 0) * SLOW_EXPORT_SHARE)
  }
  /** How long the first change without a copy may still wait for one. */
  function uncopiedLeft(): number {
    if (putOff !== undefined && putOff === uncopiedSince) return Math.max(0, restUntil - Date.now())
    const usual = usualLimit(), { ms: exportMs, doubt } = exportCost()
    const smallWord = word && exportPace() !== "slow" && smallDocument()
    const limit = smallWord ? Math.min(usual, Math.max(doubt ? MAX_UNCOPIED_MS : WORD_COPY_MS, (exportMs ?? 0) * SLOW_EXPORT_SHARE)) : usual
    return Math.max(0, Math.max(Math.min(uncopiedSince + limit, usualDue ?? Infinity), restUntil) - Date.now())
  }
  // The copy made while saving works. It leaves the autosave, its timer and the shown state alone; when it
  // fails, the change only does not count as kept, and the save that follows reports what is wrong.
  // `urgent`: it waits for nothing. Any other copy, queued behind a long export, leaves a moment after that one.
  function copyAside(urgent = false) {
    if (copying) { copyAgain = true; return }
    // Numbered when queued, as every capture: the journal keeps the newest. A copy the editor makes beside a save
    // that waits is numbered when it answers, as that save is: the later answer holds more.
    const beside = copies()
    let sequence = beside ? 0 : ++nextPreparation
    let captureId: string | undefined, dropped = false, started: number | undefined, end!: () => void
    const gone = new Promise<void>(resolve => { end = resolve })
    const giveBack = () => { const id = captureId; captureId = undefined; discardCapture(id) }
    async function copy() {
      if (dropped || !needsCopy()) return
      if (!urgent && resting()) { copyAgain = true; return }
      const epoch = edits, rebasesAsked = rebases, asked = started = Date.now(), from = captureFrom(asked)
      // An export the editor refuses in the end took its time as well.
      // Once dropped it was counted already, and later exports were timed since.
      const snapshot: Awaited<ReturnType<typeof options.engine.snapshot>> & { complete?: boolean } = await (beside ? options.engine.copy!(lifetime.signal) : options.engine.snapshot(lifetime.signal)).finally(() => { if (!dropped) exportTook(Date.now() - asked) })
      if (beside) sequence = ++nextPreparation
      answered(from, beside && snapshot.complete === true)
      captureId = snapshot.captureId
      if (dropped) { giveBack(); return }
      documentBytes = snapshot.bytes.byteLength
      // Another author's change is going into the editor, or did meanwhile: what follows it copies again.
      if (!active || !writable || replaying || rebasesAsked !== rebases || !beforeHeldInput(snapshot.revision)) return
      const holds = heldInput() && hasWorkBeforeHold(snapshot.revision) ? heldAt : epoch
      const bytes = await exportedBytes(snapshot.bytes)
      if (!active || dropped || replaying || rebasesAsked !== rebases || bytes.byteLength > (workbook ? MAX_WORKBOOK_BYTES : MAX_NATIVE_BYTES)) return
      const draft: NativeDraft = { ...draftOf(snapshot, bytes), ...(snapshot.complete === false ? { incomplete: true as const } : {}) }
      if (!validNativeDraft(draft)) return
      captured(draft, holds)
      await persistDraft(draft, sequence, from)
      if (dropped) return
      durable(draft, holds, rebasesAsked, asked)
      // There is space again: the save that waits for it need not wait for its next try.
      if (storageTimer !== undefined && timer === undefined) scheduleIfNeeded()
    }
    // The export itself is not cancelled: the editor answers it later, and that answer is only given back.
    dropCopy = () => {
      dropped = true
      if (started !== undefined) givenUpMs = Math.max(givenUpMs, Date.now() - started)
      giveBack(); end()
    }
    const made = () => Promise.race([copy().catch(reportKept), gone])
    const making = (beside ? made() : preparations.then(made)).finally(() => {
      copying = dropCopy = undefined
      giveBack()
      if (copyAgain) { copyAgain = false; keepSoon() }
    })
    copying = making
    if (!beside) preparations = making
  }
  // A Sheet's engine export is indented JSON (80 MB for a large workbook); the compact form
  // is what is hashed, validated, kept as a draft and sent, so both sides hash the same bytes.
  // A workbook file is kept exactly as the editor wrote it.
  async function exportedBytes(bytes: Uint8Array): Promise<Uint8Array> {
    return !workbook && options.applicationId === "gridcraft" && bytes.byteLength > (1 << 20) ? await compactNativeJson(bytes, lifetime.signal) : bytes.slice()
  }
  function draftOf(snapshot: Awaited<ReturnType<SingleEditorSaveOptions["engine"]["snapshot"]>>, bytes: Uint8Array): NativeDraft {
    // The cells the person changed: the editor's own list since its checkpoint and, for a restored
    // draft, what that draft changed before (counted from its own version when that is older).
    const touched = carried ? unionTouched(carried.touched, snapshot.touched ?? "unknown") : snapshot.touched
    const touchedBase = carried && touched !== undefined && BigInt(carried.base) < BigInt(baseVersion) ? carried.base : undefined
    return { applicationId: options.applicationId, enginePin: options.enginePin, sessionId: options.sessionId, generation: options.generation, baseVersion, editorRevision: snapshot.editorRevision, bytes, ...(workbook ? { format: snapshot.format ?? options.format, ...(touched !== undefined ? { touched } : {}), ...(touchedBase ? { touchedBase } : {}) } : {}) }
  }
  // `draft`, asked for at `started` with the first `proven` edits in it, is in a row of the journal.
  function durable(draft: NativeDraft, proven: number, rebasesAsked: number, started: number) {
    // A write begun before the editor moved to another version proves nothing about that one.
    if (rebasesAsked === rebases) {
      // GridCraft named this very revision once more meanwhile: it is no newer change.
      if (workbook && !held && lastRevision === draft.editorRevision) proven = edits
      keptEdits = Math.max(keptEdits, proven); copyOutdated = false
      if (keptEdits < edits) uncopiedSince = started
    }
    reportKept()
  }
  // `draft` is about to be written. Named once more by GridCraft, before or after the browser took or refused it,
  // its revision is no newer change.
  function captured(draft: NativeDraft, proven: number) {
    if (workbook && !held && lastRevision === draft.editorRevision) proven = edits
    capturedEdits = Math.max(capturedEdits, proven); capturedRevision = draft.editorRevision
  }
  // Set once read access is gone; every later refusal names it (#4721).
  let readRevoked = false
  const stop = (phase: "stopped" | "revoked" = "stopped") => {
    if (!active) return
    active = false; stopAutosave(); endStanding(); clearTimeout(reconcileTimer); stopCopyTimers(); clearTimeout(storageTimer); lifetime.abort(); pending?.abort.abort()
    latest = undefined; unconfirmed = undefined; confirmed = undefined; owedReceipt = undefined
    if (phase === "revoked") emit("revoked", "read_revoked"); else emit("stopped")
  }
  const retired = () => readRevoked ? new NativeSaveError("read_revoked") : new Error("native_session_retired")
  const unregister = options.journal.onRetire(() => stop())
  // Seed the baseline from the confirmed server bytes (same SHA-256 as a save).
  // A later receipt replaces it; a normalized or restored-draft capture hashes
  // differently, so it simply never matches and is saved.
  const seedVersion = options.baseVersion
  const seeding: Promise<void> = options.loaded
    ? crypto.subtle.digest("SHA-256", options.loaded.bytes as BufferSource).then(digest => {
      if (active && !confirmed && !baselineStale) confirmed = { nativeState: undefined, seeded: true, mountedState: options.loaded?.mountedState, version: seedVersion, contentHash: `sha256:${Array.from(new Uint8Array(digest), byte => byte.toString(16).padStart(2, "0")).join("")}` }
    }, () => {})
    : Promise.resolve()
  emit("idle")
  const heldInput = () => held && edits > heldAt
  const sheetOrder = (revision: string) => BigInt(revision.slice(revision.lastIndexOf(":") + 1))
  // Holds everything before this hold, not merely nothing of what came during it.
  const hasWorkBeforeHold = (revision: string | undefined) => revision !== undefined && heldRevision !== undefined && (revision === heldRevision
    || options.applicationId === "gridcraft" && sheetOrder(revision) >= sheetOrder(heldRevision))
  const beforeHeldInput = (revision: string | undefined) => !heldInput() || revision !== undefined && (revision === heldRevision
    || options.applicationId === "gridcraft" && firstHeldRevision !== undefined && sheetOrder(revision) < sheetOrder(firstHeldRevision))
  function stopAutosave() { clearTimeout(timer); timer = undefined }
  function endStanding() { standing = undefined; retries = 0; dueSince = undefined; clearTimeout(retryTimer); retryTimer = undefined }
  /** The server stored nothing for a reason that passes: it is said, and the next try is set. */
  function stand(reason: string) {
    standing = blocked = reason
    triedAt = Date.now()
    dueSince = undefined
    retryAt = triedAt + (slowRetry() ? SLOW_SAVE_RETRY_MS : SAVE_RETRY_MS[Math.min(retries, SAVE_RETRY_MS.length - 1)]!)
    retries++
    emit("draft", reason)
    armRetry(retryAt)
  }
  const slowRetry = () => standing === "storage_headroom" || (documentBytes ?? 0) > LARGE_DOCUMENT_BYTES
  function armRetry(at: number, spread = Math.random() * SAVE_RETRY_SPREAD_MS) {
    clearTimeout(retryTimer)
    retryTimer = active && standing && !offline ? setTimeout(() => { retryTimer = undefined; retryStanding() }, Math.max(0, at - Date.now()) + spread) : undefined
  }
  const inFlight = () => pending
  function retryStanding() {
    // A save on its way, and a question about one, set the next try themselves once they end.
    if (!active || !writable || offline || !standing || blocked !== standing || pending || unconfirmed) return
    if (trying || held || replaying || preparingCount > 0 || manualCount > 0) { armRetry(Date.now() + 1000, 0); return }
    const now = Date.now(), same = latest
    dueSince ??= now
    // Nothing changed since the last export: its bytes go again. Only without a ticket: a Sheet takes a receipt or a
    // merged version only for a file it still keeps, and that one was dropped with the refused save.
    const again = same && same.captureId === undefined && !waiting && !newerThan(same) && (same.rebases ?? 0) === rebases && same.draft.baseVersion === baseVersion
      && !(confirmed && confirmed.contentHash === same.draft.contentHash) ? { ...same, requestId: undefined, automatic: true } : undefined
    if (!again) {
      // The browser gives a frame that is not drawn no time to export.
      if (options.drawn && !options.drawn()) { armRetry(now + 1000, 0); return }
      const pause = editedAt + (largeDocument ? Math.max(idleMs, LARGE_DOCUMENT_IDLE_MS) : idleMs), latestAt = dueSince + SAVE_RETRY_TYPING_MS
      if (Math.min(pause, latestAt) > now) { armRetry(Math.min(pause, latestAt), 0); return }
    }
    dueSince = undefined
    const before = triedAt
    let sending: Promise<void>
    const own = trying = { done: Promise.resolve(), sent: false }
    if (again) {
      if (blocked === "server_timeout") retrySlowSave = true
      blocked = undefined
      sending = transmit(again, false)
    } else sending = save(undefined, undefined, false, false, undefined, true)
    own.done = (async () => {
      await sending.catch(() => {})
      for (let next = inFlight(); next?.attempt.automatic; next = inFlight()) await next.done
      if (trying === own) trying = undefined
      // Nothing was sent (the export failed, another fence came first): the next try is still owed.
      if (standing && blocked === standing && triedAt === before && retryTimer === undefined && !pending && !unconfirmed) armRetry(Date.now() + SAVE_RETRY_MS[Math.min(retries, SAVE_RETRY_MS.length - 1)]!)
    })()
  }
  function schedule() {
    stopAutosave()
    const token = ++nextAutosave
    if (active && !held && !replaying) {
      timer = setTimeout(() => {
        timer = undefined
        if (token === nextAutosave) void save(undefined, token, false, Boolean(pending?.retryingBusy))
      }, largeDocument ? Math.max(idleMs, LARGE_DOCUMENT_IDLE_MS) : idleMs)
    }
  }
  // What could not be sent either (a refusal, a conflict, a lost answer) still wants its copy, and space
  // can come back with nobody typing. An edit's own autosave comes first and starts this wait anew.
  function retryStorage() {
    clearTimeout(storageTimer)
    if (!active || !writable) return
    storageTimer = setTimeout(() => {
      storageTimer = undefined
      if (!active || !writable || !dirty) return
      // Each of these goes on by itself once it ends, and may not have needed this try.
      if (held || replaying || timer !== undefined || preparingCount > 0) { retryStorage(); return }
      storageRetries++
      void save(undefined, ++nextAutosave).catch(() => {})
    }, STORAGE_RETRY_MS[Math.min(storageRetries, STORAGE_RETRY_MS.length - 1)])
  }
  // A local storage fence is retried: the next capture either persists (which
  // lifts it) or fails visibly again. Server and authority fences never are.
  function scheduleIfNeeded() {
    if (active && writable && dirty && (!blocked || blocked === "storage") && !unconfirmed && !pending && preparingCount === 0 && manualCount === 0) schedule()
  }
  // Only a save may answer `unchanged`: reconcile proves the exact successor.
  function validReceipt(raw: unknown, attempt: Prepared, unchangedAllowed = false): raw is NativeSaveReceipt {
    if (!raw || typeof raw !== "object") return false
    const r = raw as Record<string, unknown>, d = attempt.draft
    const unchanged = unchangedAllowed && r.unchanged === true
    if ("unchanged" in r && !unchanged) return false
    return validNativeVersion(r.version) && BigInt(r.version) === BigInt(d.baseVersion) + (unchanged ? 0n : 1n)
      && r.durability === "node" && r.issuedBy === "crewship" && r.phase === "committed" && r.candidateHash === d.contentHash
      && r.workspaceId === d.workspaceId && r.pageId === d.pageId && r.applicationId === d.applicationId && r.enginePin === d.enginePin && r.baseVersion === d.baseVersion
      && r.sessionId === d.sessionId && r.generation === d.generation && r.editorRevision === d.editorRevision && r.contentHash === d.contentHash
  }
  async function settle(raw: unknown, attempt: Prepared, unchangedAllowed: boolean) {
    if (!active || !writable) return
    if (options.adoptMerged && sheetRecord(raw) && raw.kind === "merged") {
      const merged = await readMergedSheetSave(raw, attempt.draft)
      if (!active || !writable) return
      if (!merged || !attempt.captureId) {
        unconfirmed = attempt
        emit("uncertain", "invalid_receipt")
        return
      }
      // No exact-byte ACK for the submitted export. Move the editor's own
      // saved checkpoint and preserve commands entered after that export.
      const epoch = edits
      try {
        if (merged.overlap.length > 0) {
          const archive = options.journal.archiveConflict
          if (!archive) throw new Error("native_conflict_storage_unavailable")
          const recovery = await journalStep(() => archive(attempt.draft, merged.overlap, attempt.from?.at))
          if (!active || !writable) return
          try { options.onConflict?.(recovery) } catch { /* The protected copy already exists. */ }
        }
        const adopted = await options.adoptMerged(merged, attempt.captureId)
        if (!active || !writable) return
        endStanding()
        baseVersion = merged.receipt.version
        carried = undefined
        stored(attempt, merged.overlap)
        keepLocalFor = undefined
        unconfirmed = undefined; reconcileAsks = 0
        confirmed = { nativeState: adopted.nativeState, contentHash: merged.contentHash, version: baseVersion }
        latest = undefined
        baselineStale = false
        rebases++
        if (adopted.dirty || edits !== epoch) { copyOutdated = true; keepSoon(0) }
        // Retirement is scoped to the old submitted row; never erase a newer draft.
        await retireRow(attempt)
        if (!active || !writable) return
        owedReceipt = undefined
        retirementRetried = false
        dirty = adopted.dirty || edits !== epoch
        emit(dirty ? "dirty" : "saved")
      } catch (error) {
        if (!active || !writable) return
        // The server committed. Keep the draft and stop automatic publication
        // when the editor or local journal cannot confirm the new checkpoint.
        unconfirmed = undefined
        const code = error instanceof Error ? error.message : undefined
        const headConflict = code === "head_range_conflict"
        endStanding()
        blocked = headConflict ? "head_range_conflict" : "merge_adoption"
        dirty = true
        emit("draft", blocked)
        // The conflict can be a cell typed after the submitted capture. The
        // rejected RPC leaves it in the editor, so protect its current bytes.
        if (headConflict || code === "stale_base" || code === "too_large") {
          const reason = blocked
          await save(undefined, undefined, false, true).catch(() => {})
          if (active && writable && blocked === reason) emit("draft", reason)
        }
      }
      return
    }
    const receipt: unknown = raw && typeof raw === "object" ? { ...raw } : raw
    if (!validReceipt(receipt, attempt, unchangedAllowed)) { unconfirmed = attempt; emit("uncertain", "invalid_receipt"); return }
    if (!active || !writable) return
    endStanding()
    baseVersion = receipt.version
    // The editor's own checkpoint is this capture now: what it names next counts from there.
    carried = undefined
    if (!receipt.unchanged) stored(attempt)
    keepLocalFor = undefined
    unconfirmed = undefined; reconcileAsks = 0
    try { await retireRow(attempt) } catch {
      // The server committed exactly these bytes; only the local recovery row
      // could not be retired (e.g. an IDB deadline that fired late after a
      // main-thread stall, or a journal that never answered). Keep the row,
      // report it, and record the committed baseline so the retry retires the
      // row instead of sending a duplicate version. The fence lifts on the
      // next durable capture (#4852). The transport's own `finally` schedules
      // that one retry.
      if (!active || !writable) return
      confirmed = { nativeState: attempt.nativeState, contentHash: attempt.draft.contentHash, version: receipt.version }; baselineStale = false
      owedReceipt = { receipt, captureId: attempt.captureId, requestId: attempt.requestId }
      retirementRetried = true
      unretired(attempt); return
    }
    if (!active || !writable) return
    confirmed = { nativeState: attempt.nativeState, contentHash: attempt.draft.contentHash, version: receipt.version }; baselineStale = false
    owedReceipt = undefined; retirementRetried = false
    deliver(receipt, attempt.captureId)
    if (!active || !writable) return
    dirty = newerThan(attempt) || latest?.draft.editorRevision !== attempt.draft.editorRevision
    emit(dirty ? "dirty" : "saved")
  }
  // The request's identity without what only a transmission carries.
  function unsent({ bytes: _bytes, attemptId: _attemptId, ...identity }: NativeSaveRequest) { return identity }
  function attemptNonce(): string {
    return randomUUIDv4()
  }
  function stored(attempt: Prepared, replaced: MergedSheetSave["overlap"] = []) { try { options.onStored?.(attempt.draft, replaced) } catch { /* As with receipts. */ } }
  function deliver(receipt: NativeSaveReceipt, captureId?: string) {
    try {
      const result = captureId === undefined ? options.onReceipt?.(receipt) : options.onReceipt?.(receipt, captureId)
      void Promise.resolve(result).catch(() => {})
    } catch { /* Receipt observers cannot change persistence. */ }
  }
  // A journal step that never answers must not hold the transport (`pending`),
  // a manual ticket, a flush or a write retirement forever (#4852). Past the
  // deadline it counts as failed storage. The step itself keeps running in the
  // journal's own queue: a late persist is not claimed as durable here, and a
  // late confirm only ever retires this mount's row for exactly that draft.
  function journalStep<T>(step: () => Promise<T>): Promise<T> {
    return new Promise<T>((resolve, reject) => {
      const deadline = setTimeout(() => reject(new Error("journal_timeout")), timeoutMs)
      Promise.resolve().then(step).then(resolve, reject).finally(() => clearTimeout(deadline))
    })
  }
  const confirmRow = (draft: NativeDraft) => journalStep(() => options.journal.confirm(draft))
  // The server has this capture. Sent without a copy, it holds what an older row of this editor holds;
  // left there, that row would be offered over the newer saved work. A newer row stays, unless it is the same
  // work: a copy made while the answer was missing.
  async function retireRow(attempt: Prepared) {
    if (!attempt.unkept) { await confirmRow(attempt.draft); if (row?.sequence === attempt.sequence) row = undefined }
    else if (row && (row.sequence <= attempt.sequence || (row.sequence === latest?.sequence && latest.draft.contentHash === attempt.draft.contentHash))) { const { draft } = row; await confirmRow(draft); if (row?.draft === draft) row = undefined }
  }
  // Whether nothing newer than `attempt` was captured or edited since it was prepared.
  const newerThan = (attempt: Prepared) => {
    // GridCraft can report the revision of a just-exported workbook after
    // delivering the file. The same revision is already in the save.
    const editedAfterCapture = edits !== attempt.epoch && (!workbook || lastRevision !== attempt.draft.editorRevision)
    return preparingCount > 0 || lastFailedPreparation > (latest?.sequence ?? 0) || editedAfterCapture || latest?.draft.contentHash !== attempt.draft.contentHash
  }
  // The server holds these bytes but their local recovery row could not be
  // retired. Say so instead of "unsaved" when nothing newer exists; newer
  // edits keep the plain storage reason. Either way the editor stays dirty
  // (leave guard, no native ACK yet) and one retry retires the row (#4870).
  function unretired(attempt: Prepared) {
    blocked = "storage"
    emit("draft", newerThan(attempt) ? "storage" : "unretired")
  }
  // `documentBytes`: a save whose transport reports upload progress. The deadline is then no guess:
  // it follows the bytes (UPLOAD_STALL_MS without one more byte sent ends it) and, once the body is
  // sent, gives the server time for the document's size. Without progress it stays `deadlineMs`.
  async function bounded(callback: (signal: AbortSignal, progress?: SaveProgress) => Promise<unknown>, abort: AbortController, deadlineMs = timeoutMs, documentBytes?: number, publication?: Prepared): Promise<unknown> {
    let onAbort!: () => void
    const aborted = new Promise<never>((_, reject) => {
      onAbort = () => reject(new Error("save_unconfirmed"))
      abort.signal.addEventListener("abort", onAbort, { once: true })
      if (abort.signal.aborted) onAbort()
    })
    const largeUpload = workbook && documentBytes !== undefined && documentBytes > MAX_NATIVE_BYTES
    const stallMs = largeUpload ? WORKBOOK_STALL_MS : UPLOAD_STALL_MS
    const initialMs = largeUpload && options.timeoutMs === undefined && options.publicationTimeoutMs === undefined ? stallMs : deadlineMs
    // A caller abort or a failed status poll is not a publication timeout.
    const expire = () => {
      if (publication && !abort.signal.aborted) publication.timedOut = true
      abort.abort()
    }
    const serverFloor = publication?.longBudget ? RETRY_SERVER_MS : 0
    let notice: ReturnType<typeof setTimeout> | undefined
    const warnAfter = (usualMs: number) => {
      clearTimeout(notice)
      if (publication && !publication.slowRetry && serverFloor > usualMs) {
        notice = setTimeout(() => {
          if (!abort.signal.aborted && pending?.attempt === publication) emit("saving", "slow_server")
        }, usualMs)
      }
    }
    warnAfter(initialMs)
    let deadline = setTimeout(expire, Math.max(initialMs, serverFloor))
    const started = Date.now(), cap = largeUpload ? MAX_WORKBOOK_TRANSFER_MS : Math.max(deadlineMs, MAX_PROGRESS_DEADLINE_MS)
    let sent = -1, uploaded = false
    const progress: SaveProgress | undefined = documentBytes === undefined ? undefined : (loaded, total) => {
      if (abort.signal.aborted || uploaded || !Number.isFinite(loaded) || !Number.isFinite(total) || loaded < 0) return
      const done = total > 0 && loaded >= total
      if (!done && loaded <= sent) return
      sent = loaded; uploaded = done
      clearTimeout(deadline)
      if (done) warnAfter(serverDeadlineMs(documentBytes))
      else clearTimeout(notice)
      const remaining = done ? Math.max(serverFloor, serverDeadlineMs(documentBytes)) : stallMs
      deadline = setTimeout(expire, Math.max(0, Math.min(cap - (Date.now() - started), remaining)))
    }
    try {
      return await Promise.race([Promise.resolve().then(() => { if (abort.signal.aborted) throw new Error("save_retired"); return callback(abort.signal, progress) }), aborted])
    } finally { clearTimeout(notice); clearTimeout(deadline); abort.signal.removeEventListener("abort", onAbort) }
  }
  // A page frozen past the deadline loses a save it may well have made, and a
  // query cannot hurt: ask until the outcome is known. Nothing is resent here.
  function scheduleReconcile() {
    if (!unconfirmed) {
      clearTimeout(reconcileTimer); reconcileTimer = undefined
      // Saves that get lost one after another wait longer each time, not from the start again.
      if (!notStored) reconcileAsks = 0
      repeatRefused = undefined; resendAfter = 0
      return
    }
    if (reconcileTimer !== undefined || !active || !writable || !options.transport.reconcile) return
    const backoff = options.reconcileBackoffMs ?? RECONCILE_BACKOFF_MS, step = backoff[Math.min(reconcileAsks, backoff.length - 1)]!
    const large = resendable === unconfirmed && unconfirmed.draft.bytes.byteLength > LARGE_DOCUMENT_BYTES
    reconcileTimer = setTimeout(() => {
      reconcileTimer = undefined
      reconcileAsks++
      if (active && writable && unconfirmed && !pending) void ask("wait")
      else scheduleReconcile()
    }, large ? Math.max(step, requestEndedAt + RESEND_LARGE_MS - Date.now()) : step)
  }
  /** Asks about the unconfirmed save. When the server has it neither stored nor given up, the same attempt goes again,
   * once and not while offline: after its wait, when the network is back or the editor is left, or because the
   * person asks for it. Once the server refused it for good, only the person does; the question goes on, also offline
   * (it changes nothing, and a browser that calls itself offline may still reach the server). */
  async function ask(by: "wait" | "event" | "person") {
    const attempt = unconfirmed
    if (!attempt) return
    await transmit(attempt, true)
    if (!active || !writable || offline || pending || held || replaying || unconfirmed !== attempt || resendable !== attempt || attempt.draft.baseVersion !== baseVersion) return
    if (by !== "person" && repeatRefused?.attempt === attempt) return
    if (by !== "person") {
      if (Date.now() < resendAfter) return
      const gap = attempt.draft.bytes.byteLength > LARGE_DOCUMENT_BYTES ? RESEND_LARGE_MS : by === "event" ? RESEND_SOON_MS : 0
      if (Date.now() - requestEndedAt < gap) return
    }
    await transmit(attempt, false, true)
  }
  function discardCapture(captureId: string | undefined) {
    if (captureId === undefined || captureId === unconfirmed?.captureId || captureId === owedReceipt?.captureId || captureId === pending?.attempt.captureId) return
    try { options.onDiscardCapture?.(captureId) } catch { /* The draft lifecycle does not depend on the port. */ }
  }
  function waitForWorker(ms: number, signal: AbortSignal): Promise<void> {
    return new Promise(resolve => {
      const done = () => { clearTimeout(delay); signal.removeEventListener("abort", done); resolve() }
      const delay = setTimeout(done, ms)
      signal.addEventListener("abort", done, { once: true })
      if (signal.aborted) done()
    })
  }
  /** `again`: this very attempt was sent before and its outcome is open; it keeps its id, and stays unconfirmed until the server confirms it. */
  async function transmit(attempt: Prepared, reconcile: boolean, again = false) {
    if (!active || !writable || pending) return
    clearTimeout(retryTimer); retryTimer = undefined
    if (attempt.automatic && trying) trying.sent = true
    // This save's own deadline ran out: the server may well have stored it (a slow uplink, #D4).
    let askAtOnce = false
    resendable = undefined
    // The next question waits from the end of this request, however long it takes.
    if (again) { clearTimeout(reconcileTimer); reconcileTimer = undefined }
    if (!reconcile && !again) {
      attempt = { ...attempt, longBudget: learnedSlowServer || retrySlowSave, slowRetry: retrySlowSave, draft: { ...attempt.draft, attemptId: attemptNonce() } }
      retrySlowSave = false
    }
    let complete!: () => void
    const operation = { attempt, abort: new AbortController(), done: new Promise<void>(resolve => { complete = resolve }), retryingBusy: false, waitingForWorker: false }; pending = operation
    emit("saving", attempt.slowRetry ? "slow_server" : undefined)
    try {
      for (let retry = 0, preparing = 0; ; retry++) {
        let result: unknown
        try {
          const trace = reconcile ? undefined : attempt.trace
          traceRequest(attempt.draft, trace)
          // Large merges also need upload progress and time to read back the canonical file.
          const largeMerge = options.adoptMerged && attempt.draft.bytes.byteLength > MAX_NATIVE_BYTES
          // A lost merge response can return the entire canonical workbook.
          // Reconcile has no upload progress callback to extend its deadline.
          const deadline = !reconcile ? publicationTimeoutMs(attempt.draft.bytes.byteLength)
            : largeMerge ? options.publicationTimeoutMs ?? options.timeoutMs ?? MAX_WORKBOOK_TRANSFER_MS : timeoutMs
          if (options.adoptMerged && edits > attempt.epoch && localTimer === undefined) keepSoon()
          const send = () => bounded((signal, progress) => reconcile ? options.transport.reconcile!(attempt.draft, signal) : progress ? options.transport.save(attempt.draft, signal, progress) : options.transport.save(attempt.draft, signal), operation.abort, deadline, reconcile || (options.adoptMerged && !largeMerge) ? undefined : attempt.draft.bytes.byteLength, reconcile ? undefined : attempt)
          result = await (trace ? trace.phase("roundTripMs", send) : send())
        } catch (error) {
          // A repeat is not kept waiting here: whether it may still go is asked first, each time.
          if (!reconcile && !again && error instanceof NativeSaveError && error.reason === "preparing") {
            // The engine is still being prepared: nothing was judged or stored. This is a wait, not a
            // refusal: the same capture goes again after the server's Retry-After (growing to a
            // minute), the status says so, and the draft keeps the work meanwhile.
            if (!active || !writable || pending !== operation) return
            operation.waitingForWorker = true
            emit("saving", "preparing")
            if (localTimer === undefined) keepSoon()
            await waitForWorker(enginePreparingDelay(preparing++, error.retryAfterMs, options.enginePreparingBackoffMs), operation.abort.signal)
            if (!active || !writable || pending !== operation) return
            if (held) {
              emit("dirty")
              return
            }
            operation.waitingForWorker = false
            emit("saving")
            continue
          }
          if (reconcile || !options.adoptMerged || !(error instanceof NativeSaveError) || error.reason !== "busy" || attempt.automatic || again || retry >= WORKER_BUSY_BACKOFF_MS.length) throw error
          if (!active || !writable || pending !== operation) return
          // This response proves publication did not run. Keep the original
          // capture and attempt ID, including the ticket needed for adoption.
          operation.retryingBusy = true; operation.waitingForWorker = true
          await waitForWorker(WORKER_BUSY_BACKOFF_MS[retry], operation.abort.signal)
          if (!active || !writable || pending !== operation) return
          if (held) {
            emit("dirty")
            return
          }
          operation.waitingForWorker = false
          continue
        }
        if (!active || !writable || pending !== operation) return
        await settle(result, attempt, !reconcile || Boolean(options.adoptMerged && attempt.draft.attemptId))
        if (attempt.longBudget && !unconfirmed && !blocked) learnedSlowServer = true
        if (!reconcile) attempt.trace?.finish("saved")
        break
      }
    } catch (error) {
      if (!reconcile) attempt.trace?.finish(error instanceof NativeSaveError ? "refused" : "uncertain", error instanceof NativeSaveError ? error.reason : error instanceof Error ? error.message.slice(0, 80) : undefined)
      // Read loss wins over the session, write and operation fences: a write
      // retirement that met this reply must not keep the draft as a capture.
      if (error instanceof NativeSaveError && error.reason === "read_revoked") { if (active) await revokeRead().catch(() => {}); return }
      if (!active || !writable || pending !== operation) return
      if (reconcile && error instanceof NativeSaveError && error.reason === "absent" && unconfirmed === attempt) {
        // The server retired this exact attempt under its writer fence: it did
        // not commit and never will, even if its request is still pending (e.g.
        // the browser went offline before it left). That ends the uncertainty
        // without sending it again. The pipeline resumes with a fresh capture
        // at the same base, never judged "unchanged" against the old baseline,
        // so the server's base fence decides: saved, or a visible conflict
        // with the draft kept (#4899). A plain 409 stays a conflict.
        unconfirmed = undefined; confirmed = undefined; baselineStale = true; dirty = true
        if (attempt.requestId !== undefined) {
          try { options.onRetiredTicket?.(attempt.requestId) } catch { /* The server already retired it. */ }
        }
        // A 410 after a network error alone says nothing about server speed.
        // A try of the timer is one request: the next one waits its turn, however this one was lost.
        const refusal = repeatRefused?.attempt === attempt ? repeatRefused.error : undefined
        if (refusal) {
          // Nothing is stored, and the last thing the server said about this work still holds.
          endStanding()
          blocked = refusal.reason
          refusedParts = refusal.reason === "fidelity_loss" ? refusal.parts : undefined
          emit("draft", refusal.reason === "too_large" ? "document_too_large" : refusal.reason)
        } else if (attempt.automatic || attempt.longBudget && attempt.timedOut) stand("server_timeout")
        else {
          retrySlowSave = attempt.timedOut === true
          emit("dirty", "not_committed")
        }
        // The copy an edit asked for while the outcome was unknown is still owed.
        notStored = true
        keepSoon(0)
      } else if (reconcile && error instanceof NativeSaveError && error.reason === "conflict") {
        // Reconcile proved nothing and recorded nothing (lease lost or no
        // attempt id): the outcome stays unknown. Keep the attempt
        // unconfirmed, send nothing, and let a later check ask again.
        unconfirmed = attempt; emit("uncertain", "unconfirmed")
      } else if (reconcile && error instanceof NativeSaveError && error.reason === "attempt_limit") {
        // Not stored so far, and it was not retired: its request may still arrive. A new attempt could then
        // meet it; the same one cannot be stored twice, so that is what may go again.
        unconfirmed = attempt; resendable = attempt; emit("uncertain", "unconfirmed")
      } else if (again && error instanceof NativeSaveError && error.reason !== "write_revoked") {
        // Refused this time; that says nothing about the request sent before. Only the question decides.
        if (error.reason === "preparing") resendAfter = Date.now() + enginePreparingDelay(0, error.retryAfterMs, options.enginePreparingBackoffMs)
        else if (!passingRefusal(error.reason)) repeatRefused = { attempt, error }
        unconfirmed = attempt; emit("uncertain", "unconfirmed")
      } else if (error instanceof NativeSaveError) {
        if (passingRefusal(error.reason)) { stand(error.reason); return }
        endStanding()
        blocked = error.reason
        refusedParts = error.reason === "fidelity_loss" ? error.parts : undefined
        if (error.reason === "write_revoked") { revokeWrite(); return }
        emit("draft", error.reason === "too_large" ? "document_too_large" : error.reason)
      } else if (!reconcile && error instanceof Error && error.message === "save_unconfirmed" && options.transport.reconcile) {
        // Only this save's deadline passed. Ask the server about this exact attempt before saying
        // anything: a stored save ends Saved, one that never will be is sent again, and only an
        // answer that proves neither says "not confirmed". Nothing is resent here.
        unconfirmed = attempt; askAtOnce = true
      } else { unconfirmed = attempt; emit("uncertain", "unconfirmed") }
    } finally {
      if (pending === operation) pending = undefined
      if (!reconcile) requestEndedAt = Date.now()
      if (reconcile) discardCapture(attempt.captureId)
      if (askAtOnce && active && writable && unconfirmed === attempt && !pending) void transmit(attempt, true)
      complete()
      scheduleReconcile()
      scheduleIfNeeded()
      notifyStateWaiters()
      try { options.onTransportSettled?.() } catch { /* A display observer cannot change a save result. */ }
    }
  }
  // Preserve the newest durable recovery row when an older queued manual
  // snapshot rebases. Test the sequence inside this queue, after prior writes.
  // A write that missed the controller deadline still runs in the journal and
  // may land later: when it does, it advances the fence like any durable
  // write, and while it is unsettled no older snapshot may be written behind
  // it (the journal is serial, so that older write would replace the newer
  // row and a later confirm would retire it). Such an older write fails as
  // storage instead; it never overwrites a newer draft (#4887 review).
  function persistDraft(draft: NativeDraft, sequence: number, from: Capture): Promise<void> {
    const writing = draftWrites.then(async () => {
      if (!active || sequence < lastPersistedSequence) return
      if ([...unsettledWrites].some(newer => newer > sequence)) throw new Error("newer_draft_unsettled")
      const write = Promise.resolve().then(() => options.journal.persist(draft, undefined, from.at))
      unsettledWrites.add(sequence)
      void write.then(() => {
        if (sequence > lastPersistedSequence) lastPersistedSequence = sequence
        row = { draft, sequence }; copyRefused = undefined
        // Storage answered durably again: an earlier failed row retirement must
        // not stop every later save while the lease is held (#4852).
        if (blocked === "storage") blocked = undefined
      }, () => {}).finally(() => { unsettledWrites.delete(sequence) })
      proofDue = false
      const copy = await journalStep(() => write)
      if (sequence > lastPersistedSequence) lastPersistedSequence = sequence
      if (blocked === "storage") blocked = undefined
      if (active && row?.sequence === sequence) prove(copy, draft, from)
    })
    draftWrites = writing.catch(error => { copyRefused = noRoom(error) ? "full" : "failed" })
    return writing
  }
  function save(requestId?: string, autosaveToken?: number, hostFlush = false, localOnly = false, catchUpTo?: string, automatic = false): Promise<void> {
    if (readRevoked) return Promise.reject(new NativeSaveError("read_revoked"))
    if (held) return Promise.reject(new Error("native_save_held"))
    const manual = requestId !== undefined || hostFlush
    // A press of Ctrl+S: Word's carries a ticket, Sheet's has none. Revocation's
    // own capture also arrives here, but it can no longer reach the transport.
    const explicit = autosaveToken === undefined && !hostFlush && !automatic
    // A press while the timer's own try is under way is that try: what the server answers it is news to the person,
    // who has not yet asked to go past it. Once it is stored, or if it was never sent, the press goes on by itself.
    // Without a network it leaves that to the try that follows when it is back.
    // A ticket (Word's Ctrl+S) is owed its own answer.
    if (explicit && requestId === undefined && !localOnly && (pressed || trying)) {
      const own = trying
      return pressed ??= own!.done.then(() => {
        pressed = undefined
        return !active || !writable || !dirty || offline || own!.sent && (blocked || unconfirmed) ? undefined : save()
      })
    }
    if (requestId !== undefined && (typeof requestId !== "string" || !requestId || requestId.length > 128 || requestId.includes("\0"))) return Promise.reject(new Error("invalid_native_save_ticket"))
    if (manual && manualCount >= 4) return Promise.reject(new Error("native_save_backpressure"))
    if (manual) manualCount++
    stopAutosave()
    preparingCount++
    let captureId: string | undefined
    // GridCraft's merge and exact ACK both replace the package behind an export.
    // Start every publication from the package installed by the preceding one.
    // Local protection can still capture while an unresolved request is in flight.
    const serializePublication = Boolean(options.adoptMerged) && !localOnly
    const predecessor = serializePublication ? mergedPublications : undefined
    async function capture(queued: number): Promise<Prepared | undefined> {
      let sequence = queued
      // A newer idle request supersedes queued autosaves, but never an active
      // snapshot or an explicit manual ticket. Capture locally even while the
      // transport is pending/uncertain; those fences apply only to sending.
      if (!active || heldInput() || catchUpTo !== undefined && BigInt(baseVersion) >= BigInt(catchUpTo) || autosaveToken !== undefined && autosaveToken !== nextAutosave) return
      const epoch = edits
      dirty = true
      let stage = "engine"
      const rebasesAsked = rebases
      try {
        const trace = saveTraceEnabled() ? new SaveTraceRun(options.adoptMerged ? "realtime" : "single-editor") : undefined
        const timed = <T,>(key: Parameters<SaveTraceRun["phase"]>[0], step: () => Promise<T>) => trace ? trace.phase(key, step) : step()
        const started = Date.now(), from = captureFrom(started)
        const snapshot = await timed("exportMs", () => options.engine.snapshot(lifetime.signal, requestId)).finally(() => {
          // Waiting for typed input is no measure of the export, and copies made meanwhile hold less than this.
          if (!copies()) { exportTook(Date.now() - started); return }
          sequence = ++nextPreparation
        })
        documentBytes = snapshot.bytes.byteLength
        captureId = snapshot.captureId
        // An editor that counts typed input answers a save only once all of it is in.
        answered(from, copies())
        if (!active || !beforeHeldInput(snapshot.revision)) return
        // Taken before the other author's change was replayed: neither kept nor sent; a fresh capture follows.
        if (rebasesAsked !== rebases) { lastFailedPreparation = sequence; scheduleIfNeeded(); return }
        const holds = heldInput() && hasWorkBeforeHold(snapshot.revision) ? heldAt : epoch
        const exported = await exportedBytes(snapshot.bytes)
        if (!active) return
        // Past the stored-document limit nothing can be saved: say so (the work stays in the editor)
        // instead of failing as an anonymous snapshot error. Large documents also wait longer to autosave.
        largeDocument = exported.byteLength > LARGE_DOCUMENT_BYTES
        if (exported.byteLength > (workbook ? MAX_WORKBOOK_BYTES : MAX_NATIVE_BYTES)) {
          lastFailedPreparation = sequence
          // Trying again cannot help this one: only a smaller document can.
          if (standing) { if (blocked === standing) blocked = undefined; endStanding() }
          emit(writable ? "draft" : "read-only", "document_too_large")
          return
        }
        const draft = draftOf(snapshot, exported)
        if (!validNativeDraft(draft)) throw new Error("invalid_native_snapshot")
        stage = "storage"
        if (trace) trace.trace.bytes = exported.byteLength
        captured(draft, holds)
        let unkept = false
        try { await timed("localWriteMs", () => persistDraft(draft, sequence, from)) } catch (error) {
          // The work is then in this page only. The server is the safer place for it, so the save goes on from
          // memory: its attempt id, and the question to the server after a lost answer, are kept there as well.
          // Where the draft itself is what counts (a hand-over, a hold, a copy), a refusal stays a failure.
          // So does every other failure: a journal that never answered can still write this row later, and one
          // that was closed may be closed because the person signed out.
          if (localOnly || hostFlush || !writable || !noRoom(error)) throw error
          unkept = true
        }
        if (unkept) {
          // A row that could not be removed waited for storage; it must not hold up the work that came after it.
          if (blocked === "storage") blocked = undefined
          reportKept(); retryStorage()
        } else {
          durable(draft, holds, rebasesAsked, started)
          clearTimeout(storageTimer); storageTimer = undefined; storageRetries = 0
        }
        if (!active) return
        stage = "engine"
        if (!workbook) await options.engine.validate!({ ...draft, bytes: draft.bytes.slice() }, lifetime.signal)
        if (!active) return
        const digest = await timed("sha256Ms", () => crypto.subtle.digest("SHA-256", draft.bytes as BufferSource))
        if (!active) return
        const contentHash = `sha256:${Array.from(new Uint8Array(digest), byte => byte.toString(16).padStart(2, "0")).join("")}`
        if (!workbook && latest && draft.editorRevision === latest.draft.editorRevision && contentHash !== latest.draft.contentHash) throw new Error("unstable_editor_revision")
        // Word's engine identity, and a workbook file's editor revision (its file is not the stored one byte for byte).
        const nativeState = (options.applicationId === "wordcraft" || workbook) && typeof snapshot.nativeState === "string" && snapshot.nativeState.length > 0 && snapshot.nativeState.length <= 256 && !snapshot.nativeState.includes("\0") ? snapshot.nativeState : undefined
        if (rebasesAsked !== rebases) { lastFailedPreparation = sequence; scheduleIfNeeded(); return }
        latest = { nativeState, requestId, captureId: snapshot.captureId, draft: { ...draft, workspaceId: options.workspaceId, pageId: options.pageId, contentHash, ...(!workbook && snapshot.touched !== undefined ? { touched: snapshot.touched } : {}) }, epoch, sequence, from, rebases: rebasesAsked, ...(unkept ? { unkept } : {}), ...(trace ? { trace } : {}) }
        return latest
      } catch (error) {
        // Without room only the copy is missing: whether there is newer work, the edits tell.
        if (!noRoom(error)) lastFailedPreparation = sequence
        if (active) emit(writable ? "draft" : "read-only", stage)
        if (stage === "storage") retryStorage()
      }
    }
    function prepare() {
      // A manual publication may have waited behind an ACK while a newer
      // local draft ran first. Fence journal writes in actual capture order.
      const sequence = ++nextPreparation
      const preparing = preparations.then(() => capture(sequence))
      preparations = preparing.then(() => {}, () => {})
      return preparing
    }
    let reconciledBeforeCapture = false
    const snapshot = predecessor ? predecessor.then(async () => {
      if (pending) await pending.done
      if (explicit && active && writable && !held && !blocked && unconfirmed && options.transport.reconcile) {
        await ask("person")
        reconciledBeforeCapture = true
      }
      return prepare()
    }) : prepare()
    const sending = snapshot.finally(() => { preparingCount-- }).then(async attempt => {
      if (localOnly) { scheduleIfNeeded(); return }
      if (!attempt || !active) { if (manual) throw active ? new Error("native_snapshot_failed") : retired(); return }
      // A manual ticket owns this exact prepared snapshot. Wait for the bounded
      // transport, but never replay a queued ticket after an unknown ACK.
      // A full quota refused one save; it is no fence for a press. Nothing
      // committed, so Ctrl+S or "Save again" asks the server again at the
      // same base: once space is free it saves this draft (#5124). The fence
      // itself lifts only when this press actually transmits (or proves the
      // content already committed), so a press stopped by a hold or another
      // fence leaves autosave refused. Autosave never retries a quota refusal.
      const fence = () => explicit && recoverableSaveRefusal(blocked) || automatic && passingRefusal(blocked) ? undefined : blocked
      const unavailable = () => readRevoked ? "read_revoked" : !active ? "native_session_retired" : !writable ? "write_revoked" : held ? "native_save_held" : replaying ? "rebasing"
        // The network can go while a try is exported. A refusal that is tried again by itself then still stands, for
        // when it is back: neither the timer nor a press without a ticket gives that up for a request that cannot arrive.
        : offline && (automatic || explicit && requestId === undefined && standing !== undefined && blocked === standing) ? "offline" : fence() ?? (unconfirmed ? "unconfirmed" : pending ? "pending" : undefined)
      const refused = (reason: string) => reason === "read_revoked" ? new NativeSaveError("read_revoked") : new Error(reason)
      let lookedUp = reconciledBeforeCapture
      for (;;) {
        if (manual) while (pending && active && writable && !fence() && !unconfirmed) await pending.done
        // Ctrl+S during an unknown outcome first asks about the original attempt,
        // once, and resends nothing. A proven commit becomes the baseline judged
        // below; a retired attempt makes this capture a fresh save under the base
        // fence; anything else stays unconfirmed and fails below, unsent (#5075).
        if (explicit && !lookedUp && active && writable && !held && !fence() && unconfirmed && options.transport.reconcile) {
          lookedUp = true
          if (pending) await pending.done
          else await ask("person")
          continue
        }
        if (unavailable()) {
          // D13: a save still on its way stays "saving"; its own result says what comes next.
          if (unavailable() !== "pending") emit(!writable ? "read-only" : unconfirmed ? "uncertain" : "draft", blocked)
          if (manual) throw refused(unavailable()!)
          return
        }
        // Captured before the other author's change: it must never be sent on top of their version.
        if ((attempt.rebases ?? 0) !== rebases) { scheduleIfNeeded(); if (manual) throw new Error("native_save_rebased"); return }
        if (attempt.draft.baseVersion === baseVersion) {
          // Keep mine overwrites the agent's cells too: as far as the agent's undo knows, everything was touched.
          if (keepLocalFor === baseVersion && attempt.draft.rebase !== "keep-local") attempt = { ...attempt, draft: { ...attempt.draft, rebase: "keep-local", touched: "unknown" } }
          break
        }
        attempt = { ...attempt, draft: { ...attempt.draft, baseVersion } }
        // The row then still names the version before; the attempt itself is sent from memory.
        try { await persistDraft(attempt.draft, attempt.sequence, attempt.from ?? captureFrom(Date.now())) } catch (error) {
          if (hostFlush || !noRoom(error)) { emit("draft", "storage"); if (manual) throw new Error("storage"); return }
          attempt = { ...attempt, unkept: true }; reportKept(); retryStorage()
        }
        if (latest?.sequence === attempt.sequence) latest = attempt
        // Another manual operation may have started while this journal write
        // awaited storage. Repeat both the transport fence and base sampling.
      }
      // A timer, a reconnect, a host release/transfer flush or Ctrl+S can capture
      // the exact bytes already committed at the current base (any application,
      // not only Word). Never create a version from them: retire the local
      // recovery row. An idle capture stops there, as the receipt and native ACK
      // belong to the original request. Ctrl+S gets its own ACK for this capture,
      // which also needs the native state of the baseline: otherwise the server
      // decides (#5075). An untouched export of an engine mounted from the seeded
      // bytes is that same version.
      await seeding
      const baseline = confirmed
      const unchanged = baseline && (baseline.contentHash === attempt.draft.contentHash || untouched(attempt))
      const sameState = baseline && (baseline.seeded
        ? !explicit || baseline.mountedState === undefined || baseline.mountedState === attempt.nativeState
        : baseline.nativeState === attempt.nativeState)
      if (catchUpTo === undefined && baseline && unchanged && sameState && baseline.version === baseVersion) {
        const confirmation: NativeSaveReceipt | undefined = explicit ? { ...unsent(attempt.draft), baseVersion: baseline.version, version: baseline.version, durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: attempt.draft.contentHash, unchanged: true } : undefined
        try { await retireRow(attempt) } catch {
          // The bytes are committed; only their row stayed. Retry once by
          // itself, as after a failed retirement in settle, instead of waiting
          // for the next edit, Ctrl+S or flush (#4852). A press is owed its ACK
          // from that retry and fails until then.
          if (!unavailable() && confirmed === baseline && baseVersion === baseline.version) {
            if (confirmation) owedReceipt = { receipt: confirmation, captureId: attempt.captureId, requestId: attempt.requestId }
            unretired(attempt)
            if (!retirementRetried) { retirementRetried = true; scheduleIfNeeded() }
          }
          if (requestId !== undefined) throw new Error("storage")
          return
        }
        retirementRetried = false
        // Another save can finish, fail, or retire authority during storage.
        // Its state and receipt baseline always supersede this older capture.
        if (unavailable() || confirmed !== baseline || baseVersion !== baseline.version) {
          if (requestId !== undefined) throw refused(unavailable() ?? "superseded")
          return
        }
        // Storage recovered after a committed save whose row could not be
        // retired: its own validated receipt now completes the native ACK.
        const owed = owedReceipt
        if (owed && owed.receipt.version === baseline.version && (owed.receipt.unchanged || owed.receipt.contentHash === baseline.contentHash)) { owedReceipt = undefined; deliver(owed.receipt, owed.captureId) }
        if (confirmation) deliver(confirmation, attempt.captureId)
        if (recoverableSaveRefusal(blocked)) blocked = undefined
        dirty = newerThan(attempt) || latest?.nativeState !== attempt.nativeState
        emit(dirty ? "dirty" : "saved")
        attempt.trace?.finish("unchanged")
        scheduleIfNeeded()
        return
      }
      // Seeding or a row retirement was awaited: check every fence again.
      if (recoverableSaveRefusal(blocked)) {
        if (unavailable()) {
          emit(!writable ? "read-only" : unconfirmed ? "uncertain" : "draft", blocked)
          if (manual) throw refused(unavailable()!)
          return
        }
        if (blocked === "server_timeout") retrySlowSave = true
        blocked = undefined
      }
      const beforeSend = unavailable()
      if (beforeSend) {
        if (manual) throw refused(beforeSend)
        return
      }
      await transmit(automatic ? { ...attempt, automatic } : attempt, false)
      // This press's own refusal (a new quota one included) fails its ticket.
      const outcome = unavailable() ?? blocked
      if (manual && outcome) throw refused(outcome)
    })
    const finished = sending.finally(() => {
      discardCapture(captureId)
      if (manual) { manualCount--; scheduleIfNeeded(); notifyStateWaiters() }
    })
    if (serializePublication) mergedPublications = finished.catch(() => {})
    return finished
  }
  function waitForCleanSaved(): Promise<void> {
    return new Promise((resolve, reject) => {
      let finished = false
      const finish = (error?: Error) => {
        if (finished) return
        finished = true; clearTimeout(deadline); stateWaiters.delete(check)
        lifetime.signal.removeEventListener("abort", check)
        if (error) reject(error); else resolve()
      }
      const check = () => {
        if (!active || lifetime.signal.aborted) { finish(retired()); return }
        if (!writable || blocked || unconfirmed || lastState.phase === "uncertain" || lastState.phase === "read-only" || lastState.phase === "stopped" || lastState.phase === "draft" && lastState.reason) {
          finish(new Error(!writable ? "write_revoked" : blocked ?? (unconfirmed ? "unconfirmed" : lastState.reason ?? "native_save_unconfirmed"))); return
        }
        if (lastState.phase === "saved" && !lastState.dirty && !dirty && !pending && preparingCount === 0 && manualCount === 0) finish()
      }
      // Leaving waits for a save on its way as long as that save may take; giving up earlier would leave
      // while the save is still in flight. flush asks about an unconfirmed outcome before this wait.
      // The save in flight is read again whenever the wait runs out: a save still on its way (its bytes
      // moving, or one that began after this wait) is bounded by its own deadline, so the wait follows it.
      let deadline: ReturnType<typeof setTimeout>
      const arm = () => {
        const inFlight = pending?.attempt ?? latest
        deadline = setTimeout(() => { if (pending && active) arm(); else finish(new Error("native_flush_timeout")) }, Math.max(timeoutMs, publicationTimeoutMs(inFlight?.draft.bytes.byteLength ?? 0)))
      }
      arm()
      stateWaiters.add(check); lifetime.signal.addEventListener("abort", check, { once: true })
      check()
    })
  }
  // Still the seeded server version as the engine rendered it on mount: no
  // receipt since, no edit before the capture and the engine's own state
  // unchanged since bootstrap.
  function untouched(attempt: Prepared): boolean {
    // The trusted mount identity is available before its background hash.
    // Write retirement must not leave an untouched recovery row merely because
    // that hash has not settled. A receipt or proven-absent baseline excludes it.
    return options.loaded?.mountedState !== undefined && !baselineStale && baseVersion === seedVersion
      && attempt.epoch === 0 && edits === 0 && attempt.nativeState === options.loaded.mountedState
      && attempt.draft.baseVersion === seedVersion
  }
  /** The copy asked for after input was stopped for good, by revokeWrite. */
  let frozen: NativeDraft | undefined
  function revokeWrite(): Promise<boolean> {
    if (!active) return Promise.resolve(false)
    if (writeRetirement) return writeRetirement
    // Revoke sending synchronously. The host must first suspend input, then
    // await this fresh durable capture before closing the editor or journal.
    // A failed capture retains the native frame; it never grants a handoff.
    // A save already sent may have committed; its reply is abandoned here, so
    // keep it as the unconfirmed attempt for proveLost to reconcile.
    if (pending && !pending.waitingForWorker && !unconfirmed) unconfirmed = pending.attempt
    writable = false; blocked = "write_revoked"; stopAutosave(); endStanding(); clearTimeout(reconcileTimer); pending?.abort.abort()
    const sequence = nextPreparation + 1, heldEdits = held ? heldAt : undefined
    writeRetirement = new Promise<boolean>(resolve => {
      let finished = false
      const finish = (captured: boolean) => {
        if (finished) return
        finished = true; cancelDeadline(); lifetime.signal.removeEventListener("abort", abort)
        resolve(captured)
      }
      const abort = () => finish(false)
      const cancelDeadline = drawnTimeout(() => finish(false), timeoutMs, options.drawn)
      lifetime.signal.addEventListener("abort", abort, { once: true })
      if (lifetime.signal.aborted) { abort(); return }
      // Lost during a hold, the capture from before it is the draft; the buffer is not.
      void (heldEdits !== undefined ? preReturn : save(undefined, undefined, false, true)).then(async () => {
        const captured = active && (heldEdits !== undefined ? keptEdits >= heldEdits : lastPersistedSequence >= sequence)
        // A copy from before a hold is older than the end of the input: it is kept, but it is not this one.
        if (captured && heldEdits === undefined && latest && latest.sequence >= sequence) frozen = latest.draft
        if (captured && !finished) { cancelDeadline(); await proveLost(); await retireUntouched(); await retireOwed() }
        finish(captured)
      }, () => finish(false))
    })
    emit("read-only", "write_revoked")
    return writeRetirement
  }
  // A reply lost while the lease expired is still provable for its exact
  // successor. Confirm only that attempt and an identical fresh capture; any
  // other capture stays a draft to compare. Never sends the snapshot again.
  async function proveLost() {
    const attempt = unconfirmed
    if (!attempt || !options.transport.reconcile) return
    try {
      const raw = await bounded(signal => options.transport.reconcile!(attempt.draft, signal), new AbortController())
      // A merged reply cannot retire a revoked editor's draft. Its saved checkpoint
      // was never adopted, and the canonical bytes may differ from the local capture.
      const receipt: unknown = raw && typeof raw === "object" ? { ...raw } : raw
      if (!active || unconfirmed !== attempt || !validReceipt(receipt, attempt, Boolean(options.adoptMerged && attempt.draft.attemptId))) return
      unconfirmed = undefined
      await retireRow(attempt)
      const capture = latest?.draft
      if (active && capture && capture !== attempt.draft && capture.contentHash === attempt.draft.contentHash) await confirmRow(capture)
    } catch (error) {
      // Read loss purges like a save that reports it; otherwise the draft remains for comparison.
      if (error instanceof NativeSaveError && error.reason === "read_revoked") await revokeRead().catch(() => {})
    }
  }
  // Exactly the bytes of the version the server confirmed to this session (#5089).
  function isConfirmedCopy(attempt: Prepared): boolean {
    return confirmed !== undefined && !confirmed.seeded && !baselineStale && confirmed.version === baseVersion
      && attempt.draft.baseVersion === baseVersion && attempt.draft.contentHash === confirmed.contentHash
  }
  // A final capture that is the server version, untouched since mount or equal
  // to the last confirmed save, must not stay as a "local draft" offered on every
  // later open or hold the leave guard. Unproven, it stays for compare.
  async function retireUntouched() {
    const capture = latest
    if (!active || !capture || unconfirmed || !untouched(capture) && !isConfirmedCopy(capture)) return
    try {
      await confirmRow(capture.draft)
      // Confirmation may race another capture, an edit or privacy retirement.
      // Only this exact, still unchanged final capture can release the guard.
      if (active && latest === capture && !unconfirmed && !newerThan(capture) && (untouched(capture) || isConfirmedCopy(capture))) {
        dirty = false
        emit("read-only", "write_revoked")
      }
    } catch { /* It remains a draft to compare. */ }
  }
  // A final capture with exactly the bytes of a committed save whose row could
  // not be retired is that server version; retire it instead of offering it.
  async function retireOwed() {
    const owed = owedReceipt, capture = latest
    if (!active || !owed || !capture || capture.draft.contentHash !== owed.receipt.contentHash) return
    try { await confirmRow(capture.draft); owedReceipt = undefined } catch { /* It remains a draft to compare. */ }
  }
  // The single read-revocation path, whichever call learned of it (save,
  // reconcile, proveLost or the host): stop with the terminal `revoked` state,
  // once, and purge. The journal itself joins repeated purges and refuses one
  // from a mount that is already closed.
  function revokeRead() {
    if (active) { readRevoked = true; stop("revoked") }
    unregister()
    return options.journal.revokeRead()
  }
  return {
    /** True only when the host should invalidate its last acknowledgement. */
    edited(revision?: string): boolean {
      if (!active) return false
      // Workbook revisions increase within one editor document. An older notification must not
      // hide a later edit from the receipt, even if a local copy has already moved on too.
      if (workbook && revision !== undefined && lastRevision !== undefined
        && revision.slice(0, revision.lastIndexOf(":")) === lastRevision.slice(0, lastRevision.lastIndexOf(":"))
        && /:\d+$/.test(revision) && /:\d+$/.test(lastRevision) && sheetOrder(revision) < sheetOrder(lastRevision)) return false
      if (held) firstHeldRevision ??= revision
      lastRevision = revision
      // GridCraft can name a revision again that is saved, copied, refused or being copied right now: no new change,
      // so nothing shown and no timer moves. A change of the person always has a revision of its own.
      if (workbook && !held && revision !== undefined && revision === capturedRevision && capturedEdits >= edits) {
        if (timer === undefined && storageTimer === undefined) scheduleIfNeeded()
        return false
      }
      const copied = keptEdits >= edits
      if (copied) { uncopiedSince = Date.now(); if (usualDue !== undefined && usualDue <= uncopiedSince) usualDue = undefined }
      edits++; dirty = true; editedAt = Date.now(); outdated()
      if (writable && (blocked === "server_timeout" || blocked === "too_many_ranges" || blocked === "head_range_conflict" || blocked === "merge_adoption")) emit("draft", blocked)
      else if (writable && pending && lastState.reason === "slow_server" && !pending.waitingForWorker) emit("saving", "slow_server")
      // D13: while a save's bytes are still on their way it says "saving"; the edit is saved after it.
      else emit(!writable ? "read-only" : pending && !pending.waitingForWorker ? "saving" : "dirty")
      schedule()
      keepSoon()
      return true
    },
    /** Typed input is waiting in the editor, or all of it is in the document (its changes were named before this). */
    inputWaiting(value: boolean) {
      if (!active) return
      inputs++
      if (value) { typed++; editedAt = Date.now(); outdated() }
      if (waiting === value) return
      waiting = value
      emit(...emitted)
      if (waiting) return
      if (timer === undefined) scheduleIfNeeded()
      keepSoon()
    },
    /** The browser is offline (or back): offline, unsaved edits are written to the journal at once. */
    setOffline(down: boolean) {
      offline = down
      if (down) keepSoon(0)
      if (!standing) return
      emit(...emitted)
      if (down) { clearTimeout(retryTimer); retryTimer = undefined } else if (!pending && !unconfirmed) armRetry(retryAt)
    },
    /** The network, the window or the server came back: a save that waits for its next try goes soon. Never sooner than
     * the shortest wait after the last one, and never where that wait is there to spare the server. */
    trySoon() {
      if (!standing || offline || pending || unconfirmed || slowRetry()) return
      const soon = triedAt + SAVE_RETRY_MS[0]!
      if (soon < retryAt && dueSince === undefined) { retryAt = soon; armRetry(soon) }
    },
    /** The refusal that stands is a silence of the server, so its next answer to anything is a reason to try. A busy
     * engine or a full disk answers all the time. */
    waitsForServer: () => standing === "server_timeout",
    /** A save is being prepared, on its way, refused or unconfirmed: the save base cannot move to another version
     * now. Work that waits for its save, copied to this browser or not, is no save. */
    saveUnsettled(): boolean { return preparingCount > 0 || manualCount > 0 || held || replaying || pending !== undefined || unconfirmed !== undefined || blocked !== undefined },
    /** Before another version goes into the editor: waits for the copy being made right now, whose file GridCraft
     * would refuse the version over, at most COPY_WAIT_MS. False: that copy was dropped and the editor may still
     * be busy with it. The work itself stays in the editor and is copied or saved after the version. */
    async copySettled(): Promise<boolean> {
      if (!copying) return true
      let late: ReturnType<typeof setTimeout> | undefined
      const answered = await Promise.race([copying.then(() => true), new Promise<boolean>(resolve => { late = setTimeout(() => resolve(false), COPY_WAIT_MS) })])
      clearTimeout(late)
      if (!answered) dropCopy?.()
      return answered
    },
    // A hidden tab takes no keys, so this copy is clean. It is no barrier: a tab can
    // freeze before it finishes, and retirement still asks what reached the journal.
    captureNow(): Promise<void> {
      if (!copies()) return active && writable && dirty && !held ? save(undefined, undefined, false, true).catch(() => {}) : Promise.resolve()
      // Asked for in this turn, and no timer decides what follows: a page being hidden may not get another.
      const once = () => { if (!copying && needsCopy()) { stopCopyTimers(); uncopiedSince = Date.now(); copyAside(true) } return copying ?? Promise.resolve() }
      return copying ? copying.then(once) : once()
    },
    /** All of the work, typed input included: for whoever takes the editor away next. */
    captureLocal() { return active && writable && dirty && !held ? save(undefined, undefined, false, true).catch(() => {}) : Promise.resolve() },
    hold() {
      if (!writable || held) return
      stopAutosave(); stopCopyTimers()
      if (!dirty) keptEdits = edits
      // In this turn, ahead of any key: save() refuses once the hold is on.
      preReturn = keptEdits < edits || dirty && copyOutdated ? save(undefined, ++nextAutosave, false, true).catch(() => {}) : Promise.resolve()
      held = true; heldAt = edits; heldRevision = lastRevision; firstHeldRevision = undefined
    },
    release() {
      const typed = heldInput()
      held = false
      // Local, whatever the transport is doing: the send fences stay where they are.
      if (typed && writable) void save(undefined, ++nextAutosave).catch(() => {})
      else { scheduleIfNeeded(); keepSoon(copyOutdated ? 0 : undefined) }
    },
    save: (requestId?: string) => save(requestId),
    /** Bring a displayed chat Sheet up to an agent version through the same
     * protected capture and authenticated merge as an ordinary stale save. */
    async catchUp(version: string): Promise<boolean> {
      if (!options.adoptMerged || !validNativeVersion(version)) return false
      if (BigInt(baseVersion) >= BigInt(version)) return true
      if (!active || !writable || pending || unconfirmed || held || blocked && blocked !== "moved") return false
      if (blocked === "moved") blocked = undefined
      await save(undefined, ++nextAutosave, false, false, version)
      return active && writable && BigInt(baseVersion) >= BigInt(version)
    },
    // A reconciliation or local receipt retirement can still owe this native
    // request its acknowledgement. The editor needs the original ticket.
    keepsTicket(requestId: string): boolean {
      return unconfirmed?.requestId === requestId || owedReceipt?.requestId === requestId
    },
    /** Hold transmission while a replay moves both the editor and the save base. */
    beginReplay(): (() => void) | undefined {
      if (!active || !writable || replaying || held || unconfirmed || pending || blocked && blocked !== "moved") return undefined
      replaying = true
      stopAutosave()
      return () => { replaying = false; scheduleIfNeeded(); keepSoon() }
    },
    /** The server holds version `version` (hash `contentHash`, as sent by whoever stored it, for
     * example an agent) and the editor has just been brought to exactly that state without
     * reloading (a replayed command list). The next save is measured against it: the same
     * content saves nothing, other content saves as a new version on top of `version`
     * (never an overwrite). Refused (false) while anything of the person's is unsaved or in
     * flight; the caller then opens the whole version instead. */
    adoptVersion(version: string, contentHash: string): boolean {
      if (!active || !writable || blocked || unconfirmed || pending || dirty || waiting || held || !validNativeVersion(version) || !/^sha256:[a-f0-9]{64}$/.test(contentHash)) return false
      if (BigInt(version) <= BigInt(baseVersion)) return false
      baseVersion = version
      baselineStale = false
      confirmed = { nativeState: undefined, contentHash, version, seeded: true }
      return true
    },
    /**
     * Concurrent editing: another author's log was replayed over the person's unsaved work, so the editor
     * now holds `version` (whose stored bytes hash to `contentHash`) plus that work. The next save goes on
     * top of `version`; any capture asked for before this call is dropped, never relabelled. Refused while
     * a save is in flight or unresolved (the host retries once it settles).
     */
    /** Saving stopped because the editor could not take a merged version the server already committed
     * (a cell was being typed in, or the editor refused it): nothing saves until the person resolves it. */
    mergeBlocked(): boolean { return active && writable && (blocked === "head_range_conflict" || blocked === "merge_adoption") },
    /** The person resolved that conflict (Compare): the same work is sent again from its own base, so the
     * server merges once more and the editor takes the head this time. True once the editor is on a newer
     * base: the next save goes on top of the head. False when the editor refused again (the block stays). */
    async retryMerge(): Promise<boolean> {
      if (!options.adoptMerged || !active || !writable || held || pending || unconfirmed || (blocked !== "head_range_conflict" && blocked !== "merge_adoption")) return false
      const from = baseVersion
      blocked = undefined
      dirty = true
      await save(undefined, undefined, true).catch(() => {})
      return active && writable && !blocked && BigInt(baseVersion) > BigInt(from)
    },
    /** A save refused as moved, but nothing newer is logged: lift the refusal and save again on the same base (the server decides again). */
    retryMoved(): boolean {
      if (!active || !writable || blocked !== "moved" || unconfirmed || pending || held) return false
      blocked = undefined
      dirty = true
      void save(undefined, ++nextAutosave).catch(() => {})
      return true
    },
    /** The version the next save goes on top of (the person's unsaved work is on it). */
    currentBase(): string { return baseVersion },
    rebaseBase(version: string, contentHash: string, rebaseOptions: { keepLocal?: boolean } = {}): boolean {
      // A save the server refused because the Sheet moved on (409) is exactly what a rebase answers.
      if (!active || !writable || blocked && blocked !== "moved" || unconfirmed || pending || held || !validNativeVersion(version) || !/^sha256:[a-f0-9]{64}$/.test(contentHash)) return false
      if (BigInt(version) <= BigInt(baseVersion)) return false
      blocked = undefined
      // The other author's change is now in the editor too: what the person changed counts from that version.
      if (carried) carried = { ...carried, base: version }
      keepLocalFor = rebaseOptions.keepLocal ? version : undefined
      rebases++
      baseVersion = version
      baselineStale = false
      confirmed = { nativeState: undefined, contentHash, version, seeded: true }
      latest = undefined
      edits++
      dirty = true
      void save(undefined, ++nextAutosave).catch(() => {})
      return true
    },
    // Host transfer flush waits for pending transport without claiming a native Ctrl+S ticket.
    // An unconfirmed outcome (the reply was lost or its deadline passed) is asked about once, without
    // sending the save again: a save the server stored ends saved, one it never will ends dirty and fails.
    async flush() {
      const pollable = () => active && writable && !blocked && unconfirmed !== undefined && options.transport.reconcile !== undefined
      if (!pending?.retryingBusy) {
        // A save whose deadline just passed is being asked about at once: wait for that answer.
        try { await save(undefined, undefined, true) } catch (error) {
          const asked = error instanceof Error && (error.message === "unconfirmed" || error.message === "pending")
          if (!pollable() && !pending && !asked) throw error
        }
      }
      if (pending) await pending.done
      if (pollable()) {
        if (pending) await pending.done
        if (pollable() && !pending) await ask("event")
      }
      await waitForCleanSaved()
      // Saved from memory by a save that was already on its way. The write retirement that follows needs the
      // draft and would lock the editor for good; refused here, the person can hand over once there is room.
      if (copyRefused === "full") throw new Error("storage")
    },
    // The server version the editor's clean, saved content is confirmed at: the
    // last receipt, or the loaded version when nothing has changed since opening.
    confirmedVersion(): string | undefined {
      if (!active || !writable || blocked || unconfirmed || pending || dirty || lastState.phase !== "saved") return undefined
      return confirmed?.version === baseVersion ? confirmed.version : undefined
    },
    async reconcile() { if (active && writable && unconfirmed && !pending && options.transport.reconcile) await ask("event") },
    revokeWrite,
    /** What revokeWrite captured itself, after input had stopped. Undefined: what is kept is an older copy, or nothing. */
    frozenCopy: () => frozen,
    revokeRead,
    close() { stop(); unregister(); return options.journal.close() },
  }
}
