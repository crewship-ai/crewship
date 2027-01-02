import { GRIDCRAFT_MAX_FILE_BYTES } from "./gridcraft-draft-file"
import { createHash, webcrypto } from "node:crypto"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { createSingleEditorSave, NativeSaveError, type NativeSaveRequest } from "./single-editor-save"
import type { NativeDraft, NativeDraftJournal } from "./native-draft"

// WebCrypto's digest finishes on Node's thread pool, outside the fake clock, so a slow runner could let
// advanceTimersByTimeAsync return before a capture was hashed. The same SHA-256, answered in a
// microtask, keeps every step on the fake clock (as in single-editor-save-restored.test.ts).
const digest = async (_algorithm: string, data: Uint8Array) => { const hash = createHash("sha256").update(data).digest(); return hash.buffer.slice(hash.byteOffset, hash.byteOffset + hash.byteLength) }
const testCrypto = () => ({ getRandomValues: webcrypto.getRandomValues.bind(webcrypto), randomUUID: webcrypto.randomUUID.bind(webcrypto), subtle: { digest } })
beforeEach(() => vi.stubGlobal("crypto", testCrypto()))
afterEach(() => { vi.unstubAllGlobals(); vi.useRealTimers() })
const deferred = <T>() => { let resolve!: (value: T) => void; const promise = new Promise<T>(done => { resolve = done }); return { promise, resolve } }
const receipt = (r: NativeSaveRequest) => ({ durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: r.contentHash, workspaceId: r.workspaceId, pageId: r.pageId, applicationId: r.applicationId, enginePin: r.enginePin, generation: r.generation, sessionId: r.sessionId, baseVersion: r.baseVersion, editorRevision: r.editorRevision, contentHash: r.contentHash, version: (BigInt(r.baseVersion) + 1n).toString() })
function rig(baseVersion = "1", generation = "1") {
  const journal = { persist: vi.fn().mockResolvedValue(undefined), confirm: vi.fn().mockResolvedValue(undefined), recovery: vi.fn().mockResolvedValue([]), onRetire: vi.fn(() => () => {}), close: vi.fn().mockResolvedValue(undefined), revokeRead: vi.fn().mockResolvedValue(undefined), discardRecovered: vi.fn().mockResolvedValue(undefined) } satisfies NativeDraftJournal
  const engine = { snapshot: vi.fn().mockResolvedValue({ bytes: new Uint8Array([1, 2]), editorRevision: "doc:1:0" }), validate: vi.fn().mockResolvedValue(undefined) }
  const transport = { save: vi.fn(async (r: NativeSaveRequest) => receipt(r)), reconcile: vi.fn(async (r: NativeSaveRequest) => receipt(r)) }
  const state = vi.fn(), onReceipt = vi.fn()
  const options = { workspaceId: "w", pageId: "p", applicationId: "wordcraft", enginePin: "engine-pin", generation, sessionId: "tab-a", baseVersion, journal, engine, transport, onState: state, onReceipt, idleMs: 20 }
  const controller = createSingleEditorSave(options)
  return { journal, engine, transport, state, onReceipt, options, controller }
}

it("durably journals whole native bytes before validating and sending a version", async () => {
  const r = rig(), disk = deferred<void>()
  r.journal.persist.mockReturnValueOnce(disk.promise)
  r.engine.snapshot.mockResolvedValueOnce({ bytes: new Uint8Array(5 * 1024 * 1024), editorRevision: "doc:1:0" })
  const saving = r.controller.save()
  await vi.waitFor(() => expect(r.journal.persist).toHaveBeenCalledOnce())
  expect(r.transport.save).not.toHaveBeenCalled()
  disk.resolve()
  await saving
  expect(r.transport.save.mock.calls[0][0].bytes.byteLength).toBe(5 * 1024 * 1024)
  expect(r.journal.persist.mock.invocationCallOrder[0]).toBeLessThan(r.transport.save.mock.invocationCallOrder[0])
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "saved", dirty: false }))
  await r.controller.close()
})

it("never sends or reports Saved if durable storage is unavailable", async () => {
  const r = rig()
  r.journal.persist.mockRejectedValueOnce(new Error("disk unavailable"))
  await r.controller.save()
  expect(r.transport.save).not.toHaveBeenCalled()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "draft", dirty: true, reason: "storage" }))
  await r.controller.close()
})

it("keeps a lost acknowledgement uncertain, never retries blindly, and reconciles exact content", async () => {
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new Error("lost ACK"))
  await r.controller.save()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "uncertain", dirty: true }))
  expect(r.journal.confirm).not.toHaveBeenCalled()
  await r.controller.save()
  expect(r.transport.save).toHaveBeenCalledOnce()
  await r.controller.reconcile()
  expect(r.transport.reconcile).toHaveBeenCalledOnce()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "saved", dirty: false }))
  await r.controller.close()
})

it.each(["doc:7", "doc:8"])("reconciles a workbook save when the editor later reports %s", async revision => {
  const r = rig()
  const engine = { snapshot: vi.fn().mockResolvedValue({ bytes: new Uint8Array([0x50, 0x4b, 1]), editorRevision: "doc:7", format: "xlsx" }) }
  const controller = createSingleEditorSave({ ...r.options, applicationId: "gridcraft", format: "xlsx", engine, idleMs: 10_000 })
  r.transport.save.mockRejectedValueOnce(new Error("lost acknowledgement"))
  try {
    await expect(controller.save("ticket")).rejects.toThrow("unconfirmed")
    expect(controller.keepsTicket("ticket")).toBe(true)
    controller.edited(revision)
    await controller.reconcile()
    const newer = revision === "doc:8"
    expect(r.state).toHaveBeenLastCalledWith({ phase: newer ? "dirty" : "saved", dirty: newer })
    expect(r.onReceipt).toHaveBeenCalledOnce()
    expect(controller.keepsTicket("ticket")).toBe(false)
    expect(r.transport.save).toHaveBeenCalledOnce()
  } finally {
    await controller.close()
  }
})

