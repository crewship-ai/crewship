import { webcrypto } from "node:crypto"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { createNativeEditorPort, nativeWriteAccessMs, type NativeEditorPortOptions, type NativeStructuredPort } from "./native-editor-port"
import { createSingleEditorSave, type NativeSaveRequest } from "./single-editor-save"

beforeEach(() => vi.stubGlobal("crypto", webcrypto))
afterEach(() => { vi.unstubAllGlobals(); vi.useRealTimers() })
function rig(applicationId: "wordcraft" | "gridcraft" = "wordcraft", accessRequired = false, workbookFormat?: "xlsx", drawn?: () => boolean) {
  const port = { postMessage: vi.fn(), onmessage: null, start: vi.fn(), close: vi.fn() } satisfies NativeStructuredPort
  const frame = { postMessage: vi.fn() }, peer = {}
  const options: NativeEditorPortOptions = { drawn, applicationId, workbookFormat, enginePin: "pinned-engine", bundle: "a".repeat(64), frame, scope: { workspaceId: "w", pageId: "p", baseVersion: "1", generation: "9007199254740993", sessionId: "public-tab" }, createChannel: () => ({ port1: port, port2: peer }), onChanged: vi.fn(), onSaveRequest: vi.fn(), onError: vi.fn() }
  if (accessRequired) options.requireAccessProtocol = true
  const adapter = createNativeEditorPort(options)
  const hello = { source: frame, origin: "null", data: { type: `${applicationId}:hello`, protocol: workbookFormat ? 2 : 1, bundle: options.bundle } }
  const receive = (data: unknown) => (port as NativeStructuredPort).onmessage?.({ data })
  return { port, frame, peer, options, adapter, hello, receive }
}
it("transfers a private port only for the exact isolated editor and bundle", () => {
  const r = rig(); r.adapter.loaded()
  expect(r.adapter.handleWindowMessage({ ...r.hello, source: {} })).toBe(false)
  expect(r.frame.postMessage).not.toHaveBeenCalled()
  expect(r.adapter.handleWindowMessage(r.hello)).toBe(true)
  expect(r.frame.postMessage).toHaveBeenCalledWith({ type: "wordcraft:connect", protocol: 1, bundle: "a".repeat(64) }, "*", [r.peer])
  expect(JSON.stringify(r.frame.postMessage.mock.calls)).not.toContain("public-tab")
  r.adapter.close()
})
const signal = () => new AbortController().signal
const flush = async () => { await Promise.resolve(); await Promise.resolve() }
const bytes = new Uint8Array([1, 2, 255])
function reply(r: ReturnType<typeof rig>, request: Record<string, unknown>, document = "bound", revision?: string, payload: unknown = bytes) {
  r.receive({ type: r.options.applicationId === "wordcraft" ? "wordcraft:snapshot-result" : "gridcraft:native-exported", requestId: request.requestId, document, revision: revision ?? (r.options.applicationId === "wordcraft" ? "opaque:9007199254740993:7" : "18446744073709551615"), bytes: payload })
}
function latest(r: ReturnType<typeof rig>) { return r.port.postMessage.mock.calls.at(-1)![0] as Record<string, unknown> }
async function bootstrap(r: ReturnType<typeof rig>) {
  r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  const boot = r.adapter.bootstrap(bytes, signal()); void boot.catch(() => {})
  reply(r, latest(r), "seed"); await vi.waitFor(() => expect(latest(r).type).toBe(`${r.options.applicationId}:open`))
  const open = latest(r); expect(open.type).toBe(`${r.options.applicationId}:open`)
  const count = r.port.postMessage.mock.calls.length; await flush()
  expect(r.port.postMessage).toHaveBeenCalledTimes(count)
  r.receive({ type: `${r.options.applicationId}:opened`, requestId: open.requestId, document: "bound", revision: r.options.applicationId === "wordcraft" ? "opaque-open" : "1" })
  await vi.waitFor(() => expect(latest(r).type).toBe(r.options.applicationId === "wordcraft" ? "wordcraft:snapshot" : "gridcraft:export-native")); reply(r, latest(r))
  const snapshot = await boot; r.port.postMessage.mockClear(); return snapshot
}
it.each(["wordcraft", "gridcraft"] as const)("binds %s only after correlated async import and preserves opaque revision", async applicationId => {
  const r = rig(applicationId); await bootstrap(r)
  const snapshot = r.adapter.snapshot(signal()); void snapshot.catch(() => {})
  const request = latest(r)
  expect(request.type).toBe(applicationId === "wordcraft" ? "wordcraft:snapshot" : "gridcraft:export-native")
  expect(request.requestId).toMatch(/^[0-9a-f-]{36}$/)
  reply(r, request)
  expect(await snapshot).toEqual({ bytes, documentId: "bound", revision: expect.any(String), editorRevision: expect.stringContaining(`snapshot:${request.requestId}:`), ...(applicationId === "wordcraft" ? { nativeState: expect.stringMatching(/^[a-f0-9]{64}$/) } : {}) })
  expect(r.frame.postMessage).toHaveBeenCalledTimes(1); r.adapter.close()
})
it("rejects snapshots before bootstrap and does not treat changed as import completion", async () => {
  const r = rig(); r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  await expect(r.adapter.snapshot(signal())).rejects.toThrow("native_bootstrap_required")
  const boot = r.adapter.bootstrap(bytes, signal()); void boot.catch(() => {})
  reply(r, latest(r), "seed"); await vi.waitFor(() => expect(latest(r).type).toBe(`${r.options.applicationId}:open`))
  const open = latest(r)
  r.receive({ type: "wordcraft:changed", document: "other", revision: "opaque" })
  await flush(); expect(latest(r)).toBe(open); expect(r.options.onChanged).not.toHaveBeenCalled()
  r.adapter.close(); await expect(boot).rejects.toThrow()
})
it.each(["wordcraft", "gridcraft"] as const)("stops %s File New without forwarding a foreign document change", async app => {
  const r = rig(app); await bootstrap(r)
  r.receive(app === "wordcraft" ? { type: "wordcraft:changed", document: "foreign", revision: "opaque" } : { type: "gridcraft:changed", document: "foreign", revision: "2", dirty: true })
  expect(r.options.onChanged).not.toHaveBeenCalled(); expect(r.options.onError).toHaveBeenCalledWith("native_document_changed")
  await expect(r.adapter.snapshot(signal())).rejects.toThrow(); r.adapter.close()
})
it("rejects a foreign snapshot even without a changed event", async () => {
  const r = rig(); await bootstrap(r)
  const snapshot = r.adapter.snapshot(signal()); void snapshot.catch(() => {})
  reply(r, latest(r), "foreign")
  await expect(snapshot).rejects.toThrow("native_document_changed"); expect(r.options.onChanged).not.toHaveBeenCalled()
})
it("requires a new document identity after open", async () => {
  const r = rig(); r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  const boot = r.adapter.bootstrap(bytes, signal()); void boot.catch(() => {})
  reply(r, latest(r), "seed"); await vi.waitFor(() => expect(latest(r).type).toBe(`${r.options.applicationId}:open`))
  r.receive({ type: "wordcraft:opened", requestId: latest(r).requestId, document: "seed", revision: "opaque" })
  await expect(boot).rejects.toThrow("native_bootstrap_identity"); expect(r.port.close).toHaveBeenCalled()
})
it("does not let an uncorrelated opened event authorize bootstrap", async () => {
  const r = rig(); r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  const boot = r.adapter.bootstrap(bytes, signal()); void boot.catch(() => {})
  reply(r, latest(r), "seed"); await vi.waitFor(() => expect(latest(r).type).toBe(`${r.options.applicationId}:open`))
  r.receive({ type: "wordcraft:opened", requestId: "wrong-id", document: "bound", revision: "opaque" })
  await expect(boot).rejects.toThrow("native_port_protocol")
})
it("aborts a pending snapshot and ignores its late response", async () => {
  const r = rig(); await bootstrap(r); const controller = new AbortController()
  const snapshot = r.adapter.snapshot(controller.signal); void snapshot.catch(() => {})
  const request = latest(r); controller.abort(); await expect(snapshot).rejects.toThrow("native_request_aborted")
  reply(r, request); expect(r.options.onError).not.toHaveBeenCalled(); r.adapter.close()
})
// A well-formed export past the server's 32 MiB document limit is still refused, now by name: the Sheet or
// document is too large, the editor is not broken. A malformed payload stays a protocol error (next test).
it("rejects native payloads above 32MiB", async () => {
  const r = rig(); await bootstrap(r); const snapshot = r.adapter.snapshot(signal()); void snapshot.catch(() => {})
  reply(r, latest(r), "bound", undefined, new Uint8Array(32 * 1024 * 1024 + 1))
  await expect(snapshot).rejects.toThrow("native_document_too_large")
})
it("keeps a malformed native payload a protocol error", async () => {
  const r = rig(); await bootstrap(r); const snapshot = r.adapter.snapshot(signal()); void snapshot.catch(() => {})
  reply(r, latest(r), "bound", undefined, "not bytes")
  await expect(snapshot).rejects.toThrow("native_port_protocol")
  expect(r.port.close).toHaveBeenCalled()
})
it("closes on repeated hello and iframe reload", () => {
  const r = rig(); r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  expect(r.adapter.handleWindowMessage(r.hello)).toBe(false); expect(r.port.close).toHaveBeenCalled()
  const other = rig(); other.adapter.loaded(); other.adapter.handleWindowMessage(other.hello); other.adapter.loaded()
  expect(other.options.onError).toHaveBeenCalledWith("native_editor_reloaded")
})
async function receiptFor(r: ReturnType<typeof rig>, snapshot: Awaited<ReturnType<typeof r.adapter.snapshot>>) {
  const digest = await webcrypto.subtle.digest("SHA-256", new Uint8Array(snapshot.bytes))
  const contentHash = `sha256:${Array.from(new Uint8Array(digest), b => b.toString(16).padStart(2, "0")).join("")}`
  return { ...r.options.scope, applicationId: r.options.applicationId, enginePin: r.options.enginePin, editorRevision: snapshot.editorRevision, contentHash, candidateHash: contentHash, version: "2", issuedBy: "crewship" as const, durability: "node" as const, phase: "committed" as const }
}
it.each(["wordcraft", "gridcraft"] as const)("ACKs %s only for its own committed snapshot request and bound hash", async app => {
  const r = rig(app); await bootstrap(r)
  const pending = r.adapter.snapshot(signal()); const request = latest(r); reply(r, request)
  const snapshot = await pending, receipt = await receiptFor(r, snapshot)
  expect(await r.adapter.ack({ ...receipt, generation: "9007199254740994" })).toBe(false)
  expect(await r.adapter.ack({ ...receipt, contentHash: "sha256:wrong" })).toBe(false)
  expect(await r.adapter.ack({ ...receipt, version: "3" })).toBe(false)
  expect(await r.adapter.ack(receipt)).toBe(true)
  expect(latest(r)).toEqual({ type: app === "wordcraft" ? "wordcraft:saved" : "gridcraft:save-ack", requestId: request.requestId, document: "bound", revision: app === "wordcraft" ? "opaque:9007199254740993:7" : "18446744073709551615" })
  expect(await r.adapter.ack(receipt)).toBe(false); r.adapter.close()
})
it.each(["wordcraft", "gridcraft"] as const)("#5075: confirms an unchanged %s snapshot at the acknowledged version, for its own proof only", async app => {
  const r = rig(app); await bootstrap(r)
  const first = r.adapter.snapshot(signal()); reply(r, latest(r))
  const saved = await receiptFor(r, await first)
  expect(await r.adapter.ack(saved)).toBe(true)
  const second = r.adapter.snapshot(signal()); const request = latest(r); reply(r, latest(r))
  const snapshot = await second, unchanged = { ...await receiptFor(r, snapshot), baseVersion: "2", version: "2", unchanged: true as const }
  // Not a confirmation: an ordinary receipt repeating the version, another
  // hash, a skewed version, an older version, or anything but a literal true.
  expect(await r.adapter.ack({ ...unchanged, unchanged: undefined })).toBe(false)
  expect(await r.adapter.ack({ ...unchanged, contentHash: "sha256:wrong", candidateHash: "sha256:wrong" })).toBe(false)
  expect(await r.adapter.ack({ ...unchanged, baseVersion: "1" })).toBe(false)
  expect(await r.adapter.ack({ ...unchanged, baseVersion: "1", version: "1" })).toBe(false)
  expect(await r.adapter.ack({ ...unchanged, unchanged: "yes" } as never)).toBe(false)
  expect(await r.adapter.ack({ ...unchanged, editorRevision: "snapshot:other" })).toBe(false)
  r.port.postMessage.mockClear()
  expect(await r.adapter.ack(unchanged)).toBe(true)
  expect(r.port.postMessage).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ type: app === "wordcraft" ? "wordcraft:saved" : "gridcraft:save-ack", requestId: request.requestId, document: "bound" }), undefined)
  // Its proof is spent, and the next real version still acknowledges.
  expect(await r.adapter.ack(unchanged)).toBe(false)
  const third = r.adapter.snapshot(signal()); reply(r, latest(r))
  expect(await r.adapter.ack({ ...await receiptFor(r, await third), baseVersion: "2", version: "3" })).toBe(true)
  r.adapter.close()
})
it("#5075: an unchanged confirmation at the opened version acknowledges a Word ticket", async () => {
  const r = rig(); await bootstrap(r)
  r.receive({ type: "wordcraft:save-request", requestId: "ticket-clean", document: "bound", revision: "clean" })
  const pending = r.adapter.snapshot(signal(), "ticket-clean"); reply(r, latest(r), "bound", "clean")
  const receipt = { ...await receiptFor(r, await pending), version: "1", unchanged: true as const }
  expect(await r.adapter.ack(receipt)).toBe(true)
  expect(latest(r)).toEqual({ type: "wordcraft:saved", requestId: "ticket-clean", document: "bound", revision: "clean" })
  r.adapter.close()
})
it.each(["wordcraft", "gridcraft"] as const)("#5075: Ctrl+S on a saved %s document reaches the engine through the real port with no save RPC", async app => {
  const r = rig(app); await bootstrap(r)
  r.port.postMessage.mockImplementation((message: Record<string, unknown>) => {
    if (message.type === "wordcraft:snapshot" || message.type === "gridcraft:export-native") queueMicrotask(() => reply(r, message))
    if (message.type === "gridcraft:validate-native") queueMicrotask(() => r.receive({ type: "gridcraft:native-validated", requestId: message.requestId, valid: true, error: "" }))
  })
  const saves: NativeSaveRequest[] = [], acknowledged: boolean[] = []
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: app, enginePin: r.options.enginePin, baseVersion: "1", generation: r.options.scope.generation, sessionId: r.options.scope.sessionId, idleMs: 1,
    journal: { async persist() {}, async confirm() {}, async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {} },
    engine: { snapshot: (s, id) => r.adapter.snapshot(s, id), validate: (d, s) => r.adapter.validate(d, s) },
    transport: { async save(q) { saves.push(q); return { ...q, version: String(BigInt(q.baseVersion) + 1n), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: q.contentHash } } },
    onState() {},
    async onReceipt(receipt) { acknowledged.push(await r.adapter.ack(receipt)) },
  })
  try {
    controller.edited()
    await vi.waitFor(() => expect(acknowledged).toEqual([true]))
    await vi.waitFor(() => expect(controller.confirmedVersion()).toBe("2"))
    r.port.postMessage.mockClear()
    if (app === "wordcraft") r.receive({ type: "wordcraft:save-request", requestId: "ticket-saved", document: "bound", revision: "opaque:9007199254740993:7" })
    await controller.save(app === "wordcraft" ? "ticket-saved" : undefined)
    await vi.waitFor(() => expect(acknowledged).toEqual([true, true]))
    expect(saves).toHaveLength(1)
    const ack = r.port.postMessage.mock.calls.map(call => call[0] as Record<string, unknown>).at(-1)!
    expect(ack.type).toBe(app === "wordcraft" ? "wordcraft:saved" : "gridcraft:save-ack")
    if (app === "wordcraft") expect(ack.requestId).toBe("ticket-saved")
    expect(controller.confirmedVersion()).toBe("2")
  } finally { await controller.close(); r.adapter.close() }
})
it("preserves Word's manual save ticket and fails only that ticket", async () => {
  const r = rig(); await bootstrap(r)
  r.receive({ type: "wordcraft:save-request", requestId: "ticket-a", document: "bound", revision: "opaque", saveAs: false })
  expect(r.options.onSaveRequest).toHaveBeenCalledWith({ requestId: "ticket-a", documentId: "bound", editorRevision: "opaque", saveAs: false })
  const snapshot = r.adapter.snapshot(signal(), "ticket-a"); reply(r, latest(r), "bound", "opaque"); await snapshot
  expect(latest(r).requestId).toBe("ticket-a")
  expect(r.adapter.saveFailed("other", "conflict")).toBe(false)
  expect(r.adapter.saveFailed("ticket-a", "conflict")).toBe(true)
  expect(latest(r)).toEqual({ type: "wordcraft:save-failed", requestId: "ticket-a", error: "conflict" }); r.adapter.close()
})
it("uses Word's self-validated bytes without inventing a validate RPC", async () => {
  const r = rig(), snapshot = await bootstrap(r)
  const draft = { ...r.options.scope, applicationId: r.options.applicationId, enginePin: r.options.enginePin, ...snapshot }
  await expect(r.adapter.validate(draft, signal())).resolves.toBeUndefined()
  expect(r.port.postMessage).not.toHaveBeenCalled()
  await expect(r.adapter.validate({ ...draft, bytes: new Uint8Array([9]) }, signal())).rejects.toThrow("unvalidated_word_snapshot")
  r.adapter.close()
})
it("validates Grid through its existing private native RPC", async () => {
  const r = rig("gridcraft"), snapshot = await bootstrap(r)
  const validation = r.adapter.validate({ ...r.options.scope, applicationId: "gridcraft", enginePin: r.options.enginePin, ...snapshot }, signal())
  const request = latest(r); expect(request.type).toBe("gridcraft:validate-native")
  r.receive({ type: "gridcraft:native-validated", requestId: request.requestId, valid: true, error: "" })
  await expect(validation).resolves.toBeUndefined(); r.adapter.close()
})
it("does not ACK after lifecycle close while hashing", async () => {
  const r = rig(), snapshot = await bootstrap(r), receipt = await receiptFor(r, snapshot)
  r.adapter.close(); expect(await r.adapter.ack(receipt)).toBe(false)
  expect(r.port.postMessage).not.toHaveBeenCalled()
})
it("pins its lifecycle scope even when a host options object is reused", async () => {
  const r = rig(), snapshot = await bootstrap(r), receipt = await receiptFor(r, snapshot)
  r.options.scope.generation = "9007199254740994"
  expect(await r.adapter.ack(receipt)).toBe(true)
  r.adapter.close()
})
it("closes Word's pending managed Save only with the matching committed snapshot ticket", async () => {
  const r = rig(); await bootstrap(r)
  r.receive({ type: "wordcraft:save-request", requestId: "managed-ticket", document: "bound", revision: "opaque:7" })
  const pending = r.adapter.snapshot(signal(), "managed-ticket"); reply(r, latest(r), "bound", "opaque:7")
  const snapshot = await pending
  expect(await r.adapter.ack(await receiptFor(r, snapshot))).toBe(true)
  expect(latest(r)).toEqual({ type: "wordcraft:saved", requestId: "managed-ticket", document: "bound", revision: "opaque:7" })
  expect(r.adapter.saveFailed("managed-ticket", "late failure")).toBe(false); r.adapter.close()
})

