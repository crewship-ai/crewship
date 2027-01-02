// @vitest-environment node
// D4 (2026-12-17 measurement): at a ~1 Mbit/s uplink a 1.9 MB save outlived the client's fixed deadline,
// the person saw "Save not confirmed" although the server stored it. The deadline now follows upload
// progress, gives the server time for the size once the body is sent, and a deadline that still runs
// out asks the server about that exact attempt before saying anything. Never "Saved" unless confirmed.
import { createHash, webcrypto } from "node:crypto"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { createNativeDocumentClient } from "./native-document-client"
import type { NativeDraftJournal } from "./native-draft"
import { uploadWithProgress } from "./native-upload"
import { createSingleEditorSave, NativeSaveError, serverDeadlineMs, UPLOAD_STALL_MS, type NativeSaveRequest, type NativeSaveState, type SaveProgress } from "./single-editor-save"

// WebCrypto's digest finishes on Node's thread pool, outside the fake clock, so a slow runner could let
// advanceTimersByTimeAsync return before a capture was hashed. The same SHA-256, answered in a
// microtask, keeps every step on the fake clock (as in single-editor-save-restored.test.ts).
const digest = async (_algorithm: string, data: Uint8Array) => { const hash = createHash("sha256").update(data).digest(); return hash.buffer.slice(hash.byteOffset, hash.byteOffset + hash.byteLength) }
const testCrypto = () => ({ getRandomValues: webcrypto.getRandomValues.bind(webcrypto), randomUUID: webcrypto.randomUUID.bind(webcrypto), subtle: { digest } })
beforeEach(() => vi.stubGlobal("crypto", testCrypto()))
afterEach(() => { vi.unstubAllGlobals(); vi.useRealTimers() })
const deferred = <T>() => { let resolve!: (value: T) => void, reject!: (cause: unknown) => void; const promise = new Promise<T>((done, fail) => { resolve = done; reject = fail }); return { promise, resolve, reject } }
const receipt = (r: NativeSaveRequest) => ({ ...r, bytes: undefined, attemptId: undefined, version: (BigInt(r.baseVersion) + 1n).toString(), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: r.contentHash })

function rig(size = 1024, applicationId = "wordcraft") {
  const journal = { persist: vi.fn().mockResolvedValue(undefined), confirm: vi.fn().mockResolvedValue(undefined), recovery: vi.fn().mockResolvedValue([]), onRetire: vi.fn(() => () => {}), close: vi.fn().mockResolvedValue(undefined), revokeRead: vi.fn().mockResolvedValue(undefined), discardRecovered: vi.fn().mockResolvedValue(undefined) } satisfies NativeDraftJournal
  const engine = { snapshot: vi.fn(async () => ({ bytes: new Uint8Array(size).fill(7), editorRevision: "doc:1:0" })), validate: vi.fn().mockResolvedValue(undefined) }
  const transport = { save: vi.fn(async (r: NativeSaveRequest, _signal: AbortSignal, _progress?: SaveProgress): Promise<unknown> => receipt(r)), reconcile: vi.fn(async (r: NativeSaveRequest): Promise<unknown> => receipt(r)) }
  const states: NativeSaveState[] = []
  const controller = createSingleEditorSave({ workspaceId: "w", pageId: "p", applicationId, enginePin: "engine-pin", generation: "1", sessionId: "tab-a", baseVersion: "1", journal, engine, transport, onState: state => { states.push(state) }, idleMs: 20 })
  return { journal, engine, transport, states, controller, last: () => states.at(-1) }
}