it("rejects an ACK with another generation or content and preserves the local draft", async () => {
  const r = rig()
  r.transport.save.mockImplementationOnce(async req => ({ ...receipt(req), generation: "2" }))
  await r.controller.save()
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "uncertain" }))
  r.transport.reconcile.mockImplementationOnce(async req => ({ ...receipt(req), contentHash: "wrong" }))
  await r.controller.reconcile()
  expect(r.journal.confirm).not.toHaveBeenCalled()
  await r.controller.close()
})

it("times out a missing ACK, asks the server at once, and ignores its later response without replay", async () => {
  vi.useFakeTimers()
  const r = rig(), ack = deferred<ReturnType<typeof receipt>>()
  r.transport.save.mockReturnValueOnce(ack.promise)
  // The server can prove neither a commit nor its absence (e.g. the lease was lost meanwhile).
  r.transport.reconcile.mockRejectedValueOnce(new NativeSaveError("conflict"))
  const saving = r.controller.save()
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
  // A small document's save request has 15 s (publicationDeadlineMs), not the 10 s of a status poll.
  await vi.advanceTimersByTimeAsync(10_000)
  expect(r.state).not.toHaveBeenLastCalledWith(expect.objectContaining({ phase: "uncertain" }))
  await vi.advanceTimersByTimeAsync(5_000)
  await saving.catch(() => {})
  await vi.waitFor(() => expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "uncertain", dirty: true })))
  expect(r.transport.reconcile).toHaveBeenCalledOnce()
  ack.resolve(receipt(r.transport.save.mock.calls[0][0]))
  await Promise.resolve()
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.transport.save).toHaveBeenCalledOnce()
  await r.controller.close()
})

it("ignores a late old-generation ACK after write revocation", async () => {
  const r = rig(), ack = deferred<ReturnType<typeof receipt>>()
  r.transport.save.mockReturnValueOnce(ack.promise)
  const saving = r.controller.save()
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
  r.controller.revokeWrite()
  ack.resolve(receipt(r.transport.save.mock.calls[0][0]))
  await saving
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "read-only", dirty: true }))
  await r.controller.close()
})

it.each([{ durability: "memory" }, { issuedBy: "client" }, { phase: "prepared" }, { candidateHash: "other-content" }, { pageId: "foreign-page" }])("rejects an unqualified durability or publication receipt %j", async wrong => {
  const r = rig()
  r.transport.save.mockImplementationOnce(async req => ({ ...receipt(req), ...wrong }))
  await r.controller.save()
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "uncertain" }))
  await r.controller.close()
})

it.each(["0", "banana", "3", "02", "-1", "9223372036854775808"])("rejects non-successor or noncanonical version %s", async version => {
  const r = rig()
  r.transport.save.mockImplementationOnce(async req => ({ ...receipt(req), version }))
  await r.controller.save()
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "uncertain", dirty: true }))
  await r.controller.close()
})

it.each(["word-doc:9007199254740993:17", "grid-doc:18446744073709551615"])("preserves opaque engine revision %s without numeric conversion", async revision => {
  const r = rig()
  r.engine.snapshot.mockResolvedValueOnce({ bytes: new Uint8Array([1, 2]), editorRevision: revision })
  await r.controller.save()
  expect(r.transport.save).toHaveBeenCalledOnce()
  expect(r.transport.save.mock.calls[0][0].editorRevision).toBe(revision)
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "saved", dirty: false }))
  await r.controller.close()
})

it.each(["01", "-1", "abc", "9223372036854775808"])("rejects invalid canonical base version %s", base => {
  expect(() => rig(base)).toThrow()
})

it.each([["0", "1"], ["9007199254740993", "9007199254740994"]])("checks the exact successor %s→%s without losing precision", async (base, version) => {
  const r = rig(base)
  r.transport.save.mockImplementationOnce(async req => ({ ...receipt(req), version }))
  await r.controller.save()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "saved", dirty: false }))
  await r.controller.close()
})

it.each(["conflict", "quota"] as const)("preserves drafts on %s and does not automatically retry", async reason => {
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new NativeSaveError(reason))
  r.controller.edited()
  await vi.waitFor(() => expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "draft", reason })))
  r.controller.edited()
  await new Promise(resolve => setTimeout(resolve, 80))
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.transport.save).toHaveBeenCalledOnce()
  await r.controller.close()
})

it("an explicit save after a conflict still sends nothing", async () => {
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new NativeSaveError("conflict"))
  await r.controller.save()
  await r.controller.save()
  await expect(r.controller.save("ticket")).rejects.toThrow("conflict")
  expect(r.transport.save).toHaveBeenCalledOnce()
  await r.controller.close()
})

