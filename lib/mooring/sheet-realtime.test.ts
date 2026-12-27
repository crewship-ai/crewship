// @vitest-environment node
import { createHash, webcrypto } from "node:crypto"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import contract from "../../testdata/craft/sheet-realtime-contract.json"
import { createNativeDocumentClient } from "./native-document-client"
import { readMergedSheetSave, readSheetPresence, readSheetRealtimeAuthority, type SheetRange } from "./sheet-realtime"
import type { NativeDraft, NativeRecovery } from "./native-draft"
import { createSingleEditorSave, NativeSaveError, type NativeSaveRequest } from "./single-editor-save"

beforeEach(() => vi.stubGlobal("crypto", webcrypto))
afterEach(() => vi.unstubAllGlobals())

const submitted: NativeSaveRequest = {
  workspaceId: "w", pageId: "p", applicationId: "gridcraft", enginePin: "a".repeat(64), baseVersion: "1",
  generation: "2", sessionId: "session", editorRevision: "doc:4", attemptId: "attempt-1",
  bytes: Uint8Array.of(80, 75, 3), contentHash: `sha256:${"a".repeat(64)}`, format: "xlsx",
}
function merged(request: NativeSaveRequest) {
  const bytes = Buffer.from([80, 75, 4])
  const hash = "sha256:" + createHash("sha256").update(bytes).digest("hex")
  const { bytes: _bytes, attemptId, ...binding } = request
  return {
    kind: "merged", submitted: { attempt_id: attemptId, base_version: request.baseVersion, editor_revision: request.editorRevision, content_hash: request.contentHash },
    receipt: { ...binding, baseVersion: "2", version: "3", issuedBy: "crewship", durability: "node", phase: "committed", contentHash: hash, candidateHash: hash },
    head_content_hash: hash, bytes: bytes.toString("base64"),
    overlap: [], agent_ranges: [{ sheet: "Other", a1: "B2" }], head_ranges: [{ sheet: "Data", a1: "C2" }],
  }
}

it("binds the merged reply to the original attempt and verifies the canonical bytes and footprint", async () => {
  const value = merged(submitted)
  expect((await readMergedSheetSave({ ...value, bytes: Uint8Array.of(80, 75, 4) }, submitted))?.receipt.version).toBe("3")
  const { head_ranges: _head, ...legacy } = value
  expect(await readMergedSheetSave(legacy, submitted)).toBeUndefined()
  expect((await readMergedSheetSave({ ...value, head_ranges: [] }, submitted))?.headRanges).toEqual([])
  expect(await readMergedSheetSave(value, submitted)).toMatchObject({ bytes: Uint8Array.of(80, 75, 4), agentRanges: [{ sheet: "Other", a1: "B2" }] })
  expect(await readMergedSheetSave(value, { ...submitted, attemptId: "another-attempt" })).toBeUndefined()
  expect(await readMergedSheetSave({ ...value, bytes: "AAAA" }, submitted)).toBeUndefined()
  expect(await readMergedSheetSave({ ...value, agent_ranges: [{ sheet: "Other", a1: "https://example.test" }] }, submitted)).toBeUndefined()
  expect(await readMergedSheetSave({ ...value, receipt: { ...value.receipt, sessionId: "other" } }, submitted)).toBeUndefined()
})

it("adopts a merged reconcile using the original capture and never exact-ACKs it", async () => {
  const save = vi.fn(async () => { throw Error("response lost") })
  const reconcile = vi.fn(async (request: NativeSaveRequest) => merged(request))
  const adoptMerged = vi.fn(async () => ({ nativeState: "doc:saved-5", dirty: true }))
  const onReceipt = vi.fn()
  const confirm = vi.fn(async () => {})
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: "gridcraft", enginePin: "a".repeat(64), baseVersion: "1", generation: "2", sessionId: "session", format: "xlsx", idleMs: 30_000,
    journal: { async persist() {}, confirm, async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {} },
    engine: { async snapshot() { return { bytes: submitted.bytes, editorRevision: "doc:4", nativeState: "doc:4", captureId: "capture-1" } } },
    transport: { save, reconcile }, adoptMerged, onReceipt, onState() {},
  })
  try {
    controller.edited()
    await controller.save("manual").catch(() => {})
    await controller.reconcile()
    expect(adoptMerged).toHaveBeenCalledWith(expect.objectContaining({ receipt: expect.objectContaining({ version: "3" }) }), "capture-1")
    expect(onReceipt).not.toHaveBeenCalled()
    expect(confirm).toHaveBeenCalledWith(expect.objectContaining({ editorRevision: "doc:4" }))
    expect(controller.currentBase()).toBe("3")
    expect(controller.confirmedVersion()).toBeUndefined()
  } finally { await controller.close() }
})

