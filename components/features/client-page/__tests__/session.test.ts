import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { ClientAppInfo } from "../api"
import { clientCollections } from "../collections"
import { answerForms, ClientSession } from "../session"

const APP = (forms: string[]) => JSON.stringify({ schema_version: 1, title: "Garden", screens: [{ id: "a", title: "A", blocks: forms.map(id => ({ id, type: "form", title: id, answers: true, fields: [{ name: "style", label: "Style", kind: "text" }] })) }] })
const info = (release: number, forms = ["wishes"]): ClientAppInfo => ({
  name: "Garden", shared_by: "Acme", release, version: release, files: [{ path: "app.json", content: APP(forms), media_type: "application/json" }], attachments: [], forms,
  viewer: { kind: "client", name: "Jana", can_answer: true }, expires_at: "2027-01-21T00:00:00Z",
})
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
const answers = { form: "wishes", revision: 0, draft: null, sent: null }
let server: (path: string, init: RequestInit) => Response
const ended = vi.fn()
beforeEach(() => {
  vi.useFakeTimers()
  vi.stubGlobal("fetch", vi.fn(async (path: string, init: RequestInit = {}) => path.endsWith("/messages") ? json({ messages: [] }) : server(path.replace("/api/v1/client/c1/", ""), init)))
})
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); ended.mockReset() })
const settle = () => vi.advanceTimersByTimeAsync(0)
const typed = async (session: ClientSession, text: string) => {
  const form = session.form(answerForms(session.read().check.app!)[0])
  form.start(); await settle()
  form.write("style", text)
  return form
}

describe("the data of a client", () => {
  it("ticks each task in its own list, also when two lists share where that is kept", () => {
    const row = (id: string, done_in?: string[]) => ({ id, value: { name: id }, done_in })
    const out = clientCollections({ release: 1, collections: [{ collection: "now", documents: [row("#1", ["done"]), row("#2"), row("#10")] }, { collection: "later", documents: [row("#1"), row("#2", ["done"]), row("total")] }] })
    const ids = (name: string) => out.get(name)!.documents.map(item => item.id)
    expect(ids("done")).toEqual([ids("now")[0], ids("later")[1]])
    expect([...ids("now")].sort()).toEqual(ids("now"))
    expect(ids("later")[2]).toBe("total")
  })

  it("keeps the photos of a row, and their addresses apart from it", async () => {
    const copy = (n: string) => ({ sha256: n.repeat(64), width: 4, height: 3, url: `/api/v1/client/c1/photos/${n}` })
    const photo = { alt: "Birches", media_type: "image/jpeg", large: copy("a"), small: copy("b") }
    server = () => json({ release: 1, collections: [{ collection: "diary", documents: [{ id: "#1", value: { title: "Monday" }, photos: [photo, null] }, { id: "#2", value: {} }] }] })
    const session = new ClientSession("c1", info(1), ended)
    await session.refresh()
    const { data, photos } = session.read()
    const rows = data.state === "ready" ? data.collections.get("diary")!.documents : []
    expect(rows[0].photos).toMatchObject([{ alt: "Birches", small: { sha256: "b".repeat(64) } }, null])
    expect(JSON.stringify(rows)).not.toContain("/api/v1")
    expect(rows[1]).not.toHaveProperty("photos")
    expect(Object.fromEntries(photos)).toEqual({ ["a".repeat(64)]: "/api/v1/client/c1/photos/a", ["b".repeat(64)]: "/api/v1/client/c1/photos/b" })
    session.stop()
  })
})