// #5124: a full quota used to block every save until the editor closed, so work
// typed meanwhile lived only in this browser. An explicit save (Ctrl+S or
// "Save again") asks the server again; once space is free it commits.
it.each([undefined, "ticket"])("an explicit save (%s) retries a quota refusal and commits once space is free", async requestId => {
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new NativeSaveError("quota")).mockRejectedValueOnce(new NativeSaveError("quota"))
  await r.controller.save()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "draft", dirty: true, reason: "quota" }))
  // Still full: refused again, the draft stays in the journal and nothing is confirmed.
  if (requestId) await expect(r.controller.save(requestId)).rejects.toThrow("quota"); else await r.controller.save()
  expect(r.transport.save).toHaveBeenCalledTimes(2)
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "draft", dirty: true, reason: "quota" }))
  // Space freed: the same press commits the newest draft at the unchanged base.
  r.engine.snapshot.mockResolvedValue({ bytes: new Uint8Array([7, 7]), editorRevision: "doc:2:0" })
  r.controller.edited()
  await r.controller.save(requestId)
  expect(r.transport.save).toHaveBeenCalledTimes(3)
  expect(r.transport.save.mock.calls[2][0]).toMatchObject({ baseVersion: "1", editorRevision: "doc:2:0", bytes: new Uint8Array([7, 7]) })
  expect(r.journal.confirm).toHaveBeenCalledOnce()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "saved", dirty: false }))
  // Autosave works again after the commit.
  r.engine.snapshot.mockResolvedValue({ bytes: new Uint8Array([8]), editorRevision: "doc:3:0" })
  r.controller.edited()
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledTimes(4))
  await r.controller.close()
})

it("a local-only capture never lifts a quota refusal", async () => {
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new NativeSaveError("quota"))
  await r.controller.save()
  r.controller.edited()
  await r.controller.captureLocal()
  await new Promise(resolve => setTimeout(resolve, 80))
  expect(r.transport.save).toHaveBeenCalledOnce()
  await r.controller.close()
})

it("a press stopped by a hold leaves a quota refusal fenced for autosave", async () => {
  const r = rig(), capture = deferred<{ bytes: Uint8Array; editorRevision: string }>()
  r.transport.save.mockRejectedValueOnce(new NativeSaveError("quota"))
  await r.controller.save()
  r.engine.snapshot.mockReturnValueOnce(capture.promise)
  const press = r.controller.save()
  await vi.waitFor(() => expect(r.engine.snapshot).toHaveBeenCalledTimes(2))
  r.controller.hold()
  capture.resolve({ bytes: new Uint8Array([4]), editorRevision: "doc:2:0" })
  await press
  r.controller.release()
  await new Promise(resolve => setTimeout(resolve, 80))
  expect(r.transport.save).toHaveBeenCalledOnce()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "draft", reason: "quota" }))
  await r.controller.close()
})

it("keeps edits during an in-flight save dirty and persists them without replaying the original", async () => {
  const r = rig(), ack = deferred<ReturnType<typeof receipt>>()
  r.transport.save.mockReturnValueOnce(ack.promise)
  const first = r.controller.save()
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
  r.engine.snapshot.mockResolvedValue({ bytes: new Uint8Array([3]), editorRevision: "doc:2:0" })
  r.controller.edited()
  await r.controller.save()
  expect(r.journal.persist).toHaveBeenCalledTimes(2)
  expect(r.transport.save).toHaveBeenCalledOnce()
  ack.resolve(receipt(r.transport.save.mock.calls[0][0]))
  await first
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ dirty: true }))
  await r.controller.save()
  expect(r.transport.save.mock.calls[1][0]).toMatchObject({ baseVersion: "2", editorRevision: "doc:2:0" })
  await r.controller.close()
})

it("does not let an older valid ACK hide a newer failed manual snapshot", async () => {
  const r = rig(), ack = deferred<ReturnType<typeof receipt>>()
  r.transport.save.mockReturnValueOnce(ack.promise)
  const first = r.controller.save()
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
  r.engine.snapshot.mockResolvedValueOnce({ bytes: new Uint8Array([3]), editorRevision: "doc:2:0" })
  r.engine.validate.mockRejectedValueOnce(new Error("new native state failed validation"))
  await r.controller.save()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "draft", dirty: true }))
  ack.resolve(receipt(r.transport.save.mock.calls[0][0]))
  await first
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ dirty: true }))
  expect(r.state.mock.calls.at(-1)?.[0].phase).not.toBe("saved")
  await r.controller.close()
})

it("does not persist a late snapshot after read revocation or call transport", async () => {
  const r = rig(), snapshot = deferred<{ bytes: Uint8Array; editorRevision: string }>()
  r.engine.snapshot.mockReturnValueOnce(snapshot.promise)
  const saving = r.controller.save()
  await vi.waitFor(() => expect(r.engine.snapshot).toHaveBeenCalledOnce())
  await r.controller.revokeRead()
  snapshot.resolve({ bytes: new Uint8Array([9]), editorRevision: "doc:1:0" })
  await saving
  expect(r.journal.persist).not.toHaveBeenCalled()
  expect(r.transport.save).not.toHaveBeenCalled()
  expect(r.journal.revokeRead).toHaveBeenCalledOnce()
})

it("debounces native saving without relying on closing or changing tab visibility", async () => {
  vi.useFakeTimers()
  const r = rig()
  r.controller.edited()
  await vi.advanceTimersByTimeAsync(19)
  expect(r.transport.save).not.toHaveBeenCalled()
  await vi.advanceTimersByTimeAsync(1)
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
  await r.controller.close()
})


it("reconcile cannot adopt a later head instead of the pinned commit successor", async () => {
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new Error("lost ACK"))
  await r.controller.save()
  r.transport.reconcile.mockImplementationOnce(async req => ({ ...receipt(req), version: "3" }))
  await r.controller.reconcile()
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "uncertain", dirty: true }))
  await r.controller.close()
})