it("keeps presence metadata bounded and excludes cell data", () => {
  const presence = { op_id: "op-1", run_id: "run-1", agent: { id: "agent-1", name: "Morgan" }, phase: "started", ranges: [{ sheet: "Data", a1: "A2:A10", value: "hidden" }], ttl_ms: 1500 }
  expect(readSheetPresence(presence)).toEqual({ phase: "started", presence: { actorId: "agent-1", label: "Morgan", activityId: "op-1", ttlMs: 1500, ranges: [{ sheet: "Data", a1: "A2:A10" }] } })
  expect(readSheetPresence({ ...presence, kind: "read" })?.kind).toBe("read")
  expect(readSheetPresence({ ...presence, kind: "write" })?.kind).toBe("write")
  expect(readSheetPresence({ ...presence, kind: "future" })?.kind).toBeUndefined()
  expect(readSheetPresence({ ...presence, ttl_ms: 999_999 })).toBeUndefined()
})


it("opens the server contract's chat admission and proves the matching lease", async () => {
  const fetch = vi.fn<typeof globalThis.fetch>()
    .mockResolvedValueOnce(Response.json(contract.session))
    .mockResolvedValueOnce(Response.json(contract.lease))
  const client = createNativeDocumentClient({ workspaceId: "workspace-1", pageId: "sheet-1", chatId: "chat-1", fetch })
  const signal = new AbortController().signal
  try {
    const opened = await client.open(signal)
    expect(opened).toMatchObject({ realtime: { canWrite: true, generation: "1" } })
    expect(fetch.mock.calls[0]?.[1]?.body).toBe('{"chat_id":"chat-1"}')
    const lease = await client.lease(signal)
    expect(readSheetRealtimeAuthority(lease, opened.realtime?.generation)).toEqual({ canEdit: true, generation: "1" })
    expect(readSheetRealtimeAuthority(lease, "2")).toEqual({ canEdit: true })
  } finally {
    client.close()
  }
})

it("classifies only the realtime worker's explicit 503 as safe to retry", async () => {
  const fetch = vi.fn<typeof globalThis.fetch>()
    .mockResolvedValueOnce(Response.json(contract.session))
    .mockResolvedValueOnce(Response.json({ reason: "busy" }, { status: 503 }))
    .mockResolvedValueOnce(new Response("Unavailable", { status: 503 }))
  const receipt = contract.merged.receipt
  const client = createNativeDocumentClient({ workspaceId: receipt.workspaceId, pageId: receipt.pageId, chatId: "chat-1", fetch })
  const signal = new AbortController().signal
  const request = { ...submitted, ...receipt, attemptId: contract.merged.submitted.attempt_id }
  try {
    await client.open(signal)
    await expect(client.save(request, signal)).rejects.toMatchObject({ reason: "busy" })
    await expect(client.save(request, signal)).rejects.toThrow("native_snapshot_unconfirmed")
  } finally { client.close() }
})

it.each([contract.merged, contract.merged_unchanged])("accepts the canonical merge contract for $submitted.attempt_id", async value => {
  const { receipt, submitted: attempt } = value
  const request: NativeSaveRequest = {
    ...submitted, workspaceId: receipt.workspaceId, pageId: receipt.pageId, enginePin: receipt.enginePin,
    generation: receipt.generation, sessionId: receipt.sessionId, attemptId: attempt.attempt_id,
    baseVersion: attempt.base_version, editorRevision: attempt.editor_revision, contentHash: attempt.content_hash,
  }
  const parsed = await readMergedSheetSave(value, request)
  expect(parsed?.receipt).toEqual(receipt)
  expect(parsed?.bytes).toEqual(new Uint8Array(Buffer.from(value.bytes, "base64")))
  expect(parsed?.agentRanges).toEqual(value.agent_ranges)
  expect(parsed?.headRanges).toEqual(value.head_ranges)
  expect(await readMergedSheetSave({ ...value, receipt: { ...receipt, version: request.baseVersion } }, request)).toBeUndefined()
})

