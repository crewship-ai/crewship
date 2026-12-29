import { randomUUIDv4 } from "../random-id"
import { openProtectedDocumentDrafts as openDocumentDrafts } from "../protected-document-drafts"
import { sheetRanges, SHEET_MERGE_RANGE_LIMIT, type SheetRange } from "./sheet-realtime"
import { GRIDCRAFT_DRAFT_FILE, GRIDCRAFT_MAX_FILE_BYTES } from "./gridcraft-draft-file"
import { DocumentStorageError, purgeDocumentDrafts, registerDocumentDraftWriter, removeDocumentDraftRow } from "../document-queue"

export interface NativeDraft {
  applicationId: string
  enginePin: string
  baseVersion: string
  generation: string
  sessionId: string
  editorRevision: string
  bytes: Uint8Array
  /** A workbook Sheet keeps its xlsx or xlsm file itself; absent for a native document. */
  format?: NativeFileFormat
  /** The file of a save the editor refused for fidelity_loss, lacking these parts. Offered only for
   * download, never compared, copied into an editor or saved). */
  lossy?: Array<{ code: string; count: number }>
  /** The editor itself said that typed input was still missing when it made this copy: some of the latest changes
   * may be missing. Said before it is restored, and never put over the server's version without being asked for. */
  incomplete?: true
  /** A workbook Sheet: the cells the person changed since `touchedBase` (or `baseVersion`), as the
   * editor named them, or unknown. Kept with the draft, so a draft opened again in a new editor (which
   * starts with nothing changed) is still saved as exactly these changes (D11). Addresses only. */
  touched?: string[] | "unknown"
  /** The version `touched` counts from, when older than `baseVersion` (a draft restored over a newer version). */
  touchedBase?: string
}
export type NativeFileFormat = "xlsx" | "xlsm"
export interface NativeRecovery { draft: NativeDraft; actions: readonly ["compare", "copy"] | readonly ["download"]; /** Exact journal row for reading or discarding this recovery. */ source?: { id: string; snapshot: string }; overlap?: SheetRange[]; /** When the copy was asked for from the editor (ms since the epoch); absent for rows kept before it was recorded. Nothing typed later is promised to be in it. */ savedAt?: number; /** True: the editor said that it holds everything, and nothing was typed or changed between that moment and the end of its write. False: something was typed or changed after it. Absent: nobody knows. */ proven?: boolean }
/** File contents stay sealed until an action selects this exact stored row. */
export type NativeRecoveryEntry = NativeRecovery | (Omit<NativeRecovery, "draft" | "source"> & {
  draft: Omit<NativeDraft, "bytes">
  source: NonNullable<NativeRecovery["source"]>
  workbookHash: string
})
export interface NativeDraftJournal {
  /** `final`: the capture of a retiring editor. It may repeat what is stored. `capturedAt`: when the editor was
   * asked for it. The copy counts as incomplete until `prove`; answers its number for that. */
  persist(draft: NativeDraft, final?: boolean, capturedAt?: number): Promise<string | void>
  /** This very copy holds everything, if it is still the stored one and `stands` when its turn comes. */
  prove?(copy: string, stands?: () => boolean): Promise<boolean>
  /** Something followed this copy: it is known to lack that. */
  disprove?(copy: string): Promise<void>
  confirm: (draft: NativeDraft) => Promise<void>
  /** Eager compatibility path for the experimental SDK. The editor uses the index. */
  recovery(): Promise<NativeRecovery[]>
  recoveryIndex?(): Promise<NativeRecoveryEntry[]>
  readRecovery?(entry: NativeRecoveryEntry): Promise<NativeDraft>
  archiveConflict?(draft: NativeDraft, overlap: SheetRange[], capturedAt?: number): Promise<NativeRecoveryEntry>
  /** Removes the exact stored row a recovery was read from (an earlier mount's
   * draft). `confirm` only retires this mount's own row. */
  discardRecovered(recovery: NativeRecoveryEntry): Promise<void>
  onRetire(listener: () => void): () => void
  close(): Promise<void>
  revokeRead(): Promise<void>
  /** Erases only this mount's own persisted row, also after close (#4348).
   * Unlike `revokeRead`, it never touches another mount's rows, so a closed
   * handle may use it on a read revocation. */
  eraseOwnRow?(): Promise<void>
}
// Raw native payload matches the server limit; base64 and journal metadata use a larger encoded budget.
export const MAX_NATIVE_BYTES = 32 * 1024 * 1024
/** A workbook Sheet's file, compressed as the editor wrote it: the server's limit. */
export const MAX_WORKBOOK_BYTES = GRIDCRAFT_MAX_FILE_BYTES
/**
 * How an application keeps a draft as a file: its formats, their limit and the signature the bytes
 * start with. An application without one keeps only its native document.
 */