it("uses snapshot order rather than ordering opaque revision tokens", async () => {
  const r = rig()
  r.engine.snapshot.mockResolvedValueOnce({ bytes: new Uint8Array([1]), editorRevision: "z-doc:99:0" })
  await r.controller.save()
  r.engine.snapshot.mockResolvedValueOnce({ bytes: new Uint8Array([2]), editorRevision: "a-doc:1:0" })
  await r.controller.save()
  expect(r.transport.save).toHaveBeenCalledTimes(2)
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "saved", dirty: false }))
  await r.controller.close()
})

it("rejects changed bytes under the same opaque engine revision token", async () => {
  const r = rig()
  await r.controller.save()
  r.engine.snapshot.mockResolvedValueOnce({ bytes: new Uint8Array([9]), editorRevision: "doc:1:0" })
  await r.controller.save()
  expect(r.transport.save).toHaveBeenCalledOnce()
  expect(r.journal.persist).toHaveBeenCalledTimes(2)
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "draft", dirty: true, reason: "engine" }))
  await r.controller.close()
})


it("preserves a canonical int64 generation above the JavaScript integer limit", async () => {
  const r = rig("1", "9007199254740993")
  await r.controller.save()
  expect(r.transport.save.mock.calls[0][0].generation).toBe("9007199254740993")
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "saved", dirty: false }))
  await r.controller.close()
})


it("rejects an ACK for a neighboring large generation without rounding", async () => {
  const r = rig("1", "9007199254740993")
  r.transport.save.mockImplementationOnce(async req => ({ ...receipt(req), generation: "9007199254740992" }))
  await r.controller.save()
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "uncertain", dirty: true }))
  await r.controller.close()
})

it.each(["0", "01", "-1", "9223372036854775808"])("rejects a noncanonical positive generation %s", generation => {
  expect(() => rig("1", generation)).toThrow()
})

it("publishes a receipt only after journal confirmation and keeps its validated metadata immutable", async () => {
  const r = rig(), disk = deferred<void>()
  const response = receipt({ applicationId: "wordcraft", enginePin: "engine-pin", bytes: new Uint8Array(), editorRevision: "doc:1:0", generation: "1", sessionId: "tab-a", baseVersion: "1", workspaceId: "w", pageId: "p", contentHash: "unused" })
  r.transport.save.mockImplementationOnce(async req => { Object.assign(response, receipt(req)); return response })
  r.journal.confirm.mockReturnValueOnce(disk.promise)
  const saving = r.controller.save()
  await vi.waitFor(() => expect(r.journal.confirm).toHaveBeenCalledOnce())
  expect(r.onReceipt).not.toHaveBeenCalled()
  const valid = { ...response }; response.contentHash = "changed-after-validation"; response.version = "999"
  disk.resolve(); await saving
  expect(r.onReceipt).toHaveBeenCalledExactlyOnceWith(valid)
  await r.controller.close()
})
it("does not publish a receipt after read retirement during journal confirmation", async () => {
  const r = rig(), disk = deferred<void>(); r.journal.confirm.mockReturnValueOnce(disk.promise)
  const saving = r.controller.save(); await vi.waitFor(() => expect(r.journal.confirm).toHaveBeenCalledOnce())
  await r.controller.revokeRead(); disk.resolve(); await saving
  expect(r.onReceipt).not.toHaveBeenCalled()
})

it("pins immutable scope across an awaited snapshot even when host options are reused", async () => {
  const r = rig(), snapshot = deferred<{ bytes: Uint8Array; editorRevision: string }>()
  r.engine.snapshot.mockReturnValueOnce(snapshot.promise)
  const saving = r.controller.save()
  await vi.waitFor(() => expect(r.engine.snapshot).toHaveBeenCalledOnce())
  Object.assign(r.options, { workspaceId: "foreign-workspace", pageId: "foreign-page", generation: "2", sessionId: "foreign-tab", applicationId: "gridcraft", enginePin: "other-pin", baseVersion: "90" })
  snapshot.resolve({ bytes: new Uint8Array([1, 2]), editorRevision: "opaque-original" }); await saving
  expect(r.transport.save).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ workspaceId: "w", pageId: "p", generation: "1", sessionId: "tab-a", applicationId: "wordcraft", enginePin: "engine-pin", baseVersion: "1" }), expect.any(AbortSignal), expect.any(Function))
  await r.controller.close()
})