it("binds identical Word revisions and bytes to exactly one manual snapshot receipt", async () => {
  const r = rig(); await bootstrap(r)
  const snapshots = []
  for (const requestId of ["ticket-one", "ticket-two"]) {
    r.receive({ type: "wordcraft:save-request", requestId, document: "bound", revision: "same-wire-revision" })
    const pending = r.adapter.snapshot(signal(), requestId); reply(r, latest(r), "bound", "same-wire-revision")
    snapshots.push(await pending)
  }
  expect(snapshots[0].editorRevision).not.toBe(snapshots[1].editorRevision)
  r.port.postMessage.mockClear()
  expect(await r.adapter.ack(await receiptFor(r, snapshots[0]))).toBe(true)
  expect(r.port.postMessage).toHaveBeenCalledExactlyOnceWith({ type: "wordcraft:saved", requestId: "ticket-one", document: "bound", revision: "same-wire-revision" }, undefined)
  r.port.postMessage.mockClear()
  expect(await r.adapter.ack({ ...await receiptFor(r, snapshots[1]), baseVersion: "2", version: "3" })).toBe(true)
  expect(r.port.postMessage).toHaveBeenCalledExactlyOnceWith({ type: "wordcraft:saved", requestId: "ticket-two", document: "bound", revision: "same-wire-revision" }, undefined)
  r.adapter.close()
})
it("rejects a stable wire revision that changes bytes despite fresh RPC identities", async () => {
  const r = rig(); await bootstrap(r)
  const first = r.adapter.snapshot(signal()); reply(r, latest(r), "bound", "stable-wire", new Uint8Array([1])); await first
  const second = r.adapter.snapshot(signal()); void second.catch(() => {})
  reply(r, latest(r), "bound", "stable-wire", new Uint8Array([2]))
  await expect(second).rejects.toThrow("unstable_editor_revision")
})
it("preserves a pending Word ticket proof through many newer autosnapshots", async () => {
  const r = rig(); await bootstrap(r)
  r.receive({ type: "wordcraft:save-request", requestId: "delayed-ticket", document: "bound", revision: "manual-wire" })
  const manual = r.adapter.snapshot(signal(), "delayed-ticket"); reply(r, latest(r), "bound", "manual-wire")
  const receipt = await receiptFor(r, await manual)
  for (let i = 0; i < 260; i++) {
    const snapshot = r.adapter.snapshot(signal()); reply(r, latest(r), "bound", `auto-${i}`); await snapshot
  }
  r.port.postMessage.mockClear()
  expect(await r.adapter.ack(receipt)).toBe(true)
  expect(latest(r)).toEqual({ type: "wordcraft:saved", requestId: "delayed-ticket", document: "bound", revision: "manual-wire" })
  r.adapter.close()
})

