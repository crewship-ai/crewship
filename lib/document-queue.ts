import { randomUUIDv4 } from "@/lib/random-id"
import { isSignOutRow, pendingSignOutRoots, signOutRowKey } from "./document-draft-sign-out"
import { noAnswer } from "./draft-storage-wait"
import { isSealedLocalDraft, MAX_SEALED_WORKBOOK } from "./local-draft-seal"

/** Private, browser-local recovery journal. It never grants replay authority. */
export interface DocumentDraft {
  id: string
  update: string
  attempted: boolean
  schema: number
  epoch: string
  snapshot: string
  workbook?: Blob
  /** Authenticated attachment length when only listing protected rows. */
  workbookSize?: number
  /** Read only: set by `prove`, for this very write of the row. Writing the row again starts without it. False:
   * something followed this write. */
  proven?: boolean
  baselineRev?: number
  request?: { id: string; update: string; schema: number; epoch: string; kind: string; page_id?: string }
}
export interface DocumentDraftStore {
  load(options?: { row?: Pick<DocumentDraft, "schema" | "epoch" | "id">; metadataOnly?: boolean }): Promise<DocumentDraft[]>
  /** `final`: the editor's last capture as it retires, not a new edit. */
  /** Answers the number of this write, which no other write has. */
  put(draft: DocumentDraft, options?: { final?: boolean }): Promise<string | void>
  /** Marks the row in one transaction, only while it is still the write `revision`. False: it is not. */
  prove?(id: string, revision: string, proven: boolean): Promise<boolean>
  remove(id: string): Promise<void>
  close(): void
  /** True when this tab holds the Page's journal lock, so every row in it is an orphan. */
  exclusive: boolean
}
export class DocumentStorageError extends Error {}
/** The browser has no room for the draft; every other failure stays a DocumentStorageError. */
export class DocumentStorageFull extends DocumentStorageError { override name = "QuotaExceededError" }
/** Another tab of this browser is the active writer of this Page's journal. */
export class DocumentStorageBusy extends DocumentStorageError {}
/** A browser that never answers an open (blocked profile, stuck upgrade) must not stall the editor. */
export const STORAGE_OPEN_TIMEOUT_MS = 2000
export const STORAGE_LOCK_WAIT_MS = 1000
const message = "Private document storage is unavailable. Changes are unsaved; recover your draft."

/** Reuse the browser-storage deadline for transactions as well as opening.
 * Abort the actual transaction before releasing a privacy barrier: a rejected
 * promise alone would still permit a late write after the final purge. */
function boundDraftTransaction(tx: IDBTransaction, complete: () => void, reject: (cause: Error) => void): () => void {
  let settled = false, full = false
  const finish = (ok: boolean) => {
    if (settled) return
    settled = true; clearTimeout(timer)
    if (ok) complete()
    else reject(full || tx.error?.name === "QuotaExceededError" ? new DocumentStorageFull(message) : new DocumentStorageError(message))
  }
  const abort = () => {
    if (settled) return
    // InvalidStateError means the native transaction has already finished.
    try { tx.abort() } catch { /* Already committed or aborted. */ }
    finish(false)
  }
  const timer = setTimeout(abort, STORAGE_OPEN_TIMEOUT_MS)
  tx.oncomplete = () => finish(true)
  tx.onabort = () => finish(false)
  tx.onerror = event => { full = (event?.target as IDBRequest | null)?.error?.name === "QuotaExceededError"; abort() }
  return abort
}

/** Encoded row budget, including legacy snapshots. Sealed workbook Blobs have their own bound. */
export const MAX_DRAFT_STORE_BYTES = 128 * 1024 * 1024

