// A page that starts while the browser's storage is slow, with the real draft stores over a small
// IndexedDB. Until the storage answers nobody is admitted and nothing is shown or erased.
import React from "react"
import { act, cleanup, render } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { useAuth as UseAuth } from "@/hooks/use-auth"
import { AUTH_EVENT } from "@/lib/api-fetch"

type Row = { key: unknown; [field: string]: unknown }
const ARTIFACTS = "crewship-artifact-drafts", DOCUMENTS = "crewship-document-drafts"
const disk = new Map<string, Map<string, Row>>()
/** When an open is answered; `refuse` answers at once with an error. */
let answersAt = 0, refuse = false
const at = (key: unknown) => JSON.stringify(key)

type Request = { result?: unknown; onsuccess?: (() => void) | null; onerror?: (() => void) | null }
function transaction(rows: Map<string, Row>) {
  const tx: { oncomplete?: () => void; onabort?: () => void; abort(): void; objectStore(): object } = { abort() { over = true }, objectStore: () => store }
  let open = 0, over = false
  const settle = () => setTimeout(() => { if (!over && !open) { over = true; tx.oncomplete?.() } })
  const ask = (read: () => unknown) => { const request: Request = {}; open++; setTimeout(() => { open--; if (over) return; request.result = read(); request.onsuccess?.(); void settle() }); return request }
  const store = {
    get: (key: unknown) => ask(() => rows.get(at(key))),
    getAll: () => ask(() => [...rows.values()].filter(row => (row.key as string[])[0] === "sign-out")),
    put: (row: Row) => ask(() => { rows.set(at(row.key), row) }),
    delete: (key: unknown) => ask(() => { rows.delete(at(key)) }),
    openCursor() {
      const keys = [...rows.keys()], request: Request = {}
      const step = () => { open++; setTimeout(() => { open--; if (over) return; let key = keys.shift(); while (key !== undefined && !rows.has(key)) key = keys.shift(); request.result = key === undefined ? null : { value: rows.get(key), key: rows.get(key)!.key, delete: () => rows.delete(key!), continue: step }; request.onsuccess?.(); void settle() }) }
      step()
      return request
    },
  }
  void settle()
  return tx
}
const indexedDb = { open(name: string) {
  const request: Request = {}
  if (refuse) setTimeout(() => request.onerror?.())
  else if (answersAt !== Infinity) setTimeout(() => { request.result = { close() {}, transaction: () => transaction(disk.get(name)!) }; request.onsuccess?.() }, Math.max(0, answersAt - Date.now()))
  return request
} }

const sealed = JSON.stringify({ format: "crewship-local-draft-v1", envelope: "v1:x", iv: "", ciphertext: "" })
const artifact = (human: string, page: string, text: string) => disk.get(ARTIFACTS)!.set(at([human, "artifact-comment", "w", page]), { key: [human, "artifact-comment", "w", page], text, revision: page })
const page = (human: string, id: string, snapshot: string) => { const key = [at([human, "w", id]), id]; disk.get(DOCUMENTS)!.set(at(key), { key, revision: id, draft: { id, snapshot, update: "" } }) }
const stored = () => [...disk.get(ARTIFACTS)!.values()].map(row => `${(row.key as string[])[0]}/${(row.key as string[])[3]}`).concat([...disk.get(DOCUMENTS)!.values()].map(row => { const [human, , id] = JSON.parse((row.key as string[])[0]); return `${human}/${id}` })).sort()
const ALL = ["alice/kept", "alice/kept-doc", "bob/kept", "bob/kept-doc", "bob/plain", "bob/plain-doc"]
const RETAINED = ALL.filter(name => !name.includes("plain"))

let human: string | null
let channels: { onmessage: ((event: { data: unknown }) => void) | null }[]
let leave: ReturnType<typeof vi.spyOn>
const settled = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
const dialogs = () => document.querySelectorAll('[role="alertdialog"]').length

async function openTab() {
  vi.resetModules()
  const { AuthProvider, useAuth } = await import("@/hooks/use-auth")
  const tab: { auth?: ReturnType<typeof UseAuth>; seen: string[] } = { seen: [] }
  function Person() {
    const auth = useAuth(), name = auth.session?.user.id ?? auth.status
    React.useEffect(() => { tab.auth = auth; if (tab.seen[tab.seen.length - 1] !== name) tab.seen.push(name) })
    return null
  }
  render(<AuthProvider><Person /></AuthProvider>)
  return tab
}