it("forwards two manual RPC ticket IDs to separate fresh snapshots", async () => {
  const r = rig()
  const first = r.controller.save("ticket-one"), second = r.controller.save("ticket-two")
  await Promise.all([first, second])
  expect(r.engine.snapshot).toHaveBeenNthCalledWith(1, expect.any(AbortSignal), "ticket-one")
  expect(r.engine.snapshot).toHaveBeenNthCalledWith(2, expect.any(AbortSignal), "ticket-two")
  await r.controller.close()
})
it("retains the second manual RPC snapshot through a delayed first ACK and ACKs each exact ticket", async () => {
  const r = rig(), firstACK = deferred<ReturnType<typeof receipt>>()
  r.engine.snapshot.mockImplementation(async (...args: unknown[]) => ({ bytes: new TextEncoder().encode(String(args[1])), editorRevision: `rpc:${args[1]}` }))
  r.transport.save.mockReturnValueOnce(firstACK.promise)
  const first = r.controller.save("ticket-one")
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
  const second = r.controller.save("ticket-two")
  await vi.waitFor(() => expect(r.journal.persist).toHaveBeenCalledTimes(2))
  expect(r.transport.save).toHaveBeenCalledOnce()
  firstACK.resolve(receipt(r.transport.save.mock.calls[0][0])); await Promise.all([first, second])
  expect(r.transport.save).toHaveBeenCalledTimes(2)
  expect(r.transport.save.mock.calls[0][0]).toMatchObject({ editorRevision: "rpc:ticket-one", baseVersion: "1" })
  expect(r.transport.save.mock.calls[1][0]).toMatchObject({ editorRevision: "rpc:ticket-two", baseVersion: "2" })
  expect(r.onReceipt.mock.calls.map(call => call[0].editorRevision)).toEqual(["rpc:ticket-one", "rpc:ticket-two"])
  await r.controller.close()
})
it("bounds concurrent manual RPC saves without a lifetime save cap", async () => {
  const r = rig(), firstACK = deferred<ReturnType<typeof receipt>>()
  r.engine.snapshot.mockImplementation(async (...args: unknown[]) => ({ bytes: new TextEncoder().encode(String(args[1])), editorRevision: `rpc:${args[1]}` }))
  r.transport.save.mockReturnValueOnce(firstACK.promise)
  const saves = Array.from({ length: 4 }, (_, i) => r.controller.save(`ticket-${i}`))
  saves.forEach(save => { void save.catch(() => {}) })
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
  await expect(r.controller.save("ticket-overflow")).rejects.toThrow("native_save_backpressure")
  firstACK.resolve(receipt(r.transport.save.mock.calls[0][0])); await Promise.all(saves)
  await expect(r.controller.save("ticket-after-drain")).resolves.toBeUndefined()
  expect(r.transport.save).toHaveBeenCalledTimes(5); await r.controller.close()
})
it("retains unsent manual RPC drafts after unknown ACK and requires explicit recovery", async () => {
  const r = rig(), firstACK = deferred<ReturnType<typeof receipt>>()
  r.engine.snapshot.mockImplementation(async (...args: unknown[]) => ({ bytes: new Uint8Array([1, 2]), editorRevision: `rpc:${args[1]}` }))
  r.transport.save.mockImplementationOnce(async () => { await firstACK.promise; throw new Error("lost ACK") })
  const first = r.controller.save("ticket-first"); void first.catch(() => {})
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
  const second = r.controller.save("ticket-second"); void second.catch(() => {})
  await vi.waitFor(() => expect(r.journal.persist).toHaveBeenCalledTimes(2))
  // The waiting ticket looks the original up first (#5075); the server can't tell yet.
  r.transport.reconcile.mockRejectedValue(new Error("offline"))
  firstACK.resolve(receipt(r.transport.save.mock.calls[0][0]))
  await expect(first).rejects.toThrow("unconfirmed")
  await expect(second).rejects.toThrow("unconfirmed")
  expect(r.transport.reconcile).toHaveBeenCalledOnce()
  expect(r.transport.save).toHaveBeenCalledOnce(); expect(r.onReceipt).not.toHaveBeenCalled()
  expect(r.journal.confirm).not.toHaveBeenCalled(); await r.controller.close()
})
it("does not overwrite a newer durable draft when a waiting manual RPC snapshot rebases", async () => {
  const r = rig(), firstACK = deferred<ReturnType<typeof receipt>>()
  let recovery: { editorRevision: string; baseVersion: string } | undefined
  r.engine.snapshot.mockImplementation(async (...args: unknown[]) => ({ bytes: new TextEncoder().encode(String(args[1])), editorRevision: `rpc:${args[1] ?? "newer-auto"}` }))
  r.journal.persist.mockImplementation(async (draft: NativeDraft) => { recovery = { editorRevision: draft.editorRevision, baseVersion: draft.baseVersion } })
  r.journal.confirm.mockImplementation(async (draft: NativeDraft) => { if (recovery?.editorRevision === draft.editorRevision && recovery.baseVersion === draft.baseVersion) recovery = undefined })
  r.transport.save.mockReturnValueOnce(firstACK.promise)
  const first = r.controller.save("first-ticket")
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
  const second = r.controller.save("second-ticket")
  await vi.waitFor(() => expect(r.journal.persist).toHaveBeenCalledTimes(2))
  await r.controller.save()
  expect(recovery?.editorRevision).toBe("rpc:newer-auto")
  firstACK.resolve(receipt(r.transport.save.mock.calls[0][0])); await Promise.all([first, second])
  expect(r.transport.save).toHaveBeenCalledTimes(2)
  expect(recovery?.editorRevision).toBe("rpc:newer-auto")
  await r.controller.close()
})
it("publishes a receipt without letting an asynchronous observer failure change Saved", async () => {
  const r = rig(); r.onReceipt.mockRejectedValueOnce(new Error("UI observer failed"))
  await r.controller.save(); await Promise.resolve()
  expect(r.onReceipt).toHaveBeenCalledOnce()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "saved" }))
  await r.controller.close()
})

it("does not overwrite readonly state when the receipt observer retires write authority", async () => {
  const r = rig(); r.onReceipt.mockImplementationOnce(() => r.controller.revokeWrite())
  await r.controller.save()
  expect(r.state.mock.calls.map(call => call[0].phase)).not.toContain("saved")
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "read-only" }))
  await r.controller.close()
})