export interface DraftFileAdapter { formats: readonly string[]; maxBytes: number; signature(bytes: Uint8Array): boolean }
const DRAFT_FILES: Record<string, DraftFileAdapter> = { gridcraft: GRIDCRAFT_DRAFT_FILE }
export const draftFileAdapter = (applicationId: string): DraftFileAdapter | undefined => Object.prototype.hasOwnProperty.call(DRAFT_FILES, applicationId) ? DRAFT_FILES[applicationId] : undefined
// Legacy encoded rows remain readable. Workbook files now use a separate sealed Blob in the same row.
const MAX_ENCODED_BYTES = 96 * 1024 * 1024
const MAX_MARKED_ROW = 4 * 1024 * 1024
export const validWorkbookFormat = (format: unknown): format is NativeFileFormat => format === "xlsx" || format === "xlsm"
const fail = () => new DocumentStorageError("Private native draft storage is unavailable; keep a recovery copy.")
const identifier = (s: unknown): s is string => typeof s === "string" && s.length > 0 && s.length <= 256 && !s.includes("\0")
export function validNativeVersion(value: unknown): value is string {
  return typeof value === "string" && /^(0|[1-9][0-9]{0,18})$/.test(value) && BigInt(value) <= 9223372036854775807n
}
function validDraftMetadata(d: Omit<NativeDraft, "bytes">): boolean {
  return identifier(d.applicationId) && identifier(d.enginePin) && identifier(d.sessionId)
    && validNativeVersion(d.baseVersion)
    && validNativeVersion(d.generation) && d.generation !== "0"
    && identifier(d.editorRevision)
    && (d.lossy === undefined || validLossy(d))
    && (d.incomplete === undefined || d.incomplete === true)
    && (d.touched === undefined || d.format !== undefined && validTouched(d.touched))
    && (d.touchedBase === undefined || d.touched !== undefined && validNativeVersion(d.touchedBase) && d.touchedBase !== "0" && BigInt(d.touchedBase) < BigInt(d.baseVersion))
}
export function validNativeDraft(d: NativeDraft): boolean {
  return validDraftMetadata(d) && d.bytes instanceof Uint8Array
    && (d.format === undefined ? d.bytes.byteLength <= MAX_NATIVE_BYTES : validDraftFile(d))
    && (d.lossy === undefined || d.bytes.byteLength > 0)
}
/** The server's bounds of X-Craft-Touched: at most 2000 addresses and 64 KiB. */
const MAX_TOUCHED = 2000, MAX_TOUCHED_BYTES = 64 * 1024
function validTouched(touched: unknown): touched is string[] | "unknown" {
  if (touched === "unknown") return true
  return Array.isArray(touched) && touched.length <= MAX_TOUCHED && touched.every(a => typeof a === "string" && a.length > 0 && a.length <= 512 && !a.includes("\0"))
    && JSON.stringify(touched).length <= MAX_TOUCHED_BYTES
}
/** Both sets of changed cells: unknown when either is, or when together they pass the server's bounds. */
export function unionTouched(a: string[] | "unknown" | undefined, b: string[] | "unknown" | undefined): string[] | "unknown" | undefined {
  if (a === undefined || b === undefined) return a ?? b
  if (a === "unknown" || b === "unknown") return "unknown"
  const all = [...new Set([...a, ...b])]
  return validTouched(all) ? all : "unknown"
}
// A file draft as its application's adapter describes it. The empty probe of a session passes.
function validDraftFile(d: NativeDraft): boolean {
  const file = draftFileAdapter(d.applicationId)
  return file !== undefined && file.formats.includes(d.format as string) && d.bytes.byteLength <= file.maxBytes && (d.bytes.byteLength === 0 || file.signature(d.bytes))
}
const MAX_LOSSY_PARTS = 32
function validLossy(d: Omit<NativeDraft, "bytes">): boolean {
  const parts = d.lossy
  return d.format !== undefined && Array.isArray(parts) && parts.length >= 1 && parts.length <= MAX_LOSSY_PARTS
    && parts.every(p => p !== null && typeof p === "object" && Object.keys(p).length === 2 && typeof p.code === "string" && /^[a-z][a-z0-9_]{0,63}$/.test(p.code) && Number.isSafeInteger(p.count) && p.count > 0)
}
// Capture metadata before waiting for the journal queue. A file's digest is
// part of the row identity, so a late ACK cannot retire a different export.
function encode(draft: NativeDraft, overlap?: SheetRange[]): string {
  if (!validNativeDraft(draft)) throw fail()
  let binary = ""
  if (!draft.format) {
    for (let i = 0; i < draft.bytes.length; i += 32768) binary += String.fromCharCode(...draft.bytes.subarray(i, i + 32768))
  }
  return JSON.stringify({
    kind: "native-whole-document-v1", applicationId: draft.applicationId, enginePin: draft.enginePin,
    baseVersion: draft.baseVersion, generation: draft.generation, sessionId: draft.sessionId, editorRevision: draft.editorRevision,
    ...(draft.format ? { format: draft.format } : { nativeBase64: btoa(binary) }),
    ...(draft.lossy ? { lossy: draft.lossy.map(p => ({ code: p.code, count: p.count })) } : {}),
    ...(draft.incomplete ? { incomplete: true } : {}),
    touched: draft.touched, touchedBase: draft.touchedBase, overlap,
  })
}
function withDigest(encoded: string, hash?: string) {
  return hash ? `${encoded.slice(0, -1)},"workbookHash":${JSON.stringify(hash)}}` : encoded
}
export async function nativeDraftDigest(bytes: Uint8Array) {
  const digest = await crypto.subtle.digest("SHA-256", bytes as BufferSource)
  return btoa(String.fromCharCode(...new Uint8Array(digest)))
}
// A row is retired by its content: which cells a save named (Keep mine names them all) is no part of it.
const content = (draft: NativeDraft): NativeDraft => { const { touched: _touched, touchedBase: _base, ...rest } = draft; return rest }
// The time of a row's capture, added to its stored form only: `confirm` compares the row without it.
const stamped = (encoded: string, at: number) => `${encoded.slice(0, -1)},"savedAt":${at}}`
// A stored list that is no longer valid never costs the draft itself: its changes are then unknown.
function touchedOf(value: { touched?: unknown; touchedBase?: unknown; baseVersion?: unknown; format?: unknown }): Pick<NativeDraft, "touched" | "touchedBase"> {
  if (value.touched === undefined || value.format === undefined) return {}
  if (!validTouched(value.touched)) return { touched: "unknown" }
  const base = value.touchedBase
  return { touched: value.touched, ...(base === undefined ? {} : validNativeVersion(base) && base !== "0" && validNativeVersion(value.baseVersion) && BigInt(base) < BigInt(value.baseVersion) ? { touchedBase: base } : { touched: "unknown" }) }
}
function decodeMetadata(snapshot: string) {
  if (snapshot.length > MAX_ENCODED_BYTES) throw fail()
  const value = JSON.parse(snapshot)
  if (value?.kind !== "native-whole-document-v1") throw fail()
  const draft: Omit<NativeDraft, "bytes"> = {
    applicationId: value.applicationId, enginePin: value.enginePin, sessionId: value.sessionId,
    baseVersion: value.baseVersion, generation: value.generation, editorRevision: value.editorRevision,
    ...(value.format !== undefined ? { format: value.format } : {}),
    ...(value.lossy !== undefined ? { lossy: value.lossy } : {}), ...(value.incomplete !== undefined ? { incomplete: value.incomplete } : {}), ...touchedOf(value),
  }
  const overlap = value.overlap === undefined ? undefined : sheetRanges(value.overlap, SHEET_MERGE_RANGE_LIMIT)
  if (!validDraftMetadata(draft) || (value.overlap !== undefined && (!overlap?.length || draft.applicationId !== "gridcraft" || !draft.format))) throw fail()
  const savedAt = Number.isSafeInteger(value.savedAt) && value.savedAt > 0 ? value.savedAt as number : undefined
  const actions = draft.lossy ? ["download"] as const : ["compare", "copy"] as const
  return { value, draft, details: { actions, ...(overlap ? { overlap } : {}), ...(savedAt ? { savedAt } : {}) } }
}

