// @vitest-environment node
// The server is well and saving works. A Sheet saves ten seconds after the last change and Word when the
// typing stops, so a browser that crashed before that lost everything since the last save.
import { webcrypto } from "node:crypto"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { NativeDraft } from "./native-draft"
import { createSingleEditorSave, LOCAL_CAPTURE_MS, MAX_UNCOPIED_MS, NativeSaveError, SLOWER_CAPTURE_MS, SLOWER_MAX_UNCOPIED_MS, SLOW_MAX_UNCOPIED_MS, STORAGE_RETRY_MS, COPY_WAIT_MS, WORD_COPY_MS, type NativeSaveRequest, type NativeSaveState } from "./single-editor-save"

const SHEET_IDLE_MS = 10_000, WORD_IDLE_MS = 300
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

interface Trial { idleMs?: number; word?: boolean; realtime?: boolean; size?: number; exportMs?: number; echo?: boolean; writeDelay?: number; /** Added to every export: a document that grew after it was opened. */ grown?: number; /** What each export takes in turn; the last one stands for all that follow. */ exportTimes?: number[] }
function open({ idleMs, exportTimes = [], word = false, realtime = !word, size = 100, exportMs = 0, echo = false, writeDelay = 0, grown = 0 }: Trial = {}) {
  let text = "A1", revision = 0, captures = 0, cost = exportMs, broken = false, failing = false, answer: "ok" | "quota" = "ok"
  // What a new window would find: the one row of this editor, as the journal keeps it.
  let row: NativeDraft | undefined
  let nameAgain: (() => void) | undefined, echoTimer: ReturnType<typeof setTimeout> | undefined
  const began: number[] = [], opened = Date.now()
  const sent: NativeSaveRequest[] = [], states: NativeSaveState[] = [], kept: boolean[] = [], discarded: string[] = []
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: word ? "wordcraft" : "gridcraft", ...(word ? {} : { format: "xlsx" as const }), enginePin: "engine", baseVersion: "2", generation: "1", sessionId: "s",
    idleMs: idleMs ?? (word ? WORD_IDLE_MS : SHEET_IDLE_MS), loaded: { bytes: new Uint8Array(size) },
    journal: {
      async persist(draft) { if (writeDelay) await new Promise(resolve => setTimeout(resolve, writeDelay)); if (failing) throw new Error("storage failed"); row = draft },
      // As the real journal: only the row of exactly this capture goes.
      async confirm(draft) { if (row?.editorRevision === draft.editorRevision && dec(row.bytes) === dec(draft.bytes)) row = undefined },
      async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {},
    },
    engine: {
      async snapshot() {
        const nth = Math.min(captures, exportTimes.length - 1)
        if (nth >= 0) cost = exportTimes[nth]!
        began.push(Date.now())
        const id = `c${++captures}`, bytes = enc(text + " ".repeat(grown)), at = `doc:${revision}`
        if (cost) await new Promise(resolve => setTimeout(resolve, cost))
        if (broken) throw new Error("fidelity_loss")
        // GridCraft can name the exported revision again once the file was delivered.
        if (echo) {
          clearTimeout(echoTimer)
          nameAgain = () => { nameAgain = undefined; clearTimeout(echoTimer); controller.edited(at) }
          echoTimer = setTimeout(nameAgain, 5)
        }
        return { bytes, editorRevision: at, revision: at, captureId: id, ...(word ? { nativeState: at } : { format: "xlsx" as const }) }
      },
      ...(word ? { async validate() {} } : {}),
    },
    transport: {
      async save(request) {
        sent.push(request)
        if (answer === "quota") throw new NativeSaveError("quota")
        const { bytes: _bytes, attemptId: _attempt, ...identity } = request
        return { ...identity, version: String(BigInt(request.baseVersion) + 1n), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: request.contentHash }
      },
    },
    ...(realtime ? { async adoptMerged() { throw new Error("no merge here") } } : {}),
    onState(state) { states.push(state) }, onKept(value) { kept.push(value) }, onDiscardCapture(id) { discarded.push(id) },
  })
  return {
    controller, sent, states, discarded,
    type(what: string) { text += "," + what; revision++; controller.edited(`doc:${revision}`) },
    /** Types every 200 ms for `ms`, as somebody who does not pause. */
    async keepTyping(ms: number) { for (let passed = 0; passed < ms; passed += 200) { text += "x"; revision++; controller.edited(`doc:${revision}`); await wait(200) } },
    storageFails(value: boolean) { failing = value }, refuses() { answer = "quota" }, exportTakes(ms: number) { cost = ms }, exportsGrow(bytes: number) { grown = bytes }, exportFails() { broken = true },
    text: () => text, captures: () => captures,
    /** When each export began, in ms since the document was opened. */
    began: () => began.map(at => at - opened),
    /** The browser crashes here: only what the journal holds is left. */
    left: () => row && dec(row.bytes), base: () => row?.baseVersion, last: () => states.at(-1)!, kept: () => kept.at(-1),
  }
}

