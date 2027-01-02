import { webcrypto } from "node:crypto"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { createSingleEditorSave, NativeSaveError, type NativeSaveRequest } from "./single-editor-save"
import { requestTrace } from "./save-trace"
import type { NativeDraftJournal } from "./native-draft"

beforeEach(() => { vi.stubGlobal("crypto", webcrypto); delete window.__crewshipLastSaveTrace })
afterEach(() => { vi.unstubAllGlobals(); vi.mocked(window.localStorage.getItem).mockImplementation(() => null); delete window.__crewshipLastSaveTrace })
// The setup's localStorage is a mock: the flag is what getItem answers.
const debugSave = () => vi.mocked(window.localStorage.getItem).mockImplementation(key => key === "crewship-debug-save" ? "1" : null)
const receipt = (r: NativeSaveRequest) => ({ durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: r.contentHash, workspaceId: r.workspaceId, pageId: r.pageId, applicationId: r.applicationId, enginePin: r.enginePin, generation: r.generation, sessionId: r.sessionId, baseVersion: r.baseVersion, editorRevision: r.editorRevision, contentHash: r.contentHash, version: (BigInt(r.baseVersion) + 1n).toString() })
function rig() {
  const journal = { persist: vi.fn().mockResolvedValue(undefined), confirm: vi.fn().mockResolvedValue(undefined), recovery: vi.fn().mockResolvedValue([]), onRetire: vi.fn(() => () => {}), close: vi.fn().mockResolvedValue(undefined), revokeRead: vi.fn().mockResolvedValue(undefined), discardRecovered: vi.fn().mockResolvedValue(undefined) } satisfies NativeDraftJournal
  const engine = { snapshot: vi.fn().mockResolvedValue({ bytes: new Uint8Array([1, 2, 3]), editorRevision: "doc:1:0" }), validate: vi.fn().mockResolvedValue(undefined) }
  // The transport adds its own phases to the trace of the request it is given, as the document client does.
  const transport = { save: vi.fn(async (r: NativeSaveRequest) => { const run = requestTrace(r); if (run) { run.trace.encodeMs = 1; run.trace.requestMs = 2 } return receipt(r) }), reconcile: vi.fn() }
  const controller = createSingleEditorSave({ workspaceId: "w", pageId: "p", applicationId: "wordcraft", enginePin: "engine-pin", generation: "1", sessionId: "tab-a", baseVersion: "1", journal, engine, transport, onState: vi.fn(), onReceipt: vi.fn(), idleMs: 20 })
  return { transport, controller }
}

it("publishes the last save's phase timings only while crewship-debug-save is 1", async () => {
  const off = rig()
  await off.controller.save()
  expect(window.__crewshipLastSaveTrace).toBeUndefined()
  await off.controller.close()

  debugSave()
  const on = rig()
  await on.controller.save()
  const trace = window.__crewshipLastSaveTrace
  expect(trace).toMatchObject({ path: "single-editor", bytes: 3, outcome: "saved", encodeMs: 1, requestMs: 2 })
  for (const key of ["exportMs", "localWriteMs", "sha256Ms", "roundTripMs", "totalMs"] as const) expect(trace?.[key]).toBeGreaterThanOrEqual(0)
  await on.controller.close()
})

it("records a refused save with its reason", async () => {
  debugSave()
  const r = rig()
  r.transport.save.mockRejectedValueOnce(new NativeSaveError("conflict"))
  await r.controller.save().catch(() => {})
  expect(window.__crewshipLastSaveTrace).toMatchObject({ outcome: "refused", reason: "conflict" })
  await r.controller.close()
})