beforeEach(() => {
  vi.useFakeTimers()
  answersAt = 0; refuse = false; human = "alice"; channels = []; localStorage.clear()
  disk.set(ARTIFACTS, new Map()); disk.set(DOCUMENTS, new Map())
  artifact("alice", "kept", sealed); artifact("bob", "kept", sealed); artifact("bob", "plain", "Bob's words")
  page("alice", "kept-doc", sealed); page("bob", "kept-doc", sealed); page("bob", "plain-doc", "Bob's words")
  vi.stubGlobal("indexedDB", indexedDb)
  vi.stubGlobal("IDBKeyRange", { bound: () => null })
  vi.stubGlobal("BroadcastChannel", class { onmessage = null; postMessage() {} close() {} constructor() { channels.push(this) } })
  vi.stubGlobal("fetch", vi.fn(async (url: unknown) => String(url).includes("refresh")
    ? { ok: false, status: 401, json: async () => ({}) }
    : { ok: true, status: 200, json: async () => human ? { user: { id: human, name: human, email: `${human}@example.test` }, expires: "2099-01-01" } : {} }))
  leave = vi.spyOn(window.location, "replace").mockImplementation(() => {})
})
afterEach(() => { cleanup(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks() })

it.each([3_000, 20_000])("opens by itself when the storage answers after %i ms", async delay => {
  answersAt = Date.now() + delay
  const tab = await openTab()
  await settled(delay - 100)
  expect(dialogs()).toBe(0)
  expect(tab.seen).toEqual(["loading"])
  expect(stored()).toEqual(ALL)
  await settled(400)
  expect(dialogs()).toBe(0)
  expect(tab.seen).toEqual(["loading", "alice"])
  expect(stored()).toEqual(RETAINED)
})

it("asks the person after half a minute when the storage never answers, and Retry still works", async () => {
  answersAt = Infinity
  const tab = await openTab()
  await settled(29_800)
  expect(dialogs()).toBe(0)
  await settled(400)
  expect(dialogs()).toBe(1)
  expect(tab.seen).toEqual(["loading"])
  expect(stored()).toEqual(ALL)
  answersAt = 0
  await act(async () => { [...document.querySelectorAll("button")].find(button => button.textContent === "Retry keeping my changes")!.click() })
  await settled(400)
  expect(dialogs()).toBe(0)
  expect(tab.seen).toEqual(["loading", "alice"])
})

it("asks at once when the storage refuses", async () => {
  refuse = true
  const tab = await openTab()
  await settled(100)
  expect(dialogs()).toBe(1)
  expect(tab.seen).toEqual(["loading"])
})

it("admits only the person who is signed in when the storage answers", async () => {
  answersAt = Date.now() + 5_000
  const tab = await openTab()
  await settled(3_000)
  human = "bob"
  await settled(2_500)
  expect(tab.seen).toEqual(["loading", "bob"])
  expect(dialogs()).toBe(0)
})

it("a session that ended without a word during the wait admits nobody", async () => {
  answersAt = Date.now() + 5_000
  const tab = await openTab()
  await settled(3_000)
  human = null
  await settled(2_500)
  expect(tab.seen).toEqual(["loading", "unauthenticated"])
  expect(stored()).toEqual(RETAINED)
})

it("follows a sign-out in another tab during the wait", async () => {
  answersAt = Date.now() + 9_000
  const tab = await openTab()
  await settled(3_000)
  human = null
  for (const channel of channels) channel.onmessage?.({ data: { type: "signout", human: "alice" } })
  await settled(12_000)
  expect(dialogs()).toBe(0)
  expect(leave).toHaveBeenCalledTimes(1)
  expect(String(leave.mock.calls[0][0])).toContain("/login")
  expect(tab.seen).not.toContain("alice")
  expect(stored()).toEqual(RETAINED)
})

it("goes to the login page when the session expires during the wait", async () => {
  answersAt = Date.now() + 9_000
  const tab = await openTab()
  await settled(3_000)
  human = null
  window.dispatchEvent(new CustomEvent(AUTH_EVENT, { detail: { reason: "session_expired" } }))
  await settled(12_000)
  expect(dialogs()).toBe(0)
  expect(leave).toHaveBeenCalledTimes(1)
  expect(tab.seen).not.toContain("alice")
})

it("two tabs waiting for one storage both open and keep every sealed draft", async () => {
  answersAt = Date.now() + 6_000
  const one = await openTab(), two = await openTab()
  await settled(5_000)
  expect([one.seen, two.seen]).toEqual([["loading"], ["loading"]])
  await settled(1_500)
  expect([one.seen, two.seen]).toEqual([["loading", "alice"], ["loading", "alice"]])
  expect(dialogs()).toBe(0)
  expect(stored()).toEqual(RETAINED)
})

it("a page that already holds a person's work still asks after the storage's own two seconds", async () => {
  const tab = await openTab()
  await settled(500)
  expect(tab.seen).toEqual(["loading", "alice"])
  answersAt = Infinity; human = "bob"
  void tab.auth!.refresh()
  await settled(2_300)
  expect(dialogs()).toBe(1)
  expect(tab.seen).not.toContain("bob")
})