describe.each([["a Sheet beside a chat", true], ["a workbook edited alone", false]])("%s, with a healthy server", (_name, realtime) => {
  it("copies a change to this browser a second later, and sends nothing for it", async () => {
    const s = open({ realtime })
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS - 50)
    expect(s.left()).toBeUndefined()
    await wait(50)
    expect(s.left()).toBe("A1,A2")
    expect(s.kept()).toBe(true)
    expect(s.sent).toHaveLength(0)
    // The copy is not a save and does not look like one.
    expect(s.states.map(state => state.phase)).toEqual(["idle", "dirty"])
    expect(s.discarded).toEqual(["c1"])
    await s.controller.close()
  })

  it("saves as soon as before, and removes the copy once that save is confirmed", async () => {
    const s = open({ realtime })
    s.type("A2")
    await wait(SHEET_IDLE_MS - 100)
    expect(s.left()).toBe("A1,A2")
    expect(s.sent).toHaveLength(0)
    await wait(100)
    expect(s.sent).toHaveLength(1)
    expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
    expect(s.left()).toBeUndefined()
    await wait(60_000)
    expect(s.captures(), "one copy, one save").toBe(2)
    await s.controller.close()
  })

  it("a failing browser storage says nothing is kept, shows no fault of its own and is not asked at every key", async () => {
    const s = open({ realtime })
    s.storageFails(true)
    await s.keepTyping(MAX_UNCOPIED_MS * 2)
    expect(s.kept()).toBe(false)
    expect(s.states.some(state => state.phase === "draft")).toBe(false)
    expect(s.captures()).toBeLessThanOrEqual(2)
    // Space again before the save is due: it goes out at its own time.
    s.storageFails(false)
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()).toBe(s.text())
    await wait(SHEET_IDLE_MS)
    expect(s.sent).toHaveLength(1)
    expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("an editor that names the copied revision again causes no further copy and does not put the save off", async () => {
    const s = open({ realtime, echo: true })
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS)
    await wait(SHEET_IDLE_MS - LOCAL_CAPTURE_MS - 100)
    expect(s.captures()).toBe(1)
    expect(s.kept()).toBe(true)
    await wait(200)
    expect(s.sent).toHaveLength(1)
    await s.controller.close()
  })

  it("keeps the change while the server refuses for want of space, and still says so", async () => {
    const s = open({ realtime })
    s.refuses()
    s.type("A2")
    await wait(SHEET_IDLE_MS)
    expect(s.last()).toMatchObject({ phase: "draft", reason: "quota" })
    s.type("A3")
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()).toBe("A1,A2,A3")
    await s.controller.close()
  })
})

// This Sheet gives out no copies beside its saves: the sooner copies of Word are not for it either.
describe.each<[string, Trial]>([["a Sheet", {}], ["a Word document that grew large and still exports quickly", { word: true, size: 2 << 20, grown: 2 << 20 }]])("%s typed in without a pause", (_name, trial) => {
  it("is copied within the limit from the first change without a copy, again and again", async () => {
    const word = trial.word ?? false, s = open(trial)
    // Its first export is timed here, by a save.
    if (word) { s.type("first"); await wait(WORD_IDLE_MS); expect([s.sent.length, s.captures()]).toEqual([1, 1]) }
    const before = s.captures()
    await s.keepTyping(MAX_UNCOPIED_MS - 400)
    expect(s.left()).toBeUndefined()
    await s.keepTyping(600)
    const first = s.left()!
    expect(first.trimEnd().length).toBeGreaterThan(20)
    await s.keepTyping(MAX_UNCOPIED_MS + 400)
    expect(s.left()!.trimEnd().length).toBeGreaterThan(first.trimEnd().length + 15)
    expect(s.sent, "the save still waits for a pause").toHaveLength(word ? 1 : 0)
    expect(s.captures() - before).toBeLessThanOrEqual(3)
    await wait(word ? WORD_IDLE_MS : SHEET_IDLE_MS)
    expect(dec(s.sent.at(-1)!.bytes).trimEnd()).toBe(s.text())
    expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
    expect(s.left()).toBeUndefined()
    await s.controller.close()
  })
})

describe.each([["a Sheet", false], ["a Word document", true]])("%s typed in without a pause", (_name, word) => {
  it("is copied within the limit offline too", async () => {
    const s = open({ word })
    s.controller.setOffline(true)
    await s.keepTyping(MAX_UNCOPIED_MS + 400)
    expect(s.left()?.length).toBeGreaterThan(20)
    await s.controller.close()
  })
})