it("requires native access capability and a read-only boot before an access-controlled host can open", async () => {
  const r = rig("gridcraft", true)
  r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  await expect(r.adapter.bootstrap(bytes, signal())).rejects.toThrow("native_access_not_ready")
  expect(r.port.postMessage).not.toHaveBeenCalled()
  r.receive({ type: "gridcraft:ready", version: "0.12.1" })
  expect(r.options.onError).toHaveBeenCalledWith("native_access_protocol_required")
  const writable = rig("gridcraft", true)
  writable.adapter.loaded(); writable.adapter.handleWindowMessage(writable.hello)
  writable.receive({ type: "gridcraft:ready", version: "0.12.1", accessProtocol: 1, readOnly: false })
  expect(writable.options.onError).toHaveBeenCalledWith("native_access_boot_writable")
})
it("waits for a correlated applied access reply and refuses an unbound unlock", async () => {
  const r = rig("gridcraft", true)
  r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  r.receive({ type: "gridcraft:ready", version: "0.12.1", accessProtocol: 1, readOnly: true })
  await expect(r.adapter.setReadOnly(false, signal())).rejects.toThrow("native_bootstrap_required")
  // bootstrap helper supplies the single initial load/handshake itself.
  const b = rig("gridcraft")
  await bootstrap(b)
  b.receive({ type: "gridcraft:ready", version: "0.12.1", accessProtocol: 1, readOnly: true })
  const applying = b.adapter.setReadOnly(false, signal())
  let settled = false; void applying.then(() => { settled = true })
  const request = latest(b)
  expect(request).toEqual({ type: "gridcraft:set-access", requestId: expect.any(String), readOnly: false })
  await flush(); expect(settled).toBe(false)
  b.receive({ type: "gridcraft:access", requestId: request.requestId, readOnly: false })
  await expect(applying).resolves.toBe(false)
  r.adapter.close(); b.adapter.close()
})
it("closes on mismatched native applied access instead of continuing with an uncertain editor", async () => {
  const r = rig("gridcraft"); await bootstrap(r)
  r.receive({ type: "gridcraft:ready", version: "0.12.1", accessProtocol: 1, readOnly: true })
  const request = r.adapter.setReadOnly(false, signal()); void request.catch(() => {})
  r.receive({ type: "gridcraft:access", requestId: latest(r).requestId, readOnly: true })
  await expect(request).rejects.toThrow("native_access_mismatch")
  expect(r.options.onError).toHaveBeenCalledWith("native_access_mismatch")
  expect(r.port.close).toHaveBeenCalled()
})
it("retires the private port on an aborted access transition and never reuses its late ACK", async () => {
  const r = rig("gridcraft"); await bootstrap(r)
  r.receive({ type: "gridcraft:ready", version: "0.12.1", accessProtocol: 1, readOnly: true })
  const abort = new AbortController()
  const changing = r.adapter.setReadOnly(false, abort.signal); void changing.catch(() => {})
  const request = latest(r); abort.abort()
  await expect(changing).rejects.toThrow("native_access_unconfirmed")
  r.receive({ type: "gridcraft:access", requestId: request.requestId, readOnly: false })
  expect(r.port.close).toHaveBeenCalled()
  await expect(r.adapter.snapshot(signal())).rejects.toThrow()
})
it("bounds access transitions and retires a timed-out unlock", async () => {
  const r = rig("gridcraft"); await bootstrap(r)
  r.receive({ type: "gridcraft:ready", version: "0.12.1", accessProtocol: 1, readOnly: true })
  vi.useFakeTimers()
  const changing = r.adapter.setReadOnly(false, signal()); void changing.catch(() => {})
  const request = latest(r)
  await expect(r.adapter.setReadOnly(true, signal())).rejects.toThrow("native_access_unavailable")
  expect(latest(r)).toBe(request)
  await vi.advanceTimersByTimeAsync(30_001)
  await expect(changing).rejects.toThrow("native_access_unconfirmed")
  expect(r.options.onError).toHaveBeenCalledWith("native_access_unconfirmed")
  expect(r.port.close).toHaveBeenCalled()
})
it.each(["wordcraft", "gridcraft"] as const)("waits for a slow computer to make %s writable, and locks it on the short deadline", async app => {
  const r = rig(app); await bootstrap(r)
  r.receive({ type: `${app}:ready`, version: "1", accessProtocol: 1, readOnly: true })
  vi.useFakeTimers()
  const unlocking = r.adapter.setReadOnly(false, signal()); void unlocking.catch(() => {})
  await vi.advanceTimersByTimeAsync(29_000)
  expect(r.options.onError).not.toHaveBeenCalled()
  r.receive({ type: `${app}:access`, requestId: latest(r).requestId, readOnly: false })
  await expect(unlocking).resolves.toBe(false)
  const locking = r.adapter.setReadOnly(true, signal()); void locking.catch(() => {})
  await vi.advanceTimersByTimeAsync(10_001)
  await expect(locking).rejects.toThrow("native_access_unconfirmed")
  expect(r.port.close).toHaveBeenCalled()
})
it("gives an editor time to turn writable by what its document may take to open and by what it took", () => {
  expect(nativeWriteAccessMs(30_000, 800)).toBe(30_000)
  expect(nativeWriteAccessMs(30_000, 20_000)).toBe(60_000)
  expect(nativeWriteAccessMs(90_000, 2_000)).toBe(90_000)
  expect(nativeWriteAccessMs(360_000, 300_000)).toBe(180_000)
})
it("keeps a Word manual save ticket when a failure message exceeds the native UTF-8 limit", async () => {
  const r = rig(); await bootstrap(r)
  r.receive({ type: "wordcraft:save-request", requestId: "utf8-ticket", document: "bound", revision: "opaque:7" })
  expect(r.adapter.saveFailed("utf8-ticket", "漢".repeat(512))).toBe(false)
  expect(r.port.postMessage).not.toHaveBeenCalled()
  expect(r.adapter.saveFailed("utf8-ticket", "storage unavailable")).toBe(true)
  expect(latest(r)).toEqual({ type: "wordcraft:save-failed", requestId: "utf8-ticket", error: "storage unavailable" })
  r.adapter.close()
})