it("uses the shared presence snapshot, start and end messages", () => {
  expect(contract.presence_snapshot.operations.map(readSheetPresence)).toEqual([readSheetPresence(contract.presence_started)])
  expect(readSheetPresence(contract.presence_started)).toMatchObject({
    phase: "started", presence: { activityId: "operation-1", label: "Agent One", ranges: [{ sheet: "L", a1: "B3:B5" }] },
  })
  expect(readSheetPresence(contract.presence_ended)).toMatchObject({ phase: "ended", presence: { activityId: "operation-1", ttlMs: 0, ranges: [] } })
})

const overlap = [{ sheet: "Other", a1: "B2:B258" }]

function saveRig(transport: Parameters<typeof createSingleEditorSave>[0]["transport"], idleMs = 30_000) {
  let revision = 4
  let bytes = submitted.bytes
  const onReceipt = vi.fn()
  const onState = vi.fn()
  const onConflict = vi.fn()
  const adoptMerged = vi.fn(async () => ({ nativeState: "doc:5", dirty: false }))
  const persist = vi.fn(async () => {})
  const discard = vi.fn()
  const snapshot = vi.fn(async () => ({ bytes, editorRevision: `doc:${revision}`, nativeState: `doc:${revision}`, captureId: `capture-${revision}` }))
  const confirm = vi.fn(async () => {})
  const archiveConflict = vi.fn(async (draft: NativeDraft, ranges: SheetRange[]): Promise<NativeRecovery> =>
    ({ draft, overlap: ranges, actions: ["compare", "copy"] }))
  const controller = createSingleEditorSave({
    ...submitted, idleMs,
    journal: { persist, confirm, archiveConflict, async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {} },
    engine: { snapshot },
    transport, adoptMerged, onReceipt, onConflict, onDiscardCapture: discard, onState,
  })
  return {
    controller, adoptMerged, onReceipt, onState, onConflict, persist, confirm, archiveConflict, discard, snapshot,
    edit() { revision++; bytes = Uint8Array.of(80, 75, 3, 4, revision); controller.edited(`doc:${revision}`) },
  }
}

function exactReceipt(request: NativeSaveRequest, unchanged = false) {
  const { bytes: _bytes, attemptId: _attempt, ...binding } = request
  return { ...binding, version: unchanged ? request.baseVersion : String(BigInt(request.baseVersion) + 1n), ...(unchanged ? { unchanged: true } : {}),
    durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: request.contentHash }
}

it("reconciles the original plain realtime no-op after a lost reply, then publishes a different edit", async () => {
  const save = vi.fn(async (request: NativeSaveRequest) => exactReceipt(request))
    .mockRejectedValueOnce(Error("response lost"))
  const reconcile = vi.fn(async (request: NativeSaveRequest) => exactReceipt(request, true))
    .mockImplementationOnce(async (request: NativeSaveRequest) => ({ ...exactReceipt(request, true), editorRevision: "different" }))
  const r = saveRig({ save, reconcile })
  try {
    await expect(r.controller.save("manual")).rejects.toThrow("unconfirmed")
    await r.controller.reconcile()
    expect(r.onReceipt).not.toHaveBeenCalled()
    await r.controller.reconcile()
    expect(reconcile.mock.calls.map(([request]) => request.attemptId)).toEqual([save.mock.calls[0][0].attemptId, save.mock.calls[0][0].attemptId])
    expect(r.onReceipt).toHaveBeenCalledWith(expect.objectContaining({ unchanged: true, version: "1" }), "capture-4")
    r.edit()
    await r.controller.save("next")
    expect(save).toHaveBeenCalledTimes(2)
    expect(save.mock.calls[1][0]).toMatchObject({ baseVersion: "1", editorRevision: "doc:5" })
    expect(r.controller.currentBase()).toBe("2")
  } finally { await r.controller.close() }
})