describe("a small Word document typed in without a pause", () => {
  it("has its first copy due a second after the first change", async () => {
    const s = open({ word: true })
    await s.keepTyping(WORD_COPY_MS - 200)
    expect(s.captures()).toBe(0)
    await s.keepTyping(400)
    expect(s.captures()).toBe(1)
    expect(s.left()?.length, "what was typed in that second").toBeGreaterThan(5)
    expect(s.sent, "the save still waits for a pause").toHaveLength(0)
    await wait(WORD_IDLE_MS)
    expect(dec(s.sent.at(-1)!.bytes)).toBe(s.text())
    expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
    expect(s.left()).toBeUndefined()
    await s.controller.close()
  })

  it.each([[20, 1000], [100, 2000], [200, 4000]])("an export of %i ms is followed by the next one %i ms after it began", async (exportMs, limit) => {
    const s = open({ word: true, exportMs })
    await s.keepTyping(WORD_COPY_MS + 200)
    expect(s.captures()).toBe(1)
    // The first began one second after the first change; 200 ms are already over.
    await s.keepTyping(limit - 400)
    expect(s.captures(), "not yet").toBe(1)
    await s.keepTyping(600)
    expect(s.captures()).toBe(2)
    await s.controller.close()
  })

  // Measured on a slowed computer: the sooner copy put the next one off, past the time the usual limit had it.
  it.each([[250], [600], [1500]])("an export of %i ms: the sooner copy does not put off the one due after five seconds", async exportMs => {
    const s = open({ word: true, exportMs })
    await s.keepTyping(MAX_UNCOPIED_MS + 200)
    expect(s.captures()).toBe(2)
    await s.keepTyping(1800)
    expect(s.left()!.length, "seven seconds of typing").toBeGreaterThanOrEqual(MAX_UNCOPIED_MS / 200)
    // The one after that is due by the pace of this export again.
    expect(s.captures()).toBe(2)
    await s.controller.close()
  })

  it("an export that is still running when the usual copy is due is followed by it at once", async () => {
    const s = open({ word: true, exportMs: 5000 })
    await s.keepTyping(WORD_COPY_MS + 5000)
    await s.keepTyping(400)
    expect(s.captures()).toBe(2)
    await s.controller.close()
  })

  it("one opened large waits as before until its size is known to be small", async () => {
    const s = open({ word: true, size: 2 << 20 })
    await s.keepTyping(SLOWER_MAX_UNCOPIED_MS - 400)
    expect(s.captures()).toBe(0)
    await s.keepTyping(600)
    expect(s.captures()).toBe(1)
    await s.controller.close()
  })

  it("one that grew past a megabyte goes back to the longer limit after that export", async () => {
    const s = open({ word: true, grown: 2 << 20 })
    await s.keepTyping(WORD_COPY_MS + 200)
    expect(s.captures()).toBe(1)
    await s.keepTyping(MAX_UNCOPIED_MS - WORD_COPY_MS - 400)
    expect(s.captures(), "its export was quick, its size decides").toBe(1)
    await s.keepTyping(400)
    expect(s.captures(), "due five seconds after the first change, as ever").toBe(2)
    await s.keepTyping(MAX_UNCOPIED_MS - 400)
    expect(s.captures()).toBe(2)
    await s.keepTyping(600)
    expect(s.captures()).toBe(3)
    await s.controller.close()
  })

  it("a late answer to a dropped copy does not bring its size back", async () => {
    const s = open({ word: true, grown: 2 << 20, exportMs: 60_000 })
    await s.keepTyping(WORD_COPY_MS + 200)
    expect(s.captures()).toBe(1)
    // From here on the document is small. An agent's version does not wait for the old export, nor does the save.
    s.exportTakes(0); s.exportsGrow(0)
    void s.controller.copySettled()
    await wait(COPY_WAIT_MS)
    expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
    await wait(60_000)
    expect(s.discarded, "the old export was given back").toContain("c1")
    const before = s.captures()
    await s.keepTyping(WORD_COPY_MS + 200)
    expect(s.captures() - before).toBe(1)
    await s.controller.close()
  })

  it("a browser that refuses the copy is asked once for each limit, not at every key", async () => {
    const s = open({ word: true, exportMs: 100 })
    s.storageFails(true)
    await s.keepTyping(9000)
    expect(s.kept()).toBe(false)
    expect(s.captures()).toBeGreaterThan(2)
    expect(s.captures()).toBeLessThanOrEqual(5)
    await s.controller.close()
  })
})

it("Word saves after a short pause as before, without a copy of its own", async () => {
  const s = open({ word: true })
  s.type("more")
  await wait(WORD_IDLE_MS)
  expect(s.sent).toHaveLength(1)
  await wait(MAX_UNCOPIED_MS)
  expect(s.captures()).toBe(1)
  expect(s.left()).toBeUndefined()
  await s.controller.close()
})