it("exposes stable Word native state separately from distinct RPC receipt identities", async () => {
  const r = rig(); const first = await bootstrap(r)
  const secondPending = r.adapter.snapshot(signal()); reply(r, latest(r)); const second = await secondPending
  expect(first).toHaveProperty("nativeState", expect.stringMatching(/^[a-f0-9]{64}$/))
  expect(second).toHaveProperty("nativeState", first.nativeState)
  expect(second.editorRevision).not.toBe(first.editorRevision)
  const changedPending = r.adapter.snapshot(signal()); reply(r, latest(r), "bound", "changed-wire-revision", new Uint8Array([5])); const changed = await changedPending
  expect(changed.nativeState).not.toBe(first.nativeState)
  r.adapter.close()
})

it("refreshes a Ctrl+S workbook capture made before the autosave acknowledgement", async () => {
  const r = rig("gridcraft", true, "xlsx")
  r.adapter.loaded()
  expect(r.adapter.handleWindowMessage(r.hello)).toBe(true)
  r.receive({ type: "gridcraft:ready", version: "test", accessProtocol: 1, readOnly: true })
  const opening = r.adapter.bootstrap(bytes, signal())
  const open = latest(r)
  r.receive({ type: "gridcraft:opened", requestId: open.requestId, document: "2", revision: "1", format: "xlsx", calculated: false, warnings: [] })
  await opening

  const autosave = r.adapter.snapshot(signal())
  const autoId = latest(r).requestId
  const file = { type: "gridcraft:save", requestId: autoId, document: "2", revision: "4", name: "workbook.xlsx", format: "xlsx", bytes: new Uint8Array(bytes).buffer }
  r.receive(file)
  r.receive({ type: "gridcraft:save-request", requestId: "editor-1", document: file.document, revision: file.revision })
  const manualBytes = new Uint8Array([9, 8, 7])
  r.receive({ ...file, requestId: "editor-1", bytes: manualBytes.slice().buffer })
  const automatic = await autosave
  const manual = await r.adapter.snapshot(signal(), "editor-1")
  expect(automatic.captureId).toBe(autoId)
  expect(manual.captureId).toBe("editor-1")
  const autoReceipt = await receiptFor(r, automatic)
  const manualReceipt = { ...await receiptFor(r, manual), baseVersion: "2", version: "3" }

  expect(await r.adapter.ack(autoReceipt, automatic.captureId)).toBe(true)
  expect(latest(r)).toMatchObject({ type: "gridcraft:save-ack", requestId: autoId, version: "2" })
  expect(await r.adapter.ack(manualReceipt, manual.captureId)).toBe(false)
  expect(latest(r)).toMatchObject({ type: "gridcraft:save-ack", requestId: autoId, version: "2" })

  const refresh = r.adapter.snapshot(signal(), "editor-1")
  expect(r.port.postMessage).toHaveBeenCalledWith(expect.objectContaining({
    type: "gridcraft:save-failed", requestId: "editor-1", code: "conflict",
  }), undefined)
  const refreshRequest = latest(r)
  expect(refreshRequest).toMatchObject({ type: "gridcraft:save-request" })
  const refreshedId = refreshRequest.requestId
  expect(refreshedId).not.toBe("editor-1")
  r.receive({ ...file, requestId: refreshedId, bytes: manualBytes.slice().buffer })
  const refreshed = await refresh
  const refreshedReceipt = { ...await receiptFor(r, refreshed), baseVersion: "2", version: "3" }
  expect(await r.adapter.ack(refreshedReceipt, refreshed.captureId)).toBe(true)
  expect(latest(r)).toMatchObject({ type: "gridcraft:save-ack", requestId: refreshedId, version: "3" })
  r.adapter.close()
})