describe("a save whose transport reports upload progress", () => {
  it("is not cut off while its bytes keep moving, and the server then gets time for the size", async () => {
    vi.useFakeTimers()
    const r = rig(), answer = deferred<unknown>()
    let progress: SaveProgress | undefined, request: NativeSaveRequest | undefined
    r.transport.save.mockImplementationOnce((req, _signal, report) => { request = req; progress = report; return answer.promise as Promise<unknown> })
    const saving = r.controller.save()
    await vi.waitFor(() => expect(progress).toBeTypeOf("function"))
    // A slow uplink: one more slice every 10 s for 50 s, far past the 15 s fixed deadline.
    for (let sent = 1; sent <= 5; sent++) { progress!(sent * 100_000, 600_000); await vi.advanceTimersByTimeAsync(10_000) }
    progress!(600_000, 600_000)
    // The server works for a while after the last byte.
    await vi.advanceTimersByTimeAsync(serverDeadlineMs(1024) - 1_000)
    expect(r.states.some(state => state.phase === "uncertain")).toBe(false)
    answer.resolve(receipt(request!))
    await saving
    expect(r.last()).toEqual({ phase: "saved", dirty: false })
    expect(r.transport.reconcile).not.toHaveBeenCalled()
    await r.controller.close()
  })

  it("a stalled upload ends after UPLOAD_STALL_MS without a byte, then asks the server before saying anything", async () => {
    vi.useFakeTimers()
    const r = rig()
    let progress: SaveProgress | undefined
    r.transport.save.mockImplementationOnce((_req, _signal, report) => { progress = report; return new Promise(() => {}) })
    // The server never got it: the attempt is retired, then sent again and stored.
    r.transport.reconcile.mockRejectedValueOnce(new NativeSaveError("absent"))
    const saving = r.controller.save()
    await vi.waitFor(() => expect(progress).toBeTypeOf("function"))
    await vi.advanceTimersByTimeAsync(10_000)
    progress!(10, 600_000)
    // Past the fixed 15 s: the last byte moved 10 s in, so the save runs until 10 s + UPLOAD_STALL_MS.
    await vi.advanceTimersByTimeAsync(UPLOAD_STALL_MS - 100)
    expect(r.transport.reconcile).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(200)
    await saving
    await vi.waitFor(() => expect(r.transport.reconcile).toHaveBeenCalledOnce())
    expect(r.transport.reconcile.mock.calls[0][0].attemptId).toBe(r.transport.save.mock.calls[0][0].attemptId)
    await vi.advanceTimersByTimeAsync(100)
    await vi.waitFor(() => expect(r.last()).toEqual({ phase: "saved", dirty: false }))
    expect(r.transport.save).toHaveBeenCalledTimes(2)
    expect(r.states.some(state => state.phase === "uncertain")).toBe(false)
    await r.controller.close()
  })
})

describe("a save whose deadline runs out", () => {
  it("shows Saved when the server proves it stored that exact attempt, never Save not confirmed", async () => {
    vi.useFakeTimers()
    const r = rig()
    r.transport.save.mockImplementationOnce(() => new Promise(() => {}))
    const saving = r.controller.save()
    await vi.waitFor(() => expect(r.transport.save).toHaveBeenCalledOnce())
    await vi.advanceTimersByTimeAsync(15_000)
    await saving
    await vi.waitFor(() => expect(r.last()).toEqual({ phase: "saved", dirty: false }))
    expect(r.transport.reconcile).toHaveBeenCalledOnce()
    expect(r.transport.save).toHaveBeenCalledOnce()
    expect(r.states.some(state => state.phase === "uncertain")).toBe(false)
    expect(r.journal.confirm).toHaveBeenCalled()
    await r.controller.close()
  })

  it("says not confirmed only when the answer proves neither, and a network failure keeps the old path", async () => {
    const r = rig()
    r.transport.save.mockRejectedValueOnce(new TypeError("Failed to fetch"))
    await r.controller.save()
    // A failure that is not this save's deadline is not asked about at once.
    expect(r.last()).toMatchObject({ phase: "uncertain" })
    expect(r.transport.reconcile).not.toHaveBeenCalled()
    await r.controller.close()
  })

  it("leaving waits for a save that is still moving past its first deadline (the wait reads the save again)", async () => {
    vi.useFakeTimers()
    const r = rig(), answer = deferred<unknown>()
    let progress: SaveProgress | undefined, request: NativeSaveRequest | undefined
    r.transport.save.mockImplementationOnce((req, _signal, report) => { request = req; progress = report; return answer.promise as Promise<unknown> })
    r.controller.edited()
    await vi.advanceTimersByTimeAsync(50)
    await vi.waitFor(() => expect(progress).toBeTypeOf("function"))
    let left: "saved" | "refused" | undefined
    void r.controller.flush().then(() => { left = "saved" }, () => { left = "refused" })
    for (let sent = 1; sent <= 4; sent++) { progress!(sent * 1000, 10_000); await vi.advanceTimersByTimeAsync(10_000) }
    expect(left).toBeUndefined()
    answer.resolve(receipt(request!))
    await vi.waitFor(() => expect(left).toBe("saved"))
    await r.controller.close()
  })
})