// Measured on a busy computer: one export took 1.3 s and another 2.4 s among exports of 150 ms, and nothing
// typed in the 26 and 48 seconds after them had a copy.
describe("one long export of a Word document among short ones", () => {
  it.each([[[153, 78, 137, 144, 136, 139, 1318, 150]], [[151, 151, 2410, 150]]])("%j: is followed by another copy five seconds after it began", async exportTimes => {
    const s = open({ word: true, exportTimes }), long = exportTimes.length - 2
    while (s.captures() <= long) await s.keepTyping(200)
    await s.keepTyping(MAX_UNCOPIED_MS + 400)
    const began = s.began()
    expect(began.length, "a copy after the long one").toBeGreaterThan(long + 1)
    expect(began[long + 1]! - began[long]!, "no hurry with what may be costly").toBeGreaterThanOrEqual(exportTimes[long]! + 250)
    // The middle pace, until the long one is no longer among the last three. Then as before it.
    await s.keepTyping(3 * MAX_UNCOPIED_MS)
    const before = s.captures()
    await s.keepTyping(2 * 20 * 150 + 400)
    expect(s.captures() - before).toBe(2)
    await s.controller.close()
  })

  it("two of the last three: the pace slows down, and one quick export does not bring it back", async () => {
    const s = open({ word: true, exportTimes: [100, 100, 1500, 1500, 100, 1500, 100, 100] })
    while (s.captures() < 4) await s.keepTyping(200)
    const fourth = s.began()[3]!
    await s.keepTyping(SLOW_MAX_UNCOPIED_MS - 2000)
    expect(s.captures(), "slow is known by now").toBe(4)
    await s.keepTyping(2400)
    expect(s.captures()).toBe(5)
    expect(s.began()[4]! - fourth).toBeGreaterThanOrEqual(SLOW_MAX_UNCOPIED_MS)
    await s.keepTyping(SLOW_MAX_UNCOPIED_MS - 2000)
    expect(s.captures(), "the quick one was alone").toBe(5)
    await s.controller.close()
  })

  it("long and short ones by turns do not go on at the quick pace", async () => {
    const cost = (nth: number) => nth % 2 ? 1500 : 100
    const s = open({ word: true, exportTimes: Array.from({ length: 400 }, (_, nth) => cost(nth)) })
    await s.keepTyping(40_000)
    const start = s.captures()
    await s.keepTyping(700_000)
    const took = Array.from({ length: s.captures() - start }, (_, nth) => cost(start + nth)).reduce((sum, ms) => sum + ms, 0)
    expect(s.captures() - start, "still copied").toBeGreaterThan(20)
    expect(took / 700_000, "part of the time spent in exports").toBeLessThan(1 / 20)
    await s.controller.close()
  })

  it("the very first one: a small document is measured again within ten seconds, then goes by both", async () => {
    const s = open({ word: true, exportTimes: [1500, 100] })
    await s.keepTyping(WORD_COPY_MS + SLOWER_MAX_UNCOPIED_MS + 400)
    // The second is the usual one, due five seconds after the first change.
    expect(s.captures()).toBeGreaterThanOrEqual(2)
    const before = s.captures()
    await s.keepTyping(MAX_UNCOPIED_MS + 400)
    expect(s.captures(), "at the middle pace").toBeGreaterThan(before)
    await s.controller.close()
  })

  it("the very first one of a large document is believed at once", async () => {
    const s = open({ word: true, size: 5 << 20, grown: 5 << 20, exportMs: 1500 })
    await s.keepTyping(SLOWER_MAX_UNCOPIED_MS + 400)
    expect(s.captures()).toBe(1)
    await s.keepTyping(SLOW_MAX_UNCOPIED_MS - 1000)
    expect(s.captures(), "as gentle as before").toBe(1)
    await s.keepTyping(1200)
    expect(s.captures()).toBe(2)
    await s.controller.close()
  })

  // The save of a small document measured it first. Whether that one export is believed is up to its size then.
  it.each([["still small", 0, SLOWER_MAX_UNCOPIED_MS], ["past a megabyte by then", 2 << 20, SLOW_MAX_UNCOPIED_MS]])("the very first one, the document %s", async (_name, grown, limit) => {
    const s = open({ word: true, grown, exportMs: 1500 })
    s.type("A2")
    await wait(WORD_IDLE_MS + 1500)
    expect([s.sent.length, s.captures()]).toEqual([1, 1])
    await s.keepTyping(limit - 400)
    expect(s.captures()).toBe(1)
    await s.keepTyping(600)
    expect(s.captures()).toBe(2)
    await s.controller.close()
  })

  it("one that grows past a megabyte while it is typed in: a single long export is still no proof, two are", async () => {
    const s = open({ word: true, exportTimes: [151, 151, 2410, 151, 2410, 2410] })
    while (s.captures() < 2) await s.keepTyping(200)
    s.exportsGrow(2 << 20)
    while (s.captures() < 3) await s.keepTyping(200)
    // More than 150 ms and large: ten seconds are its usual limit.
    await s.keepTyping(SLOWER_MAX_UNCOPIED_MS + 400)
    expect(s.captures(), "a copy after the long one").toBe(4)
    while (s.captures() < 5) await s.keepTyping(200)
    // 2410, 151 and 2410: slow by now, and large. No copy for twenty times as long.
    await s.keepTyping(2410 * 20 - 1000)
    expect(s.captures()).toBe(5)
    await s.keepTyping(1400)
    expect(s.captures()).toBe(6)
    await s.controller.close()
  })

  it("the change that waited for it is not exported without a moment for the typing", async () => {
    const s = open({ word: true, exportTimes: [5000, 100] })
    await s.keepTyping(WORD_COPY_MS + 5000 + 600)
    const [first, second] = s.began()
    expect(second! - (first! + 5000)).toBeGreaterThanOrEqual(250)
    await s.controller.close()
  })

  // After copies of 151 ms the next one is due 3020 ms after the last began, however much is typed. An export that
  // ends just before that leaves the timer behind, and nothing is typed any more.
  it.each([2800, 2900, 3000])("a copy already scheduled while one of %i ms ran waits for that moment too", async (took) => {
    const opened = Date.now(), s = open({ word: true, idleMs: 5000, exportTimes: [151, 151, took, 100] })
    while (s.captures() < 3) await s.keepTyping(100)
    const ends = opened + s.began()[2]! + took
    for (let left = ends - 50 - Date.now(); left > 0; left = ends - 50 - Date.now()) {
      s.type(`A${left}`)
      await wait(Math.min(200, left))
    }
    expect(s.captures(), "the long one is still being made").toBe(3)
    await wait(2000)
    const after = opened + s.began()[3]! - ends
    expect(after, "after the long one ended").toBeGreaterThanOrEqual(250)
    expect(after, "and put off by no more than that").toBeLessThanOrEqual(260)
    expect(s.left(), "all of the work is kept").toBe(s.text())
    await s.controller.close()
  })

  it("a copy queued behind the long export of a save waits for that moment too", async () => {
    const s = open({ word: true, exportTimes: [3000, 100] })
    s.type("A2")
    await wait(WORD_IDLE_MS + 100)
    expect(s.captures(), "the save exports").toBe(1)
    await s.keepTyping(2800)
    await s.keepTyping(MAX_UNCOPIED_MS)
    const [first, second] = s.began()
    expect(second! - (first! + 3000)).toBeGreaterThanOrEqual(250)
    await s.controller.close()
  })

  it("the save and the copy of a page that is being hidden do not wait for it", async () => {
    for (const act of ["save", "captureNow", "captureLocal"] as const) {
      const s = open({ word: true, idleMs: 5000, exportTimes: [3900, 100] })
      await s.keepTyping(4900)
      await wait(20)
      const before = Date.now(), asked = s.captures()
      expect(asked).toBe(1)
      void s.controller[act]()
      await wait(0)
      expect(s.captures(), act).toBe(2)
      expect(Date.now() - before).toBeLessThan(5)
      await wait(200)
      await s.controller.close()
    }
  })

  // A large document: its limit runs out while the slow export of a save is still under way, and the typing goes on.
  it("a large document: the copy due during the long export of a save is made after it, the next ones at the slow pace", async () => {
    const took = 3000, s = open({ word: true, idleMs: 1500, size: 5 << 20, grown: 5 << 20, exportTimes: [took] })
    await s.keepTyping(SLOWER_MAX_UNCOPIED_MS - 2600)
    expect(s.captures()).toBe(0)
    for (let waited = 0; !s.captures() && waited < 3000; waited += 10) await wait(10)
    expect(s.captures(), "the save exports").toBe(1)
    await s.keepTyping(took + 200)
    const typed = s.text()
    await s.keepTyping(took + 400)
    const [save, copy] = s.began()
    expect(copy! - (save! + took), "after the save's export").toBeGreaterThanOrEqual(250)
    expect(copy! - (save! + took)).toBeLessThanOrEqual(300)
    expect(s.sent.length, "that was a save").toBe(1)
    expect(s.left()!.trimEnd().length, "a crash leaves all that was typed until the copy").toBeGreaterThanOrEqual(typed.length)
    expect(s.text().startsWith(s.left()!.trimEnd())).toBe(true)
    await s.keepTyping(2 * took * 20 + 2000)
    const began = s.began()
    expect(began.length, "and copies go on").toBe(4)
    for (let nth = 2; nth < began.length; nth++) expect(began[nth]! - began[nth - 1]!, `copy ${nth}`).toBeGreaterThanOrEqual(20 * took)
    await s.controller.close()
  })

  // The second long export is the proof. In a small document the copies come sooner than the usual limit, and the one
  // due by that limit stays due: it was set before the pace slowed down, and it is the only one still made. In a
  // large one the usual limit is the only one, so nothing else is due and no copy is made in between.
  it.each([
    ["one more was due before that", {}, [0, 5000, 10_000, 68_000, 126_000]],
    ["none was", { size: 5 << 20, grown: 5 << 20 }, [0, 10_000, 68_000, 126_000]],
  ] as const)("typing goes on after two long exports, then the slow pace: %s", async (_name, document, starts) => {
    const took = 2900, s = open({ word: true, ...document, exportTimes: [151, 151, took] })
    for (let typed = 0; s.captures() < 3 && typed < 60_000; typed += 200) await s.keepTyping(200)
    expect(s.captures()).toBe(3)
    await s.keepTyping(starts.at(-1)! + 2000)
    const began = s.began().slice(2)
    expect(began.map(at => at - began[0]!), "when each copy began, from the first long one").toEqual(starts)
    await s.controller.close()
  })

  it("a copy that was given up keeps the pace slow until an export ends", async () => {
    const s = open({ word: true, exportTimes: [100, 100, 60_000, 60_000] })
    while (s.captures() < 3) await s.keepTyping(200)
    void s.controller.copySettled()
    const began = s.captures()
    for (let passed = 0; passed < COPY_WAIT_MS; passed += 200) await s.keepTyping(200)
    await s.keepTyping(9000)
    expect(s.captures(), "not asked again and again").toBeLessThanOrEqual(began + 1)
    await s.controller.close()
  })
})

