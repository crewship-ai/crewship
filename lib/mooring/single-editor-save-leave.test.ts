// @vitest-environment node
import { webcrypto } from "node:crypto"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { NativeDraftJournal } from "./native-draft"
import { createSingleEditorSave, publicationDeadlineMs, type NativeSaveRequest, type NativeSaveState } from "./single-editor-save"

// Leaving waits for a save on its way as long as that save may take. The request deadline grows with the
// document (256 KB/s, between 15 s and 60 s); status polls and local steps keep their own short deadline.
beforeEach(() => { vi.stubGlobal("crypto", webcrypto) })
afterEach(() => { vi.unstubAllGlobals() })

const receipt = (r: NativeSaveRequest) => ({ ...r, bytes: undefined, version: String(BigInt(r.baseVersion) + 1n), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: r.contentHash })
function journal(): NativeDraftJournal {
  return { persist: vi.fn(async () => {}), confirm: vi.fn(async () => {}), async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {} }
}

it("the publication deadline is the upload at 256 KB/s plus the server's 5 µs per byte, 15 s at least, 60 s at most", () => {
  expect(publicationDeadlineMs(0)).toBe(15_000)
  expect(publicationDeadlineMs(1024 * 1024)).toBe(15_000)
  // 10 s of upload and 13.1 s of server work.
  expect(publicationDeadlineMs(256 * 1024 * 10)).toBe(10_000 + 13_108)
  // The slow-uplink case of D4: 3.4 MB raw gets 30 s, more than its 15.3 s upload at 1 Mbit/s plus ~4 s on the server.
  expect(publicationDeadlineMs(3_400_000)).toBe(12_970 + 17_000)
  expect(publicationDeadlineMs(32 * 1024 * 1024)).toBe(60_000)
  expect(publicationDeadlineMs(Number.NaN)).toBe(15_000)
})

function rig(options: { sendMs: number; timeoutMs: number; publicationTimeoutMs?: number; size?: number }) {
  const states: NativeSaveState[] = []
  const requests: NativeSaveRequest[] = []
  let value = 1
  const bytes = () => { const b = new Uint8Array(options.size ?? 1); b[0] = value; return b }
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: "gridcraft", enginePin: "engine", baseVersion: "1", generation: "1", sessionId: "s",
    idleMs: 5, timeoutMs: options.timeoutMs, ...(options.publicationTimeoutMs ? { publicationTimeoutMs: options.publicationTimeoutMs } : {}), journal: journal(),
    engine: { snapshot: async () => ({ bytes: bytes(), editorRevision: `grid:${value}` }), async validate() {} },
    transport: { async save(r, signal) { requests.push(r); await new Promise((resolve, reject) => { const t = setTimeout(resolve, options.sendMs); signal.addEventListener("abort", () => { clearTimeout(t); reject(new Error("aborted")) }) }); return receipt(r) } },
    onState(state) { states.push(state) },
  })
  return { controller, states, requests, edit(next: number) { value = next; controller.edited() } }
}

it("leave waits through a slow save that is within its publication deadline", async () => {
  // Status polls and local steps: 100 ms. The save takes 500 ms, within its 1 s request deadline.
  const r = rig({ sendMs: 500, timeoutMs: 100, publicationTimeoutMs: 1_000 })
  r.edit(2)
  await vi.waitFor(() => expect(r.requests).toHaveLength(1))
  await r.controller.flush()
  expect(r.states.at(-1)).toEqual({ phase: "saved", dirty: false })
  expect(r.requests).toHaveLength(1)
  await r.controller.close()
})

it("leave started before the save still waits for it to finish", async () => {
  const r = rig({ sendMs: 400, timeoutMs: 100, publicationTimeoutMs: 1_000 })
  r.edit(2)
  await r.controller.flush()
  expect(r.states.at(-1)).toEqual({ phase: "saved", dirty: false })
  await r.controller.close()
})

it("a save past its publication deadline is not claimed saved", async () => {
  const r = rig({ sendMs: 800, timeoutMs: 100, publicationTimeoutMs: 200 })
  r.edit(2)
  await expect(r.controller.flush()).rejects.toThrow()
  expect(r.states.at(-1)).toMatchObject({ phase: "uncertain" })
  await r.controller.close()
})

it("refuses a publication deadline outside 1 ms to 60 s", () => {
  expect(() => rig({ sendMs: 1, timeoutMs: 100, publicationTimeoutMs: 61_000 })).toThrow("invalid_save_deadline")
})