export async function openDocumentDrafts(human: string, workspace: string, page: string, options?: { maxDraftBytes?: number; requireExclusive?: boolean; signal?: AbortSignal }): Promise<DocumentDraftStore> {
  const maxDraftBytes = options?.maxDraftBytes ?? 4 * 1024 * 1024
  const requireExclusive = options?.requireExclusive === true
  // A caller that gave up (#5104): stop waiting, release what this open holds.
  const signal = options?.signal
  if (signal?.aborted) throw new DocumentStorageError(message)
  if (!Number.isSafeInteger(maxDraftBytes) || maxDraftBytes < 1 || maxDraftBytes > MAX_DRAFT_STORE_BYTES) throw new DocumentStorageError(message)
  if (!human || !workspace || !page || typeof indexedDB === "undefined") throw new DocumentStorageError(message)
  const owner = JSON.stringify([human, workspace, page])
  // Native journals require a real non-queued lock. Legacy callers retain
  // their remount wait and non-exclusive fallback.
  if (requireExclusive && (typeof navigator === "undefined" || !navigator.locks)) throw new DocumentStorageError(message)
  // One live writer per Page: rows in a journal that is free are orphans of a
  // closed tab and may be offered as recovery; rows of an active tab never are.
  let releaseLock: (() => void) | undefined
  if (typeof navigator !== "undefined" && navigator.locks) {
    // Wait briefly: a same-tab remount releases its own lock a moment after the
    // new instance starts. Only a lock that stays held is another live tab.
    const wait = new AbortController()
    let accepting = true
    let onAbort = () => {}
    const outcome = await new Promise<{ release: () => void } | "busy" | "none" | "aborted">(resolve => {
      const finish = (value: { release: () => void } | "busy" | "none" | "aborted") => {
        if (!accepting) return
        accepting = false; clearTimeout(timer); resolve(value)
      }
      const timer = setTimeout(() => { finish(requireExclusive ? "none" : "busy"); wait.abort() }, STORAGE_LOCK_WAIT_MS)
      onAbort = () => { finish("aborted"); wait.abort() }
      signal?.addEventListener("abort", onAbort, { once: true })
      const refused = (cause: unknown) => {
        // A refused request (SecurityError, ...) means no lock is available, not that another tab holds one.
        finish(cause instanceof DOMException && cause.name === "AbortError" ? "busy" : "none")
      }
      try {
        // The Web Locks specification forbids signal together with ifAvailable.
        navigator.locks.request(`crewship-document-drafts:${owner}`, requireExclusive ? { ifAvailable: true } : { signal: wait.signal }, lock => {
          if (!accepting) return Promise.resolve() // A late grant releases immediately after our deadline.
          if (!lock) { finish("busy"); return Promise.resolve() }
          return new Promise<void>(release => finish({ release }))
        }).catch(refused)
      } catch (cause) { refused(cause) }
    })
    signal?.removeEventListener("abort", onAbort)
    if (outcome === "aborted") throw new DocumentStorageError(message)
    if (outcome === "busy") throw new DocumentStorageBusy("Another tab is editing this document; its local draft is not available here.")
    if (outcome !== "none") releaseLock = outcome.release
    else if (requireExclusive) throw new DocumentStorageError(message)
  }
  if (signal?.aborted) { releaseLock?.(); throw new DocumentStorageError(message) }
  let dropOpen = () => {}
  const db = await new Promise<IDBDatabase>((resolve, reject) => {
    let settled = false
    const timer = setTimeout(() => { settled = true; reject(new DocumentStorageError(message)) }, STORAGE_OPEN_TIMEOUT_MS)
    const fail = () => { if (settled) return; settled = true; clearTimeout(timer); reject(new DocumentStorageError(message)) }
    dropOpen = fail
    signal?.addEventListener("abort", fail, { once: true })
    try {
      const request = indexedDB.open("crewship-document-drafts", 1)
      request.onupgradeneeded = () => request.result.createObjectStore("drafts", { keyPath: "key" })
      request.onerror = fail
      request.onblocked = fail
      request.onsuccess = () => {
        // Arrived after the timeout: nobody will use it.
        if (settled) { request.result.close(); return }
        settled = true; clearTimeout(timer); resolve(request.result)
      }
    } catch { fail() }
  }).catch(() => { releaseLock?.(); throw new DocumentStorageError(message) })
    .finally(() => signal?.removeEventListener("abort", dropOpen))
  if (signal?.aborted) { db.close(); releaseLock?.(); throw new DocumentStorageError(message) }
  db.onversionchange = () => db.close()
  const keys = new Map<string, [string, string]>()
  function transaction<T>(mode: IDBTransactionMode, action: (store: IDBObjectStore) => IDBRequest<T>): Promise<T> {
    return new Promise((resolve, reject) => {
      let abort = () => {}
      try {
        const tx = db.transaction("drafts", mode, { durability: "strict" })
        let request: IDBRequest<T>
        abort = boundDraftTransaction(tx, () => resolve(request.result), reject)
        request = action(tx.objectStore("drafts"))
      } catch { abort(); reject(new DocumentStorageError(message)) }
    })
  }
  return {
    async load({ row } = {}) {
      // The compound prefix keeps other people, workspaces and Pages out of
      // this read, including drafts from another tab of the same document.
      // A transaction that never completes must not keep the caller polling.
      let timer: ReturnType<typeof setTimeout> | undefined
      const expired = new Promise<never>((_, reject) => { timer = setTimeout(() => reject(new DocumentStorageError(message)), STORAGE_OPEN_TIMEOUT_MS) })
      try {
        const range = row ? IDBKeyRange.only([owner, JSON.stringify([row.schema, row.epoch, row.id])]) : IDBKeyRange.bound([owner, ""], [owner, "\uffff"])
        const rows = await Promise.race([transaction("readonly", store => store.getAll(range)), expired])
        return rows.map((row: { key: [string,string]; draft: DocumentDraft; proven?: unknown }) => {
          keys.set(row.draft.id,row.key)
          const { proven: _claimed, ...draft } = row.draft
          return typeof row.proven === "boolean" ? { ...draft, proven: row.proven } : draft
        })
      } finally { clearTimeout(timer) }
    },
    async put(draft, how) {
      // Bound each journal row before structured cloning large editor state.
      if (draft.workbook && (!(draft.workbook instanceof Blob) || draft.workbook.size > MAX_SEALED_WORKBOOK || draft.epoch !== "native-v1" || !isSealedLocalDraft(draft.snapshot))) throw new DocumentStorageError(message)
      const serialized = JSON.stringify(draft)
      if (serialized.length > maxDraftBytes || (options?.maxDraftBytes !== undefined && new TextEncoder().encode(serialized).byteLength > maxDraftBytes)) throw new DocumentStorageError(message)
      const key: [string,string] = [owner,JSON.stringify([draft.schema,draft.epoch,draft.id])]
      const revision = randomUUIDv4(), row = JSON.stringify(key)
      if (!how?.final) {
        ownRoots.set(row, revision)
        await transaction("readwrite", store => store.put({ key, draft, revision }))
      } else await transaction("readwrite", store => {
        const previous = store.get(key), intent = store.get(signOutRowKey(human))
        intent.onsuccess = () => {
          const root: string | undefined = previous.result?.finalRoot ?? previous.result?.revision ?? ownRoots.get(row)
          // The person already confirmed erasing this chain: nothing to keep.
          if (root && (intent.result?.roots?.includes(root) || pendingSignOutRoots(human).includes(root))) { store.delete(key); return }
          ownRoots.set(row, root ?? revision)
          store.put({ key, draft, revision, ...(root ? { finalRoot: root } : {}) })
        }
        return intent
      })
      keys.set(draft.id,key)
      return revision
    },
    async prove(id, revision, proven) {
      const key = keys.get(id)
      if (!key) return false
      let same = false
      await transaction("readwrite", store => {
        const stored = store.get(key)
        stored.onsuccess = () => {
          const row = stored.result
          same = row?.revision === revision
          if (same && row.proven !== proven) store.put({ ...row, proven })
        }
        return stored
      })
      return same
    },
    async remove(id) {
      const key = keys.get(id)
      if (!key) throw new DocumentStorageError(message)
      await transaction("readwrite", store => store.delete(key))
      keys.delete(id)
    },
    exclusive: Boolean(releaseLock),
    close() { db.close(); releaseLock?.() },
  }
}