const executed = (r: ReturnType<typeof rig>, request: Record<string, unknown>, extra: Record<string, unknown> = {}) => r.receive({ type: "gridcraft:executed", requestId: request.requestId, document: "bound", revision: "7", applied: 1, ...extra })

it("replays a fixed list of commands on the bound workbook and returns the new revision", async () => {
  const r = rig("gridcraft"); await bootstrap(r)
  const done = r.adapter.execute([{ command: "cell.set", params: { cell: "A1", input: "5" } }], { baseRevision: "bound:1" }, signal())
  const sent = latest(r)
  expect(sent).toMatchObject({ type: "gridcraft:execute", saved: true, baseRevision: "1" })
  expect(JSON.parse(sent.commands as string)).toEqual([{ command: "cell.set", params: { cell: "A1", input: "5" } }])
  executed(r, sent)
  expect(await done).toEqual({ documentId: "bound", revision: "bound:7", applied: 1 })
  r.adapter.close()
})

it("refuses commands outside the fixed list, empty or oversized lists, and a wordcraft editor, before posting anything", async () => {
  const r = rig("gridcraft"); await bootstrap(r)
  const calls = r.port.postMessage.mock.calls.length
  await expect(r.adapter.execute([{ command: "file.saveAs" as never }], {}, signal())).rejects.toThrow("native_execute_invalid")
  await expect(r.adapter.execute([], {}, signal())).rejects.toThrow("native_execute_invalid")
  await expect(r.adapter.execute(Array.from({ length: 65 }, () => ({ command: "formulas.calculateNow" as const })), {}, signal())).rejects.toThrow("native_execute_invalid")
  await expect(r.adapter.execute([{ command: "cell.set", params: { cell: "A1", input: "x".repeat(70000) } }], {}, signal())).rejects.toThrow("native_execute_invalid")
  await expect(r.adapter.execute([{ command: "cell.set" }], { baseRevision: "not a revision" }, signal())).rejects.toThrow("native_execute_invalid")
  expect(r.port.postMessage).toHaveBeenCalledTimes(calls)
  const word = rig("wordcraft"); await bootstrap(word)
  await expect(word.adapter.execute([{ command: "cell.set" }], {}, signal())).rejects.toThrow("native_bootstrap_required")
  r.adapter.close(); word.adapter.close()
})

it("an editor refusal rejects the call and leaves the port open; a malformed or foreign answer closes it", async () => {
  const r = rig("gridcraft"); await bootstrap(r)
  const refused = r.adapter.execute([{ command: "cell.set", params: { cell: "A1", input: "1" } }], {}, signal())
  r.receive({ type: "gridcraft:executed", requestId: latest(r).requestId, error: "A cell or text box is being edited." })
  await expect(refused).rejects.toThrow("A cell or text box is being edited.")
  expect(r.options.onError).not.toHaveBeenCalled()
  const odd = r.adapter.execute([{ command: "cell.set", params: { cell: "A1", input: "1" } }], {}, signal()); void odd.catch(() => {})
  executed(r, latest(r), { applied: 0 })
  expect(r.options.onError).toHaveBeenCalledWith("native_port_protocol")
  const other = rig("gridcraft"); await bootstrap(other)
  const foreign = other.adapter.execute([{ command: "cell.set", params: { cell: "A1", input: "1" } }], {}, signal()); void foreign.catch(() => {})
  executed(other, latest(other), { document: "another" })
  expect(other.options.onError).toHaveBeenCalledWith("native_document_changed")
})

async function readOnlyGrid() {
  const r = rig("gridcraft"); r.options.onEditAttempt = vi.fn(); r.options.onHeldInputDropped = vi.fn()
  const adapter = createNativeEditorPort(r.options)
  const rebound = { ...r, adapter }
  await bootstrap(rebound)
  rebound.receive({ type: "gridcraft:ready", version: "0.12.1", accessProtocol: 1, readOnly: true })
  rebound.receive({ type: "gridcraft:changed", document: "bound", revision: "1", dirty: false })
  return rebound
}
const newer = { sessionId: "public-tab", generation: "9007199254740994", baseVersion: "1" }
async function access(r: Awaited<ReturnType<typeof readOnlyGrid>>, readOnly: boolean) {
  const applying = r.adapter.setReadOnly(readOnly, signal())
  r.receive({ type: "gridcraft:access", requestId: latest(r).requestId, readOnly })
  await applying
}

