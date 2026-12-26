// @vitest-environment node
// A Sheet beside a chat: the server put the person's save together with the agent's, and a cell written
// meanwhile was just being copied to this browser. That copy was made on the version before, without the
// agent's work, and it counted as the person's kept work although the editor had moved on.
// The real draft journal, so persist and confirm wait for each other; only the storage under it is faked.
import { createHash, webcrypto } from "node:crypto"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { openNativeDraftJournal } from "./native-draft"
import { createSingleEditorSave, LOCAL_CAPTURE_MS, NativeSaveError, type NativeSaveRequest, type NativeSaveState } from "./single-editor-save"

interface Row { id: string; snapshot: string; workbook: Blob }
const store = vi.hoisted(() => ({ rows: new Map<string, unknown>(), hold: undefined as Promise<void> | undefined, held: 0 }))
const storage = () => ({
  exclusive: true,
  load: vi.fn(async () => [...store.rows.values()]),
  put: vi.fn(async (row: { id: string }) => { if (store.hold) { store.held++; await store.hold } store.rows.set(row.id, row) }),
  remove: vi.fn(async (id: string) => { store.rows.delete(id) }),
  close: vi.fn(),
})
vi.mock("../document-queue", async importOriginal => ({
  ...await importOriginal<typeof import("../document-queue")>(),
  openDocumentDrafts: vi.fn(async () => storage()), purgeDocumentDrafts: vi.fn(), removeDocumentDraftRow: vi.fn(), registerDocumentDraftWriter: () => () => {},
}))
vi.mock("../protected-document-drafts", () => ({ openProtectedDocumentDrafts: vi.fn(async () => storage()) }))

const IDLE_MS = 10_000
// A workbook file starts as a ZIP does.
const enc = (text: string) => new TextEncoder().encode("PK\u0003\u0004" + text), dec = (bytes: Uint8Array) => new TextDecoder().decode(bytes).slice(4)
const sha = async (text: string) => "sha256:" + createHash("sha256").update(enc(text)).digest("hex")
// WebCrypto's digest finishes on Node's thread pool, outside the fake clock, so a slow runner could check
// before a capture was hashed. The same SHA-256, answered in a microtask, keeps every step on the fake
// clock (as in single-editor-save-deadline.test.ts).
const digest = async (_algorithm: string, data: Uint8Array) => { const hash = createHash("sha256").update(data).digest(); return hash.buffer.slice(hash.byteOffset, hash.byteOffset + hash.byteLength) }
const testCrypto = () => ({ getRandomValues: webcrypto.getRandomValues.bind(webcrypto), randomUUID: webcrypto.randomUUID.bind(webcrypto), subtle: { digest } })
beforeEach(() => { vi.stubGlobal("crypto", testCrypto()); store.rows.clear(); store.hold = undefined; store.held = 0; vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] }) })
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })
/** Time passes, and what it started ends. */
async function wait(ms: number) {
  await vi.advanceTimersByTimeAsync(ms)
  for (let i = 0; i < 20; i++) { await new Promise(resolve => setImmediate(resolve)); await vi.advanceTimersByTimeAsync(1) }
}
function gate() { let open!: () => void; const closed = new Promise<void>(resolve => { open = resolve }); return { closed, open } }

