// @vitest-environment node
// A copy in this browser is not called complete until it is proven that nothing was typed or changed between asking the
// editor for it and the end of its write. A slow computer once left 267 of 300 numbers in a copy that looked complete.
import { webcrypto } from "node:crypto"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { NativeDraft } from "./native-draft"
import { COPY_MS, createSingleEditorSave, type NativeSaveRequest } from "./single-editor-save"

const enc = (text: string) => new TextEncoder().encode("PK\u0003\u0004" + text), dec = (bytes: Uint8Array) => new TextDecoder().decode(bytes).slice(4)
const digest = webcrypto.subtle.digest.bind(webcrypto.subtle)
let hashing = 0
beforeEach(() => {
  hashing = 0
  vi.spyOn(webcrypto.subtle, "digest").mockImplementation((...args) => { hashing++; return digest(...args).finally(() => { hashing-- }) })
  vi.stubGlobal("crypto", webcrypto)
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] })
})
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals() })
async function wait(ms: number) {
  await vi.advanceTimersByTimeAsync(ms)
  for (let quiet = 0; quiet < 10; quiet = hashing ? 0 : quiet + 1) { await new Promise(resolve => setImmediate(resolve)); await vi.advanceTimersByTimeAsync(0) }
}

/** One row, written, proven and disproven in turn, as the journal does it: a mark belongs to one write only. */
function open({ counts = true, offline = false } = {}) {
  let handled = "", revision = 0, waiting = false, writes = 0, full = false, noProof = false
  let row: { draft: NativeDraft; copy: string; at: number; proven?: boolean } | undefined
  let gate: Promise<void> | undefined, pass: (() => void) | undefined, tail: Promise<unknown> = Promise.resolve()
  const turn = <T,>(step: () => Promise<T> | T): Promise<T> => { const done = tail.then(step); tail = done.catch(() => {}); return done }
  const saves: Array<() => void> = [], sent: NativeSaveRequest[] = []
  const file = () => ({ bytes: enc(handled), editorRevision: `doc:${revision}`, revision: `doc:${revision}`, ...(counts ? { format: "xlsx" as const, touched: [] } : { nativeState: `doc:${revision}` }) })
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: counts ? "gridcraft" : "wordcraft", ...(counts ? { format: "xlsx" as const } : {}), enginePin: "engine", baseVersion: "2", generation: "1", sessionId: "s", ...(counts ? { idleMs: 10_000 } : {}),
    loaded: { bytes: new Uint8Array(100) },
    journal: {
      persist: (draft, _final, at = 0) => { const wrote = gate; return turn(async () => { await wrote; if (full) throw Object.assign(new Error("full"), { name: "QuotaExceededError" }); const copy = `w${++writes}`; row = { draft, copy, at }; return copy }) },
      prove: (copy, stands = () => true) => turn(() => { if (noProof) throw new Error("no answer"); if (row?.copy !== copy || !stands()) return false; row.proven = true; return true }),
      disprove: copy => turn(() => { if (row?.copy === copy) row.proven = false }),
      confirm: draft => turn(() => { if (row?.draft.editorRevision === draft.editorRevision) row = undefined }),
      async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {},
    },
    engine: {
      snapshot: () => new Promise(resolve => { const give = () => resolve(file()); if (waiting) saves.push(give); else give() }),
      ...(counts ? { copies: () => true, copy: async () => ({ ...file(), complete: !waiting }) } : { async validate() {} }),
    },
    transport: {
      async save(request) {
        sent.push(request)
        if (offline) throw new TypeError("Failed to fetch")
        const { bytes: _bytes, attemptId: _attempt, ...identity } = request
        return { ...identity, version: String(BigInt(request.baseVersion) + 1n), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: request.contentHash }
      },
    },
    onState() {},
  })
  const s = {
    controller, sent,
    press() { waiting = true; controller.inputWaiting(true) },
    handles(what: string) { handled += what; revision++; controller.edited(`doc:${revision}`) },
    settles() { waiting = false; for (const give of saves.splice(0)) give(); controller.inputWaiting(false) },
    types(what: string) { if (counts) { s.press(); s.handles(what); s.settles() } else s.handles(what) },
    writesHang() { gate = new Promise(resolve => { pass = resolve }) }, writesGoOn() { gate = undefined; pass?.() },
    storageFull(value: boolean) { full = value }, proofFails() { noProof = true },
    left: () => row && { text: dec(row.draft.bytes), proven: row.proven }, at: () => row?.at,
  }
  return s
}