it("rebinds a clean read-only editor to a newer generation: its saves are acknowledged, the old generation's are not", async () => {
  const r = await readOnlyGrid()
  const early = r.adapter.snapshot(signal()); reply(r, latest(r))
  const old = await receiptFor(r, await early)
  const posted = r.port.postMessage.mock.calls.length
  expect(r.adapter.rebind({ ...newer, baseVersion: "4" })).toBe(true)
  expect(r.port.postMessage).toHaveBeenCalledTimes(posted) // it tells the editor nothing and unlocks nothing
  expect(await r.adapter.ack(old)).toBe(false)
  expect(await r.adapter.ack({ ...old, generation: newer.generation, baseVersion: "4", version: "5" })).toBe(false) // a proof of the old generation is gone
  await access(r, false)
  const next = r.adapter.snapshot(signal()); reply(r, latest(r))
  const receipt = { ...await receiptFor(r, await next), generation: newer.generation, baseVersion: "4", version: "5" }
  expect(await r.adapter.ack({ ...receipt, generation: r.options.scope.generation })).toBe(false)
  expect(await r.adapter.ack(receipt)).toBe(true)
  r.adapter.close()
})

it("refuses to rebind, changing nothing, unless the editor is bound, idle, read-only and clean and the claim is newer", async () => {
  const unbound = rig("gridcraft"); unbound.adapter.loaded(); unbound.adapter.handleWindowMessage(unbound.hello)
  expect(unbound.adapter.rebind(newer)).toBe(false); unbound.adapter.close()
  const r = await readOnlyGrid()
  for (const bad of [{ ...newer, sessionId: "other-tab" }, { ...newer, generation: "0" }, { ...newer, generation: "x" }, { ...newer, generation: r.options.scope.generation }, { ...newer, generation: "5" }, { ...newer, baseVersion: "0" }, { ...newer, baseVersion: "nope" }, undefined as never]) expect(r.adapter.rebind(bad)).toBe(false)
  const busy = r.adapter.snapshot(signal())
  expect(r.adapter.rebind(newer)).toBe(false)
  reply(r, latest(r)); await busy
  r.receive({ type: "gridcraft:changed", document: "bound", revision: "2", dirty: true })
  expect(r.adapter.rebind(newer)).toBe(false)
  r.receive({ type: "gridcraft:dirty", dirty: false })
  const acking = r.adapter.ack(await receiptFor(r, await busy)) // an acknowledgement is in flight
  expect(r.adapter.rebind({ ...newer, baseVersion: "2" })).toBe(false)
  expect(await acking).toBe(true)
  expect(r.adapter.rebind(newer)).toBe(false) // version 1 is older than the acknowledged 2
  await access(r, false)
  expect(r.adapter.rebind({ ...newer, baseVersion: "2" })).toBe(false)
  await access(r, true)
  expect(r.adapter.rebind({ ...newer, baseVersion: "2" })).toBe(true)
  r.adapter.close()
  expect(r.adapter.rebind({ ...newer, generation: "9007199254740995", baseVersion: "2" })).toBe(false)
})

it("reports an attempt to write only for the bound read-only workbook, and why held keys were thrown away", async () => {
  const r = await readOnlyGrid()
  r.receive({ type: "gridcraft:edit-attempt", document: "bound", kind: "pointer" })
  r.receive({ type: "gridcraft:edit-attempt", document: "bound", kind: "key" })
  r.receive({ type: "gridcraft:edit-attempt", document: "another", kind: "key" })
  expect(vi.mocked(r.options.onEditAttempt!).mock.calls).toEqual([["pointer"], ["key"]])
  await access(r, false)
  r.receive({ type: "gridcraft:edit-attempt", document: "bound", kind: "key" })
  expect(r.options.onEditAttempt).toHaveBeenCalledTimes(2)
  for (const reason of ["refused", "timeout", "limit", "pointer", "document", "draft"]) r.receive({ type: "gridcraft:held-input-dropped", document: "bound", reason })
  expect(vi.mocked(r.options.onHeldInputDropped!).mock.calls.flat()).toEqual(["refused", "timeout", "limit", "pointer", "document", "draft"])
  expect(r.options.onError).not.toHaveBeenCalled()
  r.adapter.close()
})

it.each([
  { type: "gridcraft:edit-attempt", document: "bound", kind: "wheel" },
  { type: "gridcraft:edit-attempt", document: "bound", kind: "key", text: "secret" },
  { type: "gridcraft:edit-attempt", kind: "key" },
  { type: "gridcraft:held-input-dropped", document: "bound", reason: "because" },
  { type: "gridcraft:held-input-dropped", document: "bound" },
])("closes on a malformed write-attempt message %j", async message => {
  const r = await readOnlyGrid()
  r.receive(message)
  expect(r.options.onEditAttempt).not.toHaveBeenCalled()
  expect(r.options.onError).toHaveBeenCalledWith("native_port_protocol")
})

it("a Word editor has no write-attempt messages", async () => {
  const r = rig("wordcraft"); await bootstrap(r)
  r.receive({ type: "gridcraft:edit-attempt", document: "bound", kind: "key" })
  expect(r.options.onError).toHaveBeenCalledWith("native_port_protocol")
})