async function sheet() {
  const journal = await openNativeDraftJournal({ human: "h", workspace: "w", page: "p", applicationId: "gridcraft" })
  let text = "A1", revision = 0, captures = 0, answer: "503" | "merged" = "503", reply: Promise<void> | undefined
  const sent: NativeSaveRequest[] = [], states: NativeSaveState[] = [], kept: boolean[] = []
  const controller = createSingleEditorSave({
    workspaceId: "w", pageId: "p", applicationId: "gridcraft", format: "xlsx", enginePin: "e".repeat(64), baseVersion: "2", generation: "1", sessionId: "s",
    idleMs: IDLE_MS, reconcileBackoffMs: [500], journal,
    engine: { async snapshot() { captures++; return { bytes: enc(text), editorRevision: `doc:${revision}`, revision: `doc:${revision}`, captureId: `c${captures}`, format: "xlsx" } } },
    transport: {
      async save(request) {
        sent.push(request)
        if (answer === "503") throw new Error("HTTP 503")
        await reply
        // The agent stored version 3 meanwhile: both together are version 4.
        const { bytes: _bytes, attemptId, ...identity } = request, bytes = enc(dec(request.bytes) + "+agent"), hash = await sha(dec(bytes))
        return { kind: "merged", submitted: { attempt_id: attemptId, base_version: request.baseVersion, editor_revision: request.editorRevision, content_hash: request.contentHash },
          receipt: { ...identity, baseVersion: "3", version: "4", issuedBy: "crewship", durability: "node", phase: "committed", contentHash: hash, candidateHash: hash },
          head_content_hash: hash, bytes: Buffer.from(bytes).toString("base64"), overlap: [], agent_ranges: [], head_ranges: [] }
      },
      async reconcile() { throw new NativeSaveError("absent") },
    },
    // The editor takes the merged file and puts what was typed since the save back on top.
    async adoptMerged(save) { const merged = dec(save.bytes), dirty = text !== merged.replace("+agent", ""); text += "+agent"; revision++; return { nativeState: `doc:${revision}`, dirty } },
    onState(state) { states.push(state) }, onKept(value) { kept.push(value) },
  })
  return {
    controller, sent,
    type(cell: string) { text += "," + cell; revision++; controller.edited(`doc:${revision}`) },
    /** The next save is merged; its answer waits for the gate. */
    mergeAfter(open: Promise<void>) { answer = "merged"; reply = open },
    refuse() { answer = "503" },
    async row() {
      expect(store.rows.size).toBeLessThanOrEqual(1)
      const row = [...store.rows.values()][0] as Row | undefined
      return row && { text: dec(new Uint8Array(await row.workbook.arrayBuffer())), base: (JSON.parse(row.snapshot) as { baseVersion: string }).baseVersion }
    },
    last: () => states.at(-1)!, kept: () => kept.at(-1),
  }
}
/** 503 and then 410 for A2 and A3; the next try carries both and its answer is held. */
async function sentAgain(s: Awaited<ReturnType<typeof sheet>>) {
  s.type("A2")
  await wait(IDLE_MS)
  s.type("A3")
  await wait(500)
  const answer = gate()
  s.mergeAfter(answer.closed)
  await wait(IDLE_MS)
  expect(s.sent).toHaveLength(2)
  expect(dec(s.sent[1].bytes)).toBe("A1,A2,A3")
  return answer
}

it("a copy still being written when the merged version arrives is replaced by one on that version", async () => {
  const s = await sheet(), answer = await sentAgain(s)
  s.type("A4")
  const write = gate()
  store.hold = write.closed
  await wait(LOCAL_CAPTURE_MS)
  expect(store.held, "the copy of A4 is being written").toBe(1)
  answer.open()
  await wait(0)
  expect(s.controller.currentBase()).toBe("4")
  expect(s.kept(), "nothing on version 4 is in the browser yet").toBe(false)
  // The server refuses again, so only the copy can hold A4.
  s.refuse()
  store.hold = undefined
  write.open()
  await wait(2000)
  expect(s.last()).toMatchObject({ dirty: true })
  expect(await s.row()).toEqual({ text: "A1,A2,A3,A4+agent", base: "4" })
  expect(s.kept()).toBe(true)
  await s.controller.close()
})

it("a copy finished before the merged version arrives is replaced as well", async () => {
  const s = await sheet(), answer = await sentAgain(s)
  s.type("A4")
  await wait(LOCAL_CAPTURE_MS)
  expect(await s.row()).toEqual({ text: "A1,A2,A3,A4", base: "2" })
  expect(s.kept()).toBe(true)
  s.refuse()
  answer.open()
  await wait(2000)
  expect(s.controller.currentBase()).toBe("4")
  expect(await s.row()).toEqual({ text: "A1,A2,A3,A4+agent", base: "4" })
  expect(s.kept()).toBe(true)
  await s.controller.close()
})

it("work held back while access is checked is copied on the merged version once it is confirmed", async () => {
  const s = await sheet(), answer = await sentAgain(s)
  s.type("A4")
  await wait(LOCAL_CAPTURE_MS)
  s.controller.hold()
  s.refuse()
  answer.open()
  await wait(2000)
  expect(s.controller.currentBase()).toBe("4")
  expect(s.kept()).toBe(false)
  s.controller.release()
  await wait(LOCAL_CAPTURE_MS)
  expect(await s.row()).toEqual({ text: "A1,A2,A3,A4+agent", base: "4" })
  expect(s.kept()).toBe(true)
  await s.controller.close()
})

it("nothing written meanwhile: the merged version is saved and no copy is left or made", async () => {
  const s = await sheet(), answer = await sentAgain(s)
  answer.open()
  await wait(2000)
  expect(s.last()).toMatchObject({ phase: "saved", dirty: false })
  expect(await s.row()).toBeUndefined()
  await s.controller.close()
})
