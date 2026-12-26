// @vitest-environment node
// The browser's storage refuses the draft. The work is then in the open page only, so the save goes to the
// server from memory. What the draft guarded must hold without it: a lost answer is asked about and never sent
// twice, another version is never overwritten, and an older copy never comes back over newer saved work.
import { webcrypto } from "node:crypto"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { NativeDraft } from "./native-draft"
import { createSingleEditorSave, LOCAL_CAPTURE_MS, NativeSaveError, STORAGE_RETRY_MS, type NativeSaveRequest, type NativeSaveState } from "./single-editor-save"

const IDLE_MS = 10_000
// A workbook file starts as a ZIP does.
const enc = (text: string) => new TextEncoder().encode("PK\u0003\u0004" + text), dec = (bytes: Uint8Array) => new TextDecoder().decode(bytes).slice(4)
const sha = async (text: string) => "sha256:" + Buffer.from(await webcrypto.subtle.digest("SHA-256", enc(text))).toString("hex")
const digest = webcrypto.subtle.digest.bind(webcrypto.subtle)
let hashing = 0
beforeEach(() => {
  hashing = 0
  vi.spyOn(webcrypto.subtle, "digest").mockImplementation((...args) => { hashing++; return digest(...args).finally(() => { hashing-- }) })
  vi.stubGlobal("crypto", webcrypto)
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] })
})
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals() })
/** Time passes, and what it started (hashing runs outside the fake clock) ends. */
async function wait(ms: number) {
  await vi.advanceTimersByTimeAsync(ms)
  for (let quiet = 0; quiet < 10; quiet = hashing ? 0 : quiet + 1) { await new Promise(resolve => setImmediate(resolve)); await vi.advanceTimersByTimeAsync(0) }
}

function open(realtime: boolean, { echo = false, askAfterMs = 500, writeDelay = 0, saveTakes = 0 } = {}) {
  let text = "A1", revision = 0, captures = 0, full = true, dead = false, shut = false, stuck: Promise<void> | undefined
  // The server: what it stored, and what becomes of its next answers.
  let version = 2n, stored = "A1", answer: "ok" | "lost" | "never" | "moved" | "overlap" = "ok"
  let nameAgain: (() => void) | undefined, echoTimer: ReturnType<typeof setTimeout> | undefined
  const attempts = new Map<string, unknown>(), retired = new Set<string>()
  let row: NativeDraft | undefined, tail: Promise<unknown> = Promise.resolve()
  // The journal is serial: a step waits for the one before, also for one that is stuck.
  const step = <T>(work: () => T | Promise<T>): Promise<T> => { const next = tail.then(work); tail = next.catch(() => {}); return next }
  const sent: NativeSaveRequest[] = [], asked: string[] = [], states: NativeSaveState[] = [], refused: Array<string | undefined> = []
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: "gridcraft", format: "xlsx", enginePin: "engine", baseVersion: "2", generation: "1", sessionId: "s",
    idleMs: IDLE_MS, reconcileBackoffMs: [askAfterMs], loaded: { bytes: new Uint8Array(100) },
    journal: {
      persist: draft => step(async () => { await stuck; if (writeDelay) await new Promise(resolve => setTimeout(resolve, writeDelay)); if (shut) throw new Error("journal closed"); if (full) throw Object.assign(new Error("refused"), { name: "QuotaExceededError" }); row = draft }),
      // As the real journal: only the row of exactly this capture goes.
      confirm: draft => step(() => { if (dead) throw new Error("storage gone"); if (row?.editorRevision === draft.editorRevision && dec(row.bytes) === dec(draft.bytes)) row = undefined }),
      archiveConflict: async () => { throw Object.assign(new Error("refused"), { name: "QuotaExceededError" }) },
      async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {},
    },
    engine: { async snapshot() {
      // GridCraft can name the exported revision again once the file was delivered.
      if (echo) {
        const at = `doc:${revision}`
        clearTimeout(echoTimer)
        nameAgain = () => { nameAgain = undefined; clearTimeout(echoTimer); controller.edited(at) }
        echoTimer = setTimeout(nameAgain, 5)
      }
      return { bytes: enc(text), editorRevision: `doc:${revision}`, revision: `doc:${revision}`, captureId: `c${++captures}`, format: "xlsx" } } },
    transport: {
      async save(request) {
        sent.push(request)
        if (saveTakes) await new Promise(resolve => setTimeout(resolve, saveTakes))
        if (retired.has(request.attemptId!)) throw new NativeSaveError("conflict")
        if (answer === "never") throw new TypeError("Failed to fetch")
        if (answer === "moved" || request.baseVersion !== String(version)) throw new NativeSaveError("conflict")
        const { bytes: _bytes, attemptId, ...identity } = request
        if (answer === "overlap") {
          // The agent wrote the same cell first: its value stays in the merged version.
          const merged = "A1,agent", hash = await sha(merged)
          version += 2n; stored = merged
          return { kind: "merged", submitted: { attempt_id: attemptId, base_version: request.baseVersion, editor_revision: request.editorRevision, content_hash: request.contentHash },
            receipt: { ...identity, baseVersion: String(version - 1n), version: String(version), issuedBy: "crewship", durability: "node", phase: "committed", contentHash: hash, candidateHash: hash },
            head_content_hash: hash, bytes: Buffer.from(enc(merged)).toString("base64"),
            overlap: [{ sheet: "Sheet1", a1: "A1" }], agent_ranges: [], head_ranges: [] }
        }
        version++; stored = dec(request.bytes)
        const receipt = { ...identity, version: String(version), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: request.contentHash }
        attempts.set(attemptId!, receipt)
        if (answer === "lost") throw new TypeError("Failed to fetch")
        return receipt
      },
      async reconcile(request) {
        asked.push(request.attemptId!)
        const receipt = attempts.get(request.attemptId!)
        if (receipt) return receipt
        retired.add(request.attemptId!)
        throw new NativeSaveError("absent")
      },
    },
    ...(realtime ? { async adoptMerged() { return { nativeState: `doc:${revision}`, dirty: false } } } : {}),
    onState(state) { states.push(state) }, onCopyRefused(value) { refused.push(value) },
  })
  return {
    controller, sent, asked, states,
    type(cell: string) { text += "," + cell; revision++; controller.edited(`doc:${revision}`) },
    closed() { shut = true },
    space(value: boolean) { full = !value }, storageGone() { dead = true; full = true }, storageStuck(until: Promise<void>) { stuck = until },
    answers(value: typeof answer) { answer = value },
    server: () => ({ version: String(version), text: stored }), left: () => row && dec(row.bytes), last: () => states.at(-1)!, refused: () => refused.at(-1),
  }
}