describe("the native client sends a save with progress through its upload", () => {
  it("uses the upload only when progress is wanted", async () => {
    const send = vi.fn(async () => new Response(JSON.stringify({ session_token: "b".repeat(64), session_id: "tab-a", application_id: "wordcraft", page_id: "page" })))
    const upload = vi.fn(async (_path: string, init: { body: unknown }, progress: (sent: number, total: number) => void) => {
      const body = JSON.parse(String(init.body)) as NativeSaveRequest
      progress(5, 10); progress(10, 10)
      return new Response(JSON.stringify({ ...body, version: "2" }))
    })
    const client = createNativeDocumentClient({ workspaceId: "ws", pageId: "page", fetch: send as unknown as typeof fetch, upload })
    await client.open(new AbortController().signal)
    const request: NativeSaveRequest = { workspaceId: "ws", pageId: "page", applicationId: "wordcraft", enginePin: "e".repeat(64), baseVersion: "1", generation: "1", sessionId: "tab-a", editorRevision: "r", contentHash: "sha256:" + "a".repeat(64), bytes: new Uint8Array([1, 2, 3]) }
    const seen: number[] = []
    await client.save(request, new AbortController().signal, sent => seen.push(sent))
    expect(upload).toHaveBeenCalledOnce()
    expect(upload.mock.calls[0][0]).toBe("/api/v1/pages/%40page/craft/document/save?workspace_id=ws")
    expect(seen).toEqual([5, 10])
    await client.save(request, new AbortController().signal)
    expect(upload).toHaveBeenCalledOnce()
    expect(send).toHaveBeenCalledTimes(2)
    client.close()
  })
})