// Only the deadlines are fake; the snapshot hash (webcrypto) and other real async work still run, so each step
// waits for the exact message it needs instead of assuming the port answered within a microtask. The wait is bounded
// by real time, not by turns of the event loop: on a busy machine the hash can take longer than many turns.
const deadlinesOnly = () => vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
async function posted(r: ReturnType<typeof rig>, type: string, after = 0) {
  const deadline = performance.now() + 10_000
  while (true) {
    const found = r.port.postMessage.mock.calls.slice(after).map(call => call[0] as Record<string, unknown>).find(message => message.type === type)
    if (found) return found
    if (performance.now() > deadline) throw new Error(`the port never posted ${type}`)
    await new Promise(resolve => setImmediate(resolve))
  }
}
it("gives a large bootstrap its own deadline and keeps every later request on the port's", async () => {
  const r = rig("gridcraft"); r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  deadlinesOnly()
  const boot = r.adapter.bootstrap(bytes, signal(), 60_000); void boot.catch(() => {})
  const seed = await posted(r, "gridcraft:export-native")
  await vi.advanceTimersByTimeAsync(10_001)
  expect(r.port.postMessage.mock.calls.some(call => (call[0] as Record<string, unknown>).type === "gridcraft:open")).toBe(false)
  let sent = r.port.postMessage.mock.calls.length
  reply(r, seed, "seed")
  const open = await posted(r, "gridcraft:open", sent)
  await vi.advanceTimersByTimeAsync(59_000) // a 30 MB import and recalculation
  sent = r.port.postMessage.mock.calls.length
  r.receive({ type: "gridcraft:opened", requestId: open.requestId, document: "bound", revision: "1" })
  const exported = await posted(r, "gridcraft:export-native", sent)
  await vi.advanceTimersByTimeAsync(30_000) // the export and its hash
  reply(r, exported)
  expect((await boot).documentId).toBe("bound")
  sent = r.port.postMessage.mock.calls.length
  const later = r.adapter.snapshot(signal()); void later.catch(() => {})
  await posted(r, "gridcraft:export-native", sent)
  await vi.advanceTimersByTimeAsync(10_001)
  await expect(later).rejects.toThrow("native_request_timeout")
  r.adapter.close()
})
it("ends a bootstrap past its own deadline as a request timeout", async () => {
  const r = rig("gridcraft"); r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  deadlinesOnly()
  const boot = r.adapter.bootstrap(bytes, signal(), 20_000); void boot.catch(() => {})
  const sent = r.port.postMessage.mock.calls.length
  reply(r, await posted(r, "gridcraft:export-native"), "seed")
  await posted(r, "gridcraft:open", sent)
  await vi.advanceTimersByTimeAsync(20_001)
  await expect(boot).rejects.toThrow("native_request_timeout")
})
it("refuses a bootstrap deadline outside 1 ms to 120 s before asking the editor", async () => {
  for (const bad of [0, -1, 120_001, Number.NaN, Number.POSITIVE_INFINITY]) {
    const r = rig("gridcraft"); r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello); r.port.postMessage.mockClear()
    await expect(r.adapter.bootstrap(bytes, signal(), bad)).rejects.toThrow("invalid_native_deadline")
    expect(r.port.postMessage).not.toHaveBeenCalled()
    const ok = r.adapter.bootstrap(bytes, signal(), 120_000); void ok.catch(() => {}); await flush()
    expect(r.port.postMessage).toHaveBeenCalled()
    r.adapter.close()
  }
})
it("names a Sheet whose native export outgrows the 32 MiB document limit, without closing the editor", async () => {
  const r = rig("gridcraft"); await bootstrap(r)
  const snapshot = r.adapter.snapshot(signal()); void snapshot.catch(() => {})
  reply(r, latest(r), "bound", undefined, new Uint8Array(32 * 1024 * 1024 + 1))
  await expect(snapshot).rejects.toThrow("native_document_too_large")
  expect(r.port.close).not.toHaveBeenCalled()
  expect(r.options.onError).not.toHaveBeenCalled()
  const next = r.adapter.snapshot(signal()); void next.catch(() => {})
  reply(r, latest(r)); expect((await next).documentId).toBe("bound")
  r.adapter.close()
})
it("names the editor's own 32 MiB refusal of an export as native_document_too_large and keeps the port", async () => {
  const r = rig("gridcraft"); await bootstrap(r)
  const snapshot = r.adapter.snapshot(signal()); void snapshot.catch(() => {})
  r.receive({ type: "gridcraft:native-exported", requestId: latest(r).requestId, error: "Native validation accepts at most 32 MiB." })
  await expect(snapshot).rejects.toThrow("native_document_too_large")
  expect(r.options.onError).not.toHaveBeenCalled(); expect(r.port.close).not.toHaveBeenCalled()
  r.adapter.close()
})
it("ends a bootstrap whose post-import export the editor refuses at 32 MiB as native_document_too_large", async () => {
  const r = rig("gridcraft"); r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  const boot = r.adapter.bootstrap(bytes, signal()); void boot.catch(() => {})
  reply(r, latest(r), "seed"); await vi.waitFor(() => expect(latest(r).type).toBe("gridcraft:open"))
  r.receive({ type: "gridcraft:opened", requestId: latest(r).requestId, document: "bound", revision: "1" })
  await vi.waitFor(() => expect(latest(r).type).toBe("gridcraft:export-native"))
  r.receive({ type: "gridcraft:native-exported", requestId: latest(r).requestId, error: "Native validation accepts at most 32 MiB." })
  await expect(boot).rejects.toThrow("native_document_too_large")
  r.adapter.close()
})
it("passes any other editor error text through unchanged", async () => {
  const r = rig("gridcraft"); await bootstrap(r)
  const snapshot = r.adapter.snapshot(signal()); void snapshot.catch(() => {})
  r.receive({ type: "gridcraft:native-exported", requestId: latest(r).requestId, error: "No workbook is open." })
  await expect(snapshot).rejects.toThrow("No workbook is open.")
  r.adapter.close()
})
it("waits for an editor the browser does not draw, and takes silence for a failure once it does", async () => {
  let drawn = true
  const r = rig("wordcraft", false, undefined, () => drawn); await bootstrap(r)
  r.receive({ type: "wordcraft:ready", version: "1", accessProtocol: 1, readOnly: true })
  vi.useFakeTimers(); drawn = false
  const snapshot = r.adapter.snapshot(signal()); void snapshot.catch(() => {})
  await vi.advanceTimersByTimeAsync(120_000)
  drawn = true; reply(r, latest(r)); await expect(snapshot).resolves.toMatchObject({ bytes })
  drawn = false
  const locking = r.adapter.setReadOnly(true, signal()); void locking.catch(() => {})
  await vi.advanceTimersByTimeAsync(120_000)
  expect(r.options.onError).not.toHaveBeenCalled(); expect(r.port.close).not.toHaveBeenCalled()
  drawn = true; r.receive({ type: "wordcraft:access", requestId: latest(r).requestId, readOnly: true })
  await expect(locking).resolves.toBe(true)
  const again = r.adapter.setReadOnly(true, signal()).catch((error: Error) => error.message)
  await vi.advanceTimersByTimeAsync(300_000)
  expect(await again).toBe("native_access_unconfirmed"); expect(r.port.close).toHaveBeenCalled()
})