describe.each([["a Sheet beside a chat", true], ["a workbook edited alone", false]])("%s whose draft this browser refuses", (_name, realtime) => {
  it("is saved on the server at its usual time, and says there is no copy until then", async () => {
    const s = open(realtime)
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.refused()).toBe("full")
    expect(s.states.some(state => state.phase === "saved")).toBe(false)
    await wait(IDLE_MS - LOCAL_CAPTURE_MS)
    expect(s.server()).toEqual({ version: "3", text: "A1,A2" })
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.refused()).toBeUndefined()
    await wait(5 * 60_000)
    expect(s.sent, "nothing is sent again").toHaveLength(1)
    await s.controller.close()
  })

  it.each([["after", 0], ["before", 50]])("is saved at the same time when the editor names the revision again %s the refusal", async (_when, writeDelay) => {
    const s = open(realtime, { echo: true, writeDelay })
    s.type("A2")
    await wait(IDLE_MS)
    await wait(writeDelay)
    expect(s.server()).toEqual({ version: "3", text: "A1,A2" })
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await wait(5 * 60_000)
    expect(s.sent).toHaveLength(1)
    await s.controller.close()
  })

  it("asks about a lost answer with the same attempt, and never sends it twice", async () => {
    const s = open(realtime)
    s.answers("lost")
    s.type("A2")
    await wait(IDLE_MS)
    expect(s.last()).toMatchObject({ phase: "uncertain", dirty: true })
    expect(s.refused()).toBe("full")
    await wait(500)
    expect(s.asked).toEqual([s.sent[0].attemptId])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await wait(5 * 60_000)
    expect(s.sent).toHaveLength(1)
    expect(s.server()).toEqual({ version: "3", text: "A1,A2" })
    await s.controller.close()
  })

  it("a copy refused while the outcome is unknown is no newer work: Saved as soon as the server confirms", async () => {
    const s = open(realtime, { echo: true, askAfterMs: 2000 })
    s.answers("lost")
    s.type("A2")
    await wait(IDLE_MS)
    await wait(2100)
    expect(s.asked).toEqual([s.sent[0].attemptId])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.refused()).toBeUndefined()
    await wait(5 * 60_000)
    expect(s.sent).toHaveLength(1)
    await s.controller.close()
  })

  it.each(["the tab is hidden", "the network goes away"])("the same when %s meanwhile and the copy is tried again", async what => {
    const s = open(realtime, { askAfterMs: 2000 })
    s.answers("lost")
    s.type("A2")
    await wait(IDLE_MS)
    if (what === "the tab is hidden") await Promise.all([s.controller.captureLocal(), wait(100)])
    else { s.controller.setOffline(true); await wait(100); s.controller.setOffline(false) }
    await wait(2000)
    expect(s.asked).toEqual([s.sent[0].attemptId])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.sent).toHaveLength(1)
    await s.controller.close()
  })

  it("work typed while the outcome is unknown stays unsaved after it, and is saved next", async () => {
    const s = open(realtime, { echo: true, askAfterMs: 2000 })
    s.answers("lost")
    s.type("A2")
    await wait(IDLE_MS)
    s.answers("ok")
    s.type("A3")
    await wait(2100)
    expect(s.last()).toMatchObject({ dirty: true })
    await wait(IDLE_MS * 2)
    expect(s.server()).toEqual({ version: "4", text: "A1,A2,A3" })
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("a save that never arrived goes again only after the server said so, as a new attempt with the newest work", async () => {
    const s = open(realtime)
    s.answers("never")
    s.type("A2")
    await wait(IDLE_MS)
    s.type("A3")
    expect(s.sent, "nothing is sent while the outcome is unknown").toHaveLength(1)
    s.answers("ok")
    await wait(500)
    expect(s.asked).toEqual([s.sent[0].attemptId])
    await wait(IDLE_MS + 100)
    expect(s.sent.map(request => dec(request.bytes))).toEqual(["A1,A2", "A1,A2,A3"])
    expect(s.sent[1].attemptId).not.toBe(s.sent[0].attemptId)
    expect(s.server()).toEqual({ version: "3", text: "A1,A2,A3" })
    await s.controller.close()
  })

  it("never goes over another version: refused, unsaved, and the copy is made once there is space", async () => {
    const s = open(realtime)
    s.answers("moved")
    s.type("A2")
    await wait(IDLE_MS)
    expect(s.last()).toMatchObject({ phase: "draft", dirty: true, reason: "conflict" })
    expect(s.refused()).toBe("full")
    expect(s.server()).toEqual({ version: "2", text: "A1" })
    s.space(true)
    await wait(STORAGE_RETRY_MS[0])
    expect(s.left()).toBe("A1,A2")
    expect(s.refused()).toBeUndefined()
    expect(s.last()).toMatchObject({ phase: "draft", dirty: true, reason: "conflict" })
    expect(s.sent).toHaveLength(1)
    await s.controller.close()
  })

  it("an older copy goes once the newer work is saved, and stays until then", async () => {
    const s = open(realtime)
    s.space(true)
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS)
    s.space(false)
    s.answers("lost")
    s.type("A3")
    await wait(IDLE_MS)
    expect(s.last()).toMatchObject({ phase: "uncertain" })
    expect(s.left(), "the best there is while nobody knows").toBe("A1,A2")
    await wait(500)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.left(), "it would be offered over newer work").toBeUndefined()
    await s.controller.close()
  })

  it.each([["before", 0], ["only after", 6000]])("a copy of the same work made while the outcome is unknown goes with the save, written %s the server confirms it", async (_when, writeDelay) => {
    const s = open(realtime, { askAfterMs: 5000, writeDelay })
    s.answers("lost")
    s.type("A2")
    await wait(IDLE_MS + writeDelay)
    expect(s.last()).toMatchObject({ phase: "uncertain", dirty: true })
    s.space(true)
    // The tab is hidden.
    void s.controller.captureLocal()
    await wait(0)
    if (!writeDelay) expect(s.left()).toBe("A1,A2")
    s.answers("ok")
    // Second by second: hashing is outside the fake clock, and one long step would leave it behind.
    for (let passed = 0; passed < 5000 + 2 * writeDelay + IDLE_MS; passed += 1000) await wait(1000)
    expect(s.server(), "saved once").toEqual({ version: "3", text: "A1,A2" })
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.left(), "it would be offered over the next person's version").toBeUndefined()
    await s.controller.close()
  })

  it("a copy of newer work made while the outcome is unknown stays when the server confirms the older", async () => {
    const s = open(realtime, { askAfterMs: 5000 })
    s.answers("lost")
    s.type("A2")
    await wait(IDLE_MS)
    s.space(true)
    s.type("A3")
    await s.controller.captureLocal()
    expect(s.left()).toBe("A1,A2,A3")
    s.answers("ok")
    await wait(5000)
    expect(s.server().text).toBe("A1,A2")
    expect(s.last()).toMatchObject({ dirty: true })
    expect(s.left(), "the only other place the new cell is in").toBe("A1,A2,A3")
    await wait(IDLE_MS)
    expect(s.server()).toEqual({ version: "4", text: "A1,A2,A3" })
    expect(s.left()).toBeUndefined()
    await s.controller.close()
  })

  it("a storage that never answers may still write the row: nothing is sent until it does, and no copy stays", async () => {
    const s = open(realtime)
    let answer!: () => void
    s.space(true); s.storageStuck(new Promise(resolve => { answer = resolve }))
    s.type("A2")
    await wait(IDLE_MS + 20_000)
    expect(s.sent).toHaveLength(0)
    expect(s.refused()).toBe("failed")
    answer(); s.storageStuck(Promise.resolve())
    await wait(2 * 60_000)
    expect(s.server().text).toBe("A1,A2")
    expect(s.left()).toBeUndefined()
    await s.controller.close()
  })

  it("a journal closed under the editor, as at sign-out, sends nothing", async () => {
    const s = open(realtime)
    s.closed()
    s.type("A2")
    await wait(5 * 60_000)
    expect(s.sent).toHaveLength(0)
    expect(s.states.some(state => state.phase === "saved")).toBe(false)
    await s.controller.close()
  })

  it("copies again by itself once there is space", async () => {
    const s = open(realtime)
    s.type("A2")
    await wait(IDLE_MS)
    s.space(true)
    s.type("A3")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()).toBe("A1,A2,A3")
    expect(s.refused()).toBeUndefined()
    await wait(IDLE_MS)
    expect(s.server().text).toBe("A1,A2,A3")
    expect(s.left()).toBeUndefined()
    await s.controller.close()
  })

  it("goes on saving when not even the old copy can be removed", async () => {
    const s = open(realtime)
    s.space(true)
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS)
    s.storageGone()
    s.type("A3")
    await wait(IDLE_MS * 2)
    expect(s.server().text).toBe("A1,A2,A3")
    s.type("A4")
    await wait(IDLE_MS * 2)
    expect(s.server().text).toBe("A1,A2,A3,A4")
    await s.controller.close()
  })

  it("a flush before a hand-over sends nothing without a copy, and works once there is space", async () => {
    const s = open(realtime)
    s.type("A2")
    const flushed = s.controller.flush().then(() => "done", () => "refused")
    await wait(100)
    expect(await flushed).toBe("refused")
    expect(s.sent).toHaveLength(0)
    s.space(true)
    const again = s.controller.flush().then(() => "done", () => "refused")
    await wait(100)
    expect(await again).toBe("done")
    expect(s.server().text).toBe("A1,A2")
    expect(await Promise.race([s.controller.revokeWrite(), wait(100).then(() => "no answer")])).toBe(true)
    await s.controller.close()
  })

  it("the same when a save without a copy is already on its way", async () => {
    const s = open(realtime, { saveTakes: 1000 })
    s.type("A2")
    await wait(IDLE_MS)
    expect(s.sent).toHaveLength(1)
    const flushed = s.controller.flush().then(() => "done", () => "refused")
    await wait(3000)
    expect(await flushed, "the final capture still has no copy").toBe("refused")
    expect(s.server().text, "the save itself goes on").toBe("A1,A2")
    await s.controller.close()
  })

  it("does not hand editing over: that still needs the draft in this browser", async () => {
    const s = open(realtime)
    s.type("A2")
    await wait(0)
    const handed = s.controller.revokeWrite()
    await wait(100)
    expect(await handed).toBe(false)
    expect(s.sent).toHaveLength(0)
    await s.controller.close()
  })
})

it("the agent wrote the same cell: never Saved, as the person's value could not be put aside", async () => {
  const s = open(true)
  s.answers("overlap")
  s.type("mine")
  await wait(IDLE_MS)
  expect(s.sent).toHaveLength(1)
  expect(s.last()).toMatchObject({ phase: "draft", dirty: true, reason: "merge_adoption" })
  expect(s.controller.mergeBlocked()).toBe(true)
  expect(s.states.some(state => state.phase === "saved")).toBe(false)
  await wait(5 * 60_000)
  expect(s.sent, "nothing more is sent over the agent's version").toHaveLength(1)
  s.space(true)
  await wait(STORAGE_RETRY_MS[2])
  expect(s.left()).toBe("A1,mine")
  await s.controller.close()
})