describe("uploadWithProgress", () => {
  class FakeXHR {
    static last: FakeXHR
    upload: { onprogress?: (e: { loaded: number; total: number; lengthComputable: boolean }) => void; onload?: () => void } = {}
    onload?: () => void; onerror?: () => void; ontimeout?: () => void; onabort?: () => void
    responseType = ""; withCredentials = false; status = 0; statusText = ""; response: ArrayBuffer | null = null; responseURL = ""
    headers: Record<string, string> = {}; method = ""; url = ""; body: unknown
    constructor() { FakeXHR.last = this }
    open(method: string, url: string) { this.method = method; this.url = url }
    setRequestHeader(name: string, value: string) { this.headers[name] = value }
    getAllResponseHeaders() { return "content-type: application/json\r\nx-crewship-upload-limit-mib: 8\r\n" }
    send(body: unknown) { this.body = body }
    abort() { this.onabort?.() }
    answer(status: number, text: string, url = this.url) { this.status = status; this.response = new TextEncoder().encode(text).buffer as ArrayBuffer; this.responseURL = url; this.onload?.() }
  }
  beforeEach(() => { vi.stubGlobal("XMLHttpRequest", FakeXHR); vi.stubGlobal("location", { href: "https://crewship.example/chat" }) })

  it("gives a retry a full minute after XHR finishes uploading", async () => {
    vi.useFakeTimers()
    const r = rig()
    r.transport.save.mockImplementation(async (req, signal, progress) => {
      await uploadWithProgress("/api/save", { method: "POST", headers: {}, body: "payload", signal }, progress!)
      return receipt(req)
    })
    r.transport.reconcile.mockRejectedValueOnce(new NativeSaveError("absent"))
    r.controller.edited()
    await vi.advanceTimersByTimeAsync(50)
    const first = FakeXHR.last
    first.upload.onload?.()
    await vi.advanceTimersByTimeAsync(16_000)
    const second = FakeXHR.last
    expect(second).not.toBe(first)
    second.upload.onprogress?.({ loaded: 2, total: 7, lengthComputable: true })
    await vi.advanceTimersByTimeAsync(12_000)
    second.upload.onload?.()
    await vi.advanceTimersByTimeAsync(59_999)
    expect(r.transport.reconcile).toHaveBeenCalledOnce()
    second.answer(200, "{}", "https://crewship.example/api/save")
    await vi.advanceTimersByTimeAsync(0)
    expect(r.last()?.phase).toBe("saved")
    expect(r.transport.save).toHaveBeenCalledTimes(2)
    await r.controller.close()
  })

  it("reports the body's bytes as they leave and answers with the server's response", async () => {
    const seen: Array<[number, number]> = []
    const result = uploadWithProgress("/api/v1/pages/%40p/craft/document/save?workspace_id=w", { method: "POST", headers: { "Content-Type": "application/json", "X-Craft-Session": "t" }, body: "0123456789", signal: new AbortController().signal }, (sent, total) => seen.push([sent, total]))
    const xhr = FakeXHR.last
    expect(xhr.method).toBe("POST"); expect(xhr.headers["X-Craft-Session"]).toBe("t"); expect(xhr.body).toBe("0123456789")
    xhr.upload.onprogress?.({ loaded: 4, total: 10, lengthComputable: true }); xhr.upload.onload?.()
    xhr.answer(200, '{"version":"2"}', "https://crewship.example/api/v1/pages/%40p/craft/document/save?workspace_id=w")
    const response = await result
    expect(seen).toEqual([[4, 10], [10, 10]])
    expect(response.status).toBe(200)
    await expect(response.json()).resolves.toEqual({ version: "2" })
  })

  it("refuses a redirected answer and turns an abort and a network failure into errors", async () => {
    const redirected = uploadWithProgress("/api/x?workspace_id=w", { method: "POST", headers: {}, body: "a", signal: new AbortController().signal }, () => {})
    FakeXHR.last.answer(200, "{}", "https://elsewhere.example/api/x")
    await expect(redirected).rejects.toThrow("native_upload_redirected")
    const controller = new AbortController()
    const aborted = uploadWithProgress("/api/x?workspace_id=w", { method: "POST", headers: {}, body: "a", signal: controller.signal }, () => {})
    controller.abort()
    await expect(aborted).rejects.toMatchObject({ name: "AbortError" })
    const failed = uploadWithProgress("/api/x?workspace_id=w", { method: "POST", headers: {}, body: "a", signal: new AbortController().signal }, () => {})
    FakeXHR.last.onerror?.()
    await expect(failed).rejects.toBeInstanceOf(TypeError)
    await expect(uploadWithProgress("https://elsewhere.example/api/x", { method: "POST", headers: {}, body: "a", signal: new AbortController().signal }, () => {})).rejects.toThrow("native_upload_refused")
  })
})

it("keeps a large realtime workbook moving beyond ten minutes and stops it at fifteen", async () => {
  vi.useFakeTimers()
  const bytes = new Uint8Array(33 * 1024 * 1024)
  bytes.set([80, 75])
  const journal = { async persist() {}, async confirm() {}, async recovery() { return [] }, onRetire: () => () => {}, async close() {}, async revokeRead() {}, async discardRecovered() {} }
  let progress: SaveProgress | undefined
  let signal: AbortSignal | undefined
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: "gridcraft", enginePin: "engine", generation: "1", sessionId: "tab", baseVersion: "1", format: "xlsx",
    journal, engine: { async snapshot() { return { bytes, editorRevision: "doc:2", captureId: "c1" } } },
    transport: { save(_request, abort, report) { signal = abort; progress = report; return new Promise(() => {}) } },
    onState() {}, async adoptMerged() { throw Error("unexpected merge") },
  })
  try {
    controller.edited()
    const saving = controller.save().catch(() => {})
    await vi.waitFor(() => expect(progress).toBeTypeOf("function"))
    for (let i = 1; i <= 10; i++) {
      expect(signal?.aborted).toBe(false)
      progress!(i * 1024, bytes.length)
      await vi.advanceTimersByTimeAsync(90_000)
    }
    expect(signal?.aborted).toBe(true)
    await saving
  } finally { await controller.close() }
})