it("a Sheet goes by its last export, as before", async () => {
  const s = open({ exportTimes: [100, 100, 1500, 100] })
  while (s.captures() < 3) await s.keepTyping(200)
  await s.keepTyping(SLOW_MAX_UNCOPIED_MS - 2000)
  expect(s.captures(), "one long export slows a Sheet down").toBe(3)
  await s.keepTyping(2400)
  expect(s.captures()).toBe(4)
  await s.keepTyping(MAX_UNCOPIED_MS + 400)
  expect(s.captures(), "and one quick export brings the pace back").toBe(5)
  await s.controller.close()
})

describe("how often, by how long the editor stands still for an export", () => {
  it("more than 150 ms: three seconds after the change, and ten at most", async () => {
    const s = open({ exportMs: 400 })
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS + 400)
    expect(s.left()).toBe("A1,A2")
    s.type("A3")
    await wait(SLOWER_CAPTURE_MS - 50)
    expect(s.captures()).toBe(1)
    await wait(500)
    expect(s.left()).toBe("A1,A2,A3")
    await s.keepTyping(SLOWER_MAX_UNCOPIED_MS - 400)
    expect(s.captures()).toBe(2)
    await s.keepTyping(1200)
    expect(s.captures()).toBe(3)
    await s.controller.close()
  })

  it("more than a second: the save carries it, when there is a pause for one", async () => {
    const s = open({ exportMs: 1500 })
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS + 1500)
    expect(s.captures()).toBe(1)
    s.type("A3")
    await wait(SHEET_IDLE_MS - 100)
    expect(s.captures()).toBe(1)
    // Its save measures again; a document that got cheap is copied again.
    s.exportTakes(20)
    await wait(200)
    expect(s.sent).toHaveLength(1)
    s.type("A4")
    await wait(LOCAL_CAPTURE_MS + 20)
    expect(s.left()).toBe("A1,A2,A3,A4")
    await s.controller.close()
  })

  it("more than a second, without a pause for a save: at the limit, again and again, and the save still waits", async () => {
    const s = open({ exportMs: 1500 })
    s.type("A2")
    await wait(SHEET_IDLE_MS + 1500)
    expect([s.sent.length, s.captures()]).toEqual([1, 2])
    /** Another cell every two seconds. */
    const edit = async (ms: number) => { for (let passed = 0; passed < ms; passed += 2000) { s.type(`B${passed}`); await wait(2000) } }
    await edit(SLOW_MAX_UNCOPIED_MS - 2000)
    expect([s.left(), s.captures()], "not yet").toEqual([undefined, 2])
    await edit(6000)
    const first = s.left()!
    expect(first.split(",").length, "a crash now takes only the last edits").toBeGreaterThan(14)
    await edit(SLOW_MAX_UNCOPIED_MS + 2000)
    expect(s.left()!.length).toBeGreaterThan(first.length + 14 * 4)
    expect([s.sent.length, s.captures()], "a copy for each limit, no save").toEqual([1, 4])
    await wait(SHEET_IDLE_MS + 1500)
    expect(dec(s.sent.at(-1)!.bytes)).toBe(s.text())
    expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
    expect(s.left()).toBeUndefined()
    await s.controller.close()
  })

  it("the limit grows with the export: copying takes a twentieth of the time at most", async () => {
    const s = open({ exportMs: 5000 })
    s.type("A2")
    await wait(SHEET_IDLE_MS + 5000)
    expect([s.sent.length, s.captures()]).toEqual([1, 2])
    await s.keepTyping(99_000)
    expect(s.captures()).toBe(2)
    await s.keepTyping(7000)
    expect(s.captures()).toBe(3)
    expect(s.left()?.length).toBeGreaterThan(400)
    await s.controller.close()
  })

  it("a slow document typed in without a pause is copied within the limit offline too", async () => {
    const s = open({ size: 9 << 20, exportMs: 1500 })
    s.controller.setOffline(true)
    await s.keepTyping(SLOW_MAX_UNCOPIED_MS + 2000)
    expect(s.left()?.length).toBeGreaterThan(100)
    await s.controller.close()
  })

  it("when saving stops working, a slow document does not wait for that limit", async () => {
    const s = open({ size: 9 << 20, exportMs: 1500 })
    s.type("A2")
    await wait(2000)
    expect(s.captures()).toBe(0)
    s.controller.setOffline(true)
    await wait(1500)
    expect(s.left()).toBe("A1,A2")
    await s.controller.close()
  })

  it("an export the editor refuses counts with the time it took", async () => {
    const s = open({ exportMs: 1500 })
    s.exportFails()
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS + 1500)
    expect(s.kept()).toBe(false)
    expect(s.states.some(state => state.phase === "draft"), "the save says it, not the copy").toBe(false)
    s.type("A3")
    await wait(SHEET_IDLE_MS - 100)
    expect(s.captures()).toBe(1)
    await wait(100 + 1500)
    expect(s.last()).toMatchObject({ phase: "draft", dirty: true })
    await s.controller.close()
  })

  it("before the first export the size of the opened document decides", async () => {
    const middle = open({ size: 3 << 20 }), large = open({ size: 9 << 20 })
    middle.type("A2"); large.type("A2")
    await wait(SLOWER_CAPTURE_MS - 50)
    expect(middle.captures()).toBe(0)
    await wait(50)
    expect(middle.left()).toBe("A1,A2")
    await wait(4000)
    expect(large.captures()).toBe(0)
    await middle.controller.close(); await large.controller.close()
  })
})