it.each([false, true])("sends the same attempt again when the server can give up no more of them, and takes over the merged version (busy first: %s)", async busyFirst => {
  const save = vi.fn(async (request: NativeSaveRequest) => merged(request)).mockRejectedValueOnce(Error("never arrived"))
  if (busyFirst) save.mockRejectedValueOnce(new NativeSaveError("busy"))
  const reconcile = vi.fn(async (_request: NativeSaveRequest) => { throw new NativeSaveError("attempt_limit") })
  const r = saveRig({ save, reconcile })
  // The editor holds the merged workbook once it took it over.
  r.adoptMerged.mockImplementation(async () => {
    r.snapshot.mockResolvedValue({ bytes: Uint8Array.of(80, 75, 4), editorRevision: "doc:5", nativeState: "doc:5", captureId: "capture-5" })
    return { nativeState: "doc:5", dirty: false }
  })
  try {
    await expect(r.controller.save("manual")).rejects.toThrow("unconfirmed")
    if (busyFirst) {
      await r.controller.save().catch(() => {})
      expect(save).toHaveBeenCalledTimes(2)
      expect(r.onState).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "uncertain", dirty: true }))
    }
    await r.controller.save().catch(() => {})
    await vi.waitFor(() => expect(r.adoptMerged).toHaveBeenCalledOnce())
    expect(r.adoptMerged).toHaveBeenCalledWith(expect.anything(), "capture-4")
    expect(save).toHaveBeenCalledTimes(busyFirst ? 3 : 2)
    for (const [request] of save.mock.calls) expect(request).toEqual(save.mock.calls[0][0])
    expect(r.onState).toHaveBeenLastCalledWith({ phase: "saved", dirty: false })
    expect(r.controller.currentBase()).toBe("3")
  } finally { await r.controller.close() }
})

it("automatically retries explicit worker contention with the original capture and one attempt", async () => {
  const reconcile = vi.fn()
  let busy = true
  const save = vi.fn(async (request: NativeSaveRequest) => {
    if (busy) throw new NativeSaveError("busy")
    return merged(request)
  })
  const r = saveRig({ save, reconcile })
  try {
    const saving = r.controller.catchUp("3")
    await vi.waitFor(() => expect(save).toHaveBeenCalledOnce())
    expect(r.discard).not.toHaveBeenCalled()
    r.edit()
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(5), { timeout: 7_000 })
    // The later edit gets a copy in this browser; the capture being sent keeps its ticket.
    expect(r.snapshot).toHaveBeenCalledTimes(2)
    expect(r.persist).toHaveBeenLastCalledWith(expect.objectContaining({ editorRevision: "doc:5" }), undefined, expect.any(Number))
    expect(r.discard.mock.calls).toEqual([["capture-5"]])
    busy = false
    await expect(saving).resolves.toBe(true)
    expect(save).toHaveBeenCalledTimes(6)
    const original = save.mock.calls[0][0]
    expect(original.attemptId).toBeTruthy()
    for (const [request] of save.mock.calls) expect(request).toBe(original)
    expect(reconcile).not.toHaveBeenCalled()
    expect(r.adoptMerged).toHaveBeenCalledWith(expect.any(Object), "capture-4")
    expect(r.confirm).toHaveBeenCalledOnce()
    expect(r.discard).toHaveBeenCalledTimes(2)
    expect(r.controller.currentBase()).toBe("3")
  } finally { await r.controller.close() }
})

it("persists and releases a newer local draft while the original save keeps retrying", async () => {
  const reconcile = vi.fn()
  const save = vi.fn(async (_: NativeSaveRequest) => { throw new NativeSaveError("busy") })
  const r = saveRig({ save, reconcile }, 20)
  const saving = r.controller.catchUp("3")
  try {
    await vi.waitFor(() => expect(save).toHaveBeenCalled())
    r.edit()
    await vi.waitFor(() => expect(r.discard).toHaveBeenCalledWith("capture-5"))
    expect(r.discard).not.toHaveBeenCalledWith("capture-4")
    expect(r.persist).toHaveBeenLastCalledWith(expect.objectContaining({ editorRevision: "doc:5", bytes: Uint8Array.of(80, 75, 3, 4, 5) }), undefined, expect.any(Number))
    await vi.waitFor(() => expect(save.mock.calls.length).toBeGreaterThan(1))
    for (const [request] of save.mock.calls) expect(request).toBe(save.mock.calls[0][0])
    expect(r.snapshot).toHaveBeenCalledTimes(2)
    expect(r.confirm).not.toHaveBeenCalled()
    expect(reconcile).not.toHaveBeenCalled()
  } finally {
    await r.controller.close()
    await expect(saving).resolves.toBe(false)
  }
})