it("does not create a version when an opaque editor revision changes but the bytes match the confirmed save", async () => {
  const r = rig()
  await r.controller.save()
  r.engine.snapshot.mockResolvedValueOnce({ bytes: new Uint8Array([1, 2]), editorRevision: "doc:next:opaque" })
  r.controller.edited()
  await vi.waitFor(() => expect(r.engine.snapshot).toHaveBeenCalledTimes(2))
  await new Promise(done => setTimeout(done, 50))
  expect(r.transport.save).toHaveBeenCalledOnce()
  await r.controller.close()
})

it("still journals newer edits after an unknown ACK without automatically retrying transport", async () => {
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new Error("lost acknowledgement"))
  await r.controller.save()
  r.engine.snapshot.mockResolvedValueOnce({ bytes: new Uint8Array([3]), editorRevision: "doc:newer:opaque" })
  r.controller.edited()
  await vi.waitFor(() => expect(r.journal.persist).toHaveBeenLastCalledWith(expect.objectContaining({ editorRevision: "doc:newer:opaque", bytes: new Uint8Array([3]) }), undefined, expect.any(Number)))
  expect(r.transport.save).toHaveBeenCalledOnce()
  await r.controller.close()
})
it("returns an awaitable write-retirement barrier only after the fresh native draft is durable", async () => {
  const r = rig()
  let complete!: (value: { bytes: Uint8Array; editorRevision: string }) => void
  r.engine.snapshot.mockImplementationOnce(() => new Promise(resolve => { complete = resolve }))
  const retiring = r.controller.revokeWrite()
  try {
    expect(retiring).toBeInstanceOf(Promise)
    expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "read-only" }))
    await vi.waitFor(() => expect(r.engine.snapshot).toHaveBeenCalledOnce())
    expect(r.journal.persist).not.toHaveBeenCalled()
    complete({ bytes: new Uint8Array([4]), editorRevision: "last-unblurred-draft" })
    await expect(retiring).resolves.toBe(true)
    expect(r.journal.persist).toHaveBeenLastCalledWith(expect.objectContaining({ editorRevision: "last-unblurred-draft", bytes: new Uint8Array([4]) }), undefined, expect.any(Number))
    expect(r.transport.save).not.toHaveBeenCalled()
  } finally { await r.controller.close() }
})
it("read revocation interrupts a write-retirement wait without waiting for a hung editor", async () => {
  const r = rig()
  r.engine.snapshot.mockImplementationOnce(() => new Promise(() => {}))
  const retiring = r.controller.revokeWrite()
  try {
    expect(retiring).toBeInstanceOf(Promise)
    await vi.waitFor(() => expect(r.engine.snapshot).toHaveBeenCalledOnce())
    await r.controller.revokeRead()
    await expect(retiring).resolves.toBe(false)
    expect(r.journal.revokeRead).toHaveBeenCalledOnce()
    expect(r.journal.persist).not.toHaveBeenCalled()
  } finally { await r.controller.close() }
})
it("reports an unconfirmed write retirement when the editor cannot finish before its deadline", async () => {
  const r = rig()
  vi.useFakeTimers()
  r.engine.snapshot.mockImplementationOnce(() => new Promise(() => {}))
  const retiring = r.controller.revokeWrite()
  await vi.advanceTimersByTimeAsync(10_001)
  await expect(retiring).resolves.toBe(false)
  expect(r.journal.persist).not.toHaveBeenCalled()
  expect(r.transport.save).not.toHaveBeenCalled()
  expect(r.controller.revokeWrite()).toBe(retiring)
  await r.controller.close()
})
it("reports a failed write retirement without pretending an undurable draft was captured", async () => {
  const r = rig()
  r.journal.persist.mockRejectedValueOnce(new Error("storage unavailable"))
  await expect(r.controller.revokeWrite()).resolves.toBe(false)
  expect(r.transport.save).not.toHaveBeenCalled()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "read-only" }))
  await r.controller.close()
})
it("reuses one write-retirement barrier when its state observer requests retirement again", async () => {
  const r = rig()
  let nested: Promise<boolean> | undefined
  r.state.mockImplementationOnce(() => { nested = r.controller.revokeWrite() })
  const retiring = r.controller.revokeWrite()
  try {
    expect(nested).toBe(retiring)
    await expect(retiring).resolves.toBe(true)
    expect(r.engine.snapshot).toHaveBeenCalledOnce()
  } finally { await r.controller.close() }
})

it("flush waits for pending transport and commits its own snapshot without inventing a native save ticket", async () => {
  const r = rig(), first = deferred<ReturnType<typeof receipt>>()
  r.engine.snapshot.mockResolvedValueOnce({ bytes: new Uint8Array([1]), editorRevision: "idle" }).mockResolvedValueOnce({ bytes: new Uint8Array([2]), editorRevision: "final" })
  r.transport.save.mockReturnValueOnce(first.promise)
  const idle = r.controller.save()
  await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
  const flush = r.controller.flush()
  await vi.waitFor(() => expect(r.engine.snapshot).toHaveBeenCalledTimes(2))
  expect(r.engine.snapshot.mock.calls[1]).toEqual([expect.any(AbortSignal), undefined])
  expect(r.transport.save).toHaveBeenCalledOnce()
  first.resolve(receipt(r.transport.save.mock.calls[0][0]))
  await Promise.all([idle, flush])
  expect(r.transport.save).toHaveBeenCalledTimes(2)
  expect(r.transport.save.mock.calls[1][0]).toMatchObject({ baseVersion: "2", editorRevision: "final" })
  expect(r.onReceipt).toHaveBeenCalledTimes(2)
  expect(r.state).toHaveBeenLastCalledWith({ phase: "saved", dirty: false })
  await r.controller.close()
})