describe("while the agent's change goes into the editor", () => {
  it("a copy taken in the middle is dropped and made again on the new version", async () => {
    const s = open({ exportMs: 100 })
    // The save that follows the new version is refused, so what is kept here stays to be read.
    s.refuses()
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS + 50)
    const end = s.controller.beginReplay()!
    await wait(100)
    expect(s.left(), "half of the agent's change may be in it").toBeUndefined()
    s.type("agent")
    await wait(LOCAL_CAPTURE_MS * 2)
    expect(s.captures(), "nothing is exported during the replay").toBe(1)
    expect(s.controller.rebaseBase("3", await sha("A1,agent"))).toBe(true)
    end()
    await wait(LOCAL_CAPTURE_MS + 200)
    expect(s.left()).toBe("A1,A2,agent")
    expect(s.base()).toBe("3")
    await s.controller.close()
  })

  it("a version taken in place can wait for the copy being made: its export is given back by then", async () => {
    const s = open({ exportMs: 100 })
    await s.controller.copySettled()
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS + 50)
    let settled = false
    void s.controller.copySettled().then(answered => { settled = answered })
    await wait(0)
    expect([settled, s.discarded]).toEqual([false, []])
    await wait(50)
    expect([settled, s.discarded]).toEqual([true, ["c1"]])
    await s.controller.close()
  })

  it("a version does not wait longer than a few seconds: the copy is dropped, its late file given back, and the work saved", async () => {
    const s = open({ exportMs: 60_000 })
    s.type("A2")
    await wait(LOCAL_CAPTURE_MS + 50)
    let answered: boolean | undefined
    void s.controller.copySettled().then(value => { answered = value })
    await wait(COPY_WAIT_MS - 50)
    expect(answered).toBeUndefined()
    await wait(50)
    expect(answered).toBe(false)
    expect(s.controller.saveUnsettled()).toBe(false)
    // The version is in the editor; its save does not wait for the old export.
    s.exportTakes(20)
    s.type("agent")
    expect(s.controller.rebaseBase("3", await sha("A1,agent"))).toBe(true)
    await wait(100)
    expect(s.sent.map(request => [request.baseVersion, dec(request.bytes)])).toEqual([["3", "A1,A2,agent"]])
    expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
    await wait(60_000)
    expect(s.discarded).toContain("c1")
    expect(s.left(), "the old export is not kept").toBeUndefined()
    // How long the dropped export took in the end says nothing about the next one.
    s.type("A4")
    await wait(LOCAL_CAPTURE_MS + 100)
    expect(s.left()).toBe("A1,A2,agent,A4")
    await s.controller.close()
  })

  it("a copy is no save: another version can be taken with one made or on its way, but not during or after a refused save", async () => {
    const s = open({ exportMs: 100 })
    s.type("A2")
    expect(s.controller.saveUnsettled()).toBe(false)
    await wait(LOCAL_CAPTURE_MS + 50)
    expect(s.controller.saveUnsettled(), "being copied").toBe(false)
    await wait(50)
    expect([s.left(), s.controller.saveUnsettled()]).toEqual(["A1,A2", false])
    s.refuses()
    await wait(SHEET_IDLE_MS - LOCAL_CAPTURE_MS - 50)
    expect(s.controller.saveUnsettled(), "its save is being prepared").toBe(true)
    await wait(200)
    expect(s.last()).toMatchObject({ reason: "quota" })
    expect(s.controller.saveUnsettled(), "refused").toBe(true)
    await s.controller.close()
  })

  it("a replay that ends without a new version leaves the change copied", async () => {
    const s = open()
    s.type("A2")
    const end = s.controller.beginReplay()!
    await wait(LOCAL_CAPTURE_MS * 2)
    expect(s.left()).toBeUndefined()
    end()
    await wait(LOCAL_CAPTURE_MS)
    expect(s.left()).toBe("A1,A2")
    await s.controller.close()
  })
})