it("after the busy retry limit sends one request at a time, and a person can save the draft at once", async () => {
  let busy = true
  const save = vi.fn(async (request: NativeSaveRequest) => {
    if (busy) throw new NativeSaveError("busy")
    return merged(request)
  })
  const r = saveRig({ save })
  vi.useFakeTimers()
  try {
    const saving = r.controller.catchUp("3")
    await vi.waitFor(() => expect(save).toHaveBeenCalledOnce())
    await vi.advanceTimersByTimeAsync(12_000)
    await expect(saving).resolves.toBe(false)
    expect(save).toHaveBeenCalledTimes(9)
    expect(r.snapshot).toHaveBeenCalledOnce()
    expect(r.onState).toHaveBeenLastCalledWith({ phase: "draft", dirty: true, reason: "busy", standing: "busy", retrying: true })
    expect(r.confirm).not.toHaveBeenCalled()
    // One more try is due by now: one request, not another series, and of a file the editor still keeps.
    await vi.advanceTimersByTimeAsync(7_000)
    // The hash is made outside the fake clock.
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(10))
    await vi.advanceTimersByTimeAsync(4_000)
    expect(save).toHaveBeenCalledTimes(10)
    expect(r.snapshot).toHaveBeenCalledTimes(2)
    expect(save.mock.calls[9][0].attemptId).not.toBe(save.mock.calls[0][0].attemptId)
    busy = false
    await r.controller.save("manual")
    expect(save).toHaveBeenCalledTimes(11)
    expect(r.controller.currentBase()).toBe("3")
  } finally {
    vi.useRealTimers()
    await r.controller.close()
  }
})

// The person presses Save again while the try of the timer is already under way: the press is that try.
it.each([["busy", "on its way"], ["quota", "on its way"], ["busy", "exported"], ["quota", "exported"]] as const)("a press during its own try adds no request when the answer is %s (the try is being %s)", async (answer, stage) => {
  let refuse: ((reason: "busy" | "quota") => void) | undefined
  const save = vi.fn((_request: NativeSaveRequest) => save.mock.calls.length < 10 ? Promise.reject(new NativeSaveError("busy"))
    : new Promise((_, reject) => { refuse = reason => reject(new NativeSaveError(reason)) }))
  const r = saveRig({ save }), realTurn = setImmediate
  vi.useFakeTimers()
  try {
    const saving = r.controller.catchUp("3")
    await vi.waitFor(() => expect(save).toHaveBeenCalledOnce())
    await vi.advanceTimersByTimeAsync(12_000)
    await saving
    expect(save).toHaveBeenCalledTimes(9)
    let exported: (() => void) | undefined
    if (stage === "exported") {
      const answered = r.snapshot.getMockImplementation()!
      r.snapshot.mockImplementationOnce(async () => { await new Promise<void>(resolve => { exported = resolve }); return answered() })
    }
    await vi.advanceTimersByTimeAsync(7_000)
    if (stage === "exported") expect(exported).toBeDefined()
    else await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(10))
    const pressed = [r.controller.save(), r.controller.save()]
    await vi.advanceTimersByTimeAsync(0)
    exported?.()
    await vi.waitFor(() => expect(refuse).toBeDefined())
    refuse!(answer)
    void Promise.all(pressed).catch(() => {})
    // Real time for the hash of a request that must not come.
    for (let i = 0; i < 20; i++) await new Promise<void>(resolve => realTurn(resolve))
    await vi.advanceTimersByTimeAsync(4_000)
    expect(save).toHaveBeenCalledTimes(10)
    expect(r.snapshot).toHaveBeenCalledTimes(2)
    await vi.advanceTimersByTimeAsync(120_000)
    if (answer === "quota") expect(save).toHaveBeenCalledTimes(10)
    else await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(11))
    expect(r.onState).toHaveBeenCalledWith(expect.objectContaining({ phase: "draft", reason: answer }))
  } finally {
    vi.useRealTimers()
    refuse?.("quota")
    await r.controller.close()
  }
})

