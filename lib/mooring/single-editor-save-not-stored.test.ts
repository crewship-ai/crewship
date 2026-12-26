// @vitest-environment node
// A Sheet beside a chat: a save is refused (503), the server then says it never happened (410), and the
// person writes another cell. The next automatic save is ten seconds away; closing the window before it
// lost that cell, as it was neither on the server nor in this browser.
import { createHash, webcrypto } from "node:crypto"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { NativeDraft } from "./native-draft"
import { createSingleEditorSave, LOCAL_CAPTURE_MS, NativeSaveError, type NativeSaveRequest, type NativeSaveState } from "./single-editor-save"

const IDLE_MS = 10_000
// A workbook file starts as a ZIP does.
const enc = (text: string) => new TextEncoder().encode("PK\u0003\u0004" + text), dec = (bytes: Uint8Array) => new TextDecoder().decode(bytes).slice(4)
const sha = async (text: string) => "sha256:" + createHash("sha256").update(enc(text)).digest("hex")
// WebCrypto's digest finishes on Node's thread pool, outside the fake clock, so a slow runner could check
// before a capture was hashed. The same SHA-256, answered in a microtask, keeps every step on the fake
// clock (as in single-editor-save-deadline.test.ts).
const digest = async (_algorithm: string, data: Uint8Array) => { const hash = createHash("sha256").update(data).digest(); return hash.buffer.slice(hash.byteOffset, hash.byteOffset + hash.byteLength) }
const testCrypto = () => ({ getRandomValues: webcrypto.getRandomValues.bind(webcrypto), randomUUID: webcrypto.randomUUID.bind(webcrypto), subtle: { digest } })

beforeEach(() => { vi.stubGlobal("crypto", testCrypto()); vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] }) })
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })
/** Time passes, and what it started ends. */
async function wait(ms: number) {
  await vi.advanceTimersByTimeAsync(ms)
  for (let i = 0; i < 20; i++) { await new Promise(resolve => setImmediate(resolve)); await vi.advanceTimersByTimeAsync(1) }
}

function sheet(realtime = true) {
  let text = "A1", revision = 0, captures = 0
  let answer: "503" | "ok" | "quota" | "merged" = "ok", full = false
  // What a new window would find: the one row of this editor, as the journal keeps it.
  let row: NativeDraft | undefined
  // Runs while a save is on its way.
  let during: (() => void) | undefined
  const sent: NativeSaveRequest[] = [], states: NativeSaveState[] = [], kept: boolean[] = [], retired: string[] = []
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: "gridcraft", format: "xlsx", enginePin: "engine", baseVersion: "2", generation: "1", sessionId: "s",
    idleMs: IDLE_MS, reconcileBackoffMs: [500],
    journal: {
      async persist(draft) { if (full) throw new Error("QuotaExceededError"); row = draft },
      // As the real journal: only the row of exactly this capture goes.
      async confirm(draft) { retired.push(dec(draft.bytes)); if (row?.editorRevision === draft.editorRevision) row = undefined },
      async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {},
    },
    engine: { async snapshot() { captures++; return { bytes: enc(text), editorRevision: `doc:${revision}`, revision: `doc:${revision}`, captureId: `c${captures}`, format: "xlsx" } } },
    transport: {
      async save(request) {
        sent.push(request)
        if (answer === "503") throw new Error("HTTP 503")
        if (answer === "quota") throw new NativeSaveError("quota")
        const { bytes: _bytes, attemptId, ...identity } = request
        if (answer === "merged") {
          // The agent stored version 3 meanwhile: the server puts both together as version 4.
          during?.()
          const bytes = enc(dec(request.bytes) + "+agent"), hash = await sha(dec(bytes))
          return { kind: "merged", submitted: { attempt_id: attemptId, base_version: request.baseVersion, editor_revision: request.editorRevision, content_hash: request.contentHash },
            receipt: { ...identity, baseVersion: "3", version: "4", issuedBy: "crewship", durability: "node", phase: "committed", contentHash: hash, candidateHash: hash },
            head_content_hash: hash, bytes: Buffer.from(bytes).toString("base64"), overlap: [], agent_ranges: [], head_ranges: [] }
        }
        return { ...identity, version: String(BigInt(request.baseVersion) + 1n), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: request.contentHash }
      },
      async reconcile() { throw new NativeSaveError("absent") },
    },
    ...(realtime ? { async adoptMerged(save: { bytes: Uint8Array }) { const typed = text !== dec(save.bytes).replace("+agent", ""); text += "+agent"; return { nativeState: `doc:${revision}`, dirty: typed } } } : {}),
    onState(state) { states.push(state) }, onKept(value) { kept.push(value) },
  })
  return {
    controller, sent, states, retired,
    type(cell: string) { text += "," + cell; revision++; controller.edited(`doc:${revision}`) },
    answers(value: typeof answer) { answer = value }, whileSaving(value: () => void) { during = value }, storageFull(value: boolean) { full = value },
    /** The window closes here: only what the journal holds is left. */
    left: () => row && { text: dec(row.bytes), base: row.baseVersion },
    last: () => states.at(-1)!, kept: () => kept.at(-1), captures: () => captures,
  }
}
/** A2 is refused; A3 is written while its outcome is unknown, just before the server says "not stored". */
async function refused(s: ReturnType<typeof sheet>) {
  s.answers("503")
  s.type("A2")
  await wait(IDLE_MS)
  expect(s.last()).toMatchObject({ phase: "uncertain" })
  s.type("A3")
  await wait(500)
  expect(s.last()).toMatchObject({ phase: "dirty", reason: "not_committed" })
}