function realtimeRig(size = 4) {
  let revision = 1, captures = 0
  let row: { editorRevision: string; baseVersion: string } | undefined
  const ack = deferred<unknown>(), lookup = deferred<unknown>()
  const save = vi.fn(async (_request: NativeSaveRequest) => ack.promise)
  const reconcile = vi.fn(async (_request: NativeSaveRequest, _signal: AbortSignal) => lookup.promise)
  const onReceipt = vi.fn(), discard = vi.fn(), onKept = vi.fn()
  const adoptMerged = vi.fn(async () => ({ nativeState: "merged", dirty: true }))
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: "gridcraft", enginePin: "engine", generation: "1", sessionId: "tab", baseVersion: "1", format: "xlsx",
    idleMs: 30_000, reconcileBackoffMs: [2_000],
    journal: {
      async persist(d) { row = { editorRevision: d.editorRevision, baseVersion: d.baseVersion } },
      async confirm(d) { if (row?.editorRevision === d.editorRevision && row.baseVersion === d.baseVersion) row = undefined },
      async recovery() { return [] }, onRetire: () => () => {}, async close() {}, async revokeRead() {}, async discardRecovered() {},
    },
    engine: { async snapshot() {
      const bytes = new Uint8Array(revision === 1 ? size : 4)
      bytes.set([80, 75, 3, revision])
      return { bytes, editorRevision: `doc:${revision}`, captureId: `capture-${++captures}` }
    } },
    transport: { save, reconcile }, adoptMerged, onReceipt, onDiscardCapture: discard, onKept, onState() {},
  })
  return { controller, ack, lookup, save, reconcile, onReceipt, discard, onKept, adoptMerged, get row() { return row },
    edit() { controller.edited(`doc:${++revision}`) } }
}

it("keeps later realtime edits during transfer and fences an older ACK from the new draft", async () => {
  vi.useFakeTimers()
  const r = realtimeRig()
  try {
    const first = r.controller.save("first")
    await vi.advanceTimersByTimeAsync(0)
    const original = r.save.mock.calls[0][0]
    r.edit()
    await vi.advanceTimersByTimeAsync(1_000)
    expect(r.row).toEqual({ editorRevision: "doc:2", baseVersion: "1" })
    expect(r.onKept).toHaveBeenLastCalledWith(true)
    expect(r.discard.mock.calls).toEqual([["capture-2"]])
    expect(r.save).toHaveBeenCalledOnce()
    r.ack.resolve(receipt(original))
    await first
    expect(r.onReceipt).toHaveBeenCalledWith(expect.objectContaining({ editorRevision: "doc:1" }), "capture-1")
    expect(r.row).toEqual({ editorRevision: "doc:2", baseVersion: "1" })
    expect(r.controller.confirmedVersion()).toBeUndefined()
    expect(r.controller.currentBase()).toBe("2")
  } finally { await r.controller.close() }
})

it("persists a queued manual save after a local capture overtakes its ticket", async () => {
  vi.useFakeTimers()
  const r = realtimeRig()
  try {
    const first = r.controller.save("first")
    await vi.advanceTimersByTimeAsync(0)
    const original = r.save.mock.calls[0][0]
    r.edit()
    const second = r.controller.save("second")
    await vi.advanceTimersByTimeAsync(1_000)
    expect(r.row?.editorRevision).toBe("doc:2")
    expect(r.save).toHaveBeenCalledOnce()
    r.edit()
    r.save.mockImplementationOnce(async request => receipt(request))
    r.ack.resolve(receipt(original))
    await Promise.all([first, second])
    expect(r.save.mock.calls[1][0]).toMatchObject({ editorRevision: "doc:3", baseVersion: "2" })
    expect(r.row).toBeUndefined()
    expect(r.controller.confirmedVersion()).toBe("3")
  } finally { await r.controller.close() }
})