it("presses during the export of its own try send nothing once the network is gone, and one save follows", async () => {
  const save = vi.fn((_request: NativeSaveRequest) => Promise.reject(new NativeSaveError("busy")))
  const r = saveRig({ save }), realTurn = setImmediate
  const turns = async () => { for (let i = 0; i < 20; i++) await new Promise<void>(resolve => realTurn(resolve)) }
  vi.useFakeTimers()
  try {
    const saving = r.controller.catchUp("3")
    await vi.waitFor(() => expect(save).toHaveBeenCalledOnce())
    await vi.advanceTimersByTimeAsync(12_000)
    await saving
    expect(save).toHaveBeenCalledTimes(9)
    let exported: (() => void) | undefined
    const answered = r.snapshot.getMockImplementation()!
    r.snapshot.mockImplementationOnce(async () => { await new Promise<void>(resolve => { exported = resolve }); return answered() })
    await vi.advanceTimersByTimeAsync(7_000)
    expect(exported).toBeDefined()
    void Promise.all([r.controller.save(), r.controller.save()]).catch(() => {})
    r.controller.setOffline(true)
    exported!()
    for (let i = 0; i < 5; i++) { await turns(); await vi.advanceTimersByTimeAsync(30_000) }
    expect(save).toHaveBeenCalledTimes(9)
    expect(r.onState).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "draft", reason: "busy", standing: "busy" }))
    r.controller.setOffline(false)
    await vi.advanceTimersByTimeAsync(7_000); await turns()
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(10))
    await turns(); await vi.advanceTimersByTimeAsync(2_000); await turns()
    expect(save).toHaveBeenCalledTimes(10)
  } finally {
    vi.useRealTimers()
    await r.controller.close()
  }
})

it.each(["save", "proactive"] as const)("keeps the captured overlap before adopting in the %s path", async mode => {
  const save = vi.fn(async (request: NativeSaveRequest) => ({ ...merged(request), overlap }))
  const r = saveRig({ save })
  try {
    if (mode === "save") await r.controller.save("manual")
    else expect(await r.controller.catchUp("3")).toBe(true)
    expect(r.archiveConflict).toHaveBeenCalledWith(expect.objectContaining({ editorRevision: "doc:4", bytes: submitted.bytes }), overlap, expect.any(Number))
    expect(r.archiveConflict.mock.invocationCallOrder[0]).toBeLessThan(r.adoptMerged.mock.invocationCallOrder[0])
    expect(r.onConflict).toHaveBeenCalledWith(expect.objectContaining({ overlap }))
    expect(r.confirm).toHaveBeenCalledOnce()
    expect(r.onReceipt).not.toHaveBeenCalled()
  } finally { await r.controller.close() }
})

it("keeps the original editor and draft when conflict storage refuses", async () => {
  const r = saveRig({ save: async request => ({ ...merged(request), overlap }) })
  r.archiveConflict.mockRejectedValueOnce(Error("storage full"))
  try {
    expect(await r.controller.catchUp("3")).toBe(false)
    expect(r.persist).toHaveBeenCalledOnce()
    expect(r.adoptMerged).not.toHaveBeenCalled()
    expect(r.confirm).not.toHaveBeenCalled()
    expect(r.onConflict).not.toHaveBeenCalled()
    expect(r.controller.currentBase()).toBe("1")
  } finally { await r.controller.close() }
})

it("accepts complete bounded server footprints and refuses an oversized footprint", async () => {
  const value = merged(submitted)
  const ranges = Array.from({ length: 256 }, (_, i) => ({ sheet: "Other", a1: `A${i + 1}` }))
  expect((await readMergedSheetSave({ ...value, agent_ranges: ranges, overlap: ranges }, submitted))?.overlap).toHaveLength(256)
  expect(await readMergedSheetSave({ ...value, agent_ranges: [...ranges, overlap[0]] }, submitted)).toBeUndefined()
  expect(await readMergedSheetSave({ ...value, head_ranges: [...ranges, overlap[0]] }, submitted)).toBeUndefined()
  const event = { ...contract.presence_started, ranges: ranges.slice(0, 32) }
  expect(readSheetPresence(event)?.presence.ranges).toHaveLength(32)
  expect(readSheetPresence({ ...event, truncated: true })?.truncated).toBe(true)
  expect(readSheetPresence({ ...event, ranges: ranges.slice(0, 33) })).toBeUndefined()
})

it("keeps the draft after too_many_ranges and never retries that base automatically", async () => {
  const fetch = vi.fn<typeof globalThis.fetch>()
    .mockResolvedValueOnce(Response.json({ ...contract.session, session_id: "session", page_id: "p", generation: "2" }))
    .mockResolvedValueOnce(Response.json({ reason: "too_many_ranges" }, { status: 422 }))
  const client = createNativeDocumentClient({ workspaceId: "w", pageId: "p", chatId: "chat-1", fetch })
  await client.open(new AbortController().signal)
  const r = saveRig(client)
  try {
    await expect(r.controller.save("manual")).rejects.toThrow("too_many_ranges")
    expect(await r.controller.catchUp("2")).toBe(false)
    await expect(r.controller.save("again")).rejects.toThrow("too_many_ranges")
    expect(fetch.mock.calls.filter(([url]) => String(url).includes("/document/save"))).toHaveLength(1)
    expect(r.persist).toHaveBeenCalled()
    expect(r.confirm).not.toHaveBeenCalled()
    expect(r.controller.currentBase()).toBe("1")
  } finally { await r.controller.close(); client.close() }
})


