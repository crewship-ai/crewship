// @vitest-environment node
import { createHash, webcrypto } from "node:crypto"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { DocumentDraft } from "../document-queue"
import { openNativeDraftJournal, type NativeDraft, type NativeDraftJournal } from "./native-draft"
import { createSingleEditorSave, type NativeSaveRequest, type NativeSaveState } from "./single-editor-save"

// #4852 after #4864: the paths where one local journal step could still stop
// native saving for good, and an identity switch while a write is pending.
// The real native-draft journal runs here (its serial queue, row ownership and
// retirement); only the IndexedDB store under it is an in-memory double.
const mock = vi.hoisted(() => ({ open: vi.fn(), purge: vi.fn(), removeRow: vi.fn(), retire: undefined as undefined | (() => Promise<void>) }))
vi.mock("../document-queue", async importOriginal => ({
  ...await importOriginal<typeof import("../document-queue")>(),
  openDocumentDrafts: mock.open,
  purgeDocumentDrafts: mock.purge,
  removeDocumentDraftRow: mock.removeRow,
  registerDocumentDraftWriter: (_human: string, retire: () => Promise<void>) => { mock.retire = retire; return () => {} },
}))
vi.mock("../protected-document-drafts", () => ({ openProtectedDocumentDrafts: mock.open }))

const rows = new Map<string, DocumentDraft>()
const store = { exclusive: true, load: vi.fn(async () => [...rows.values()]), put: vi.fn(async (row: DocumentDraft) => { rows.set(row.id, row) }), remove: vi.fn(async (id: string) => { rows.delete(id) }), close: vi.fn() }
// WebCrypto's digest finishes on Node's thread pool, outside the fake clock, so a slow runner could let
// advanceTimersByTimeAsync return before a capture was hashed. The same SHA-256, answered in a
// microtask, keeps every step on the fake clock (as in single-editor-save-restored.test.ts).
const digest = async (_algorithm: string, data: Uint8Array) => { const hash = createHash("sha256").update(data).digest(); return hash.buffer.slice(hash.byteOffset, hash.byteOffset + hash.byteLength) }
const testCrypto = () => ({ getRandomValues: webcrypto.getRandomValues.bind(webcrypto), randomUUID: webcrypto.randomUUID.bind(webcrypto), subtle: { digest } })
beforeEach(() => {
  vi.stubGlobal("crypto", testCrypto())
  rows.clear(); store.put.mockReset(); store.remove.mockClear(); store.load.mockClear()
  store.put.mockImplementation(async (row: DocumentDraft) => { rows.set(row.id, row) })
  store.remove.mockImplementation(async (id: string) => { rows.delete(id) })
  mock.open.mockReset(); mock.open.mockResolvedValue(store); mock.retire = undefined
})
afterEach(() => { vi.unstubAllGlobals(); vi.useRealTimers() })

const receipt = (r: NativeSaveRequest) => ({ ...r, bytes: undefined, version: String(BigInt(r.baseVersion) + 1n), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: r.contentHash })
const never = () => new Promise<never>(() => {})

async function rig(options: { journal?: NativeDraftJournal; timeoutMs?: number; idleMs?: number; reconcile?: (r: NativeSaveRequest) => Promise<unknown>; reconcileBackoffMs?: number[] } = {}) {
  const journal = options.journal ?? await openNativeDraftJournal({ human: "alice", workspace: "w", page: "p", applicationId: "gridcraft" })
  let value = 1, captures = 0
  const requests: NativeSaveRequest[] = [], states: NativeSaveState[] = []
  const onReceipt = vi.fn()
  const send = vi.fn(async (r: NativeSaveRequest): Promise<unknown> => receipt(r))
  const snapshot = vi.fn(async (_signal: AbortSignal, id?: string) => { captures++; return { bytes: new Uint8Array([value]), editorRevision: id ?? `grid:${captures}` } })
  const controller = createSingleEditorSave({ workspaceId: "w", pageId: "p", applicationId: "gridcraft", enginePin: "engine", baseVersion: "1", generation: "1", sessionId: "session",
    idleMs: options.idleMs ?? 5, timeoutMs: options.timeoutMs ?? 200, reconcileBackoffMs: options.reconcileBackoffMs, journal,
    engine: { snapshot, async validate() {} },
    transport: { async save(r) { requests.push(r); return send(r) }, ...(options.reconcile ? { reconcile: (r: NativeSaveRequest) => options.reconcile!(r) } : {}) },
    onState(state) { states.push(state) }, onReceipt,
  })
  return { controller, journal, requests, states, onReceipt, send, snapshot, edit(next: number) { value = next; controller.edited() } }
}
type Rig = Awaited<ReturnType<typeof rig>>
const last = (r: Rig) => r.states.at(-1)
// A journal double for paths that need one exact confirm to misbehave.
function scriptedJournal() {
  let stored: NativeDraft | undefined
  const journal = {
    persist: vi.fn(async (d: NativeDraft) => { stored = d }),
    confirm: vi.fn(async (d: NativeDraft) => { if (stored?.editorRevision === d.editorRevision) stored = undefined }),
    async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {},
  } satisfies NativeDraftJournal
  return { journal, get stored() { return stored } }
}

