// @vitest-environment node
// The server keeps at most eight attempts it has said "never stored" about while a document stays open at one
// version. A network that lets the questions through but not the saves used them up in some twenty seconds: the
// ninth attempt was neither stored nor given up, and the editor asked about it for as long as it stayed open.
// The page's own client and its save pipeline, against a small model of the server's rules.
import { createHash, webcrypto } from "node:crypto"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { createNativeDocumentClient } from "./native-document-client"
import type { NativeDraft } from "./native-draft"
import { createSingleEditorSave, NativeSaveError, type NativeSaveState } from "./single-editor-save"

const LIMIT = 8, MINUTE = 60_000
const digest = async (_algorithm: string, data: Uint8Array) => { const hash = createHash("sha256").update(data).digest(); return hash.buffer.slice(hash.byteOffset, hash.byteOffset + hash.byteLength) }
beforeEach(() => {
  vi.stubGlobal("crypto", { getRandomValues: webcrypto.getRandomValues.bind(webcrypto), randomUUID: webcrypto.randomUUID.bind(webcrypto), subtle: { digest } })
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] })
})
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })
async function wait(ms: number) {
  for (let left = ms; left > 0; left -= 500) {
    await vi.advanceTimersByTimeAsync(Math.min(500, left))
    for (let i = 0; i < 6; i++) await new Promise(resolve => setImmediate(resolve))
  }
}

type Body = { attemptId: string; baseVersion: string; editorRevision: string; contentHash: string; bytes: string; [key: string]: unknown }
const LASTING = {
  quota: [413, { error: "no room", code: "quota" }],
  "too large": [413, { error: "too large" }],
  "would lose something": [422, { error: "fidelity", code: "fidelity_loss" }],
} as const
type Saves = keyof typeof LASTING | "engine is prepared" | "arrive" | "are refused" | "never arrive" | "fail slowly" | "lose their answer"