it.each(["head_range_conflict", "stale_base", "too_large"])("protects edits entered after capture when the editor refuses %s", async code => {
  const save = vi.fn(async (request: NativeSaveRequest) => merged(request))
  const r = saveRig({ save })
  r.adoptMerged.mockImplementationOnce(async () => {
    r.edit()
    throw Error(code)
  })
  try {
    expect(await r.controller.catchUp("3")).toBe(false)
    expect(save).toHaveBeenCalledOnce()
    expect(r.persist).toHaveBeenLastCalledWith(expect.objectContaining({ editorRevision: "doc:5", bytes: Uint8Array.of(80, 75, 3, 4, 5) }), undefined, expect.any(Number))
    expect(r.confirm).not.toHaveBeenCalled()
    expect(r.onReceipt).not.toHaveBeenCalled()
    expect(r.controller.currentBase()).toBe("1")
    expect(r.controller.confirmedVersion()).toBeUndefined()
  } finally { await r.controller.close() }
})

it("after a conflict the editor could not take (a cell being typed in), resolving it saves again against the head", async () => {
  const save = vi.fn(async (request: NativeSaveRequest) => request.baseVersion === "1" ? merged(request) : exactReceipt(request))
  const r = saveRig({ save })
  r.adoptMerged.mockImplementationOnce(async () => { r.edit(); throw Error("head_range_conflict") })
  try {
    expect(await r.controller.catchUp("3")).toBe(false)
    expect(r.controller.mergeBlocked()).toBe(true)
    // Blocked: further typing saves nothing.
    r.edit()
    await r.controller.save()
    expect(save).toHaveBeenCalledOnce()
    // Compare resolved it: the work goes again from its base, and this time the editor takes the merged head.
    expect(await r.controller.retryMerge()).toBe(true)
    expect(save).toHaveBeenCalledTimes(2)
    expect(save.mock.calls[1][0]).toMatchObject({ baseVersion: "1" })
    expect(r.controller.mergeBlocked()).toBe(false)
    expect(r.controller.currentBase()).toBe("3")
    // The person's values put back on top: the next save goes against the head.
    r.edit()
    await r.controller.save()
    expect(save).toHaveBeenCalledTimes(3)
    expect(save.mock.calls[2][0]).toMatchObject({ baseVersion: "3" })
    expect(r.controller.confirmedVersion()).toBe("4")
  } finally { await r.controller.close() }
})

it("keeps the block when the editor refuses the merged version again", async () => {
  const save = vi.fn(async (request: NativeSaveRequest) => merged(request))
  const r = saveRig({ save })
  r.adoptMerged.mockImplementation(async () => { throw Error("head_range_conflict") })
  try {
    expect(await r.controller.catchUp("3")).toBe(false)
    expect(await r.controller.retryMerge()).toBe(false)
    expect(r.controller.mergeBlocked()).toBe(true)
    expect(r.controller.currentBase()).toBe("1")
  } finally { await r.controller.close() }
})

it("keeps a realtime Sheet's edits in this browser at once while offline", async () => {
  const save = vi.fn(async (request: NativeSaveRequest) => exactReceipt(request))
  const r = saveRig({ save })
  try {
    r.controller.setOffline(true)
    r.edit()
    await vi.waitFor(() => expect(r.persist).toHaveBeenCalled(), { timeout: 3000 })
    expect(save).not.toHaveBeenCalled()
  } finally { await r.controller.close() }
})

