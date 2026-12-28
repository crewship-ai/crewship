import { afterEach, beforeEach, expect, it, vi } from "vitest"

import { _resetRefreshInflightForTesting, apiFetch, refreshAnySession, tryRefresh } from "@/lib/api-fetch"
import { onRequestSessionChanged, SESSION_TAG_HEADER, SessionChangedError, sessionQuestionSettled, setRequestSessionTag, settleSessionQuestion, workspaceFetch } from "@/lib/workspace-availability"
import { createEditorFetch } from "@/lib/workbooks/editor-client"

const sent: { url: string; tag: string | null }[] = []
let answer: (url: string) => Response | Promise<Response>
const refused = () => new Response(JSON.stringify({ code: "session_changed" }), { status: 409, headers: { [SESSION_TAG_HEADER]: "changed" } })
const asked = vi.fn()
let release = () => {}

beforeEach(() => {
  sent.length = 0
  asked.mockClear()
  answer = () => new Response("{}")
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(input instanceof Request ? input.url : String(input), location.origin)
    sent.push({ url: url.origin === location.origin ? url.pathname : url.href, tag: new Headers(init?.headers).get(SESSION_TAG_HEADER) })
    return answer(url.pathname)
  }))
  release = onRequestSessionChanged(asked)
  setRequestSessionTag("alice", "tag-a")
})
afterEach(() => {
  release()
  setRequestSessionTag(null, null)
  _resetRefreshInflightForTesting()
  vi.unstubAllGlobals()
})

it("names the page's session to its own API and to nobody else", async () => {
  await apiFetch("/api/v1/chats", { method: "POST", headers: { "Content-Type": "application/json" } })
  window.__CREWSHIP_SERVER_BASE__ = "https://elsewhere.test"
  try {
    await workspaceFetch("https://elsewhere.test/api/v1/chats")
  } finally {
    delete window.__CREWSHIP_SERVER_BASE__
  }
  await workspaceFetch("/logo.svg")
  await workspaceFetch("/api/v1/chats", { headers: { Authorization: "Bearer x" } })
  expect(sent.map(request => request.tag)).toEqual(["tag-a", null, null, null])
})

it("sends no tag when the server gave none", async () => {
  setRequestSessionTag("alice", null)
  await apiFetch("/api/v1/chats")
  expect(sent).toEqual([{ url: "/api/v1/chats", tag: null }])
})

it("does not repeat a refused write and asks who is signed in", async () => {
  answer = refused
  await expect(apiFetch("/api/v1/chats", { method: "POST" })).rejects.toBeInstanceOf(SessionChangedError)
  expect(sent).toHaveLength(1)
  expect(asked).toHaveBeenCalledTimes(1)
})

it("leaves an ordinary conflict to its caller", async () => {
  answer = () => new Response(JSON.stringify({ error: "moved" }), { status: 409 })
  expect((await apiFetch("/api/v1/chats", { method: "PUT" })).status).toBe(409)
  expect(asked).not.toHaveBeenCalled()
})

it("ends a write whose refresh finds another session, without sending it again", async () => {
  answer = url => url.endsWith("/token/refresh") ? refused() : new Response(JSON.stringify({ reason: "session_expired" }), { status: 401 })
  await expect(apiFetch("/api/v1/chats", { method: "POST" })).rejects.toBeInstanceOf(SessionChangedError)
  expect(sent).toEqual([{ url: "/api/v1/chats", tag: "tag-a" }, { url: "/api/auth/token/refresh", tag: "tag-a" }])
  expect(asked).toHaveBeenCalledTimes(1)
})

it("never gives a waiting write the tag of the next session", async () => {
  let refreshed = () => {}
  answer = url => url.endsWith("/token/refresh")
    ? new Promise<Response>(done => { refreshed = () => done(new Response("{}")) })
    : new Response(JSON.stringify({ reason: "session_expired" }), { status: 401 })
  const write = apiFetch("/api/v1/chats", { method: "POST" }).then(() => "answered", () => "ended")
  await vi.waitFor(() => expect(sent).toHaveLength(2))
  setRequestSessionTag("alice", "tag-a2") // The same person signed in again.
  refreshed()
  await write
  expect(sent.filter(request => request.url === "/api/v1/chats")).toEqual([{ url: "/api/v1/chats", tag: "tag-a" }])
})

it("renews any session only for asking who is signed in", async () => {
  await tryRefresh()
  await refreshAnySession()
  expect(sent.map(request => request.tag)).toEqual(["tag-a", null])
})

it("ignores a late refusal about the session before", async () => {
  let late = () => {}
  answer = () => new Promise<Response>(done => { late = () => done(refused()) })
  const write = apiFetch("/api/v1/chats", { method: "POST" }).then(() => "answered", () => "ended")
  await vi.waitFor(() => expect(sent).toHaveLength(1))
  setRequestSessionTag("bob", "tag-b")
  late()
  expect(await write).toBe("ended")
  expect(asked).not.toHaveBeenCalled()
})

it("tells a renewal refused for the session from an outage", async () => {
  answer = refused
  expect(await tryRefresh()).toBe("session_changed")
  answer = () => new Response("{}", { status: 503 })
  expect(await tryRefresh()).toBe("retryable_failed")
})

it("sends an editor request neither again nor as an outage when its renewal finds another session", async () => {
  answer = url => url.endsWith("/token/refresh") ? refused() : new Response(JSON.stringify({ error: "session_expired" }), { status: 401 })
  const send = createEditorFetch({ apiFetch, tryRefresh, bearer: () => false })
  await expect(send("/api/v1/workbooks/edit", { method: "POST" })).rejects.toBeInstanceOf(SessionChangedError)
  expect(sent.map(request => request.url)).toEqual(["/api/v1/workbooks/edit", "/api/auth/token/refresh"])
})

it("lets who waits go on once the page knows who is signed in", async () => {
  let went = false
  const waiting = sessionQuestionSettled().then(() => { went = true })
  await Promise.resolve()
  expect(went).toBe(false)
  settleSessionQuestion()
  await waiting
  expect(went).toBe(true)
})