it("proves a lost acknowledgement when write ends after the lease expired, without saving again", async () => {
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new Error("lost ACK"))
  await r.controller.save()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "uncertain" }))
  const lost = r.transport.save.mock.calls[0][0]
  await expect(r.controller.revokeWrite()).resolves.toBe(true)
  expect(r.transport.save).toHaveBeenCalledOnce()
  expect(r.transport.reconcile).toHaveBeenCalledOnce()
  expect(r.transport.reconcile.mock.calls[0][0]).toMatchObject({ contentHash: lost.contentHash, baseVersion: "1", generation: "1" })
  // Both the lost attempt and the identical fresh capture are confirmed, so no recovery is offered.
  expect(r.journal.confirm.mock.calls.map(c => c[0].contentHash)).toEqual([lost.contentHash, lost.contentHash])
  await r.controller.close()
})

it("keeps the captured draft for comparison when the lost acknowledgement cannot be proven", async () => {
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new Error("lost ACK"))
  r.transport.reconcile.mockRejectedValueOnce(new NativeSaveError("conflict"))
  await r.controller.save()
  await expect(r.controller.revokeWrite()).resolves.toBe(true)
  expect(r.transport.reconcile).toHaveBeenCalledOnce()
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.transport.save).toHaveBeenCalledOnce()
  await r.controller.close()
})

// Write and read revoked together: the fresh capture is journaled, then the
// lost save's reconcile reports read loss. It takes the same purge path as a
// save that reports read_revoked; any other reconcile error keeps the draft.
it.each([
  ["after an uncertain save", false],
  ["for a save still in flight", true],
] as const)("purges the journal when reconcile reports read_revoked during write revocation (%s)", async (_case, inFlight) => {
  const r = rig()
  if (inFlight) r.transport.save.mockImplementationOnce(() => new Promise(() => {}))
  else r.transport.save.mockRejectedValueOnce(new Error("lost ACK"))
  r.transport.reconcile.mockRejectedValueOnce(new NativeSaveError("read_revoked"))
  if (inFlight) { void r.controller.save(); await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce()) }
  else await r.controller.save()
  const captured = await r.controller.revokeWrite()
  expect(r.transport.reconcile).toHaveBeenCalledOnce()
  // The fresh capture was journaled before reconcile; read loss must erase it.
  expect(r.journal.persist.mock.invocationCallOrder.at(-1)!).toBeLessThan(r.transport.reconcile.mock.invocationCallOrder[0])
  expect(r.journal.revokeRead).toHaveBeenCalledOnce()
  // A purged capture is no capture: the host must not hand it off or list it.
  expect(captured).toBe(false)
  expect(r.journal.confirm).not.toHaveBeenCalled()
  expect(r.transport.save).toHaveBeenCalledOnce()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "revoked", reason: "read_revoked" }))
  await r.controller.close()
})

it("a write refusal from reconcile during write revocation keeps the captured draft", async () => {
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new Error("lost ACK"))
  r.transport.reconcile.mockRejectedValueOnce(new NativeSaveError("write_revoked"))
  await r.controller.save()
  await expect(r.controller.revokeWrite()).resolves.toBe(true)
  expect(r.journal.revokeRead).not.toHaveBeenCalled()
  expect(r.journal.confirm).not.toHaveBeenCalled()
  await r.controller.close()
})

it("releases a saved document as clean: a final capture of the confirmed bytes is that version (#5089)", async () => {
  const r = rig()
  r.controller.edited()
  await r.controller.save()
  expect(r.transport.save).toHaveBeenCalledOnce()
  expect(await r.controller.revokeWrite()).toBe(true)
  expect(r.transport.save).toHaveBeenCalledOnce()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "read-only", dirty: false }))
  // The journal must not keep the final capture as a draft to offer on the next open.
  expect(r.journal.persist).toHaveBeenCalledTimes(2)
  expect(r.journal.confirm).toHaveBeenCalledTimes(2)
  expect(r.journal.confirm).toHaveBeenLastCalledWith(expect.objectContaining({ baseVersion: "2" }))
  await r.controller.close()
})

it("keeps a final capture with other bytes as a draft after a save (#5089)", async () => {
  const r = rig()
  r.controller.edited()
  await r.controller.save()
  r.engine.snapshot.mockResolvedValueOnce({ bytes: new Uint8Array([9]), editorRevision: "doc:1:1" })
  r.controller.edited("doc:1:1")
  const confirms = r.journal.confirm.mock.calls.length
  expect(await r.controller.revokeWrite()).toBe(true)
  expect(r.journal.confirm).toHaveBeenCalledTimes(confirms)
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "read-only", dirty: true }))
  await r.controller.close()
})

it("keeps the draft when the save before a release was never confirmed (#5089)", async () => {
  const r = rig()
  r.controller.edited()
  r.transport.save.mockRejectedValueOnce(new Error("lost ACK"))
  await r.controller.save()
  const confirms = r.journal.confirm.mock.calls.length
  r.transport.reconcile.mockRejectedValue(new Error("offline"))
  await r.controller.revokeWrite()
  expect(r.journal.confirm).toHaveBeenCalledTimes(confirms)
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "read-only", dirty: true }))
  await r.controller.close()
})