it("proves a copy once its write ended and nothing followed", async () => {
  const s = open()
  s.types("1001")
  await wait(COPY_MS)
  expect(s.left()).toEqual({ text: "1001", proven: true })
})

it("takes the proof away at the next key, before the editor has done anything with it", async () => {
  const s = open()
  s.types("1001")
  await wait(COPY_MS)
  s.press()
  await wait(0)
  expect(s.left()).toEqual({ text: "1001", proven: false })
})

it("does not prove a copy that a key followed while it was being written, also when nothing waits by then", async () => {
  const s = open()
  s.types("1001")
  s.writesHang()
  await wait(COPY_MS)
  s.types(",1002")
  s.writesGoOn()
  await wait(0)
  expect(s.left()).toEqual({ text: "1001", proven: false })
  await wait(COPY_MS * 8)
  expect(s.left()).toEqual({ text: "1001,1002", proven: true })
})

it("copies once more when typed input that changed nothing came during the write", async () => {
  const s = open()
  s.types("1001")
  s.writesHang()
  await wait(COPY_MS)
  s.press(); s.settles()
  s.writesGoOn()
  await wait(0)
  expect(s.left()).toEqual({ text: "1001", proven: false })
  await wait(COPY_MS * 8)
  expect(s.left()).toEqual({ text: "1001", proven: true })
})

it("keeps the earlier copy, no longer proven, when storage refuses the next one", async () => {
  const s = open()
  s.types("1001")
  await wait(COPY_MS)
  s.storageFull(true)
  s.types(",1002")
  await wait(COPY_MS * 8)
  expect(s.left()).toEqual({ text: "1001", proven: false })
})

it("does not call a copy complete when its proof could not be written", async () => {
  const s = open()
  s.proofFails()
  s.types("1001")
  await wait(COPY_MS * 4)
  expect(s.left()).toEqual({ text: "1001", proven: undefined })
})

it("follows the same rule for the copy a save writes, and its next try keeps the first time", async () => {
  const s = open({ offline: true })
  s.types("1001")
  await wait(COPY_MS)
  const at = s.at()!
  await wait(10_000)
  expect(s.sent.length).toBeGreaterThan(0)
  expect(s.left()).toMatchObject({ text: "1001", proven: true })
  s.press()
  await wait(0)
  expect(s.left()).toEqual({ text: "1001", proven: false })
  expect(s.at()).toBeGreaterThanOrEqual(at)
})

it("says when the editor was asked, not when the write ended", async () => {
  const s = open()
  s.types("1001")
  s.writesHang()
  await wait(COPY_MS)
  const asked = Date.now()
  await wait(3000)
  s.writesGoOn()
  await wait(0)
  expect(s.at()).toBeLessThanOrEqual(asked)
  expect(s.left()?.text).toBe("1001")
})

it("never proves a copy of an editor that does not count typed input", async () => {
  const s = open({ counts: false, offline: true })
  s.types("Hello")
  await wait(5000)
  expect(s.left()).toEqual({ text: "Hello", proven: undefined })
})

it("knows that Word changed after its copy", async () => {
  const s = open({ counts: false, offline: true })
  s.types("Hello")
  await wait(5000)
  s.storageFull(true)
  s.types(" world")
  await wait(0)
  expect(s.left()).toEqual({ text: "Hello", proven: false })
})

it("proves the last copy of an editor that is being locked, once it said that all typing is in", async () => {
  const s = open({ offline: true })
  s.press(); s.handles("1001")
  const locked = s.controller.revokeWrite()
  await wait(0)
  s.settles()
  await wait(0)
  await locked
  await wait(COPY_MS)
  // The input settled while the copy waited for it: it holds everything, but only an undisturbed copy is proof.
  expect(s.left()).toEqual({ text: "1001", proven: undefined })
  const calm = open({ offline: true })
  calm.types("1001")
  await calm.controller.revokeWrite()
  await wait(0)
  expect(calm.left()).toEqual({ text: "1001", proven: true })
})

it("tells the copy made after input had stopped from an older one", async () => {
  const s = open({ offline: true })
  s.types("1001")
  await s.controller.revokeWrite()
  expect(dec(s.controller.frozenCopy()!.bytes)).toBe("1001")
  // While access is checked again nothing typed is kept: what is left is the copy from before.
  const held = open({ offline: true })
  held.types("1001")
  await wait(COPY_MS)
  held.controller.hold()
  held.types(",1002")
  expect(await held.controller.revokeWrite()).toBe(true)
  expect(held.left()?.text).toBe("1001")
  expect(held.controller.frozenCopy()).toBeUndefined()
})