async function word({ namesLimit = true } = {}) {
  let saves: Saves = "arrive", lease = true, text = "", revision = 0
  const stored: { attempt: string; text: string }[] = [], retired = new Set<string>(), receipts = new Map<string, object>()
  const tried: string[] = [], at: number[] = [], ended: number[] = [], asked: { attempt: string; status: number }[] = []
  const reply = (status: number, body: object) => new Response(JSON.stringify(body), { status })
  const conflict = () => reply(409, { error: "native document or lease changed; keep the local draft", code: "conflict" })
  let lastBody: Body | undefined
  /** Stores an attempt once, however often it arrives. */
  function commit({ bytes, attemptId, ...identity }: Body): boolean {
    if (receipts.has(attemptId)) return true
    if (retired.has(attemptId) || identity.baseVersion !== String(stored.length + 1)) return false
    stored.push({ attempt: attemptId, text: Buffer.from(bytes, "base64").toString() })
    receipts.set(attemptId, { ...identity, version: String(stored.length + 1), durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: identity.contentHash })
    retired.clear()
    return true
  }
  const client = createNativeDocumentClient({
    workspaceId: "w", pageId: "p",
    async fetch(input, init) {
      const url = String(input)
      if (!url.includes("/document/")) return reply(201, { session_token: "b".repeat(64), session_id: "s", application_id: "wordcraft", page_id: "p" })
      const body = JSON.parse(String(init?.body)) as Body, id = body.attemptId
      if (url.includes("/document/reconcile")) {
        const answer = receipts.has(id) ? reply(200, receipts.get(id)!)
          : !lease ? conflict()
          : retired.has(id) || retired.size < LIMIT ? (retired.add(id), reply(410, { error: "never" }))
          : reply(409, { error: "not known", code: namesLimit ? "attempt_limit" : "conflict" })
        asked.push({ attempt: id, status: answer.status })
        return answer
      }
      tried.push(id); at.push(Date.now()); lastBody = body
      if (saves === "fail slowly") await new Promise(resolve => setTimeout(resolve, 8000))
      ended.push(Date.now())
      if (saves === "never arrive" || saves === "fail slowly") throw new TypeError("Failed to fetch")
      if (!lease || retired.has(id)) return conflict()
      if (saves in LASTING) { const [status, body] = LASTING[saves as keyof typeof LASTING]; return reply(status, body) }
      if (saves === "engine is prepared") return new Response(JSON.stringify({ error: "wait", code: "craft_engine_preparing" }), { status: 503, headers: { "Retry-After": "40" } })
      if (saves === "are refused" || !commit(body)) return conflict()
      if (saves === "lose their answer") throw new TypeError("Failed to fetch")
      return reply(200, receipts.get(id)!)
    },
  })
  await client.open(new AbortController().signal)
  let row: NativeDraft | undefined
  const states: NativeSaveState[] = []
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: "wordcraft", enginePin: "engine", baseVersion: "1", generation: "1", sessionId: "s",
    journal: {
      async persist(draft) { row = draft }, async confirm(draft) { if (row?.editorRevision === draft.editorRevision) row = undefined },
      async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {},
    },
    engine: { async snapshot() { return { bytes: new TextEncoder().encode(text), editorRevision: `doc:${revision}`, nativeState: `doc:${revision}` } }, async validate() {} },
    transport: { save: (request, signal) => client.save(request, signal), reconcile: (request, signal) => client.reconcile(request, signal) },
    onState(state) { states.push(state) },
  })
  return {
    controller, states, stored, retired, tried, at, ended, asked,
    type(value: string) { text += value; revision++; controller.edited(`doc:${revision}`) },
    saves(value: Saves) { saves = value }, loseLease() { lease = false },
    /** The request that seemed lost reaches the server after all. */
    lateArrival() { expect(commit(lastBody!)).toBe(true) },
    last: () => states.at(-1)!, draft: () => row && new TextDecoder().decode(row.bytes),
    /** The network keeps the saves away and lets the questions through, until the server remembers no more of them. */
    async outage() {
      saves = "never arrive"
      this.type("typed in the outage")
      for (let i = 0; i < 900 && !asked.some(question => question.status === 409); i++) await wait(1000)
      expect(asked.filter(question => question.status === 410)).toHaveLength(LIMIT)
      expect(asked.at(-1)).toEqual({ attempt: tried[LIMIT], status: 409 })
      expect(stored).toEqual([])
    },
  }
}