it("while access is being confirmed nothing typed is copied, and it is once access is back", async () => {
  const s = open()
  s.type("A2")
  await wait(LOCAL_CAPTURE_MS)
  s.controller.hold()
  s.type("secret")
  await wait(MAX_UNCOPIED_MS * 2)
  expect(s.left()).toBe("A1,A2")
  s.controller.release()
  await wait(LOCAL_CAPTURE_MS)
  expect([s.left(), s.sent.at(-1) && dec(s.sent.at(-1)!.bytes)]).toContain("A1,A2,secret")
  await s.controller.close()
})

it("Ctrl+S during a copy saves the newest text and leaves no copy behind", async () => {
  const s = open({ exportMs: 100 })
  s.type("A2")
  await wait(LOCAL_CAPTURE_MS + 50)
  s.type("A3")
  const saved = s.controller.save()
  await wait(300)
  await saved
  expect(dec(s.sent.at(-1)!.bytes)).toBe("A1,A2,A3")
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  await wait(SHEET_IDLE_MS)
  expect(s.left()).toBeUndefined()
  await s.controller.close()
})

describe.each([["a Sheet", false], ["a Word document", true]])("%s whose browser storage fails for a while", (_name, word) => {
  const idle = word ? WORD_IDLE_MS : SHEET_IDLE_MS
  it("saves by itself once there is space again, with nobody typing", async () => {
    const s = open({ word })
    s.storageFails(true)
    s.type("A2")
    await wait(idle)
    expect(s.last()).toEqual({ phase: "draft", dirty: true, reason: "storage" })
    await wait(STORAGE_RETRY_MS[0])
    expect(s.sent, "never sent without a draft in this browser").toHaveLength(0)
    expect(s.last()).toEqual({ phase: "draft", dirty: true, reason: "storage" })
    s.storageFails(false)
    await wait(STORAGE_RETRY_MS[1])
    expect(s.sent.map(request => dec(request.bytes))).toEqual(["A1,A2"])
    expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
    expect(s.left()).toBeUndefined()
    const before = s.captures()
    await wait(10 * 60_000)
    expect(s.captures(), "nothing is tried again after that").toBe(before)
    await s.controller.close()
  })

  it("is asked ever more rarely, once a minute at most", async () => {
    const s = open({ word })
    s.storageFails(true)
    s.type("A2")
    // Word tries its copy a second after the change as well.
    await wait(Math.max(idle, LOCAL_CAPTURE_MS))
    const before = s.captures()
    await wait(STORAGE_RETRY_MS[0] + STORAGE_RETRY_MS[1] + 10 * 60_000)
    expect(s.captures() - before).toBe(12)
    // The state is one and the same all the time: nothing on the screen moves.
    expect(new Set(s.states.slice(s.states.findIndex(state => state.phase === "draft")).map(state => JSON.stringify(state))).size).toBe(1)
    await s.controller.close()
    await wait(5 * 60_000)
    expect(s.captures() - before, "not after the editor closed").toBe(12)
  })

  it("the next change is saved at its own time, not at the time of the retry", async () => {
    const s = open({ word })
    s.storageFails(true)
    s.type("A2")
    await wait(idle)
    s.storageFails(false)
    s.type("A3")
    await wait(idle)
    expect(s.sent.map(request => dec(request.bytes))).toEqual(["A1,A2,A3"])
    await wait(5 * 60_000)
    expect(s.sent).toHaveLength(1)
    await s.controller.close()
  })
})