it("speaks to Word as before: no input to follow and no copies beside its saves", async () => {
  const onInput = vi.fn(), r = rig(); r.options.onInput = onInput
  await bootstrap(r)
  expect(r.adapter.copies).toBeUndefined(); expect(r.adapter.copy).toBeUndefined()
  r.receive({ type: "wordcraft:changed", document: "bound", revision: "opaque:2" })
  const snapshot = r.adapter.snapshot(signal()); void snapshot.catch(() => {})
  expect(r.port.postMessage.mock.calls.map(([message]) => (message as { type: string }).type)).toEqual(["wordcraft:snapshot"])
  expect(onInput).not.toHaveBeenCalled()
  r.adapter.close()
})
async function writableWord() {
  const r = rig("wordcraft", true); r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  r.receive({ type: "wordcraft:ready", version: "0.21.0", accessProtocol: 1, readOnly: true }); await bootstrapped(r)
  const unlocked = r.adapter.setReadOnly(false, signal()); r.receive({ type: "wordcraft:access", requestId: latest(r).requestId, readOnly: false }); await unlocked
  r.port.postMessage.mockClear(); return r
}
async function bootstrapped(r: ReturnType<typeof rig>) {
  const boot = r.adapter.bootstrap(bytes, signal()); void boot.catch(() => {})
  reply(r, latest(r), "seed"); await vi.waitFor(() => expect(latest(r).type).toBe("wordcraft:open"))
  r.receive({ type: "wordcraft:opened", requestId: latest(r).requestId, document: "bound", revision: "opaque-open" })
  await vi.waitFor(() => expect(latest(r).type).toBe("wordcraft:snapshot")); reply(r, latest(r)); await boot
}
it("asks Word for the keyboard and takes only the answer to the latest question", async () => {
  const r = await writableWord()
  const first = r.adapter.confirmKeyboard!(signal(), 1_000), firstId = latest(r).requestId
  expect(latest(r)).toEqual({ type: "wordcraft:confirm-keyboard", requestId: expect.any(String) })
  const second = r.adapter.confirmKeyboard!(signal(), 1_000), secondId = latest(r).requestId
  expect(await first).toBe(false); expect(secondId).not.toBe(firstId)
  const settled = vi.fn(); void second.then(settled)
  r.receive({ type: "wordcraft:keyboard", requestId: firstId }); await flush(); expect(settled).not.toHaveBeenCalled()
  r.receive({ type: "wordcraft:keyboard", requestId: secondId }); expect(await second).toBe(true)
  r.receive({ type: "wordcraft:keyboard", requestId: secondId }); expect(r.options.onError).not.toHaveBeenCalled(); r.adapter.close()
})
it("a question about the keyboard ends with no when it is given up, late, locked or closed", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const r = await writableWord(), left = new AbortController()
  const given = r.adapter.confirmKeyboard!(left.signal, 1_000); left.abort(); expect(await given).toBe(false)
  const late = r.adapter.confirmKeyboard!(signal(), 1_000), lateId = latest(r).requestId
  await vi.advanceTimersByTimeAsync(1_000); expect(await late).toBe(false)
  r.receive({ type: "wordcraft:keyboard", requestId: lateId }); expect(r.options.onError).not.toHaveBeenCalled()
  const locked = r.adapter.confirmKeyboard!(signal(), 1_000), lock = r.adapter.setReadOnly(true, signal()); expect(await locked).toBe(false)
  r.receive({ type: "wordcraft:access", requestId: latest(r).requestId, readOnly: true }); await lock
  r.port.postMessage.mockClear(); expect(await r.adapter.confirmKeyboard!(signal(), 1_000)).toBe(false); expect(r.port.postMessage).not.toHaveBeenCalled()
  const again = r.adapter.setReadOnly(false, signal()); r.receive({ type: "wordcraft:access", requestId: latest(r).requestId, readOnly: false }); await again
  const closed = r.adapter.confirmKeyboard!(signal(), 1_000); r.adapter.close(); expect(await closed).toBe(false)
})
it("a very late answer about the keyboard keeps the connection, a malformed one ends it", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const r = await writableWord(), late = r.adapter.confirmKeyboard!(signal(), 1_000), lateId = latest(r).requestId
  await vi.advanceTimersByTimeAsync(1_000); expect(await late).toBe(false)
  expect(latest(r)).toEqual({ type: "wordcraft:cancel-keyboard", requestId: lateId })
  // The port remembers the last 64 finished requests.
  for (let at = 0; at < 70; at++) { const copy = r.adapter.snapshot(signal()); reply(r, latest(r)); await copy }
  r.receive({ type: "wordcraft:keyboard", requestId: lateId }); expect(r.options.onError).not.toHaveBeenCalled()
  const next = r.adapter.confirmKeyboard!(signal(), 1_000); r.receive({ type: "wordcraft:keyboard", requestId: latest(r).requestId }); expect(await next).toBe(true)
  r.receive({ type: "wordcraft:keyboard", requestId: lateId, extra: true }); expect(r.options.onError).toHaveBeenCalledWith("native_port_protocol")
})
const input = (r: ReturnType<typeof rig>, sequence: unknown, done = false) => r.receive({ type: done ? "wordcraft:input-done" : "wordcraft:input", document: "bound", sequence })
const sent = (r: ReturnType<typeof rig>) => r.port.postMessage.mock.calls.map(call => call[0])
async function watched() { const r = rig(); await bootstrap(r); r.adapter.watchInput!(); return r }
it("asks Word once to announce input, and only after the document is open", async () => {
  const r = rig(); r.adapter.loaded(); r.adapter.handleWindowMessage(r.hello)
  r.adapter.watchInput!(); expect(sent(r)).not.toContainEqual({ type: "wordcraft:watch-input" }); r.adapter.close()
  const open = await watched(); open.adapter.watchInput!()
  expect(sent(open)).toEqual([{ type: "wordcraft:watch-input" }]); open.adapter.close()
  const sheet = rig("gridcraft"); await bootstrap(sheet); sheet.adapter.watchInput!()
  expect(sheet.port.postMessage).not.toHaveBeenCalled(); sheet.adapter.close()
})
it("an arrow, a copy or a cancelled composition reaches Word and ends without a change", async () => {
  const r = await watched()
  input(r, 1); expect(r.adapter.inputPending).toBe(true)
  const settled = r.adapter.settleInput!(signal(), 1000)
  input(r, 1, true); expect(await settled).toBe("settled")
  expect(r.adapter.inputPending).toBe(false)
  expect(r.options.onChanged).not.toHaveBeenCalled(); expect(r.options.onSaveRequest).not.toHaveBeenCalled()
  // Neither a snapshot nor a copy was asked for.
  expect(r.port.postMessage).toHaveBeenCalledTimes(1); r.adapter.close()
})
it("typed, pasted or deleted text is reported as a change before its input is settled", async () => {
  const r = await watched(), order: string[] = []
  vi.mocked(r.options.onChanged).mockImplementation(() => { order.push("changed") })
  input(r, 1)
  const settled = r.adapter.settleInput!(signal(), 1000).then(outcome => order.push(outcome))
  r.receive({ type: "wordcraft:changed", document: "bound", revision: "r2" }); input(r, 1, true)
  await settled; expect(order).toEqual(["changed", "settled"]); r.adapter.close()
})
it("another character during the wait has to be dealt with as well", async () => {
  const r = await watched(), done = vi.fn()
  input(r, 1); void r.adapter.settleInput!(signal(), 1000).then(done)
  input(r, 2); input(r, 1, true); await flush()
  expect(done).not.toHaveBeenCalled(); expect(r.adapter.inputPending).toBe(true)
  input(r, 2, true); await flush(); expect(done).toHaveBeenCalledWith("settled"); r.adapter.close()
})
it("a late answer to an older input takes back neither newer input nor a reported change", async () => {
  const r = await watched()
  input(r, 1); r.receive({ type: "wordcraft:changed", document: "bound", revision: "r2" }); input(r, 2)
  input(r, 2, true); input(r, 3); input(r, 1, true)
  expect(r.adapter.inputPending).toBe(true); expect(r.options.onChanged).toHaveBeenCalledTimes(1)
  expect(r.options.onError).not.toHaveBeenCalled(); r.adapter.close()
})
it("input Word does not answer in time, given up or cut off stays unclear", async () => {
  const r = await watched(); input(r, 1)
  vi.useFakeTimers()
  const late = r.adapter.settleInput!(signal(), 500); await vi.advanceTimersByTimeAsync(500); expect(await late).toBe("unclear")
  vi.useRealTimers()
  const stop = new AbortController(), given = r.adapter.settleInput!(stop.signal, 1000); stop.abort(); expect(await given).toBe("unclear")
  const cut = r.adapter.settleInput!(signal(), 1000); r.adapter.close(); expect(await cut).toBe("unclear")
  expect(await r.adapter.settleInput!(signal(), 1000)).toBe("unclear")
})
it("a Word that was not asked behaves as before, and nothing waits for it", async () => {
  const r = rig(); await bootstrap(r)
  expect(r.adapter.inputPending).toBe(false); expect(await r.adapter.settleInput!(signal(), 1000)).toBe("settled")
  r.receive({ type: "wordcraft:changed", document: "bound", revision: "r2" }); expect(r.options.onChanged).toHaveBeenCalledTimes(1)
  // Only an editor that was asked may say this.
  input(r, 1); expect(r.options.onError).toHaveBeenCalledWith("native_port_protocol")
})
it.each([["a repeated number", [1, 1], false], ["an answer to input never announced", [1, 2], true], ["no whole number", [1.5], false], ["text", ["1"], false]] as const)("%s ends the connection", async (_name, sequences, done) => {
  const r = await watched()
  sequences.forEach((sequence, index) => input(r, sequence, done && index === sequences.length - 1))
  expect(r.options.onError).toHaveBeenCalledWith("native_port_protocol")
})