function workbookEntry(source: NonNullable<NativeRecovery["source"]>, size: number): NativeRecoveryEntry {
  const { value, draft, details } = decodeMetadata(source.snapshot)
  if (!Number.isSafeInteger(size) || size < 2 || size > MAX_WORKBOOK_BYTES || draft.applicationId !== "gridcraft" || !validWorkbookFormat(draft.format)
    || typeof value.workbookHash !== "string" || !/^[A-Za-z0-9+/]{43}=$/.test(value.workbookHash)) throw fail()
  return { ...details, draft, source, workbookHash: value.workbookHash }
}

async function decode(source: NonNullable<NativeRecovery["source"]>, workbook?: Blob): Promise<NativeRecovery | null> {
  try {
    const { value, draft, details } = decodeMetadata(source.snapshot)
    if (workbook && workbook.size > MAX_WORKBOOK_BYTES) throw fail()
    if (!workbook && typeof value.nativeBase64 !== "string") return null
    const bytes = workbook ? new Uint8Array(await workbook.arrayBuffer()) : Uint8Array.from(atob(value.nativeBase64), c => c.charCodeAt(0))
    if (workbook && (!validWorkbookFormat(draft.format) || await nativeDraftDigest(bytes) !== value.workbookHash)) throw fail()
    if (!validNativeDraft({ ...draft, bytes })) throw fail()
    return { ...details, source, draft: { ...draft, bytes } }
  } catch (error) { if (workbook) throw error; return null }
}