it("downloads a lost realtime merge beyond a minute using the original ticket while protecting later edits", async () => {
  vi.useFakeTimers()
  const r = realtimeRig(33 << 20)
  try {
    const first = r.controller.save("first")
    await vi.advanceTimersByTimeAsync(0)
    const original = r.save.mock.calls[0][0]
    r.ack.reject(Error("response lost"))
    await expect(first).rejects.toThrow("unconfirmed")
    await vi.advanceTimersByTimeAsync(2_000)
    const [request, signal] = r.reconcile.mock.calls[0]
    expect(request).toBe(original)
    r.edit()
    await vi.advanceTimersByTimeAsync(120_000)
    expect(signal.aborted).toBe(false)
    expect(r.row?.editorRevision).toBe("doc:2")
    expect(r.controller.keepsTicket("first")).toBe(true)
    expect(r.discard).not.toHaveBeenCalledWith("capture-1")
    const bytes = Uint8Array.of(80, 75, 3, 5)
    const hash = "sha256:" + createHash("sha256").update(bytes).digest("hex")
    r.lookup.resolve({
      kind: "merged", bytes, head_content_hash: hash, overlap: [], agent_ranges: [], head_ranges: [],
      submitted: { attempt_id: request.attemptId, base_version: "1", editor_revision: "doc:1", content_hash: request.contentHash },
      receipt: { ...receipt(request), baseVersion: "2", version: "3", contentHash: hash, candidateHash: hash },
    })
    await vi.advanceTimersByTimeAsync(0)
    expect(r.adoptMerged).toHaveBeenCalledWith(expect.objectContaining({ contentHash: hash }), "capture-1")
    expect(r.controller.currentBase()).toBe("3")
    expect(r.row?.editorRevision).toBe("doc:2")
    expect(r.onReceipt).not.toHaveBeenCalled()
    expect(r.save).toHaveBeenCalledOnce()
    expect(r.reconcile).toHaveBeenCalledOnce()
  } finally { await r.controller.close() }
})

it("bounds a stalled large merge lookup and retains the original attempt for the next poll", async () => {
  vi.useFakeTimers()
  const r = realtimeRig(33 << 20)
  try {
    const first = r.controller.save("first")
    await vi.advanceTimersByTimeAsync(0)
    r.ack.reject(Error("response lost"))
    await expect(first).rejects.toThrow("unconfirmed")
    await vi.advanceTimersByTimeAsync(2_000)
    const [request, signal] = r.reconcile.mock.calls[0]
    await vi.advanceTimersByTimeAsync(15 * 60_000)
    expect(signal.aborted).toBe(true)
    expect(r.controller.keepsTicket("first")).toBe(true)
    expect(r.row?.editorRevision).toBe("doc:1")
    await vi.advanceTimersByTimeAsync(2_000)
    expect(r.reconcile.mock.calls[1][0]).toBe(request)
    expect(r.save).toHaveBeenCalledOnce()
  } finally { await r.controller.close() }
})