describe("a Sheet beside a chat: the agent saved while the server refused the person", () => {
  it("both are put together, and the copy goes only then", async () => {
    const s = sheet()
    await refused(s)
    s.type("A4")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()).toEqual({ text: "A1,A2,A3,A4", base: "2" })
    s.answers("merged")
    await wait(IDLE_MS)
    // Sent from the version it was made on, so the server keeps the agent's change.
    expect(s.sent.at(-1)).toMatchObject({ baseVersion: "2" })
    expect(s.controller.currentBase()).toBe("4")
    expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
    expect(s.left()).toBeUndefined()
    await s.controller.close()
  })

  it("a cell written while they were put together is copied on the new version", async () => {
    const s = sheet()
    await refused(s)
    s.answers("merged")
    s.whileSaving(() => s.type("A4"))
    await wait(IDLE_MS + 10)
    expect(s.controller.currentBase()).toBe("4")
    expect(s.last()).toMatchObject({ dirty: true })
    s.answers("503")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()).toEqual({ text: "A1,A2,A3,A4+agent", base: "4" })
    await s.controller.close()
  })
})

describe.each([["a Sheet beside a chat", true], ["a workbook edited alone", false]])("%s, after a save that never happened", (_name, realtime) => {
  it("keeps a cell written before that answer at once, and one written after it a second later", async () => {
    const s = sheet(realtime)
    await refused(s)
    expect(s.left()).toEqual({ text: "A1,A2,A3", base: "2" })
    s.type("A4")
    expect(s.kept()).toBe(false)
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()).toEqual({ text: "A1,A2,A3,A4", base: "2" })
    expect(s.kept()).toBe(true)
    expect(s.sent, "a copy sends nothing").toHaveLength(1)
    await s.controller.close()
  })

  it("goes on while the server keeps refusing, and does not put off the next try", async () => {
    const s = sheet(realtime)
    await refused(s)
    await wait(IDLE_MS + 100)
    expect(s.sent).toHaveLength(2)
    await wait(600)
    s.type("A4")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()?.text).toBe("A1,A2,A3,A4")
    await s.controller.close()
  })

  it("removes the copy only once a save with the last change is confirmed, then copies no more", async () => {
    const s = sheet(realtime)
    await refused(s)
    s.answers("ok")
    s.type("A4")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()?.text).toBe("A1,A2,A3,A4")
    await wait(IDLE_MS)
    expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
    expect(s.left()).toBeUndefined()
    expect(s.retired).toEqual(["A1,A2,A3,A4"])
    // Healthy again: an edit waits for its own save, as before.
    const before = s.captures()
    s.type("A5")
    await wait(LOCAL_CAPTURE_MS * 2)
    expect(s.captures()).toBe(before)
    await s.controller.close()
  })

  it("is not lifted by the agent's version: the work moves on top of it and stays protected", async () => {
    const s = sheet(realtime)
    await refused(s)
    expect(s.left()).toEqual({ text: "A1,A2,A3", base: "2" })
    // The agent saved version 3 and its change is now in the editor too. The server still refuses.
    s.type("agent")
    expect(s.controller.rebaseBase("3", await sha("A1,agent"))).toBe(true)
    await wait(0)
    await wait(500)
    s.type("A4")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()).toEqual({ text: "A1,A2,A3,agent,A4", base: "3" })
    s.answers("ok")
    await wait(IDLE_MS)
    // Saved as a new version on the agent's, never over it from the old base.
    expect(s.sent.at(-1)).toMatchObject({ baseVersion: "3" })
    expect(dec(s.sent.at(-1)!.bytes)).toBe("A1,A2,A3,agent,A4")
    expect(s.left()).toBeUndefined()
    await s.controller.close()
  })

  it("an agent's version this editor has not taken leaves the copy on the version it was made on", async () => {
    const s = sheet(realtime)
    await refused(s)
    // Nothing here knows of version 3. A copy that claimed it would later go over the agent's change.
    expect(s.controller.adoptVersion("3", await sha("A1,agent"))).toBe(false)
    s.type("A4")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()).toEqual({ text: "A1,A2,A3,A4", base: "2" })
    await s.controller.close()
  })

  it("a full browser storage never counts as kept", async () => {
    const s = sheet(realtime)
    s.answers("503")
    s.type("A2")
    await wait(IDLE_MS)
    s.storageFull(true)
    s.type("A3")
    await wait(500)
    expect(s.last()).toMatchObject({ phase: "draft", reason: "storage", dirty: true })
    expect(s.kept()).toBe(false)
    expect(s.left()?.text, "the older copy stays, and is not called complete").toBe("A1,A2")
    s.storageFull(false)
    s.type("A4")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()?.text).toBe("A1,A2,A3,A4")
    expect(s.kept()).toBe(true)
    await s.controller.close()
  })

  it("a full version history on the server stays said while the copy is made", async () => {
    const s = sheet(realtime)
    await refused(s)
    s.answers("quota")
    await wait(IDLE_MS + 100)
    expect(s.last()).toMatchObject({ phase: "draft", reason: "quota", dirty: true })
    expect(s.left()?.text).toBe("A1,A2,A3")
    await wait(LOCAL_CAPTURE_MS * 2)
    expect(s.last()).toMatchObject({ phase: "draft", reason: "quota", dirty: true })
    await s.controller.close()
  })
})