it("(a) an idle capture of committed bytes whose row retirement fails retries by itself instead of blocking for good", async () => {
  const s = scriptedJournal()
  const r = await rig({ journal: s.journal })
  try {
    r.edit(2)
    await vi.waitFor(() => expect(last(r)).toEqual({ phase: "saved", dirty: false }))
    expect(r.requests).toHaveLength(1)
    // The engine reports a change whose export equals the committed bytes
    // (Sheet: same content); the idle path only retires the local row, and
    // that retirement fails once (e.g. the IDB deadline after a stall).
    s.journal.confirm.mockRejectedValueOnce(Error("storage deadline"))
    r.edit(2)
    await vi.waitFor(() => expect(r.states).toContainEqual(expect.objectContaining({ phase: "draft", dirty: true })))
    // No edit, no Ctrl+S, no flush: the editor still settles on Saved.
    await vi.waitFor(() => expect(last(r)).toEqual({ phase: "saved", dirty: false }))
    expect(r.requests).toHaveLength(1)
    expect(s.stored).toBeUndefined()
    expect(r.controller.confirmedVersion()).toBe("2")
  } finally { await r.controller.close() }
})

it("(a) the idle retry is bounded: storage that keeps failing stays visible and recoverable, with no loop and no send", async () => {
  const s = scriptedJournal()
  const r = await rig({ journal: s.journal })
  try {
    r.edit(2)
    await vi.waitFor(() => expect(last(r)).toEqual({ phase: "saved", dirty: false }))
    s.journal.confirm.mockRejectedValue(Error("storage deadline"))
    r.edit(2)
    // The first failure, then exactly one retry, then it stops.
    await vi.waitFor(() => expect(s.journal.confirm).toHaveBeenCalledTimes(3))
    vi.useFakeTimers()
    await vi.advanceTimersByTimeAsync(5_000)
    vi.useRealTimers()
    expect(s.journal.confirm).toHaveBeenCalledTimes(3)
    expect(r.requests).toHaveLength(1)
    expect(last(r)).toEqual({ phase: "draft", dirty: true, reason: "unretired" })
    // Storage recovers; the next edit saves normally.
    s.journal.confirm.mockResolvedValue(undefined)
    r.edit(3)
    await vi.waitFor(() => expect(r.requests).toHaveLength(2))
    await vi.waitFor(() => expect(last(r)).toEqual({ phase: "saved", dirty: false }))
  } finally { await r.controller.close() }
})

it("(b) a journal confirm that never answers after a committed save ends in a visible state, not pending forever", async () => {
  const s = scriptedJournal()
  const r = await rig({ journal: s.journal, timeoutMs: 100 })
  try {
    s.journal.confirm.mockImplementationOnce(never)
    r.edit(2)
    await vi.waitFor(() => expect(r.requests).toHaveLength(1))
    // Bounded by the save deadline: the server committed, the row is kept.
    await vi.waitFor(() => expect(r.states).toContainEqual(expect.objectContaining({ phase: "draft", dirty: true })), { timeout: 2_000 })
    // The one retry finds the bytes committed: no duplicate version, the row
    // is retired and the original validated receipt is delivered once.
    await vi.waitFor(() => expect(last(r)).toEqual({ phase: "saved", dirty: false }))
    expect(r.requests).toHaveLength(1)
    expect(s.stored).toBeUndefined()
    expect(r.onReceipt).toHaveBeenCalledOnce()
    expect(r.onReceipt).toHaveBeenCalledWith(expect.objectContaining({ version: "2", editorRevision: r.requests[0].editorRevision }))
  } finally { await r.controller.close() }
})