describe("more lost saves than the server remembers", () => {
  it("are over with the outage: the work is stored, once, with nobody pressing anything", async () => {
    const s = await word()
    await s.outage()
    s.saves("arrive")
    await wait(2 * MINUTE)
    expect(s.stored.map(version => version.text)).toEqual(["typed in the outage"])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("go on as the one attempt nobody knows about, never as a new one", async () => {
    const s = await word()
    await s.outage()
    await wait(5 * MINUTE)
    s.saves("arrive"); await wait(2 * MINUTE)
    expect(new Set(s.tried).size).toBe(LIMIT + 1)
    expect(s.stored).toEqual([{ attempt: s.tried[LIMIT], text: "typed in the outage" }])
    // Rare while nothing gets through: this is no second autosave.
    expect(s.tried.length).toBeLessThan(LIMIT + 14)
    await s.controller.close()
  })

  it("are stored once when the answer to that attempt is lost as well", async () => {
    const s = await word()
    await s.outage()
    s.saves("lose their answer"); await wait(3 * MINUTE)
    expect(s.stored.map(version => version.text)).toEqual(["typed in the outage"])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it.each(["before", "after"] as const)("are stored once when the first request of that attempt arrives after all, %s the next one", async order => {
    const s = await word()
    await s.outage()
    if (order === "before") s.lateArrival()
    s.saves("arrive"); await wait(2 * MINUTE)
    if (order === "after") s.lateArrival()
    await wait(2 * MINUTE)
    expect(s.stored).toEqual([{ attempt: s.tried[LIMIT], text: "typed in the outage" }])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it.each(["the server took it back", "the page was told"] as const)("send nothing once the edit access is gone: %s", async how => {
    const s = await word()
    await s.outage()
    s.loseLease(); if (how === "the page was told") await s.controller.revokeWrite()
    const sent = s.tried.length
    s.saves("arrive"); void s.controller.save().catch(() => {}); await wait(5 * MINUTE)
    expect(s.tried).toHaveLength(sent)
    expect(s.stored).toEqual([])
    expect(s.draft()).toBe("typed in the outage")
    await s.controller.close()
  })

  it("wait longer from one to the next, up to a minute", async () => {
    const s = await word()
    await s.outage()
    const gaps = s.at.slice(1).map((at, i) => at - s.at[i]!)
    expect(gaps[0]).toBeLessThan(5000)
    for (const [i, least] of [[1, 10_000], [2, 30_000], [3, MINUTE], [LIMIT - 1, MINUTE]] as const) expect(gaps[i]).toBeGreaterThanOrEqual(least)
    await s.controller.close()
  })

  it("stay an open question when the repeat is refused: the first request may still arrive", async () => {
    const s = await word()
    await s.outage()
    s.saves("are refused")
    const sent = s.tried.length, said = s.states.length
    await wait(3 * MINUTE)
    expect(s.tried.length).toBeGreaterThan(sent)
    // Not "somebody else changed the document": nobody knows that.
    expect(new Set(s.states.slice(said).map(state => state.phase))).toEqual(new Set(["saving", "uncertain"]))
    s.lateArrival(); s.saves("arrive"); s.type(", and after it"); await wait(2 * MINUTE)
    expect(s.stored.map(version => version.text)).toEqual(["typed in the outage", "typed in the outage, and after it"])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  describe.each(Object.keys(LASTING) as (keyof typeof LASTING)[])("the repeat is refused for good: %s", refusal => {
    async function refused() {
      const s = await word()
      await s.outage()
      const before = s.tried.length
      s.saves(refusal)
      for (let i = 0; i < 180 && s.tried.length === before; i++) await wait(1000)
      expect(s.tried).toHaveLength(before + 1)
      return s
    }
    it("nothing but a press sends it again, while the question goes on", async () => {
      const s = await refused(), sent = s.tried.length, asked = s.asked.length
      await wait(10 * MINUTE)
      s.controller.setOffline(true); await wait(MINUTE); s.controller.setOffline(false)
      await s.controller.reconcile(); s.controller.trySoon(); await wait(MINUTE)
      s.type(", and after it"); await wait(MINUTE)
      await s.controller.flush().catch(() => {}); await wait(MINUTE)
      expect(s.tried).toHaveLength(sent)
      expect(s.asked.length).toBeGreaterThan(asked + 8)
      expect(s.last()).toMatchObject({ phase: "uncertain", dirty: true, refused: { reason: refusal === "quota" ? "quota" : refusal === "too large" ? "too_large" : "fidelity_loss" } })
      expect(s.draft()).toBe("typed in the outage, and after it")
      // One press is one try, and no leave for the ones after it.
      void s.controller.save().catch(() => {}); await wait(10 * MINUTE)
      expect(s.tried).toHaveLength(sent + 1)
      s.saves("arrive"); await wait(5 * MINUTE)
      expect(s.tried).toHaveLength(sent + 1)
      void s.controller.save().catch(() => {}); await wait(MINUTE)
      expect(new Set(s.tried.slice(LIMIT, sent + 2)).size).toBe(1)
      expect(s.stored.map(version => version.text)).toEqual(["typed in the outage", "typed in the outage, and after it"])
      expect(s.last()).toEqual({ phase: "saved", dirty: false })
      await s.controller.close()
    })
    it("the first request arriving after all still counts, and what was typed since is saved after it", async () => {
      const s = await refused()
      s.type(", and after it"); await wait(5 * MINUTE)
      s.lateArrival(); s.saves("arrive"); await wait(2 * MINUTE)
      expect(s.stored.map(version => version.text)).toEqual(["typed in the outage", "typed in the outage, and after it"])
      expect(s.last()).toEqual({ phase: "saved", dirty: false })
      await s.controller.close()
    })
    it("given up by the server after all, the refusal is said and nothing goes by itself", async () => {
      const s = await refused(), sent = s.tried.length
      s.retired.clear(); await wait(10 * MINUTE)
      expect(s.asked.at(-1)!.status).toBe(410)
      expect(s.tried).toHaveLength(sent)
      expect(s.last()).toMatchObject({ phase: "draft", dirty: true, reason: { quota: "quota", "too large": "document_too_large", "would lose something": "fidelity_loss" }[refusal] })
      s.saves("arrive"); void s.controller.save().catch(() => {}); await wait(5000)
      expect(s.stored.map(version => version.text)).toEqual(["typed in the outage"])
      await s.controller.close()
    })
  })

  it("ask again before each try while the engine is being prepared, and send nothing once the network is gone", async () => {
    const s = await word()
    await s.outage()
    const before = s.tried.length
    s.saves("engine is prepared"); await wait(3 * MINUTE)
    const sent = s.tried.length
    expect(sent).toBeGreaterThan(before + 1)
    for (let i = before + 1; i < sent; i++) expect(s.at[i]! - s.ended[i - 1]!).toBeGreaterThanOrEqual(40_000)
    s.controller.setOffline(true); await wait(5 * MINUTE)
    expect(s.tried).toHaveLength(sent)
    s.controller.setOffline(false); s.saves("arrive"); await wait(2 * MINUTE)
    expect(s.stored).toEqual([{ attempt: s.tried[LIMIT], text: "typed in the outage" }])
    await s.controller.close()
  })

  it("is not sent sooner than the server asked while its engine is being prepared, whatever comes back", async () => {
    const s = await word()
    await s.outage()
    const before = s.tried.length
    s.saves("engine is prepared")
    for (let i = 0; i < 180 && s.tried.length === before; i++) await wait(1000)
    const sent = s.tried.length
    for (let i = 0; i < 3; i++) { await wait(10_000); void s.controller.reconcile() }
    expect(s.tried).toHaveLength(sent)
    await s.controller.close()
  })

  it("leaving the editor asks, and sends nothing sooner than the server allowed", async () => {
    const s = await word()
    await s.outage()
    s.saves("engine is prepared")
    const before = s.tried.length
    void s.controller.save().catch(() => {}); await wait(2000)
    expect(s.tried).toHaveLength(before + 1)
    const asked = s.asked.length
    for (let i = 0; i < 5; i++) { void s.controller.flush().catch(() => {}); await wait(1000) }
    expect(s.asked.length).toBeGreaterThan(asked)
    expect(s.tried).toHaveLength(before + 1)
    expect(s.last().refused).toBeUndefined()
  })
  it("count the wait from the end of a request that took long", async () => {
    const s = await word()
    await s.outage()
    s.saves("fail slowly"); await wait(6 * MINUTE)
    expect(s.tried.length).toBeGreaterThan(LIMIT + 3)
    for (let i = LIMIT + 1; i < s.tried.length; i++) expect(s.at[i]! - s.ended[i - 1]!).toBeGreaterThanOrEqual(MINUTE)
    await s.controller.close()
  })

  it("send nothing while the browser is offline, and that attempt when it is back", async () => {
    const s = await word()
    await s.outage()
    const sent = s.tried.length
    s.saves("arrive"); s.controller.setOffline(true); await wait(5 * MINUTE)
    void s.controller.save().catch(() => {}); await wait(MINUTE)
    expect(s.tried).toHaveLength(sent)
    s.controller.setOffline(false); await wait(2 * MINUTE)
    expect(s.stored).toEqual([{ attempt: s.tried[LIMIT], text: "typed in the outage" }])
    await s.controller.close()
  })

  it("never send an attempt the server gave up", async () => {
    const s = await word()
    await s.outage()
    s.saves("arrive"); await wait(2 * MINUTE)
    for (const attempt of s.asked.filter(question => question.status === 410).map(question => question.attempt))
      expect(s.tried.filter(id => id === attempt)).toHaveLength(1)
    await s.controller.close()
  })

  it("take a press at once", async () => {
    const s = await word()
    await s.outage()
    s.saves("arrive")
    void s.controller.save().catch(() => {}); await wait(1000)
    expect(s.stored.map(version => version.text)).toEqual(["typed in the outage"])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })

  it("leave what was typed while waiting for the save after it", async () => {
    const s = await word()
    await s.outage()
    s.type(", and after it"); await wait(5000)
    expect(s.last().dirty).toBe(true)
    s.saves("arrive"); await wait(2 * MINUTE)
    expect(s.stored.map(version => version.text)).toEqual(["typed in the outage", "typed in the outage, and after it"])
    expect(s.last()).toEqual({ phase: "saved", dirty: false })
    await s.controller.close()
  })
})

describe("an unknown outcome that is no full memory sends nothing, as before", () => {
  it("when the edit access is gone", async () => {
    const s = await word()
    s.saves("never arrive"); s.loseLease()
    s.type("typed"); await wait(1000)
    const sent = s.tried.length
    s.saves("arrive"); await wait(5 * MINUTE)
    expect(s.tried).toHaveLength(sent)
    expect(s.asked.every(question => question.status === 409)).toBe(true)
    expect(s.last()).toMatchObject({ phase: "uncertain", dirty: true })
    expect(s.draft()).toBe("typed")
    await s.controller.close()
  })

  it("when an older server does not name the limit", async () => {
    const s = await word({ namesLimit: false })
    await s.outage()
    const sent = s.tried.length
    s.saves("arrive"); await wait(5 * MINUTE)
    expect(s.tried).toHaveLength(sent)
    expect(s.last()).toMatchObject({ phase: "uncertain", dirty: true })
    expect(s.draft()).toBe("typed in the outage")
    await s.controller.close()
  })
})

describe("the same attempt of a document over 8 MiB", () => {
  it.each(["the network fails", "the engine is prepared"] as const)("is a whole transfer: a minute between two of them, whatever asks, but at once for a press (%s)", async how => {
    const sent: { at: number; attempt: string }[] = [], failure = { up: false }
    let edited = 0
    const bytes = new Uint8Array(9 << 20).fill(7), states: NativeSaveState[] = []
    const controller = createSingleEditorSave({
      workspaceId: "w", pageId: "p", applicationId: "wordcraft", enginePin: "engine", baseVersion: "1", generation: "1", sessionId: "s",
      journal: { async persist() {}, async confirm() {}, async recovery() { return [] }, onRetire() { return () => {} }, async close() {}, async revokeRead() {}, async discardRecovered() {} },
      engine: { async snapshot() { return { bytes, editorRevision: `doc:${edited}`, nativeState: `doc:${edited}` } }, async validate() {} },
      transport: {
        async save({ bytes: _bytes, attemptId, ...identity }) {
          sent.push({ at: Date.now(), attempt: attemptId! })
          if (!failure.up) throw how === "the engine is prepared" && sent.length > 1 ? new NativeSaveError("preparing", undefined, 5000) : new TypeError("Failed to fetch")
          return { ...identity, version: "2", durability: "node", issuedBy: "crewship", phase: "committed", candidateHash: identity.contentHash }
        },
        async reconcile() { throw new NativeSaveError("attempt_limit") },
      },
      onState(state) { states.push(state) },
    })
    edited++; controller.edited("doc:1")
    for (let i = 0; i < 20; i++) { await wait(15_000); void (i % 2 ? controller.reconcile() : controller.flush().catch(() => {})) }
    expect(sent.length).toBeGreaterThan(2)
    for (let i = 1; i < sent.length; i++) expect(sent[i]!.at - sent[i - 1]!.at).toBeGreaterThanOrEqual(MINUTE)
    expect(new Set(sent.map(request => request.attempt)).size).toBe(1)
    failure.up = true
    const before = sent.length
    void controller.save().catch(() => {}); await wait(1000)
    expect(sent).toHaveLength(before + 1)
    expect(states.at(-1)).toEqual({ phase: "saved", dirty: false })
    await controller.close()
  })
})
