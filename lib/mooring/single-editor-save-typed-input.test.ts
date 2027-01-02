// @vitest-environment node
// A Sheet takes fast typing in little by little. Until all of it is in the workbook nothing is "Saved", and what is in
// already is copied to this browser without waiting for the rest.
import { webcrypto } from "node:crypto"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { NativeDraft } from "./native-draft"
import { COPY_MS, createSingleEditorSave, type NativeSaveRequest, type NativeSaveState } from "./single-editor-save"

const IDLE_MS = 10_000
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

/** The editor as it behaves: a save is answered once no input waits, a copy at once. */
function open({ counts = true } = {}) {
  let handled = "", revision = 0, waiting = false, full = false
  let row: NativeDraft | undefined, answer: (() => void) | undefined
  const saves: Array<() => void> = [], sent: NativeSaveRequest[] = [], states: NativeSaveState[] = [], rows: NativeDraft[] = [], kept: boolean[] = []
  let holdServer = false, copied = 0
  const file = () => ({ bytes: enc(handled), editorRevision: `doc:${revision}`, revision: `doc:${revision}`, format: "xlsx" as const, touched: [] })
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: "gridcraft", format: "xlsx", enginePin: "engine", baseVersion: "2", generation: "1", sessionId: "s", idleMs: IDLE_MS,
    loaded: { bytes: new Uint8Array(100) },
    journal: {
      async persist(draft) { if (full) throw Object.assign(new Error("full"), { name: "QuotaExceededError" }); row = draft; rows.push(draft) },
      async confirm(draft) { if (row?.editorRevision === draft.editorRevision && dec(row.bytes) === dec(draft.bytes) && row.incomplete === draft.incomplete) row = undefined },
      async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {},
    },
    engine: {
      snapshot: () => new Promise(resolve => { const give = () => resolve(file()); if (waiting) saves.push(give); else give() }),
      ...(counts ? { copies: () => true, copy: async () => { copied++; return { ...file(), complete: !waiting } } } : {}),
    },
    transport: {
      async save(request) {
        sent.push(request)
        if (holdServer) await new Promise<void>(resolve => { answer = resolve })
        const { bytes: _bytes, attemptId: _attempt, ...identity } = request
        return { ...identity, version: String(BigInt(request.baseVersion) + 1n), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: request.contentHash }
      },
    },
    onState(state) { states.push(state) }, onKept(value) { kept.push(value) },
  })
  return {
    controller, sent, states, rows,
    press() { waiting = true; controller.inputWaiting(true) },
    /** The editor puts `what` into the workbook; more still waits. */
    handles(what: string) { handled += what; revision++; controller.edited(`doc:${revision}`) },
    settles() { waiting = false; for (const give of saves.splice(0)) give(); controller.inputWaiting(false) },
    serverHolds() { holdServer = true }, serverAnswers() { holdServer = false; answer?.() }, storageFull(value: boolean) { full = value },
    copies: () => copied, row: () => row && { text: dec(row.bytes), incomplete: row.incomplete === true }, last: () => states.at(-1)!, kept: () => kept.at(-1),
  }
}

it("is unsaved from the first key, before the editor has done anything with it", async () => {
  const s = open()
  s.press()
  expect(s.last()).toMatchObject({ phase: "dirty", dirty: true })
  expect(s.controller.confirmedVersion()).toBeUndefined()
  s.settles()
  // An arrow in the open cell, a letter in a menu: nothing changed, and nothing is saved for it.
  expect(s.last()).toMatchObject({ phase: "idle", dirty: false })
  await wait(IDLE_MS * 2)
  expect(s.sent).toHaveLength(0)
  await s.controller.close()
})