it("(b) a native Ctrl+S during a hung confirm answers within the deadline instead of waiting forever", async () => {
  const s = scriptedJournal()
  const r = await rig({ journal: s.journal, timeoutMs: 100, idleMs: 20 })
  try {
    s.journal.confirm.mockImplementationOnce(never)
    const first = r.controller.save()
    await vi.waitFor(() => expect(s.journal.confirm).toHaveBeenCalledOnce())
    r.edit(3)
    // Before the fix this ticket waited on `pending.done` for ever. Now it
    // ends (here as a visible failure the engine reports) and is never
    // replayed; the edit itself is then saved by the ordinary retry.
    const outcome = await r.controller.save("ctrl-s").then(() => "sent", (error: Error) => error.message)
    await first
    expect(outcome).toBe("storage")
    await vi.waitFor(() => expect(r.requests).toHaveLength(2))
    expect(r.requests[1].editorRevision).not.toBe("ctrl-s")
    expect(r.requests[1].bytes).toEqual(new Uint8Array([3]))
    expect(r.requests[1].baseVersion).toBe("2")
    await vi.waitFor(() => expect(last(r)).toEqual({ phase: "saved", dirty: false }))
    expect(r.requests).toHaveLength(2)
  } finally { await r.controller.close() }
})

it("(b) with the real journal, a hung row removal blocks no save silently and deletes nothing it does not own", async () => {
  const hung: Array<() => void> = []
  const r = await rig({ timeoutMs: 100, idleMs: 5 })
  try {
    // The journal's IDB row removal never answers; its queue (and so every
    // later persist) waits behind it, as a real stuck transaction would.
    store.remove.mockImplementationOnce((id: string) => new Promise<void>(resolve => { hung.push(() => { rows.delete(id); resolve() }) }))
    r.edit(2)
    await vi.waitFor(() => expect(r.requests).toHaveLength(1))
    await vi.waitFor(() => expect(r.states).toContainEqual({ phase: "draft", dirty: true, reason: "unretired" }))
    // The one automatic retry cannot write its local copy behind the stuck
    // removal either; it says so instead of waiting.
    await vi.waitFor(() => expect(last(r)).toEqual({ phase: "draft", dirty: true, reason: "storage" }))
    // A further edit cannot be captured durably while the journal is stuck:
    // it says so, and nothing is sent without a local copy.
    const before = r.states.length
    r.edit(3)
    await vi.waitFor(() => expect(r.states.slice(before + 1)).toContainEqual({ phase: "draft", dirty: true, reason: "storage" }))
    expect(r.requests).toHaveLength(1)
    expect(rows.size).toBe(1)
    // The journal answers again: the next edit is captured and saved, at the
    // committed base, and only this mount's row is ever removed.
    for (const release of hung) release()
    r.edit(4)
    await vi.waitFor(() => expect(r.requests).toHaveLength(2))
    expect(r.requests[1].bytes).toEqual(new Uint8Array([4]))
    expect(r.requests[1].baseVersion).toBe("2")
    await vi.waitFor(() => expect(last(r)).toEqual({ phase: "saved", dirty: false }))
    await vi.waitFor(() => expect(rows.size).toBe(0))
  } finally { await r.controller.close() }
})

it("reports a failed retirement as unsaved, not as on the server, when a newer edit exists", async () => {
  const s = scriptedJournal()
  const r = await rig({ journal: s.journal, idleMs: 1000 })
  let release!: () => void
  r.send.mockImplementationOnce(req => new Promise(resolve => { release = () => resolve(receipt(req)) }))
  try {
    s.journal.confirm.mockRejectedValueOnce(Error("storage deadline"))
    const first = r.controller.save()
    await vi.waitFor(() => expect(r.requests).toHaveLength(1))
    r.edit(3) // newer than what is in flight
    release(); await first
    expect(r.states).toContainEqual({ phase: "draft", dirty: true, reason: "storage" })
    expect(r.states).not.toContainEqual(expect.objectContaining({ reason: "unretired" }))
  } finally { await r.controller.close() }
})

