// @vitest-environment node
// The server said it did not store a save, for a reason that passes by itself. Saving used to stop there until the
// person pressed Try again: typing sent nothing either. It goes on by itself now, one try at a time.
import { createHash, webcrypto } from "node:crypto"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { NativeDraft } from "./native-draft"
import { createSingleEditorSave, NativeSaveError, type NativeSaveFailure, type NativeSaveRequest, type NativeSaveState } from "./single-editor-save"

// The same SHA-256, answered in a microtask, keeps every step on the fake clock (as in single-editor-save-progress.test.ts).
const digest = async (_algorithm: string, data: Uint8Array) => { const hash = createHash("sha256").update(data).digest(); return hash.buffer.slice(hash.byteOffset, hash.byteOffset + hash.byteLength) }
beforeEach(() => {
  vi.stubGlobal("crypto", { getRandomValues: webcrypto.getRandomValues.bind(webcrypto), randomUUID: webcrypto.randomUUID.bind(webcrypto), subtle: { digest } })
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] })
})
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })

const MINUTE = 60_000
/** Tries leave up to this much later than planned, so many windows do not ask a server at once. */
const SPREAD_MS = 2_000

type Answer = "ok" | "silent" | "stored, answer lost" | NativeSaveFailure

/** One Word document and a server with a version of its own: it stores a save only on the version it holds. */
function word(answer: Answer = "ok", size = 64, tickets = false) {
  let text = 1, exports = 0, version = 1, drawn = true
  const sent: { at: number; request: NativeSaveRequest }[] = [], stored: NativeSaveRequest[] = [], asked: string[] = [], acknowledged: unknown[] = [], states: NativeSaveState[] = []
  let finish: (() => void) | undefined, answers: boolean | "late" = true, exporting: Promise<void> | undefined
  let now = answer, underWay = 0, most = 0, row: NativeDraft | undefined
  const started = Date.now()
  const receipt = (r: NativeSaveRequest) => ({ ...r, bytes: undefined, attemptId: undefined, version: String(BigInt(r.baseVersion) + 1n), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: r.contentHash })
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: "wordcraft", enginePin: "engine", generation: "1", sessionId: "tab", baseVersion: "1",
    journal: { async persist(draft) { row = draft }, async confirm(draft) { if (row?.editorRevision === draft.editorRevision) row = undefined }, async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {} },
    engine: { async snapshot() { exports++; if (exporting) await exporting; return { bytes: new Uint8Array(size).fill(text), editorRevision: `doc:${text}:0`, nativeState: `doc:${text}`, ...(tickets ? { captureId: `c${exports}` } : {}) } }, async validate() {} },
    transport: {
      async save(request, signal) {
        sent.push({ at: Date.now() - started, request }); most = Math.max(most, ++underWay)
        try {
          if (now === "silent" || now === "stored, answer lost") {
            if (now !== "silent") { version++; stored.push(request) }
            return await new Promise((resolve, reject) => { finish = () => { version++; stored.push(request); resolve(receipt(request)) }; signal.addEventListener("abort", () => reject(new Error("aborted")), { once: true }) })
          }
          if (now !== "ok") throw new NativeSaveError(now)
          if (request.baseVersion !== String(version)) throw new NativeSaveError("conflict")
          version++; stored.push(request); return receipt(request)
        } finally { underWay-- }
      },
      async reconcile(request) {
        asked.push(request.attemptId!)
        if (!answers) throw new Error("HTTP 502")
        if (answers === "late") await new Promise(resolve => setTimeout(resolve, 9000))
        const found = stored.find(r => r.attemptId === request.attemptId)
        if (!found) throw new NativeSaveError("absent")
        return receipt(found)
      },
    },
    drawn: () => drawn,
    onReceipt(_receipt: unknown, captureId?: string) { acknowledged.push(captureId) },
    onState(state) { states.push(state) },
  })
  return {
    controller, sent, stored, asked, acknowledged, states, last: () => states.at(-1)!, exports: () => exports, most: () => most, draft: () => row,
    type() { text++; controller.edited(`doc:${text}:0`) },
    server(value: Answer) { now = value }, questions(value: boolean | "late") { answers = value },
    /** The next exports take until the returned function is called. */
    slowExport() { let done!: () => void; exporting = new Promise(resolve => { done = resolve }); return () => { exporting = undefined; done() } },
    /** The save on its way is stored after all, and the server says so. */
    answer() { finish?.() }, someoneElseSaves() { version++ }, hidden(value: boolean) { drawn = !value },
  }
}
type Word = ReturnType<typeof word>
const wait = (ms: number) => vi.advanceTimersByTimeAsync(ms)