it("copies what is handled while the rest waits, marks it incomplete, and replaces it by the whole", async () => {
  const s = open()
  s.press(); s.handles("1,")
  await wait(COPY_MS)
  expect(s.row()).toEqual({ text: "1,", incomplete: true })
  expect(s.kept()).not.toBe(true)
  for (const what of ["2,", "3,", "4,", "5,"]) { s.handles(what); await wait(100) }
  expect(s.row()!.text.startsWith("1,2,3,")).toBe(true)
  s.settles()
  await wait(COPY_MS)
  expect(s.row()).toEqual({ text: "1,2,3,4,5,", incomplete: false })
  expect(s.kept()).toBe(true)
  // Never back to less.
  const lengths = s.rows.map(row => row.bytes.length)
  expect(lengths).toEqual([...lengths].sort((a, b) => a - b))
  await s.controller.close()
})

it("a save that waits for typed input neither holds a copy up nor is replaced by one made meanwhile", async () => {
  const s = open()
  s.press(); s.handles("1,")
  const saving = s.controller.save()
  await wait(0)
  s.handles("2,")
  await wait(COPY_MS)
  expect(s.row()).toEqual({ text: "1,2,", incomplete: true })
  expect(s.sent).toHaveLength(0)
  s.handles("3,"); s.settles()
  await wait(0); await saving; await wait(0)
  expect(dec(s.sent[0].bytes)).toBe("1,2,3,")
  expect(s.rows.at(-1)!.incomplete).toBeUndefined()
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  expect(s.row(), "the saved work leaves no copy behind").toBeUndefined()
  await s.controller.close()
})

it("a late confirmation of an earlier save never says Saved over newer input, and keeps its copy", async () => {
  const s = open()
  s.serverHolds()
  s.press(); s.handles("A,"); s.settles()
  await wait(IDLE_MS)
  expect(s.sent).toHaveLength(1)
  s.press()
  s.serverAnswers()
  await wait(0)
  expect(s.states.filter(state => state.phase === "saved" || !state.dirty && state.phase !== "idle")).toEqual([])
  expect(s.last().dirty).toBe(true)
  s.handles("B,")
  await wait(COPY_MS)
  expect(s.row()).toEqual({ text: "A,B,", incomplete: true })
  s.settles()
  expect(s.last().dirty).toBe(true)
  await wait(IDLE_MS + COPY_MS)
  expect(dec(s.sent[1].bytes)).toBe("A,B,")
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  expect(s.row()).toBeUndefined()
  await s.controller.close()
})

it("leaving waits until the input is in and saved", async () => {
  const s = open()
  s.press(); s.handles("1,")
  let left = false
  const leaving = s.controller.flush().then(() => { left = true })
  await wait(1000)
  expect(left).toBe(false)
  s.handles("2,"); s.settles()
  await wait(0); await leaving
  expect(dec(s.sent.at(-1)!.bytes)).toBe("1,2,")
  await s.controller.close()
})

it("a page being hidden copies in the same turn, without a timer", async () => {
  const s = open()
  s.press(); s.handles("1,")
  await wait(0) // the opened file is hashed first
  await s.controller.captureNow()
  expect(s.row()).toEqual({ text: "1,", incomplete: true })
  await s.controller.close()
})

it("a full browser keeps the copy before and says that not everything is kept", async () => {
  const s = open()
  s.press(); s.handles("1,")
  await wait(COPY_MS)
  s.storageFull(true); s.handles("2,")
  const asked = s.copies()
  await wait(COPY_MS * 40)
  expect(s.copies() - asked, "a refusing browser is not asked over and over").toBe(1)
  expect(s.row()).toEqual({ text: "1,", incomplete: true })
  expect(s.kept()).not.toBe(true)
  s.storageFull(false); s.settles()
  await wait(IDLE_MS)
  await s.controller.close()
})

it("asks an editor that gives out no copies for a save, as before", async () => {
  const s = open({ counts: false })
  s.handles("1,")
  await wait(0) // the opened file is hashed first
  await s.controller.captureNow()
  expect(s.row()).toEqual({ text: "1,", incomplete: false })
  await s.controller.close()
})