// Auth transitions retire mounted writers synchronously, before any asynchronous
// storage operation. A late mount from the old principal is retired too.
interface DraftWriter { human: string; retire: () => Promise<void>; suspend: () => Promise<void>; storage: boolean; hasDraft: () => boolean }
const draftWriters = new Map<symbol, DraftWriter>()
let journalHuman: string | null | undefined
let identityPurge = Promise.resolve()
export function registerDocumentDraftWriter(human: string, retire: () => Promise<void>, options?: { suspend?: () => Promise<void>; storage?: boolean; hasDraft?: () => boolean }): () => void {
  if (journalHuman !== undefined && human !== journalHuman) {
    void retire().catch(() => {})
    return () => {}
  }
  const key = Symbol()
  draftWriters.set(key, { human, retire, suspend: options?.suspend ?? retire, storage: options?.storage === true, hasDraft: options?.hasDraft ?? (() => false) })
  return () => { draftWriters.delete(key) }
}

/**
 * Privacy purge, independent of any open store or Page lock. The journal holds
 * snapshots of private Documents, so access loss (a Page denial) and sign-out
 * or an identity change delete the rows themselves, not only what is on screen.
 * Best effort: unavailable storage cannot be cleaned and must not block the caller.
 */
async function purgeRows(range: () => IDBKeyRange | undefined, owns: (owner: string) => boolean): Promise<void> {
  if (typeof indexedDB === "undefined") return
  try {
    const db = await new Promise<IDBDatabase>((resolve, reject) => {
      let settled = false
      const fail = () => { if (settled) return; settled = true; clearTimeout(timer); reject(new Error("open")) }
      const timer = setTimeout(fail, STORAGE_OPEN_TIMEOUT_MS)
      const request = indexedDB.open("crewship-document-drafts", 1)
      request.onupgradeneeded = () => request.result.createObjectStore("drafts", { keyPath: "key" })
      request.onerror = request.onblocked = fail
      request.onsuccess = () => {
        if (settled) { request.result.close(); return }
        settled = true; clearTimeout(timer); resolve(request.result)
      }
    })
    try {
      await new Promise<void>((resolve, reject) => {
        const tx = db.transaction("drafts", "readwrite")
        const abort = boundDraftTransaction(tx, resolve, reject)
        try {
          const cursor = tx.objectStore("drafts").openCursor(range())
          cursor.onsuccess = () => {
            try {
              const row = cursor.result
              if (!row) return
              const key = row.key as [string, string]
              if (!isSignOutRow(key[0]) && owns(key[0])) row.delete()
              row.continue()
            } catch { abort() }
          }
        } catch { abort() }
      })
    } finally { db.close() }
  } catch { /* Nothing more can be done for rows the browser will not let us delete. */ }
}
/** Deletes this Page's journal rows for one human and workspace. Best effort; never throws. */
export function purgeDocumentDrafts(human: string, workspace: string, page: string): Promise<void> {
  if (!human || !workspace || !page) return Promise.resolve()
  const owner = JSON.stringify([human, workspace, page])
  return purgeRows(() => IDBKeyRange.bound([owner, ""], [owner, "\uffff"]), () => true)
}
/**
 * Deletes every journal row not owned by `userId` (all rows when null: sign-out).
 * A shared browser never keeps one person's private text for the next sign-in.
 */
