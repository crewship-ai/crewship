import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

import { REFRESH_CHANNEL, _resetRefreshInflightForTesting, apiFetch, tryRefresh } from "@/lib/api-fetch"
import { setWorkspaceRequestSession } from "@/lib/workspace-availability"

// A refresh that one account started must not decide about the next one signed in on the same page.
const URL_ = "/api/v1/workspaces"
const expiredCookie = () => new Response(JSON.stringify({ error: "session_expired" }), { status: 401 })
const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

let refreshes: ((response: Response) => void)[]
let answers: Response[]
let sent: number
const ended = vi.fn()
let posted: ReturnType<typeof vi.spyOn>

function fakeLocks() {
  let tail: Promise<unknown> = Promise.resolve()
  return { request: (_name: string, _options: unknown, run: () => Promise<unknown>) => (tail = tail.then(run, run)) }
}

beforeEach(() => {
  refreshes = []
  answers = []
  sent = 0
  ended.mockReset()
  _resetRefreshInflightForTesting()
  setWorkspaceRequestSession("alice")
  vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL) => {
    if (String(input).endsWith("/api/auth/token/refresh")) return new Promise<Response>((resolve) => { refreshes.push(resolve) })
    sent++
    return Promise.resolve(answers.shift()!)
  }))
  window.addEventListener("auth:session-expired", ended)
  posted = vi.spyOn(BroadcastChannel.prototype, "postMessage")
})
afterEach(() => {
  window.removeEventListener("auth:session-expired", ended)
  setWorkspaceRequestSession(null)
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

const endings = () => posted.mock.calls.filter(([message]: unknown[]) => (message as { type?: string }).type === "session-expired")

describe.each(["without Web Locks", "with Web Locks"])("a refresh across a change of account, %s", (kind) => {
  beforeEach(() => { vi.stubGlobal("navigator", { ...(kind === "with Web Locks" ? { locks: fakeLocks() } : {}) }) })

  it("does not end the new session with the outcome of the one before", async () => {
    answers = [expiredCookie(), expiredCookie(), Response.json(["bob"])]
    const ofAlice = apiFetch(URL_)
    await settle()
    expect(refreshes).toHaveLength(1)

    setWorkspaceRequestSession("bob")
    const ofBob = apiFetch(URL_)
    await settle()
    refreshes[0](expiredCookie())
    await settle()
    expect((await ofAlice).status).toBe(401)
    expect(ended).not.toHaveBeenCalled()

    expect(refreshes).toHaveLength(2)
    refreshes[1](new Response("{}"))
    expect(await (await ofBob).json()).toEqual(["bob"])
    expect(ended).not.toHaveBeenCalled()
    expect(endings()).toEqual([])
  })

  it("does not repeat a request of the account before under the new one", async () => {
    answers = [expiredCookie(), Response.json(["bob"])]
    const ofAlice = apiFetch("/api/v1/me/preferences", { method: "PUT", body: "{}" })
    await settle()
    setWorkspaceRequestSession("bob")
    refreshes[0](new Response("{}"))
    expect((await ofAlice).status).toBe(401)
    expect(sent).toBe(1)
  })

  it("ends the new session when its own refresh is refused", async () => {
    answers = [expiredCookie(), expiredCookie()]
    void apiFetch(URL_)
    await settle()
    setWorkspaceRequestSession("bob")
    const ofBob = apiFetch(URL_)
    await settle()
    refreshes[0](new Response("{}"))
    await settle()
    refreshes[1](expiredCookie())
    expect((await ofBob).status).toBe(401)
    expect(ended).toHaveBeenCalledOnce()
    expect(endings()).toHaveLength(1)
  })

  it.each(["session_expired", "session_revoked"])("lets a first answer that comes after the change decide nothing: %s", async (error) => {
    let answer!: (response: Response) => void
    answers = [new Promise<Response>((resolve) => { answer = resolve }) as unknown as Response, Response.json("bob")]
    const ofAlice = apiFetch("/api/v1/me/preferences", { method: "PUT", body: "{}" })
    await settle()
    setWorkspaceRequestSession("bob")
    answer(new Response(JSON.stringify({ error }), { status: 401 }))
    await settle()
    refreshes[0]?.(new Response("{}"))
    expect((await ofAlice).status).toBe(401)
    expect([refreshes.length, sent, endings().length]).toEqual([0, 1, 0])
    expect(ended).not.toHaveBeenCalled()
  })

  it("still shares one refresh among the requests of one account", async () => {
    answers = [expiredCookie(), expiredCookie(), expiredCookie(), Response.json(1), Response.json(1), Response.json(1)]
    const all = [apiFetch(URL_), apiFetch(URL_), apiFetch(URL_)]
    await settle()
    expect(refreshes).toHaveLength(1)
    refreshes[0](new Response("{}"))
    expect((await Promise.all(all)).map((r) => r.status)).toEqual([200, 200, 200])
    expect(refreshes).toHaveLength(1)
  })
})

// The wait for another tab's refresh can outlast the account. What waited must then neither send the new account's
// cookies nor take the other tab's success for its own.
describe("an account change while a refresh waits for another tab", () => {
  function heldLock() {
    let release!: () => void
    const held = new Promise<void>((resolve) => { release = resolve })
    let tail: Promise<unknown> = held
    vi.stubGlobal("navigator", { locks: { request: (_name: string, _options: unknown, run: () => Promise<unknown>) => (tail = tail.then(run, run)) } })
    return release
  }

  it("sends nothing for the account before once the lock is free, and refreshes the new one", async () => {
    const release = heldLock()
    answers = [expiredCookie(), expiredCookie(), Response.json(["bob"])]
    const ofAlice = apiFetch("/api/v1/me/preferences", { method: "PUT", body: "{}" })
    await settle()
    setWorkspaceRequestSession("bob")
    release()
    expect((await ofAlice).status).toBe(401)
    expect([refreshes.length, sent]).toEqual([0, 1])

    const ofBob = apiFetch(URL_)
    await settle()
    expect(refreshes).toHaveLength(1)
    refreshes[0](new Response("{}"))
    expect(await (await ofBob).json()).toEqual(["bob"])
    expect(ended).not.toHaveBeenCalled()
    expect(endings()).toEqual([])
  })

  it("does not call another tab's refresh a success of the account before", async () => {
    const release = heldLock()
    const ofAlice = tryRefresh()
    const other = new BroadcastChannel(REFRESH_CHANNEL)
    other.postMessage({ type: "refresh-done", from: "other-tab", result: "ok" })
    await new Promise((resolve) => setTimeout(resolve, 20))
    setWorkspaceRequestSession("bob")
    release()
    expect(await ofAlice).toBe("retryable_failed")
    expect(refreshes).toHaveLength(0)
    other.close()
  })
})

it("tells whoever refreshed for the account before that nothing was renewed for them", async () => {
  const ofAlice = tryRefresh()
  await settle()
  setWorkspaceRequestSession("bob")
  refreshes[0](new Response("{}"))
  expect(await ofAlice).toBe("retryable_failed")
})

it("does not send an editor's request again for another account", async () => {
  const { createEditorFetch } = await import("@/lib/workbooks/editor-client")
  const calls: string[] = []
  const send = createEditorFetch({
    apiFetch: async (url) => { calls.push(url); return expiredCookie() },
    tryRefresh: async () => { setWorkspaceRequestSession("bob"); return "ok" },
    bearer: () => false,
  })
  expect((await send("/api/v1/pages/p/workbook", { method: "POST" })).status).toBe(401)
  expect(calls).toHaveLength(1)
})

it.each([["the answer", true], ["its body", false]])("renews nothing when %s of an editor's request comes after an account change", async (_what, whole) => {
  const { createEditorFetch } = await import("@/lib/workbooks/editor-client")
  let release!: () => void
  const held = new Promise<void>((resolve) => { release = resolve })
  const refused = expiredCookie()
  if (!whole) vi.spyOn(refused, "clone").mockReturnValue({ json: async () => { await held; return { error: "session_expired" } } } as unknown as Response)
  const request = vi.fn(async () => { if (whole) await held; return refused }), renew = vi.fn(async () => "ok" as const)
  const answer = createEditorFetch({ apiFetch: request, tryRefresh: renew, bearer: () => false })("/api/v1/pages/p/workbook", { method: "POST" })
  await settle()
  setWorkspaceRequestSession("bob")
  release()
  expect(await answer).toBe(refused)
  expect([request.mock.calls.length, renew.mock.calls.length]).toEqual([1, 0])
})

it("does not read the new account's workspaces for a refusal of the account before", async () => {
  const { noticeWorkspaceRefusal, onWorkspaceRefused } = await import("@/lib/workspace-availability")
  const read = vi.fn()
  onWorkspaceRefused(read)
  for (const change of [false, true]) {
    let release!: () => void
    const held = new Promise<void>((resolve) => { release = resolve })
    const refused = new Response("{}", { status: 403 })
    vi.spyOn(refused, "clone").mockReturnValue({ json: async () => { await held; return { code: "not_workspace_member" } } } as unknown as Response)
    noticeWorkspaceRefusal(refused, 1)
    if (change) setWorkspaceRequestSession("bob")
    release()
    await settle()
    expect(read).toHaveBeenCalledTimes(1) // the refusal without a change, and no other
  }
})