export function recoveryIndex(journal: NativeDraftJournal) {
  return journal.recoveryIndex?.() ?? journal.recovery()
}

/** Existing private IDB journal, with a separate row per mounted tab. Recovery
 * is data for compare/copy only; it never creates a write or adopts a lease. */
export async function openNativeDraftJournal(scope: { human: string; workspace: string; page: string; applicationId: string }, options?: { signal?: AbortSignal }): Promise<NativeDraftJournal> {
  scope = { ...scope }
  if (![scope.human, scope.workspace, scope.page, scope.applicationId].every(identifier)) throw fail()
  const id = `native:${randomUUIDv4()}`
  let active = true, closed = false, closing = false, revoking = false
  // `current`: this mount's row as stored (with its time); `currentDraft`: the same row without it, as `confirm` encodes it.
  let current: string | undefined, currentDraft: string | undefined
  const archives = new Set<string>()
  let store: Awaited<ReturnType<typeof openDocumentDrafts>> | undefined
  let opening: Promise<Awaited<ReturnType<typeof openDocumentDrafts>>> | undefined
  let tail = Promise.resolve()
  let retired: Promise<void> | undefined, purged: Promise<void> | undefined
  let unregister = () => {}
  const listeners = new Set<() => void>()
  const closeStore = () => { if (!closed && store) { closed = true; store.close() } }
  const retire = () => {
    if (retired) return retired
    active = false
    unregister()
    retired = Promise.resolve(opening).catch(() => {}).then(() => tail)
    for (const listener of listeners) { try { listener() } catch { /* Observer failures cannot block privacy retirement. */ } }
    return retired
  }
  const close = () => {
    if (revoking) return purged!
    closing = true
    return retire().then(closeStore)
  }
  unregister = registerDocumentDraftWriter(scope.human, close, { storage: true, hasDraft: () => current !== undefined || archives.size > 0 })
  try {
    if (!active) throw fail()
    opening = openDocumentDrafts(scope.human, scope.workspace, scope.page, { maxDraftBytes: MAX_ENCODED_BYTES, requireExclusive: true, signal: options?.signal })
    store = await opening
    if (!active || !store.exclusive) { closeStore(); throw fail() }
  } catch (error) { active = false; unregister(); closeStore(); throw error }
  const journal = store
  function enqueue<T>(fn: () => Promise<T>): Promise<T> {
    if (!active) return Promise.reject(fail())
    const work = tail.then(async () => { if (!active) throw fail(); return fn() })
    tail = work.then(() => {}, () => {})
    return work.then(value => { if (!active) throw fail(); return value })
  }
  const exactRow = async (source: NonNullable<NativeRecovery["source"]>, metadataOnly: boolean) => {
    const rows = await journal.load({ row: { schema: 1, epoch: "native-v1", id: source.id }, metadataOnly })
    return rows.find(row => row.id === source.id && row.snapshot === source.snapshot && row.schema === 1 && row.epoch === "native-v1")
  }
  async function list(metadataOnly: false): Promise<NativeRecovery[]>
  async function list(metadataOnly: true): Promise<NativeRecoveryEntry[]>
  async function list(metadataOnly: boolean): Promise<NativeRecoveryEntry[]> {
    const recovered: NativeRecoveryEntry[] = []
    for (const row of await journal.load({ metadataOnly })) {
      if (row.id === id || row.schema !== 1 || row.epoch !== "native-v1") continue
      const source = { id: row.id, snapshot: row.snapshot }
      const entry = row.workbookSize !== undefined ? workbookEntry(source, row.workbookSize) : await decode(source, row.workbook)
      if (entry?.draft.applicationId === scope.applicationId) recovered.push(row.proven === undefined || entry.draft.incomplete ? entry : { ...entry, proven: row.proven })
    }
    return recovered
  }
  return {
    persist(draft, final, capturedAt = Date.now()) {
      if (!active || draft.applicationId !== scope.applicationId) return Promise.reject(fail())
      const encoded = encode(draft)
      const plain = draft.touched === undefined ? encoded : encode(content(draft))
      const workbook = draft.format ? new Blob([draft.bytes as BlobPart]) : undefined
      const digest = workbook && nativeDraftDigest(draft.bytes)
      return enqueue(async () => {
        const hash = await digest
        const snapshot = stamped(withDigest(encoded, hash), capturedAt)
        const copy = await journal.put({ id, schema: 1, epoch: "native-v1", update: "", attempted: true, snapshot, workbook }, { final })
        current = snapshot; currentDraft = withDigest(plain, hash)
        return copy
      })
    },
    prove: (copy, stands = () => true) => enqueue(async () => current !== undefined && stands() && await journal.prove?.(id, copy, true) === true),
    // A Word document is text in its row: writing a large one again for a mark would hold up the typing. A workbook is
    // a file beside its row. Every offer warns of later typing whatever the mark says, and no mark starts a restore.
    disprove: copy => enqueue(async () => { if (current !== undefined && current.length <= MAX_MARKED_ROW) await journal.prove?.(id, copy, false) }),
    confirm: (draft) => {
      if (!active) return Promise.reject(fail())
      const encoded = encode(content(draft))
      const digest = draft.format ? nativeDraftDigest(draft.bytes) : undefined
      return enqueue(async () => {
        if (current !== undefined && currentDraft === withDigest(encoded, await digest)) {
          await journal.remove(id)
          current = undefined
          currentDraft = undefined
        }
      })
    },
    archiveConflict(draft, ranges, capturedAt = Date.now()) {
      const overlap = sheetRanges(ranges, SHEET_MERGE_RANGE_LIMIT)
      if (!active || draft.applicationId !== scope.applicationId || draft.applicationId !== "gridcraft" || !draft.format || !overlap?.length) return Promise.reject(fail())
      const archiveId = `native:conflict:${randomUUIDv4()}`
      const encoded = encode(draft, overlap)
      const workbook = new Blob([draft.bytes as BlobPart])
      const digest = nativeDraftDigest(draft.bytes)
      return enqueue(async () => {
        const snapshot = stamped(withDigest(encoded, await digest), capturedAt)
        await journal.put({ id: archiveId, schema: 1, epoch: "native-v1", update: "", attempted: true, snapshot, workbook })
        archives.add(archiveId)
        return workbookEntry({ id: archiveId, snapshot }, workbook.size)
      })
    },
    discardRecovered(recovery) {
      const source = recovery.source
      if (!source || source.id === id) return Promise.resolve()
      return enqueue(async () => {
        if (!journal.exclusive) return
        const row = await exactRow(source, true)
        if (row) { await journal.remove(row.id); archives.delete(row.id) }
      })
    },
    recovery: () => enqueue(() => list(false)),
    recoveryIndex: () => enqueue(() => list(true)),
    readRecovery(entry) {
      return enqueue(async () => {
        if (!entry.source || entry.source.id === id) throw fail()
        const row = await exactRow(entry.source, false)
        if (!row) throw fail()
        const recovered = await decode(entry.source, row.workbook)
        if (!recovered || recovered.draft.applicationId !== scope.applicationId) throw fail()
        return recovered.draft
      })
    },
    onRetire(listener) {
      if (!active) listener()
      else listeners.add(listener)
      return () => { listeners.delete(listener) }
    },
    close,
    eraseOwnRow() {
      // Writes already queued finish first; a retired handle accepts no more.
      return retire().then(async () => {
        await Promise.all([id, ...archives].map(rowId => removeDocumentDraftRow(scope.human, scope.workspace, scope.page, { schema: 1, epoch: "native-v1", id: rowId })))
        current = undefined; currentDraft = undefined; archives.clear()
      }).finally(closeStore)
    },
    revokeRead() {
      if (purged) return purged
      // An old closed mount has no live admission to erase a fresh mount.
      if (closing || !active) return Promise.reject(fail())
      revoking = true
      let complete!: () => void, reject!: (cause: unknown) => void
      purged = new Promise<void>((resolve, fail) => { complete = resolve; reject = fail })
      // Install the promise before observers run, so a reentrant close joins
      // this purge and cannot release the exclusive Page lock prematurely.
      void retire().then(() => purgeDocumentDrafts(scope.human, scope.workspace, scope.page)).then(
        () => { closeStore(); complete() },
        error => { closeStore(); reject(error) },
      )
      return purged
    },
  }
}

/** The drafts an earlier editor of this page left in this browser, read without editing: the journal is
 * opened (exclusively, so no live tab's row is read), read and closed again. Nothing is written or erased.
 * Empty where this browser cannot lock its draft storage, or another tab of it holds the page. */
export async function peekNativeRecovery(scope: { human: string; workspace: string; page: string; applicationId: string }, options?: { signal?: AbortSignal }): Promise<NativeRecoveryEntry[]> {
  if (typeof navigator === "undefined" || !navigator.locks) return []
  const journal = await openNativeDraftJournal(scope, options)
  try { return await recoveryIndex(journal) } finally { await journal.close().catch(() => {}) }
}