export function purgeOtherDocumentDrafts(userId: string | null): Promise<void> {
  journalHuman = userId
  const barriers: Promise<void>[] = []
  for (const [key, writer] of draftWriters) {
    if (userId !== null && writer.human === userId) continue
    draftWriters.delete(key)
    barriers.push(writer.retire())
  }
  // Serializing transitions prevents an older purge from deleting a new
  // principal's edits after that principal has been exposed by the auth hook.
  const drained = Promise.allSettled(barriers)
  identityPurge = identityPurge.catch(() => {}).then(() => drained).then(() => purgeRows(() => undefined, owner => {
    try { return !userId || JSON.parse(owner)[0] !== userId } catch { return true }
  }))
  return identityPurge
}

// An editor's final capture keeps the root revision of its chain: however many
// retirement writes follow one another, confirming any of them confirms the root.
// A real edit starts a new chain. The confirming tab may have erased the row
// first; what this tab last wrote there still names the root.
const ownRoots = new Map<string, string>()

/** Preserve rows on expiry/account replacement. Editors capture before journals close.
 * `answerMs`: how long the storage may take to answer. */
let suspensionInFlight: Promise<void> | undefined
export function suspendOtherDocumentDrafts(userId: string | null, answerMs?: number): Promise<void> {
  const previous = journalHuman
  journalHuman = userId
  const perform = () => {
    const retiring: Array<[symbol, DraftWriter]> = []
    for (const [key, writer] of draftWriters) {
      if (userId !== null && writer.human === userId && previous === userId) continue
      draftWriters.delete(key); retiring.push([key, writer])
    }
    const editors = retiring.filter(([, writer]) => !writer.storage), storage = retiring.filter(([, writer]) => writer.storage)
    const suspend = (writer: DraftWriter) => { try { return writer.suspend() } catch (error) { return Promise.reject(error) } }
    return Promise.allSettled(editors.map(([, writer]) => suspend(writer))).then(async results => {
      const failure = results.find(result => result.status === "rejected")
      if (failure?.status === "rejected") {
        for (let i = 0; i < editors.length; i++) if (results[i].status === "rejected") draftWriters.set(...editors[i])
        for (const item of storage) draftWriters.set(...item)
        throw failure.reason
      }
      const closed = await Promise.allSettled(storage.map(([, writer]) => suspend(writer)))
      for (let i = 0; i < closed.length; i++) if (closed[i].status === "rejected") draftWriters.set(...storage[i])
      const closeFailure = closed.find(result => result.status === "rejected")
      if (closeFailure?.status === "rejected") throw closeFailure.reason
      // Old builds stored plaintext. Only encrypted rows qualify for expiry
      // retention. Finish this strict transaction before exposing an identity.
      if (typeof indexedDB !== "undefined") await withDraftRows<void>("readwrite", (store, done) => {
        done(undefined)
        const cursor = store.openCursor()
        cursor.onsuccess = () => {
          const row = cursor.result; if (!row) return
          const value = row.value
          if (isSignOutRow(value.key[0])) { row.continue(); return }
          let human: unknown
          try { human = JSON.parse(value.key[0])[0] } catch { /* Unknown plaintext ownership is not retainable. */ }
          const sealed = typeof value.draft?.snapshot === "string" && isSealedLocalDraft(value.draft.snapshot) && value.draft.update === "" && !value.draft.request
          if ((!userId || human !== userId) && !sealed) row.delete()
          row.continue()
        }
      }, answerMs)
    })
  }
  // Start the first retirement synchronously. Later transitions select again
  // after it settles, so they cannot overlook a reinserted failed writer.
  const work = suspensionInFlight ? suspensionInFlight.catch(() => {}).then(perform) : perform()
  suspensionInFlight = identityPurge = work
  void work.then(() => { if (suspensionInFlight === work) suspensionInFlight = undefined }, () => { if (suspensionInFlight === work) suspensionInFlight = undefined })
  return work
}
export interface CapturedDocumentDraft { key: [string, string]; revision: string | null; /** The chain this revision belongs to. */ root?: string; draft?: string }
async function withDraftRows<T>(mode: IDBTransactionMode, action: (store: IDBObjectStore, done: (value: T) => void) => void, answerMs = STORAGE_OPEN_TIMEOUT_MS): Promise<T> {
  if (typeof indexedDB === "undefined") throw new DocumentStorageError(message)
  return new Promise<T>((resolve, reject) => {
    let settled = false, db: IDBDatabase | undefined, transaction: IDBTransaction | undefined, value: T
    const end = (error: Error) => { if (settled) return; settled = true; clearTimeout(timer); try { transaction?.abort() } catch { /* Already completed. */ }; db?.close(); reject(error) }
    const fail = () => end(new DocumentStorageError(message))
    const timer = setTimeout(() => end(noAnswer(new DocumentStorageError(message))), answerMs)
    const request = indexedDB.open("crewship-document-drafts", 1)
    request.onupgradeneeded = () => request.result.createObjectStore("drafts", { keyPath: "key" })
    request.onerror = request.onblocked = fail
    request.onsuccess = () => {
      db = request.result
      if (settled) { db.close(); return }
      try {
        transaction = db.transaction("drafts", mode, { durability: "strict" })
        transaction.onabort = transaction.onerror = fail
        transaction.oncomplete = () => { if (!settled) { settled = true; clearTimeout(timer); resolve(value) }; db?.close() }
        action(transaction.objectStore("drafts"), result => { value = result })
      } catch { fail() }
    }
  })
}
export function captureDocumentDrafts(human: string, workspace?: string, page?: string, answerMs?: number): Promise<CapturedDocumentDraft[]> {
  if (typeof indexedDB === "undefined") return Promise.resolve([])
  return withDraftRows("readwrite", (store, done) => {
    const rows: CapturedDocumentDraft[] = []; done(rows)
    const cursor = store.openCursor()
    cursor.onsuccess = () => {
      const row = cursor.result; if (!row) return
      const value = row.value
      try {
        const owner = JSON.parse(value.key[0])
        if (owner[0] === human && (!workspace || owner[1] === workspace) && (!page || owner[2] === page) && value.draft) {
          const revision = typeof value.revision === "string" ? value.revision : randomUUIDv4()
          if (!value.revision) row.update({...value, revision})
          rows.push({key:value.key, revision, root: value.finalRoot ?? revision})
        }
      } catch { /* Unknown legacy rows are preserved. */ }
      row.continue()
    }
  }, answerMs)
}
/** Deletes exactly one journal row by its full key, for a journal handle that
 * is already closed (#4348). It needs no Page lock: the key names one mount's
 * own row, so no other tab's or mount's row can match. Rejects when the
 * deletion is not confirmed. */
export function removeDocumentDraftRow(human: string, workspace: string, page: string, row: { schema: number; epoch: string; id: string }): Promise<void> {
  if (!human || !workspace || !page || !row.id) return Promise.reject(new DocumentStorageError(message))
  const key: [string, string] = [JSON.stringify([human, workspace, page]), JSON.stringify([row.schema, row.epoch, row.id])]
  return withDraftRows("readwrite", (store, done) => { done(undefined); store.delete(key) })
}
export function removeCapturedDocumentDrafts(rows: CapturedDocumentDraft[]): Promise<void> {
  if (!rows.length) return Promise.resolve()
  return withDraftRows("readwrite", (store, done) => {
    done(undefined)
    for (const row of rows) { const get = store.get(row.key); get.onsuccess = () => { if (row.revision !== null ? get.result?.revision === row.revision : get.result && !get.result.revision && JSON.stringify(get.result.draft) === row.draft) store.delete(row.key) } }
  })
}