it("an identity switch while a save is in flight leaks nothing: no receipt, no later journal write, no further send", async () => {
  const r = await rig({ idleMs: 1000 })
  let release!: () => void
  r.send.mockImplementationOnce(req => new Promise(resolve => { release = () => resolve(receipt(req)) }))
  const first = r.controller.save()
  await vi.waitFor(() => expect(r.requests).toHaveLength(1))
  const puts = store.put.mock.calls.length
  // Sign-out / account switch retires every draft writer of the old identity.
  await mock.retire!()
  expect(last(r)).toMatchObject({ phase: "stopped" })
  release(); await first
  r.edit(9)
  await expect(r.controller.save("late-ticket")).rejects.toThrow()
  expect(r.onReceipt).not.toHaveBeenCalled()
  expect(store.put.mock.calls.length).toBe(puts)
  expect(store.remove).not.toHaveBeenCalled()
  expect(r.requests).toHaveLength(1)
  expect(r.snapshot).toHaveBeenCalledOnce()
  expect(r.states.slice(r.states.findIndex(s => s.phase === "stopped")).every(s => s.phase === "stopped")).toBe(true)
})

it("an identity switch while a row retirement hangs: the deadline afterwards captures, sends and reports nothing", async () => {
  const s = scriptedJournal()
  let retire!: () => void
  const journal = { ...s.journal, onRetire(listener: () => void) { retire = listener; return () => {} } }
  const r = await rig({ journal, timeoutMs: 100, idleMs: 5 })
  s.journal.confirm.mockImplementationOnce(never)
  r.edit(2)
  await vi.waitFor(() => expect(s.journal.confirm).toHaveBeenCalledOnce())
  retire()
  const stoppedAt = r.states.length
  expect(last(r)).toMatchObject({ phase: "stopped" })
  vi.useFakeTimers()
  await vi.advanceTimersByTimeAsync(1_000)
  vi.useRealTimers()
  expect(r.states).toHaveLength(stoppedAt)
  expect(r.onReceipt).not.toHaveBeenCalled()
  expect(r.snapshot).toHaveBeenCalledOnce()
  expect(r.requests).toHaveLength(1)
})

// Signal the actual I/O milestones before moving the fake controller clock.
function stagedWrites(r: Rig) {
  const sending = Promise.withResolvers<void>()
  const commit = Promise.withResolvers<void>()
  r.send.mockImplementationOnce(async request => {
    sending.resolve()
    await commit.promise
    return receipt(request)
  })

  const manualStored = Promise.withResolvers<void>()
  function saveManual() {
    store.put.mockImplementationOnce(async row => {
      rows.set(row.id, row)
      manualStored.resolve()
    })
    return r.controller.save("ticket-b").then(() => "sent", (error: Error) => error.message)
  }

  const newerStarted = Promise.withResolvers<DocumentDraft>()
  const land = Promise.withResolvers<void>()
  const landed = Promise.withResolvers<void>()
  function saveNewer() {
    store.put.mockImplementationOnce(async row => {
      newerStarted.resolve(row)
      await land.promise
      rows.set(row.id, row)
      landed.resolve()
    })
    r.edit(3)
    return r.controller.save()
  }

  return { sending, commit, manualStored, saveManual, newerStarted, land, landed, saveNewer }
}

it("a timed-out persist that lands late is never overwritten or retired by an older queued manual ticket", async ({ onTestFinished }) => {
  // A is in flight while manual ticket B queues behind it. Newer edit C
  // misses the deadline, then lands before A retires its journal row.
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
  const base = await openNativeDraftJournal({ human: "alice", workspace: "w", page: "p", applicationId: "gridcraft" })
  const confirming = Promise.withResolvers<void>()
  const confirm = vi.fn((d: NativeDraft) => { confirming.resolve(); return base.confirm(d) })
  const journal = { ...base, confirm }
  const r = await rig({ journal, timeoutMs: 100, idleMs: 1000 })
  const writes = stagedWrites(r)
  onTestFinished(async () => {
    writes.commit.resolve()
    writes.land.resolve()
    vi.useRealTimers()
    await r.controller.close()
  })

  r.edit(2)
  const a = r.controller.save()
  await writes.sending.promise
  expect(r.requests).toHaveLength(1)
  let bDone = false
  const b = writes.saveManual().finally(() => { bDone = true })
  await writes.manualStored.promise
  expect(store.put).toHaveBeenCalledTimes(2)
  const c = writes.saveNewer()
  const rowC = await writes.newerStarted.promise
  expect(store.put).toHaveBeenCalledTimes(3)

  await vi.advanceTimersByTimeAsync(50)
  writes.commit.resolve()
  await confirming.promise
  expect(confirm).toHaveBeenCalledOnce()
  // C expires while A is still waiting for the queued journal confirmation.
  await vi.advanceTimersByTimeAsync(60)
  await c
  expect(bDone).toBe(false)

  writes.land.resolve()
  await a
  await b
  expect([...rows.values()].map(row => row.snapshot)).toEqual([rowC.snapshot])
  expect(r.requests.map(q => q.bytes[0])).not.toContain(3)
})

