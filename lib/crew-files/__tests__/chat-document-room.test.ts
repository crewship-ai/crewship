import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
vi.mock("@/lib/mooring/native-document-client", () => ({ releaseInitializedLease: async () => undefined }))

import { CHAT_DOCUMENT_ROOM_TRIES, forgetOpenedChatDocuments, openChatDocument } from "../chat-document"

const BUSY = "Too many artifact uploads are in progress. Nothing was saved; keep your draft and retry shortly."
/** The server's rule: 2 documents being made for a person, 4 in a workspace, one document for a file. */
function server({ full = false, makingMs = 3000 } = {}) {
  const making: string[] = [], pages = new Map<string, string>(), asked: { file: string; at: number }[] = []
  let made = 0
  api.fetch.mockImplementation((url: string, init: { signal?: AbortSignal }) => new Promise((resolve, reject) => {
    const [, person, file] = /chats\/([^/]+)\/attachments\/([^/]+)\/document/.exec(url)!
    init.signal?.addEventListener("abort", () => reject(init.signal!.reason), { once: true })
    asked.push({ file, at: Date.now() })
    const reply = (body: unknown, status: number, headers = {}) => resolve(new Response(JSON.stringify(body), { status, headers }))
    const page = pages.get(file)
    if (page) return reply({ page_id: page, application: "wordcraft" }, 200)
    if (full || making.length >= 4 || making.filter(p => p === person).length >= 2) return reply({ code: "artifact_storage_busy", error: BUSY }, 503, { "Retry-After": "5" })
    making.push(person)
    setTimeout(() => { making.splice(making.indexOf(person), 1); pages.set(file, `page-${++made}`); reply({ page_id: pages.get(file), application: "wordcraft" }, 201) }, makingMs)
  }))
  return { asked, made: () => made, of: (file: string) => asked.filter(a => a.file === file) }
}
const open = (person: string, file: string, more: { signal?: AbortSignal; onWaiting?: () => void } = {}) => openChatDocument({ workspaceId: "ws", agentId: "a", chatId: person, attachmentId: file, ...more })

beforeEach(() => { vi.useFakeTimers(); api.fetch.mockReset(); forgetOpenedChatDocuments() })
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks() })

describe("chat files opened when the server has no room", () => {
  it("one person opens three at once: all three open, each made once", async () => {
    const s = server(), waiting = vi.fn()
    const all = Promise.all(["f1", "f2", "f3"].map(f => open("p1", f, { onWaiting: () => waiting(f) })))
    await vi.advanceTimersByTimeAsync(20_000)
    const opened = await all
    expect(opened.every(o => "pageId" in o)).toBe(true)
    expect(new Set(opened.map(o => "pageId" in o && o.pageId)).size).toBe(3)
    expect(s.made()).toBe(3)
    expect(waiting.mock.calls).toEqual([["f3"]])
    // Not before the server said, and not much later.
    const [first, second] = s.of("f3").map(a => a.at)
    expect(second - first).toBeGreaterThanOrEqual(5000)
    expect(second - first).toBeLessThanOrEqual(7500)
  })

  it("five people open at once: everyone's opens, each made once", async () => {
    const s = server()
    const all = Promise.all(["p1", "p2", "p3", "p4", "p5"].map(p => open(p, `file-of-${p}`)))
    await vi.advanceTimersByTimeAsync(20_000)
    expect((await all).every(o => "pageId" in o)).toBe(true)
    expect(s.made()).toBe(5)
  })

  it("those refused together do not come back together", async () => {
    const s = server({ full: true })
    let n = 0
    vi.spyOn(Math, "random").mockImplementation(() => [0, 0.5, 0.99][n++ % 3])
    const stop = new AbortController()
    const all = Promise.allSettled(["p1", "p2", "p3"].map(p => open(p, `file-of-${p}`, { signal: stop.signal })))
    await vi.advanceTimersByTimeAsync(7600)
    const back = s.asked.slice(3).map(a => a.at)
    expect(back).toHaveLength(3)
    expect(new Set(back).size).toBe(3)
    stop.abort(); await all
  })

  it("room that never comes ends after a set number of tries, offers another, and speaks of no draft", async () => {
    const s = server({ full: true })
    const one = open("p1", "f1")
    await vi.advanceTimersByTimeAsync(120_000)
    const refused = await one
    expect(refused).toMatchObject({ code: "artifact_storage_busy", retry: true })
    expect("reason" in refused && refused.reason).not.toMatch(/draft|saved|upload/i)
    expect(s.asked).toHaveLength(CHAT_DOCUMENT_ROOM_TRIES + 1)
  })

  it("stops asking once the file is closed", async () => {
    const s = server({ full: true }), closed = new AbortController()
    const one = expect(open("p1", "f1", { signal: closed.signal })).rejects.toBeDefined()
    await vi.advanceTimersByTimeAsync(1000)
    closed.abort()
    await one
    await vi.advanceTimersByTimeAsync(60_000)
    expect(s.asked).toHaveLength(1)
  })
})