describe("an open link", () => {
  it("never draws the rows of one release in the App of another", async () => {
    server = path => path === "data" ? json({ release: 2, collections: [] }) : json({ code: "server_error" }, 500)
    const session = new ClientSession("c1", info(1), ended)
    await session.refresh()
    expect(session.read()).toMatchObject({ info: { release: 1 }, data: { state: "loading" } })
    server = path => path === "data" ? json({ release: 2, collections: [] }) : json(info(2))
    await session.refresh()
    expect(session.read()).toMatchObject({ info: { release: 2 }, data: { state: "ready" } })
  })

  it("asks less often when anyone may have it open", async () => {
    const reads = vi.fn(() => json({ release: 1, collections: [] }))
    server = reads
    const session = new ClientSession("c1", { ...info(1, []), viewer: { kind: "public", name: "", can_answer: false } }, ended)
    const stop = session.start()
    await settle()
    await vi.advanceTimersByTimeAsync(89_000)
    expect(reads).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(62_000)
    expect(reads).toHaveBeenCalledTimes(2)
    stop(); session.stop()
  })

  it("does not let all public pages ask at the same moment", async () => {
    const asked: number[] = []
    for (const random of [0, 0.999]) {
      vi.spyOn(Math, "random").mockReturnValue(random)
      const reads = vi.fn(() => json({ release: 1, collections: [] }))
      server = reads
      const session = new ClientSession("c1", { ...info(1, []), viewer: { kind: "public", name: "", can_answer: false } }, ended)
      const stop = session.start()
      await settle()
      await vi.advanceTimersByTimeAsync(100_000)
      asked.push(reads.mock.calls.length)
      stop(); session.stop()
    }
    vi.mocked(Math.random).mockRestore()
    expect(asked).toEqual([2, 1])
  })

  it("asks at once when somebody comes back to the page, so a link that ended is gone", async () => {
    server = () => json({ release: 1, collections: [] })
    const session = new ClientSession("c1", { ...info(1, []), viewer: { kind: "public", name: "", can_answer: false } }, ended)
    const stop = session.start()
    await settle()
    server = () => json({ code: "client_link_unavailable" }, 404)
    document.dispatchEvent(new Event("visibilitychange"))
    await settle()
    expect(ended).toHaveBeenCalledTimes(1)
    stop()
  })

  it("hands over only the unsent answers when the link ends", async () => {
    server = path => path === "data" ? json({ release: 1, collections: [] }) : json(answers)
    const session = new ClientSession("c1", info(1), ended)
    const stop = session.start()
    await typed(session, "Wild")
    server = () => json({ code: "client_link_unavailable" }, 404)
    await vi.advanceTimersByTimeAsync(2000)
    expect(ended.mock.calls).toEqual([[["Wild"]]])
    const asked = vi.mocked(fetch).mock.calls.length
    await vi.advanceTimersByTimeAsync(120_000)
    expect(vi.mocked(fetch).mock.calls.length).toBe(asked)
    stop()
  })

  it("keeps the rows and says so when the connection is lost", async () => {
    server = () => json({ release: 1, collections: [{ collection: "a", documents: [] }] })
    const session = new ClientSession("c1", info(1), ended)
    await session.refresh()
    server = () => { throw new TypeError("network") }
    await session.refresh()
    expect(session.read()).toMatchObject({ lost: true, data: { state: "ready" } })
    expect(ended).not.toHaveBeenCalled()
  })

  it("leaves unsent answers to copy when their form is gone from the App", async () => {
    server = () => json(answers)
    const session = new ClientSession("c1", info(1), ended)
    await typed(session, "Wild")
    server = path => path === "data" ? json({ release: 2, collections: [] }) : json(info(2, ["other"]))
    await session.refresh()
    expect(session.read().left).toEqual(["Wild"])
    expect(session.unsaved()).toBe(false)
  })

  it("leaves an unsent answer to copy when only its question is gone", async () => {
    server = () => json(answers)
    const session = new ClientSession("c1", info(1), ended)
    await typed(session, "Wild")
    const next = info(2)
    next.files[0].content = next.files[0].content.replaceAll('"style"', '"colour"')
    server = (path, init) => path === "data" ? json({ release: 2, collections: [] }) : path === "app" ? json(next) : init.method === "PUT" ? json({ ...answers, revision: 1 }) : json(answers)
    await session.refresh()
    expect(session.read().left).toEqual(["Wild"])
    await session.save()
    expect(session.read().left).toEqual(["Wild"])
    session.end()
    expect(ended.mock.calls).toEqual([[["Wild"]]])
  })

  it("shows what a draft has left over on the next visit", async () => {
    server = () => json({ ...answers, revision: 2, draft: { old_question: "Wild" } })
    const session = new ClientSession("c1", info(2), ended)
    session.form(answerForms(session.read().check.app!)[0]).start()
    await settle()
    expect(session.read().left).toEqual(["Wild"])
    session.stop()
  })

  it("saves with the release on screen and the header of this page", async () => {
    server = () => json(answers)
    const session = new ClientSession("c1", info(5), ended)
    await typed(session, "Wild")
    await session.save(true)
    const [path, init] = vi.mocked(fetch).mock.lastCall!
    expect([path, init!.method, init!.keepalive, JSON.parse(String(init!.body))]).toEqual(["/api/v1/client/c1/forms/wishes", "PUT", true, { release: 5, revision: 0, values: { style: "Wild" } }])
    expect(init!.headers).toMatchObject({ "X-Crewship-Client": "1" })
  })
})
