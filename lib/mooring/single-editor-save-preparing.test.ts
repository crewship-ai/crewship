// @vitest-environment node
// After a server start or a Craft install the engine is prepared in the background. A save that
// arrives first is answered 503 craft_engine_preparing: nothing was judged or stored. That is a
// wait, not a refusal: autosave sends the same capture again after a growing delay, the status
// says the engine is being prepared (never "Saved"), and the save completes by itself.
import { webcrypto } from "node:crypto"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { NativeDraft } from "./native-draft"
import { createSingleEditorSave, enginePreparingDelay, NativeSaveError, type NativeSaveRequest } from "./single-editor-save"

beforeEach(() => vi.stubGlobal("crypto", webcrypto))
afterEach(() => vi.unstubAllGlobals())

const receipt = (r: NativeSaveRequest) => ({ ...r, version: String(BigInt(r.baseVersion) + 1n), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: r.contentHash })
const enc = (s: string) => new TextEncoder().encode(s), dec = (b: Uint8Array) => new TextDecoder().decode(b)

it("waits while the engine is prepared and then saves the same capture by itself", async () => {
  let preparing = 2
  const requests: NativeSaveRequest[] = [], states: { phase: string; reason?: string }[] = [], rows: string[] = []
  const controller = createSingleEditorSave({ workspaceId: "w", pageId: "p", applicationId: "wordcraft", enginePin: "engine", baseVersion: "1", generation: "1", sessionId: "s", idleMs: 5,
    enginePreparingBackoffMs: [30, 60],
    journal: { async persist(d: NativeDraft) { rows.push(dec(d.bytes)) }, async confirm() {}, async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {} },
    engine: { async snapshot(_s, id) { return { bytes: enc('{"v":"person"}'), editorRevision: id ?? "rpc:1", nativeState: undefined, revision: undefined } }, async validate() {} },
    transport: { async save(r) { requests.push(r); if (preparing-- > 0) throw new NativeSaveError("preparing"); return receipt(r) } },
    onState(s) { states.push(s as { phase: string; reason?: string }) }, onReceipt: vi.fn(), timeoutMs: 5000,
  })
  try {
    controller.edited()
    await vi.waitFor(() => expect(states.at(-1)?.phase).toBe("saved"), { timeout: 3000 })
    expect(requests, "sent again after each wait, without a press").toHaveLength(3)
    expect(new Set(requests.map(r => r.contentHash)).size, "the same capture").toBe(1)
    expect(states).toContainEqual(expect.objectContaining({ phase: "saving", reason: "preparing" }))
    expect(states.some(s => s.phase === "draft"), "never reported as a refused save").toBe(false)
    expect(rows, "the draft kept the work meanwhile").toContain('{"v":"person"}')
  } finally { await controller.close() }
})

it("waits at least the server's Retry-After, growing to a minute", () => {
  expect(enginePreparingDelay(0)).toBe(15_000)
  expect(enginePreparingDelay(0, 20_000)).toBe(20_000)
  expect(enginePreparingDelay(2)).toBe(30_000)
  expect(enginePreparingDelay(9)).toBe(60_000)
  expect(enginePreparingDelay(9, 300_000), "never longer than a minute between tries").toBe(60_000)
})
