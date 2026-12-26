"use client"

import { randomUUIDv4 } from "@/lib/random-id"
import { createLocalDraftCipher, LocalDraftProtectionError, LocalDraftReadRevoked } from "@/lib/local-draft-seal"
import { openProtectedDocumentDrafts as openDocumentDrafts } from "@/lib/protected-document-drafts"

import { useCallback, useEffect, useMemo, useReducer, useRef, useState } from "react"
import * as Y from "yjs"
import { documentSchema } from "@/lib/documents/schema"
import { apiFetch } from "@/lib/api-fetch"
import { useSessionSafe } from "@/hooks/use-auth"
import { DocumentStorageError, DocumentStorageBusy, purgeDocumentDrafts, captureDocumentDrafts, removeCapturedDocumentDrafts, type CapturedDocumentDraft, registerDocumentDraftWriter, type DocumentDraft, type DocumentDraftStore } from "@/lib/document-queue"

import { useQueryClient } from "@tanstack/react-query"
import { verifyMutationReceipt, type DocumentState } from "@/lib/documents/contracts"
import { durabilityOf, initialSaveState, saveReducer, type SaveDurability } from "@/lib/editor-lifecycle/save-state"
import { createWriteQueue, UNPACED, type SendFailure } from "@/lib/editor-lifecycle/write-queue"
import { useLeaveGuard } from "@/lib/editor-lifecycle/use-leave-guard"
export type { DocumentState } from "@/lib/documents/contracts"

export const documentKeys = { all: (workspace: string) => ["page-document",workspace] as const, detail: (workspace: string, pageId: string, human: string) => ["page-document",workspace,pageId,human] as const }
/** Journal writes of edits that arrive in separate tasks are merged within this window; the barrier before a send never waits for it. */
const JOURNAL_COALESCE_MS = 200
export class UnconfirmedReceipt extends Error {}
/** The editor's shared content (the Collaboration field). */
const CONTENT_FIELD = "default"
/** Nothing is queued, yet the confirmed document lacks content this editor holds: never call that Saved (#5162). */
export const NOT_CONFIRMED = "Not confirmed · the saved document lacks changes in this editor. Download them before you reopen the document."
export function decodeUpdate(value: string): Uint8Array { return Uint8Array.from(atob(value), c => c.charCodeAt(0)) }
export function encodeUpdate(value: Uint8Array): string { let text = ""; for (const byte of value) text += String.fromCharCode(byte); return btoa(text) }
/** Where unsent work stands. Only "confirmed" means the server holds everything. */
export type DocumentDurability = SaveDurability
export class DocumentAPIError extends Error { constructor(message: string, public status: number, public code?: string) { super(message) } }
/**
 * One reading of a failed request for both the shared write queue and the poll loop, so
 * the queue halts exactly where the poll blocks. Only a document quota makes a 429 a
 * rejection; any other 429 (document_rate_limit, the general per-IP limiter) is retried.
 */
export function documentFailure(cause: unknown): SendFailure {
  if (cause instanceof UnconfirmedReceipt) return { kind: "unconfirmed" }
  if (!(cause instanceof DocumentAPIError)) return { kind: "offline" }
  if ([401, 403, 404].includes(cause.status)) return { kind: "denied" }
  if (cause.status === 409) return { kind: "conflict" }
  if ([400, 413, 422].includes(cause.status) || (cause.status === 429 && cause.code === "document_quota")) return { kind: "rejected" }
  if (cause.status === 429) return { kind: "rate-limited" }
  return { kind: "transient" }
}
export async function documentRequest<T>(workspace: string, slug: string, path = "", body?: unknown, signal?: AbortSignal): Promise<T> {
  const response = await apiFetch(`/api/v1/pages/${encodeURIComponent(slug)}/document${path}?workspace_id=${encodeURIComponent(workspace)}`, body === undefined ? {signal} : { signal, method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) })
  const value = await response.json().catch(() => null)
  if (!response.ok) throw new DocumentAPIError(value?.error ?? `Document request failed (${response.status}).`, response.status, value?.code)
  return value as T
}