it("an older manual ticket never writes behind a newer local write that has not settled yet", async ({ onTestFinished }) => {
  // A can confirm independently of C. B must fail visibly while C is
  // pending, leaving the newer edit recoverable after the write lands.
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
  const base = await openNativeDraftJournal({ human: "alice", workspace: "w", page: "p", applicationId: "gridcraft" })
  const journal = { ...base, async confirm() {} }
  const r = await rig({ journal, timeoutMs: 100, idleMs: 1000 })
  const writes = stagedWrites(r)
  onTestFinished(async () => {
    writes.commit.resolve()
    writes.land.resolve()
    vi.useRealTimers()
    await r.controller.close()
  })

  r.edit(2)
  const a = r.controller.save()
  await writes.sending.promise
  expect(r.requests).toHaveLength(1)
  const b = writes.saveManual()
  await writes.manualStored.promise
  expect(store.put).toHaveBeenCalledTimes(2)
  const c = writes.saveNewer()
  const rowC = await writes.newerStarted.promise
  expect(store.put).toHaveBeenCalledTimes(3)

  await vi.advanceTimersByTimeAsync(50)
  writes.commit.resolve()
  await a
  await vi.advanceTimersByTimeAsync(60)
  await c
  expect(await b).toBe("storage")
  expect(r.requests).toHaveLength(1)

  writes.land.resolve()
  await writes.landed.promise
  expect([...rows.values()].map(row => row.snapshot)).toEqual([rowC.snapshot])
})

// A frozen page outlives the save deadline even when the reply is on its way
// (hour run: 14.4 s, reply already sent). Asking the server is a query, so the
// editor does it by itself and nobody has to find a button.
it("asks the server by itself after a save outlived its deadline, and resends nothing", async () => {
  const reconcile = vi.fn(async (r: NativeSaveRequest): Promise<unknown> => receipt(r))
  const r = await rig({ timeoutMs: 20, reconcile, reconcileBackoffMs: [10] })
  r.send.mockImplementationOnce(never)
  try {
    r.edit(2)
    await vi.waitFor(() => expect(last(r)?.phase).toBe("saved"), { timeout: 2_000 })
    expect(reconcile).toHaveBeenCalledOnce()
    expect(reconcile.mock.calls[0][0].attemptId).toBe(r.requests[0].attemptId)
    expect(r.requests).toHaveLength(1)
  } finally { await r.controller.close() }
})

it("keeps asking at the backoff while the outcome stays unknown, always about the same attempt", async () => {
  const reconcile = vi.fn(async (r: NativeSaveRequest): Promise<unknown> => receipt(r))
  reconcile.mockRejectedValueOnce(new TypeError("Failed to fetch")).mockRejectedValueOnce(new TypeError("Failed to fetch"))
  const r = await rig({ timeoutMs: 20, reconcile, reconcileBackoffMs: [5, 10] })
  r.send.mockImplementationOnce(never)
  try {
    r.edit(2)
    await vi.waitFor(() => expect(last(r)?.phase).toBe("saved"), { timeout: 2_000 })
    expect(reconcile).toHaveBeenCalledTimes(3)
    expect(new Set(reconcile.mock.calls.map(c => c[0].attemptId)).size).toBe(1)
    expect(r.requests).toHaveLength(1)
  } finally { await r.controller.close() }
})

it("stops asking once the editor is closed", async () => {
  const reconcile = vi.fn(never as (r: NativeSaveRequest) => Promise<unknown>)
  // The backoff is long next to the 1 ms poll below: the poll sees "uncertain" before the next ask is due,
  // even when a loaded runner delays the timers (CI run 50123599597 polled at the 50 ms default and
  // caught the second, scheduled ask already made).
  const r = await rig({ timeoutMs: 20, reconcile, reconcileBackoffMs: [250] })
  r.send.mockImplementationOnce(never)
  r.edit(2)
  await vi.waitFor(() => expect(last(r)?.phase).toBe("uncertain"), { timeout: 2_000, interval: 1 })
  // The save's own deadline asked once at once (D4); that question timed out too.
  expect(reconcile).toHaveBeenCalledOnce()
  const asked = reconcile.mock.calls.length
  await r.controller.close()
  // Past the scheduled ask: closing cancelled it.
  await new Promise(resolve => setTimeout(resolve, 400))
  expect(reconcile).toHaveBeenCalledTimes(asked)
})