describe("a slow server that retires a timed-out save", () => {
  it.each(["wordcraft", "gridcraft", "pdfcraft", "cadcraft", "figcraft", "deckcraft"].flatMap(app => [true, false].map(xhr => ({ app, xhr }))))("allows one longer retry on $app, says so and keeps trying (upload progress: $xhr)", async ({ app, xhr }) => {
    vi.useFakeTimers()
    const r = rig(1024, app), late = deferred<unknown>()
    r.transport.save.mockImplementation((req, _signal, progress) => {
      if (xhr) progress!(1024, 1024)
      return req.editorRevision === "doc:1:0" ? late.promise : new Promise(() => {})
    })
    r.transport.reconcile.mockRejectedValue(new NativeSaveError("absent"))
    r.controller.edited()
    await vi.advanceTimersByTimeAsync(500)
    r.engine.snapshot.mockResolvedValue({ bytes: new Uint8Array([8]), editorRevision: "doc:2:0" })
    r.controller.edited()
    await vi.advanceTimersByTimeAsync(16_000)
    expect(r.transport.save).toHaveBeenCalledTimes(2)
    const [first, next] = r.transport.save.mock.calls.map(([req]) => req)
    expect(r.transport.reconcile.mock.calls[0][0].attemptId).toBe(first.attemptId)
    expect(next.attemptId).not.toBe(first.attemptId)
    expect(next.baseVersion).toBe(first.baseVersion)
    expect(next.editorRevision).toBe("doc:2:0")
    late.resolve(receipt(first))
    await vi.advanceTimersByTimeAsync(58_000)
    expect(r.transport.reconcile).toHaveBeenCalledOnce()
    expect(r.last()).toMatchObject({ phase: "saving", reason: "slow_server" })
    expect(r.journal.confirm).not.toHaveBeenCalled()
    for (let i = 0; i < 90 && r.last()?.standing === undefined; i++) await vi.advanceTimersByTimeAsync(1_000)
    expect(r.transport.reconcile.mock.calls[1][0].attemptId).toBe(next.attemptId)
    expect(r.transport.save).toHaveBeenCalledTimes(2)
    expect(r.last()).toMatchObject({ phase: "draft", dirty: true, reason: "server_timeout", standing: "server_timeout", retrying: true })
    const newest = { bytes: new Uint8Array([9]), editorRevision: "doc:3:0" }
    r.engine.snapshot.mockResolvedValue(newest)
    r.controller.edited()
    // The copy in this browser waits for no try.
    await vi.advanceTimersByTimeAsync(3_500)
    expect(r.journal.persist).toHaveBeenLastCalledWith(expect.objectContaining(newest), undefined, expect.any(Number))
    expect(r.transport.save).toHaveBeenCalledTimes(2)
    r.transport.save.mockImplementationOnce(async (req, _, progress) => {
      if (xhr) progress!(1, 1)
      await new Promise(resolve => setTimeout(resolve, 20_000))
      return receipt(req)
    })
    const manual = r.controller.save()
    await vi.advanceTimersByTimeAsync(21_000)
    await manual
    expect(r.transport.save.mock.calls[2][0]).toMatchObject(newest)
    expect(r.transport.reconcile).toHaveBeenCalledTimes(2)
    expect(r.last()?.phase).toBe("saved")
    await r.controller.close()
  })

  it.each([true, false])("remembers a slow success only for this session (progress: %s)", async xhr => {
    vi.useFakeTimers()
    const r = rig()
    r.transport.reconcile.mockRejectedValue(new NativeSaveError("absent"))
    r.transport.save.mockImplementation(async (req, _, progress) => {
      if (xhr) progress!(1, 1)
      await new Promise(resolve => setTimeout(resolve, 20_000))
      return receipt(req)
    })
    r.controller.edited()
    await vi.advanceTimersByTimeAsync(36_000)
    expect(r.last()?.phase).toBe("saved")
    r.engine.snapshot.mockResolvedValue({ bytes: new Uint8Array([8]), editorRevision: "doc:2:0" })
    r.controller.edited()
    await vi.advanceTimersByTimeAsync(14_000)
    expect(r.last()).toEqual({ phase: "saving", dirty: true })
    await vi.advanceTimersByTimeAsync(2_000)
    expect(r.last()?.reason).toBe("slow_server")
    await vi.advanceTimersByTimeAsync(5_000)
    expect(r.last()?.phase).toBe("saved")
    expect(r.transport.save).toHaveBeenCalledTimes(3)
    expect(r.transport.reconcile).toHaveBeenCalledOnce()
    await r.controller.close()
  })

  it("only polls an uncertain attempt and surfaces a conflict on the next publication", async () => {
    vi.useFakeTimers()
    const r = rig()
    r.transport.save.mockImplementationOnce(() => new Promise(() => {})).mockRejectedValueOnce(new NativeSaveError("conflict"))
    r.transport.reconcile.mockRejectedValueOnce(new NativeSaveError("conflict")).mockRejectedValueOnce(new NativeSaveError("absent"))
    r.controller.edited()
    await vi.advanceTimersByTimeAsync(16_000)
    expect(r.last()?.phase).toBe("uncertain")
    expect(r.transport.save).toHaveBeenCalledOnce()
    await vi.advanceTimersByTimeAsync(5_000)
    expect(r.transport.reconcile.mock.calls.map(([req]) => req.attemptId)).toEqual(Array(2).fill(r.transport.save.mock.calls[0][0].attemptId))
    expect(r.last()).toMatchObject({ phase: "draft", reason: "conflict" })
    await r.controller.close()
  })
})