it.each([["named once more by the editor", true], ["not named again", false]])("a refused copy of a revision %s is made once, and does not put the save off", async (_name, echo) => {
  const s = open({ echo })
  s.storageFails(true)
  s.type("A2")
  await wait(SHEET_IDLE_MS - 100)
  expect(s.captures(), "one copy, no other after it").toBe(1)
  await wait(200)
  expect(s.captures(), "the save at its usual time").toBe(2)
  await wait(STORAGE_RETRY_MS[0] - 200)
  expect(s.captures(), "no try before the one that waits").toBe(2)
  expect(s.last()).toMatchObject({ phase: "draft", reason: "storage" })
  // A change of the person counts as ever.
  s.type("A3")
  await wait(LOCAL_CAPTURE_MS + 50)
  expect(s.captures()).toBe(3)
  s.storageFails(false)
  await wait(SHEET_IDLE_MS - LOCAL_CAPTURE_MS - 50)
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  await wait(6)
  expect(s.last(), "the saved revision named again").toMatchObject({ phase: "saved", dirty: false })
  await wait(SHEET_IDLE_MS)
  expect(s.captures(), "and not saved again").toBe(4)
  expect(s.sent.map(request => dec(request.bytes))).toEqual(["A1,A2,A3"])
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  await s.controller.close()
})

it("the same when the editor names the revision before the browser refuses it", async () => {
  const s = open({ echo: true, writeDelay: 50 })
  s.storageFails(true)
  s.type("A2")
  await wait(SHEET_IDLE_MS - 100)
  expect(s.captures(), "one copy, no other after it").toBe(1)
  await wait(300)
  expect(s.captures(), "the save at its usual time").toBe(2)
  expect(s.last()).toMatchObject({ phase: "draft", reason: "storage" })
  await wait(STORAGE_RETRY_MS[0] - 400)
  expect(s.captures(), "no try before the one that waits").toBe(2)
  s.storageFails(false)
  await wait(600)
  expect(s.sent.map(request => dec(request.bytes))).toEqual(["A1,A2"])
  await wait(100)
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  await s.controller.close()
})

it("a slow write of a copy does not put the save off when the editor names the revision again", async () => {
  const s = open({ echo: true, writeDelay: 50 })
  s.type("A2")
  await wait(SHEET_IDLE_MS - 100)
  expect([s.captures(), s.left(), s.kept()]).toEqual([1, "A1,A2", true])
  await wait(300)
  expect(s.sent.map(request => dec(request.bytes))).toEqual(["A1,A2"])
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  await s.controller.close()
})

it("a slow write that succeeds is one copy and one save, however long nobody types", async () => {
  const s = open({ echo: true, writeDelay: 50 })
  s.type("A2")
  // Ten seconds, and the write of the save's own draft.
  await wait(SHEET_IDLE_MS + 56)
  await wait(50)
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  await wait(30_000)
  expect(s.captures(), "one copy and one save").toBe(2)
  expect(s.sent).toHaveLength(1)
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  await s.controller.close()
})

it("a new revision right after the save of another one is a change as ever", async () => {
  const s = open({ echo: true })
  s.type("A2")
  await wait(SHEET_IDLE_MS)
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  s.type("A3")
  expect(s.last()).toMatchObject({ phase: "dirty", dirty: true })
  await wait(6)
  expect(s.last(), "the saved revision named late").toMatchObject({ dirty: true })
  await wait(SHEET_IDLE_MS)
  expect(s.sent.map(request => dec(request.bytes))).toEqual(["A1,A2", "A1,A2,A3"])
  await s.controller.close()
})

it("a copy that finds space again brings the save with it, before its next try", async () => {
  const s = open({ word: true })
  s.storageFails(true)
  s.type("A2")
  await wait(WORD_IDLE_MS + 100)
  expect(s.last()).toMatchObject({ phase: "draft", reason: "storage" })
  s.storageFails(false)
  await wait(LOCAL_CAPTURE_MS + WORD_IDLE_MS)
  expect(s.sent.map(request => dec(request.bytes))).toEqual(["A1,A2"])
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  await s.controller.close()
})

it("while access is being confirmed a failing storage is not tried; the work is saved after that", async () => {
  const s = open()
  s.storageFails(true)
  s.type("A2")
  await wait(SHEET_IDLE_MS)
  const before = s.captures()
  s.controller.hold()
  await wait(0)
  s.storageFails(false)
  const held = s.captures()
  await wait(5 * 60_000)
  expect([held - before, s.captures() - held, s.sent.length]).toEqual([1, 0, 0])
  s.controller.release()
  await wait(STORAGE_RETRY_MS[2])
  expect(s.sent.map(request => dec(request.bytes))).toEqual(["A1,A2"])
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  await s.controller.close()
})