it("lets a workbook Sheet wait up to 30 s before an autosave; other documents keep 5 s", () => {
  const base = rig().options
  expect(() => createSingleEditorSave({ ...base, idleMs: 10_000 })).toThrow("invalid_save_deadline")
  const sheet = { ...base, applicationId: "gridcraft", format: "xlsx" as const }
  expect(() => createSingleEditorSave({ ...sheet, idleMs: 10_000 })).not.toThrow()
  expect(() => createSingleEditorSave({ ...sheet, idleMs: 30_001 })).toThrow("invalid_save_deadline")
})

it("saves a workbook Sheet's file as the editor gave it: no compaction, no engine validation, its format sent", async () => {
  const r = rig()
  const file = new Uint8Array(3 << 20).map((_, i) => i % 251); file[0] = 0x50; file[1] = 0x4b
  const engine = { snapshot: vi.fn().mockResolvedValue({ bytes: file, editorRevision: "doc-1:7", format: "xlsm" }) }
  const controller = createSingleEditorSave({ ...r.options, applicationId: "gridcraft", format: "xlsx", engine, idleMs: 10_000 })
  await controller.save()
  const sent = r.transport.save.mock.calls[0][0]
  expect(sent.format).toBe("xlsm")
  expect(Array.from(sent.bytes.subarray(0, 8))).toEqual(Array.from(file.subarray(0, 8)))
  expect(sent.bytes.byteLength).toBe(file.byteLength)
  expect(r.journal.persist.mock.calls[0][0].format).toBe("xlsm")
  await controller.close()
})

it("refuses a workbook file past the workbook limit as too large and sends nothing", async () => {
  const r = rig()
  const big = new Uint8Array(GRIDCRAFT_MAX_FILE_BYTES + 1); big[0] = 0x50; big[1] = 0x4b
  const engine = { snapshot: vi.fn().mockResolvedValue({ bytes: big, editorRevision: "doc-1:8" }) }
  const controller = createSingleEditorSave({ ...r.options, applicationId: "gridcraft", format: "xlsx", engine })
  await controller.save()
  expect(r.transport.save).not.toHaveBeenCalled()
  expect(r.state).toHaveBeenLastCalledWith(expect.objectContaining({ reason: "document_too_large" }))
  await controller.close()
})

it("never stores the editor's rewrite of an untouched workbook: a hand-over stays on the loaded version", async () => {
  // The editor's file of an unedited workbook is not the stored file byte for byte; its revision, mounted at open, says it is untouched.
  const r = rig()
  const stored = new Uint8Array([0x50, 0x4b, 3, 4, 1]), rewritten = new Uint8Array([0x50, 0x4b, 3, 4, 2])
  const engine = { snapshot: vi.fn().mockResolvedValue({ bytes: rewritten, editorRevision: "doc-1:1", nativeState: "doc-1:1", format: "xlsx" }) }
  const controller = createSingleEditorSave({ ...r.options, applicationId: "gridcraft", format: "xlsx", engine, loaded: { bytes: stored, mountedState: "doc-1:1" } })
  await controller.flush()
  expect(engine.snapshot).toHaveBeenCalled()
  expect(r.transport.save).not.toHaveBeenCalled()
  await controller.close()
})

it("stores an edited workbook on hand-over even when its revision marker is the editor's own", async () => {
  const r = rig()
  const stored = new Uint8Array([0x50, 0x4b, 3, 4, 1]), edited = new Uint8Array([0x50, 0x4b, 3, 4, 3])
  const engine = { snapshot: vi.fn().mockResolvedValue({ bytes: edited, editorRevision: "doc-1:2", nativeState: "doc-1:2", format: "xlsx" }) }
  const controller = createSingleEditorSave({ ...r.options, applicationId: "gridcraft", format: "xlsx", engine, loaded: { bytes: stored, mountedState: "doc-1:1" } })
  controller.edited("doc-1:2")
  await controller.flush()
  expect(r.transport.save).toHaveBeenCalledTimes(1)
  await controller.close()
})

it.each([["doc:3", "doc:2"], ["doc:2", "doc:3"]])("autosaves the newer Sheet edit after %s then %s during reconciliation", async (first, second) => {
  vi.useFakeTimers()
  const r = rig(), reply = deferred<void>()
  const snapshot = (n: number) => ({ bytes: new Uint8Array([0x50, 0x4b, n]), editorRevision: `doc:${n}`, format: "xlsx" })
  const engine = { snapshot: vi.fn().mockResolvedValueOnce(snapshot(2)).mockResolvedValue(snapshot(3)) }
  const controller = createSingleEditorSave({ ...r.options, applicationId: "gridcraft", format: "xlsx", engine })
  r.transport.save.mockRejectedValueOnce(new Error("lost acknowledgement"))
  r.transport.reconcile.mockImplementationOnce(async request => { await reply.promise; return receipt(request) })
  try {
    await expect(controller.save("ticket")).rejects.toThrow("unconfirmed")
    const checking = controller.reconcile()
    await vi.advanceTimersByTimeAsync(0)
    expect(r.transport.reconcile).toHaveBeenCalledOnce()
    controller.edited(first)
    controller.edited(second)
    reply.resolve()
    await checking
    expect(r.state).toHaveBeenLastCalledWith({ phase: "dirty", dirty: true })
    await vi.advanceTimersByTimeAsync(r.options.idleMs)
    expect(r.transport.save).toHaveBeenCalledTimes(2)
    expect(r.transport.save.mock.calls[1][0]).toMatchObject({ editorRevision: "doc:3", baseVersion: "2" })
    expect(r.state).toHaveBeenLastCalledWith({ phase: "saved", dirty: false })
  } finally {
    await controller.close()
    await r.controller.close()
    vi.useRealTimers()
  }
})