it("publishes disjoint edits after discarding local captures at the GridCraft limit", async () => {
  const outstanding = new Set<string>()
  let sequence = 0
  let revision = 4
  const release = (captureId: string) => { outstanding.delete(captureId) }
  const save = vi.fn(async (request: NativeSaveRequest) => merged(request))
  const controller = createSingleEditorSave({
    ...submitted, idleMs: 30_000,
    journal: {
      async persist() {}, async confirm() {}, async recovery() { return [] }, onRetire() { return () => {} },
      async close() {}, async revokeRead() {}, async discardRecovered() {},
    },
    engine: { async snapshot() {
      if (outstanding.size === 4) throw Error("native_save_backpressure")
      const captureId = `capture-${++sequence}`
      outstanding.add(captureId)
      return { bytes: Uint8Array.of(80, 75, 3, 4, revision), editorRevision: `doc:${revision}`, captureId }
    } },
    transport: { save },
    async adoptMerged(_save, captureId) {
      expect(outstanding.has(captureId)).toBe(true)
      outstanding.clear()
      return { nativeState: "doc:6", dirty: false }
    },
    onDiscardCapture: release,
    onState() {},
  })
  try {
    controller.edited("doc:4")
    for (let i = 0; i < 4; i++) await controller.captureLocal()
    revision++
    controller.edited("doc:5")
    expect(await controller.catchUp("2")).toBe(true)
    expect(save).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ baseVersion: "1", editorRevision: "doc:5", bytes: Uint8Array.of(80, 75, 3, 4, 5) }), expect.any(AbortSignal))
    expect(controller.confirmedVersion()).toBe("3")
    expect(outstanding.size).toBe(0)
  } finally { await controller.close() }
})

it("captures a second publication after the first receipt installs the new package", async () => {
  let releaseFirst!: () => void
  const firstResponse = new Promise<void>(resolve => { releaseFirst = resolve })
  let started!: () => void
  const firstStarted = new Promise<void>(resolve => { started = resolve })
  const save = vi.fn(async (request: NativeSaveRequest) => exactReceipt(request))
    .mockImplementationOnce(async request => {
      started()
      await firstResponse
      return exactReceipt(request)
    })
  let installed = "1"
  const snapshots: string[] = []
  const controller = createSingleEditorSave({
    ...submitted, idleMs: 30_000,
    journal: {
      async persist() {}, async confirm() {}, async recovery() { return [] }, onRetire() { return () => {} },
      async close() {}, async revokeRead() {}, async discardRecovered() {},
    },
    engine: { async snapshot() {
      snapshots.push(installed)
      return { bytes: Uint8Array.of(80, 75, 3, 4, snapshots.length), editorRevision: `doc:${snapshots.length}`, captureId: `capture-${snapshots.length}` }
    } },
    transport: { save },
    async adoptMerged() { throw Error("unexpected merge") },
    onReceipt(receipt) { installed = receipt.version },
    onState() {},
  })
  try {
    const first = controller.save("first")
    await firstStarted
    const second = controller.save("second")
    // Let a queued snapshot run while the previous transport is still open.
    await new Promise<void>(resolve => setTimeout(resolve, 0))
    releaseFirst()
    await Promise.all([first, second])
    expect(snapshots).toEqual(["1", "2"])
    expect(save.mock.calls.map(([request]) => request.baseVersion)).toEqual(["1", "2"])
    expect(controller.confirmedVersion()).toBe("3")
  } finally { releaseFirst(); await controller.close() }
})

it("keeps a slow realtime save in flight when another save is requested", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
  let release!: () => void
  const response = new Promise<void>(resolve => { release = resolve })
  let started!: (signal: AbortSignal) => void
  const sending = new Promise<AbortSignal>(resolve => { started = resolve })
  const save = vi.fn(async (request: NativeSaveRequest, _signal: AbortSignal): Promise<unknown> => exactReceipt(request))
    .mockImplementationOnce(async (request, signal) => {
      started(signal)
      await response
      return merged(request)
    })
  const reconcile = vi.fn()
  const rig = saveRig({ save, reconcile })
  const first = rig.controller.catchUp("2")
  const outcome = Promise.all([first, sending]).catch(() => {})
  let second: Promise<unknown> | undefined
  try {
    const signal = await sending
    rig.edit()
    second = rig.controller.save("manual").catch(error => error)
    await vi.advanceTimersByTimeAsync(12_000)
    expect(signal.aborted).toBe(false)
    expect(save).toHaveBeenCalledTimes(1)
    expect(reconcile).not.toHaveBeenCalled()
    release()
    expect(await first).toBe(true)
    expect(await second).toBeUndefined()
    expect(rig.adoptMerged).toHaveBeenCalledOnce()
  } finally {
    release()
    await outcome
    await second
    await rig.controller.close()
    vi.useRealTimers()
  }
})