/** Acknowledged updates are removed only after the API confirms them. Remote
 * updates merge into the same CRDT, never replace a locally edited JSON body. */
// Access loss also drops the unsent edits (they may quote the document), so
// say they were lost instead of only that access is gone.
const deniedStatus = (unsent: boolean) => unsent
  ? "Your latest edits were not saved: access to this document was removed."
  : "Document access is unavailable."

export function usePageDocument(workspace: string, slug: string, pageId: string, allowWrites = true) {
  const client = useQueryClient()
  const session = useSessionSafe()
  const human = session.status === "authenticated" ? session.data?.user.id ?? "" : ""
  const writesAllowed = useRef(allowWrites); writesAllowed.current = allowWrites
  const identity = JSON.stringify([human, workspace, pageId])
  const [activeIdentity, setActiveIdentity] = useState(identity)
  const current = Boolean(human) && activeIdentity === identity
  const endpoint = useRef(slug); endpoint.current = slug
  const doc = useMemo(() => new Y.Doc({ gc: false, guid: `${workspace}:${identity}` }), [workspace, identity])
  const [confirmed, setConfirmed] = useState<{identity:string;value:DocumentState}>()
  const state = current && confirmed?.identity === identity ? confirmed.value : undefined
  const setState = (value: DocumentState) => setConfirmed({identity,value})
  const [status, setStatus] = useState("Loading document…")
  const [error, setError] = useState<string>()
  // Pending writes, journal progress and receipts go through the shared save machine.
  const [save, dispatch] = useReducer(saveReducer, initialSaveState)
  const [recovery, setRecovery] = useState(false)
  const [denied, setDenied] = useState(false)
  // Browser storage is unusable (private mode, blocked, quota, hung): the server
  // read still works, edits are held in memory only and reported as unsaved.
  const [protectionReady, setProtectionReady] = useState(false)
  const [storageOff, setStorageOff] = useState(false)
  const [storageBusy, setStorageBusy] = useState(false)
  const [storageLockless, setStorageLockless] = useState(false)
  // Rows found in a journal this tab could not lock: owner unknown, so download-only until explicitly discarded.
  const [unverified, setUnverified] = useState<DocumentDraft[]>([])
  const [recoveredDrafts, setRecoveredDrafts] = useState<DocumentDraft[]>([])
  const hold = useCallback((drafts: DocumentDraft[], pending?: number) => { setRecoveredDrafts(drafts); dispatch({ type: "held", drafts: drafts.length, pending }) }, [])
  const discardRecovery = useRef<() => Promise<void>>(async () => {})
  const discardRecoveredDrafts = useCallback(() => discardRecovery.current(), [])
  const authorizationLost=useRef(false)
  // Deletes this Page's journal rows once any write in flight has settled; set by the active effect.
  const purgeJournal = useRef<() => void>(() => {})
  const checkReadAfterRefusal = useRef<() => Promise<void>>(async () => {})
  const deny = useCallback(() => {
    setConfirmed(undefined); setDenied(true); setUnverified([]); setRecovery(save.pending > 0)
    setStatus("Sign in again or reopen to verify access. Your private draft is retained.")
    void checkReadAfterRefusal.current().catch(() => {})
  }, [save.pending])
  useEffect(() => {
    setActiveIdentity(identity)
    setConfirmed(undefined)
    dispatch({ type: "reset" }); setStorageOff(false); setStorageBusy(false); setStorageLockless(false); setUnverified([]); setRecoveredDrafts([])
    discardRecovery.current = async () => {};
    purgeJournal.current = () => {}
    checkReadAfterRefusal.current = async () => {}
    authorizationLost.current=false
    setProtectionReady(false)
    setDenied(false);setRecovery(false);setStatus("Loading document…");setError(undefined)
    if (!human) return () => { doc.destroy() }
    const queryKey = documentKeys.detail(workspace,pageId,human)
    const controller = new AbortController()
    let requiredRev = 0
    let externalRefused = false
    let readLossSnapshot: CapturedDocumentDraft[] = []
    let active = true, retired = false, epoch: string | undefined, polling = false, blocked = false
    let storage: DocumentDraftStore | undefined, schema = 0, durableOff = false
    let journalBroken = false, unverifiedStaged: DocumentDraft[] | undefined, blockedOther = false, opening: Promise<void> | undefined, retryAt = 0, retryDelay = 5000, tried = false
    const stored = new Set<string>()
    // The content of the last confirmed read: "Saved" is said only while this editor shows exactly that.
    let serverText: string | undefined
    let unconfirmedReads = 0
    let restored: DocumentDraft[] = []
    // Bounded journal: one writer loop, one pending row per draft. Edits made
    // while a write is in flight coalesce into the next write of the same draft.
    const dirty = new Map<string, DocumentDraft>()
    let purging: Promise<void> | undefined
    let flushing: Promise<void> | undefined, inflight = 0
    const countWrites = () => { if (active) dispatch({ type: "journal", writes: dirty.size + inflight }) }
    // One batch per run: a snapshot is encoded once per batch, and edits arriving
    // in separate tasks wait for the next timer, so cost does not scale with keystrokes.
    let flushTimer: ReturnType<typeof setTimeout> | undefined
    const run = () => flushing = Promise.resolve().then(async () => {
      try {
        // Frozen at batch start: a row attempted while an earlier one is writing is written by the next batch, once.
        const rows = [...dirty.values()].map(draft => structuredClone(draft)); dirty.clear(); inflight = rows.length; countWrites()
        let snapshot: string | undefined
        for (const draft of rows) {
          if (retired || authorizationLost.current) break
          if (!storage) throw new DocumentStorageError("Private document storage is unavailable.")
          // The packet (update, request) of an attempted draft is never rewritten; only the recovery baseline is taken here.
          if (!draft.attempted || !draft.snapshot) draft.snapshot = snapshot ??= encodeUpdate(Y.encodeStateAsUpdate(doc))
          await storage.put(draft)
          inflight--
        }
      } catch (cause) {
        dirty.clear()
        // A denial already processed owns the status; a journal failure must not rewrite it.
        if (!active || authorizationLost.current) return
        journalBroken = true;blocked = blockedOther = true;dispatch({ type: "storage-unavailable", failed: true });setRecovery(true);setStatus("Private document storage failed · changes are unsaved")
        setError(cause instanceof Error ? cause.message : "Could not retain draft.")
        throw cause
      } finally { inflight = 0; flushing = undefined; countWrites(); if (dirty.size) schedule() }
    })
    function schedule() { flushTimer ??= setTimeout(() => { flushTimer = undefined; if (!flushing && dirty.size) void run().catch(() => {}) }, JOURNAL_COALESCE_MS) }
    /** The durable barrier: resolves only when every queued row has been written. */
    const flushAll = async () => {
      clearTimeout(flushTimer); flushTimer = undefined
      while (flushing || dirty.size) await (flushing ?? run())
    }
    const persist = (batch: DocumentDraft) => {
      if (retired || durableOff || authorizationLost.current) return
      stored.add(batch.id)
      dirty.set(batch.id, batch)
      countWrites()
      schedule()
    }
    // The journal is the queue's persistence hook. The 500 ms poll paces sends and words every failure.
    const queue = createWriteQueue<DocumentDraft>({
      pacing: UNPACED,
      persist: { put: persist, remove: async batch => { if (storage && stored.has(batch.id)) await storage.remove(batch.id) } },
      classify: documentFailure,
      duplicate: result => (result as { duplicate?: unknown } | null)?.duplicate === true,
      onEvent: event => { if (active) dispatch("pending" in event ? { ...event, pending: total() } : event) },
    })
    const local = (update: Uint8Array, origin: unknown) => {
      if (origin === "remote") return
      if (!queue.coalesce(last => { last.update = encodeUpdate(Y.mergeUpdates([decodeUpdate(last.update), update])) }))
        queue.enqueue({ id: randomUUIDv4(), update: encodeUpdate(update), attempted: false, schema, epoch: epoch ?? "", snapshot: "" })
      dispatch({ type: "edit", pending: total() }); setStatus("Saving…")
    }
    purgeJournal.current = () => {
      // After a denial nothing is written (persist and the writer check authorizationLost); the purge runs once
      // a write already in flight has settled, so it cannot bring a row back. Covers recovered and staged rows too.
      dirty.clear()
      purging = (flushing ?? Promise.resolve()).catch(() => {}).then(() => storage?.exclusive ? purgeDocumentDrafts(human, workspace, pageId) : removeCapturedDocumentDrafts(readLossSnapshot))
      void purging.catch(() => {})
    }
    checkReadAfterRefusal.current = async () => {
      externalRefused = blocked = blockedOther = true
      try {
        if (!storage?.exclusive) readLossSnapshot = await captureDocumentDrafts(human, workspace, pageId)
        const cipher = await createLocalDraftCipher({human, workspace, page:pageId}); cipher.close()
      } catch (cause) {
        if (active && cause instanceof LocalDraftReadRevoked) {
          authorizationLost.current = true; purgeJournal.current(); hold([])
          setStatus(deniedStatus(total() > 0))
        }
      }
    }
    doc.on("update", local)
    // Mobile browsers and tab closes may skip beforeunload: write what is queued, best effort.
    const hide = (event: Event) => { if (event.type === "pagehide" || document.visibilityState === "hidden") void flushAll().catch(() => {}) }
    window.addEventListener("pagehide", hide); document.addEventListener("visibilitychange", hide)
    const total = () => queue.size + restored.length
    const recount = () => dispatch({ type: "recount", pending: total() })
    function accept(next: DocumentState): boolean {
        if (!active || authorizationLost.current || externalRefused) return false
        if (next.rev < requiredRev) throw new Error("The acknowledged revision is not yet available. Your update is confirmed; refreshing saved content.")
        recount()
        if (!Number.isSafeInteger(next.rev) || next.rev<0 || typeof next.epoch!=="string" || !next.epoch || next.epoch.length>256 || typeof next.snapshot!=="string" || typeof next.can_write!=="boolean" || (next.updates!==undefined && (!Array.isArray(next.updates) || next.updates.some(update=>typeof update!=="string")))) throw new DocumentAPIError("Invalid confirmed document metadata; content preserved.",400)
        if (![1,2,3,4,5,6].includes(next.schema)) { blocked = blockedOther = true; setRecovery(queue.size > 0); setDenied(true); setStatus("This document needs a newer editor."); return false }
        if (next.page_id !== pageId) throw new DocumentAPIError("The original Page identity changed. Recover your draft before reopening.",409)
        let remote: Y.Doc | undefined, confirmedText: string
        try { const loaded = documentSchema.load(next.snapshot); if (!(loaded instanceof Y.Doc)) throw new Error("Invalid document binary type"); remote=loaded; for (const update of next.updates ?? []) Y.applyUpdate(loaded,decodeUpdate(update)); documentSchema.validate(loaded,next.schema); confirmedText = loaded.getXmlFragment(CONTENT_FIELD).toString() } catch(cause) { throw new DocumentAPIError(cause instanceof Error ? `Confirmed document content rejected: ${cause.message}` : "Confirmed document content rejected.",400) } finally { remote?.destroy() }
        if (epoch !== undefined && next.epoch !== epoch) {
          // An opaque epoch change invalidates earlier attempts. Never replay a draft automatically.
          blocked = blockedOther = true; setRecovery(true); setStatus("Document needs to be reopened. Recover your draft first."); return false
        }
        epoch = next.epoch
        schema = next.schema
        serverText = confirmedText
        if (next.snapshot) Y.applyUpdate(doc, decodeUpdate(next.snapshot), "remote")
        for (const update of next.updates ?? []) Y.applyUpdate(doc, decodeUpdate(update), "remote")
        setState(next)
        dispatch({ type: "opened", canWrite: next.can_write })
        if (!next.can_write && queue.size) { blocked = blockedOther = true; setRecovery(true); setStatus("Write access changed. Recover your unsaved draft."); return false }
        return true
    }
    const read = () => client.fetchQuery({queryKey,staleTime:0,gcTime:0,retry:false,queryFn:({signal})=>documentRequest<DocumentState>(workspace,endpoint.current,"",undefined,signal)})
    async function attemptOpen() {
      try {
        const opened = await openDocumentDrafts(human,workspace,pageId)
        let rows: DocumentDraft[]
        try { rows = await opened.load() } catch (cause) { opened.close(); throw cause }
        // Access may have been revoked while the store was opening.
        if (!active || authorizationLost.current) { opened.close(); return }
        storage = opened
        if (!opened.exclusive) readLossSnapshot = await captureDocumentDrafts(human, workspace, pageId)
        setProtectionReady(true)
        if (!opened.exclusive) {
          // No lock, no journal: this tab never writes rows it could not later prove it owns.
          // Rows already there may belong to a live tab: download-only, editing continues in memory.
          if (rows.length) unverifiedStaged = rows
          restored = []; durableOff = true; setStorageOff(true); setStorageBusy(false); setStorageLockless(true)
          if (!rows.length) opened.close()
          return
        }
        restored = rows
        if (durableOff) {
          durableOff = false; setStorageOff(false); setStorageBusy(false)
          // Edits made while storage was away join the journal next to any held draft.
          for (const draft of queue.writes()) persist(draft)
          recount()
        }
      } catch (cause) {
        if (!active) return
        if (cause instanceof LocalDraftReadRevoked) { authorizationLost.current = true; purgeJournal.current(); setConfirmed(undefined); hold([]); setUnverified([]); setDenied(true); setStatus(deniedStatus(queue.size > 0)); return }
        setProtectionReady(!(cause instanceof LocalDraftProtectionError))
        durableOff = true; restored = []; setStorageOff(true); setStorageBusy(cause instanceof DocumentStorageBusy)
        retryAt = Date.now() + retryDelay; retryDelay = Math.min(retryDelay * 2, 30000)
      }
    }
    // Private rows of an unlocked journal become visible only after a fresh authorized read.
    function publishUnverified() { if (unverifiedStaged && active && !authorizationLost.current) { setUnverified(unverifiedStaged); unverifiedStaged = undefined } }
    async function poll() {
      if (!workspace || !pageId || !active || authorizationLost.current || polling) return
      polling = true
      try {
        if (blocked && !restored.length) {
          // Read-only authority check: a blocked mount (broken journal, rejection, epoch change) never journals,
          // sends or accepts content again, but it must still notice a revocation.
          await read()
          return
        }
        let next = await read()
        if (!accept(next)) return
        publishUnverified()
        if (!storage) {
          // The first open gates only the editor becoming writable. Later
          // retries run in the background with backoff and never hold a send.
          if (!tried) {
            tried = true; await attemptOpen(); if (!active || authorizationLost.current) return
            // Authorization may have changed while the store opened: read again before exposing anything.
            next = await read(); if (!accept(next)) return
            publishUnverified()
          }
          else if (!opening && Date.now() >= retryAt) { opening = attemptOpen().finally(() => { opening = undefined }) }
        }
        if (restored.length) {
          // Read authorization must succeed before exposing any private
          // baseline from this browser. Regrant still never enables replay.
          const drafts = restored
          hold(drafts, total())
          discardRecovery.current = async () => {
            // Without the Page's lock these rows may belong to a live tab: never delete them.
            if (!active || authorizationLost.current || !storage) return
            await flushAll().catch(() => {})
            for (const draft of drafts) { dirty.delete(draft.id); await storage.remove(draft.id) }
            if (!active) return
            restored=[];hold([], queue.size)
            // Blocks with another cause (rejection, epoch change, failed journal) stay.
            blocked = blockedOther
            if (!blockedOther) { setRecovery(false);dispatch({ type: "stored" }) }
            void poll()
          }
          blocked = true;setRecovery(true);setStatus("Unsaved document draft found · recover before reopening")
          return
        }
        if (!durableOff) dispatch({ type: "stored" })
        if (queue.size && active && next.can_write && writesAllowed.current) {
          const batch = queue.head()!; batch.attempted = true
          try { documentSchema.validate(doc,next.schema) } catch (cause) { throw new DocumentAPIError(cause instanceof Error ? `Local document content rejected: ${cause.message}` : "Local document content rejected.",400) }
          if (!epoch) throw new DocumentAPIError("Confirmed document epoch required.",409)
          batch.baselineRev ??= next.rev
          const fresh = !batch.request
          batch.request ??= { id:batch.id,update:batch.update,schema:next.schema===1?2:next.schema,epoch,kind:"human",...((pageId ?? next.page_id)?{page_id:pageId ?? next.page_id}:{}) }
          if (fresh) persist(batch) // a written attempted row is never rewritten
          await flushAll()
          if (!active || authorizationLost.current || blocked) return
          const request = batch.request, baselineRev = batch.baselineRev
          // A retry resends this same request: same id, same body. The receipt fence is
          // retained even if journal cleanup fails: this mount must never recommit acknowledged content.
          const acknowledged = await queue.deliver(() => documentRequest(workspace,endpoint.current,"/patch",request,controller.signal), result => {
            try {
              const receipt = verifyMutationReceipt(result,{...request,baselineRev})
              requiredRev = Math.max(requiredRev,receipt.rev)
            } catch (cause) { throw new UnconfirmedReceipt(cause instanceof Error ? cause.message : "Document update could not be confirmed.") }
            return active && !externalRefused
          })
          if (!acknowledged) return
          // The receipt confirms durability, but the pre-write read is stale.
          // Refresh authorized head metadata before enabling checkpoints.
          next = await read()
          if (!accept(next)) return
          recount()
        }
        if (!queue.size && next.can_write && serverText !== doc.getXmlFragment(CONTENT_FIELD).toString()) {
          // Nothing is queued, yet the server's confirmed copy lacks what this editor holds. One such read may be a
          // shared in-flight response from before the write, so the next poll reads again; on a second one in a row
          // stop like any other unconfirmable state (no further sends built on it, read-only, the local copy offered
          // for download). Never Saved meanwhile.
          if (++unconfirmedReads < 2) { setError(undefined); setStatus("Saving…"); return }
          blocked = blockedOther = true; setRecovery(true); setError(undefined); setStatus(NOT_CONFIRMED); return
        }
        unconfirmedReads = 0
        setError(undefined); setStatus(queue.size ? "Saving…" : next.can_write ? "Saved" : "Read only")
      } catch (cause) {
        if (!active) return
        recount()
        const failure = documentFailure(cause)
        // Authority decides first: a denial must not be masked by a storage failure, whatever the journal state.
        if (failure.kind === "denied" && !authorizationLost.current) {
          // Authentication expiry is not evidence that this person lost Page read.
          // Preserve the journal until a fresh same-person read proves revocation.
          let readRevoked = false
          if (cause instanceof DocumentAPIError && cause.status !== 401) {
            try {
              if (!storage?.exclusive) readLossSnapshot = await captureDocumentDrafts(human, workspace, pageId)
              const cipher = await createLocalDraftCipher({ human, workspace, page: pageId }); cipher.close() }
            catch (error) { readRevoked = error instanceof LocalDraftReadRevoked }
          }
          if (!readRevoked) { blocked = blockedOther = true; setConfirmed(undefined); setDenied(true); setUnverified([]); hold([]); setRecovery(queue.size > 0); setStatus("Sign in again or reopen to verify access. Your private draft is retained."); return }
          authorizationLost.current = true
        }
        if (authorizationLost.current) {
          authorizationLost.current=true;purgeJournal.current();setConfirmed(undefined);hold([]);setUnverified([]);unverifiedStaged=undefined;restored=[];client.removeQueries({queryKey,exact:true})
          blocked = blockedOther = true; setDenied(true); setRecovery(queue.size > 0); setStatus(deniedStatus(queue.size > 0))
        } else if (cause instanceof DocumentStorageError || journalBroken) {
          blocked = blockedOther = true;dispatch({ type: "storage-unavailable", failed: true });setRecovery(queue.size>0);setStatus(requiredRev && !queue.size ? "Update confirmed · private storage cleanup failed" : "Private document storage is unavailable · changes are unsaved")
        } else if (failure.kind === "unconfirmed") {
          blocked = blockedOther = true;setRecovery(true);setStatus("Save confirmation unavailable · changes are unsaved")
        } else if (failure.kind === "rejected") {
          blocked = blockedOther = true; setRecovery(true); setStatus("Document update was rejected. Recover your draft before reopening.")
        } else if (failure.kind === "rate-limited" && (cause as DocumentAPIError).code === "document_rate_limit") {
          setStatus("Temporarily rate limited · changes are unsaved")
        } else if (failure.kind === "conflict") {
          blocked = blockedOther = true; setRecovery(true); setStatus("Document changed. Recover your draft before reopening.")
        } else setStatus(queue.size ? "Disconnected · changes are unsaved" : "Disconnected")
        setError(cause instanceof Error ? cause.message : "Could not sync document.")
      } finally { polling = false }
    }
    const timer = setInterval(() => void poll(), 500)
    const suspendWriter = async () => {
      clearInterval(timer); clearTimeout(flushTimer); flushTimer = undefined
      controller.abort(); doc.off("update", local)
      blocked = true; setDenied(true); setStatus("Session ended · private draft retained")
      // A previous failed flush kept the only copy in this Y.Doc/queue.
      // Re-stage it for local persistence; no server mutation is replayed.
      if (queue.size && (durableOff || !storage || !storage.exclusive)) {
        await attemptOpen()
        if (durableOff || !storage?.exclusive) throw new DocumentStorageError("The only unsaved copy is still in this editor.")
      }
      for (const draft of queue.writes()) persist(draft)
      await flushAll()
      retired = true; active = false; authorizationLost.current = true
      setConfirmed(undefined); hold([]); setUnverified([]); storage?.close()
    }
    const unregisterWriter = registerDocumentDraftWriter(human, () => {
      retired = true; active = false; authorizationLost.current = true
      clearInterval(timer); clearTimeout(flushTimer); flushTimer = undefined
      const unsent = dirty.size > 0 || queue.size > 0
      controller.abort(); dirty.clear()
      setConfirmed(undefined); hold([]); setUnverified([]); setDenied(true)
      setStatus(deniedStatus(unsent))
      // A put already started owns a transaction. Drain it before auth's final
      // purge; neither queued edits nor the later unmount may start another.
      return (flushing ?? Promise.resolve()).catch(() => {})
    }, { suspend: suspendWriter, hasDraft: () => dirty.size > 0 || queue.size > 0 || inflight > 0 })
    if (workspace && pageId) void poll()
    return () => {
      unregisterWriter()
      active = false; clearInterval(timer); controller.abort()
      window.removeEventListener("pagehide", hide); document.removeEventListener("visibilitychange", hide)
      void client.cancelQueries({queryKey,exact:true})
      client.removeQueries({queryKey,exact:true})
      doc.off("update", local); doc.destroy()
      void (purging ?? (retired ? flushing ?? Promise.resolve() : flushAll())).catch(() => {}).finally(() => { storage?.close() })
    }
  // The queue is scoped to the human and immutable Page identity; the ref follows slug renames.
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [workspace, pageId, human, identity, doc, client])
  useLeaveGuard(current && save.pending > 0)
  const durability: DocumentDurability = durabilityOf(save)
  return { durability: current ? durability : "confirmed", doc, state, status: !human ? "Document access is unavailable." : current ? status : "Loading document…", error: current ? error : undefined, pending: current ? save.pending : 0, recovery: current && recovery, recoveredDrafts: current ? recoveredDrafts : [], discardRecoveredDrafts, denied: !human || (current && denied), deny, storageUnavailable: current && storageOff && !denied, unverifiedDrafts: current ? unverified : [], storageLockless: current && storageOff && storageLockless && !denied, storageBusy: current && storageOff && storageBusy && !denied, editable: Boolean(current && state?.can_write && protectionReady && (save.stored || storageOff) && allowWrites && !recovery && !denied) }
}