/** Two saves in a row ran out of time and the server retired both: saving stopped. */
async function timedOutTwice(s: Word) {
  s.server("silent"); s.type()
  for (let i = 0; i < 200 && s.last()?.reason !== "server_timeout"; i++) await wait(1000)
  expect(s.last()).toMatchObject({ phase: "draft", dirty: true, reason: "server_timeout" })
  expect(s.sent).toHaveLength(2)
}
/** The try that is due next runs out of time as well. */
async function timedOutAgain(s: Word) {
  s.server("silent")
  await wait(5000 + SPREAD_MS + 61_000)
  expect(s.last()).toMatchObject({ standing: "server_timeout" })
}
async function refusedFor(s: Word, reason: NativeSaveFailure) {
  s.server(reason); s.type(); await wait(1000)
  expect(s.sent).toHaveLength(1)
}

describe("a save the server said it did not store", () => {
  it("is tried again after two timeouts, without a press or a key", async () => {
    const s = word()
    await timedOutTwice(s)
    s.server("ok")
    await wait(5000 + SPREAD_MS)
    expect(s.sent).toHaveLength(3)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.stored).toHaveLength(1)
    expect(s.draft()).toBeUndefined()
    // Saved: nothing more is due.
    await wait(10 * MINUTE)
    expect(s.sent).toHaveLength(3)
    await s.controller.close()
  })

  it("waits longer each time, measured from the end of the try before", async () => {
    const s = word()
    await refusedFor(s, "busy")
    await wait(5 * MINUTE)
    const gaps = s.sent.slice(1).map((x, i) => x.at - s.sent[i].at)
    for (const [i, due] of [5000, 15_000, 30_000, 60_000, 60_000].entries()) {
      expect(gaps[i]).toBeGreaterThanOrEqual(due)
      expect(gaps[i]).toBeLessThanOrEqual(due + SPREAD_MS + 500)
    }
    await s.controller.close()
  })

  it("starts from the short wait again once a save succeeded", async () => {
    const s = word()
    await refusedFor(s, "busy")
    await wait(30_000)
    s.server("ok")
    await wait(MINUTE)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    const before = s.sent.length
    s.server("busy"); s.type(); await wait(1000)
    expect(s.sent).toHaveLength(before + 1)
    await wait(5000 + SPREAD_MS)
    expect(s.sent).toHaveLength(before + 2)
    await s.controller.close()
  })

  it("waits a minute at once when the server has no room, and for a large document", async () => {
    const full = word(), large = word("ok", (8 << 20) + 1)
    await refusedFor(full, "storage_headroom")
    large.server("busy"); large.type(); await wait(5000)
    expect(large.sent).toHaveLength(1)
    await wait(50_000)
    expect([full.sent.length, large.sent.length]).toEqual([1, 1])
    full.server("ok"); large.server("ok")
    await wait(20_000)
    expect([full.last().phase, large.last().phase]).toEqual(["saved", "saved"])
    await full.controller.close(); await large.controller.close()
  })

  it.each(["conflict", "moved", "quota", "too_large", "unsupported", "fidelity_loss", "too_many_ranges", "write_revoked"] as const)("is never tried again by itself after %s", async reason => {
    const s = word()
    await refusedFor(s, reason)
    s.server("ok"); s.controller.trySoon()
    await wait(10 * MINUTE)
    expect(s.sent).toHaveLength(1)
    expect(s.states.some(state => state.standing || state.retrying)).toBe(false)
    await s.controller.close()
  })

  it("never overwrites a newer version somebody else stored meanwhile, and stops there", async () => {
    const s = word()
    await refusedFor(s, "busy")
    s.someoneElseSaves(); s.server("ok")
    await wait(10 * MINUTE)
    expect(s.sent).toHaveLength(2)
    expect(s.stored).toHaveLength(0)
    expect(s.last()).toMatchObject({ phase: "draft", dirty: true, reason: "conflict" })
    expect(s.last().standing).toBeUndefined()
    expect(s.draft()).toBeDefined()
    await s.controller.close()
  })

  it("asks about a try whose answer was lost, and stores the work once", async () => {
    const s = word()
    await timedOutTwice(s)
    s.server("stored, answer lost")
    await wait(5000 + SPREAD_MS)
    expect(s.sent).toHaveLength(3)
    await wait(3 * MINUTE)
    expect(s.asked.at(-1)).toBe(s.sent[2].request.attemptId)
    expect(s.sent).toHaveLength(3)
    expect(s.stored).toHaveLength(1)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(new Set(s.sent.map(x => x.request.attemptId)).size).toBe(3)
    await s.controller.close()
  })

  it("makes one try of the network, the window and a press coming back together", async () => {
    const s = word()
    await timedOutTwice(s)
    s.server("silent")
    s.controller.trySoon(); s.controller.trySoon()
    const pressed = s.controller.save().catch(() => {})
    s.controller.trySoon()
    await wait(10_000)
    expect(s.sent).toHaveLength(3)
    expect(s.most()).toBe(1)
    await s.controller.close(); await pressed
  })

  it("goes soon when the server is back, not at the next wait, and not in a storm", async () => {
    const s = word()
    await refusedFor(s, "busy")
    await wait(25_000)
    // Two tries later the next one is 30 s away.
    expect(s.sent).toHaveLength(3)
    const last = s.sent[2].at
    for (let i = 0; i < 40; i++) { s.controller.trySoon(); await wait(100) }
    await wait(10_000)
    expect(s.sent[3].at - last).toBeLessThan(30_000)
    // However often it is told so, 5 s lie between two tries.
    for (let i = 0; i < 300; i++) { s.controller.trySoon(); await wait(100) }
    for (const [i, x] of s.sent.slice(1).entries()) expect(x.at - s.sent[i].at).toBeGreaterThanOrEqual(5000)
    await s.controller.close()
  })

  it.each([["storage_headroom", 64], ["busy", (8 << 20) + 1]] as const)("keeps its minute after %s of %i bytes, whatever comes back; only a press goes at once", async (reason, size) => {
    const s = word("ok", size)
    s.server(reason); s.type(); await wait(5000)
    expect(s.sent).toHaveLength(1)
    for (let i = 0; i < 100; i++) { s.controller.trySoon(); await wait(500) }
    expect(s.sent).toHaveLength(1)
    s.server("ok")
    await s.controller.save()
    expect(s.sent).toHaveLength(2)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("only a silent server is asked again because something else answers", async () => {
    const s = word()
    await refusedFor(s, "busy")
    expect(s.controller.waitsForServer()).toBe(false)
    await timedOutAgain(s)
    expect(s.controller.waitsForServer()).toBe(true)
    await s.controller.close()
  })

  it("does not call newer typing saved, nor drop its draft, when the older work arrives", async () => {
    const s = word()
    await refusedFor(s, "busy")
    s.server("silent"); await wait(5000 + SPREAD_MS)
    expect(s.sent).toHaveLength(2)
    s.type(); await wait(1200)
    s.answer()
    await wait(0)
    expect(s.stored).toHaveLength(1)
    expect(s.states.some(state => state.phase === "saved")).toBe(false)
    expect(s.draft()).toMatchObject({ editorRevision: "doc:3:0" })
    s.server("ok"); await wait(2000)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.stored.at(-1)!.editorRevision).toBe("doc:3:0")
    await s.controller.close()
  })

  it("says that the outcome is not known while the question about a try gets no answer", async () => {
    const s = word()
    await timedOutTwice(s)
    s.server("stored, answer lost"); s.questions(false)
    await wait(5000 + SPREAD_MS + 61_000)
    expect(s.sent).toHaveLength(3)
    expect(s.last()).toMatchObject({ phase: "uncertain", dirty: true })
    expect(s.last().standing).toBeUndefined()
    await wait(5 * MINUTE)
    expect(s.sent).toHaveLength(3)
    s.questions(true); await wait(MINUTE)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.stored).toHaveLength(1)
    await s.controller.close()
  })

  it("sends nothing while the browser is offline, and goes on once it is back", async () => {
    const s = word()
    await refusedFor(s, "busy")
    s.controller.setOffline(true); s.server("ok")
    expect(s.last()).toMatchObject({ standing: "busy" }); expect(s.last().retrying).toBeUndefined()
    await wait(10 * MINUTE)
    expect(s.sent).toHaveLength(1)
    s.controller.setOffline(false)
    await wait(5000 + SPREAD_MS)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("does not go out when the network is lost during its export, and goes once after that", async () => {
    const s = word("ok", 64, true)
    await refusedFor(s, "busy")
    const exported = s.slowExport()
    await wait(5000 + SPREAD_MS)
    expect(s.exports()).toBe(2)
    s.controller.setOffline(true); s.server("ok")
    exported(); await wait(10 * MINUTE)
    expect(s.sent).toHaveLength(1)
    expect(s.last()).toMatchObject({ phase: "draft", dirty: true, reason: "busy", standing: "busy" })
    expect(s.last().retrying).toBeUndefined()
    expect(s.draft()).toBeDefined()
    s.controller.setOffline(false)
    await wait(5000 + SPREAD_MS)
    expect(s.sent).toHaveLength(2)
    expect(s.stored).toHaveLength(1)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await wait(5 * MINUTE)
    expect(s.sent).toHaveLength(2)
    await s.controller.close()
  })

  it.each([{ questions: "late", how: "gets its answer late" }, { questions: false, how: "gets no answer" }] as const)("sends nothing while the question about a lost answer $how, whatever comes back meanwhile", async ({ questions }) => {
    const s = word()
    await timedOutTwice(s)
    // The same bytes go again: nothing was typed. The server stores them and its answer is lost.
    s.server("stored, answer lost"); s.questions(questions)
    await wait(5000 + SPREAD_MS + 58_000)
    expect(s.sent).toHaveLength(3)
    for (let i = 0; i < 40; i++) {
      // Once the network, all the time the window.
      if (i === 4) { s.controller.setOffline(true); s.controller.setOffline(false) }
      s.controller.trySoon(); await wait(500)
    }
    expect(s.sent).toHaveLength(3)
    s.questions(true); s.server("ok"); await wait(2 * MINUTE)
    expect(s.sent).toHaveLength(3)
    expect(s.stored).toHaveLength(1)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it.each([["", 64], [" of a large document", 9 << 20]] as const)("presses during its export do not send it once the network is gone (document%s), and one save follows when it is back", async (_what, size) => {
    const s = word("ok", size, true)
    s.server("busy"); s.type(); await wait(5000)
    expect(s.sent).toHaveLength(1)
    const exported = s.slowExport()
    await wait(size > 64 ? MINUTE + SPREAD_MS : 5000 + SPREAD_MS)
    expect(s.exports()).toBe(2)
    const pressed = [s.controller.save(), s.controller.save()]
    s.controller.setOffline(true); s.server("ok")
    exported(); await wait(10 * MINUTE); await Promise.all(pressed)
    expect(s.sent).toHaveLength(1)
    expect(s.last()).toMatchObject({ phase: "draft", dirty: true, reason: "busy", standing: "busy" })
    expect(s.draft()).toBeDefined()
    // Pressed while there is no network at all: the same.
    void s.controller.save().catch(() => {}); await wait(MINUTE)
    expect(s.sent).toHaveLength(1)
    expect(s.last()).toMatchObject({ phase: "draft", reason: "busy", standing: "busy" })
    s.controller.setOffline(false); await wait(2 * MINUTE)
    expect(s.sent).toHaveLength(2)
    expect(s.stored).toHaveLength(1)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("three presses during a try are one save after it", async () => {
    const s = word()
    await refusedFor(s, "busy")
    s.server("silent"); await wait(5000 + SPREAD_MS)
    expect(s.sent).toHaveLength(2)
    // Two presses, one save after them: the one of what was typed since.
    s.type()
    const pressed = [s.controller.save(), s.controller.save(), s.controller.save()]
    s.server("ok"); s.answer(); await wait(2000); await Promise.all(pressed)
    expect(s.sent).toHaveLength(3)
    expect(s.stored).toHaveLength(2)
    await s.controller.close()
  })

  it("the network lost while the save after a stored try is exported loses nothing: that save goes, fails, and one follows", async () => {
    // Nothing was refused any more, so this is an ordinary save: it is sent, its request fails, and the server is asked.
    const s = word("ok", 64, true)
    await refusedFor(s, "busy")
    s.server("silent"); await wait(5000 + SPREAD_MS)
    expect(s.sent).toHaveLength(2)
    s.type()
    const pressed = s.controller.save().catch(() => {}), before = s.exports()
    const exported = s.slowExport()
    s.answer(); await wait(100)
    expect(s.stored).toHaveLength(1)
    expect(s.exports()).toBeGreaterThan(before)
    s.controller.setOffline(true); s.questions(false)
    exported(); await wait(5 * MINUTE); await pressed
    expect(s.sent).toHaveLength(3)
    expect(s.last()).toMatchObject({ phase: "uncertain", dirty: true })
    expect(s.draft()?.bytes[0]).toBe(3)
    s.questions(true); s.server("ok"); s.controller.setOffline(false); await wait(2 * MINUTE)
    expect(s.sent).toHaveLength(4)
    expect(s.stored.map(request => request.bytes[0])).toEqual([2, 3])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("presses during a try ask a busy server no more than one press does", async () => {
    const after = async (presses: number) => {
      const s = word()
      await refusedFor(s, "busy")
      s.server("silent"); await wait(5000 + SPREAD_MS)
      expect(s.sent).toHaveLength(2)
      s.type()
      const pressed = Array.from({ length: presses }, () => s.controller.save())
      s.server("busy"); s.answer(); await wait(4000); await Promise.allSettled(pressed)
      expect(s.stored).toHaveLength(1)
      expect(s.last()).toMatchObject({ phase: "draft", dirty: true, reason: "busy" })
      const sent = s.sent.length
      await s.controller.close()
      return sent
    }
    const one = await after(1)
    expect(one).toBeGreaterThan(2)
    expect(await after(4)).toBe(one)
  })

  it.each([[false, "was never stored"], [true, "was stored"]] as const)("presses, the network gone and the answer lost: one save in the end (%s: the try %s)", async (storedIt, _what) => {
    const s = word()
    await timedOutTwice(s)
    s.server(storedIt ? "stored, answer lost" : "silent"); s.questions(false)
    await wait(5000 + SPREAD_MS)
    expect(s.sent).toHaveLength(3)
    const pressed = [s.controller.save(), s.controller.save()]
    s.controller.setOffline(true); s.server("ok")
    await wait(5 * MINUTE); await Promise.all(pressed)
    expect(s.sent).toHaveLength(3)
    s.questions(true); s.controller.setOffline(false)
    await wait(3 * MINUTE)
    expect(s.sent).toHaveLength(storedIt ? 3 : 4)
    expect(s.stored).toHaveLength(1)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("presses during a try refused for a full history send nothing when the network is back either", async () => {
    const s = word("ok", 64, true)
    await refusedFor(s, "busy")
    const exported = s.slowExport()
    await wait(5000 + SPREAD_MS)
    const pressed = [s.controller.save(), s.controller.save()]
    s.server("quota"); exported(); await wait(1000); await Promise.all(pressed)
    expect(s.sent).toHaveLength(2)
    s.controller.setOffline(true); s.controller.setOffline(false); s.controller.trySoon(); await wait(10 * MINUTE)
    expect(s.sent).toHaveLength(2)
    expect(s.last()).toMatchObject({ phase: "draft", reason: "quota" })
    s.server("ok"); void s.controller.save(); await wait(1000)
    expect(s.sent).toHaveLength(3)
    await s.controller.close()
  })

  it.each(["loses the edit access", "is closed"] as const)("presses waiting for a try send nothing once the editor %s", async how => {
    const s = word("ok", 64, true)
    await refusedFor(s, "busy")
    const exported = s.slowExport()
    await wait(5000 + SPREAD_MS)
    const pressed = [s.controller.save(), s.controller.save()]
    s.server("ok")
    const ended = how === "is closed" ? s.controller.close() : s.controller.revokeWrite()
    exported(); await wait(5 * MINUTE)
    await Promise.allSettled([ended, ...pressed])
    expect(s.sent).toHaveLength(1)
    await s.controller.close()
  })

  it("a press while the server is asked about a lost try waits for that answer too", async () => {
    const s = word()
    await timedOutTwice(s)
    s.server("silent"); s.questions("late")
    await wait(5000 + SPREAD_MS + 58_000)
    for (let i = 0; i < 20 && s.asked.length < 3; i++) await wait(500)
    expect(s.asked).toHaveLength(3)
    const pressed = s.controller.save()
    await wait(12_000); await pressed
    // It was not stored; that is said, and the next try keeps its own time.
    expect(s.sent).toHaveLength(3)
    expect(s.last()).toMatchObject({ phase: "draft", reason: "server_timeout", retrying: true })
    s.server("ok"); s.questions(true); await wait(20_000)
    expect(s.sent).toHaveLength(4)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("a press during its own try is that try, and saves at once what was typed after it", async () => {
    const s = word()
    await timedOutTwice(s)
    s.server("silent"); await wait(5000 + SPREAD_MS)
    expect(s.sent).toHaveLength(3)
    s.type(); const pressed = s.controller.save()
    s.server("ok"); s.answer(); await wait(0); await pressed
    expect(s.sent).toHaveLength(4)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("is over with the lease, with a hold and with the window", async () => {
    const lost = word(), held = word(), closed = word()
    for (const s of [lost, held, closed]) await refusedFor(s, "busy")
    for (const s of [lost, held, closed]) s.server("ok")
    void lost.controller.revokeWrite(); held.controller.hold(); await closed.controller.close()
    await wait(10 * MINUTE)
    expect([lost, held, closed].map(s => s.sent.length)).toEqual([1, 1, 1])
    held.controller.release()
    await wait(5000 + SPREAD_MS)
    expect(held.last()).toEqual({ phase: "saved", dirty: false })
    await lost.controller.close(); await held.controller.close()
  })

  it("exports anew for an editor with tickets, and never in a window that is not drawn", async () => {
    const s = word("ok", 64, true)
    await refusedFor(s, "busy")
    await wait(5000 + SPREAD_MS)
    // The ticket of the first file went with its refusal: a receipt for it would find nothing.
    expect(s.sent).toHaveLength(2)
    expect(s.exports()).toBe(2)
    s.hidden(true)
    await wait(5 * MINUTE)
    expect([s.sent.length, s.exports()]).toEqual([2, 2])
    s.server("ok"); s.hidden(false)
    await wait(5000)
    expect([s.sent.length, s.exports()]).toEqual([3, 3])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.acknowledged).toEqual(["c3"])
    await s.controller.close()
  })

  it("sends what is already exported from a window that is not drawn", async () => {
    const s = word()
    await refusedFor(s, "busy")
    s.hidden(true); s.server("ok")
    await wait(5000 + SPREAD_MS)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.exports()).toBe(1)
    await s.controller.close()
  })

  it("sends the same bytes without another export when nothing changed", async () => {
    const s = word()
    await refusedFor(s, "busy")
    await wait(2000)
    const exports = s.exports()
    await wait(MINUTE)
    expect(s.sent.length).toBeGreaterThan(3)
    expect(s.exports()).toBe(exports)
    await s.controller.close()
  })

  it("takes the newest work, in a pause of the typing or at most 30 s late", async () => {
    const s = word()
    await refusedFor(s, "busy")
    s.server("ok")
    for (let i = 0; i < 230; i++) { s.type(); await wait(200) }
    expect(s.sent.length).toBeGreaterThan(1)
    // The person never paused: the try was due after five seconds and waited for a pause as long as it may.
    expect(s.sent[1].at).toBeGreaterThanOrEqual(5000 + 30_000)
    expect(s.sent[1].at).toBeLessThanOrEqual(1000 + 5000 + SPREAD_MS + 30_000 + 500)
    await wait(5000)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    expect(s.stored.at(-1)!.editorRevision).toBe("doc:232:0")
    await s.controller.close()
  })

  it("goes in the first pause of the typing once it is due", async () => {
    const s = word()
    await refusedFor(s, "busy")
    s.server("ok")
    for (let i = 0; i < 60; i++) { s.type(); await wait(200) }
    expect(s.sent).toHaveLength(1)
    await wait(5000)
    expect(s.sent).toHaveLength(2)
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("says one thing the whole time, also while a try is on its way", async () => {
    const s = word()
    await timedOutTwice(s)
    const from = s.states.length
    await wait(6 * MINUTE)
    expect(s.sent.length).toBeGreaterThan(4)
    for (const state of s.states.slice(from)) expect(state).toMatchObject({ dirty: true, standing: "server_timeout", retrying: true })
    // The phase itself stays true: whoever hands the document over waits for a save on its way.
    expect(s.states.slice(from).some(state => state.phase === "saving")).toBe(true)
    await s.controller.close()
  })
})
