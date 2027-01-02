import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { act, renderHook, waitFor } from "@testing-library/react"


// jsdom has no IndexedDB; the slot has its own tests in a browser.
vi.mock("@/lib/browser-sign-in", async original => ({
  ...await original<typeof import("@/lib/browser-sign-in")>(),
  beginSignIn: async () => ({ address: "", slot: "s".repeat(43), n: 4, revision: "r", attempt: "t".repeat(43) }), keepSignIn: async () => "kept", settleSignIn: async () => true,
}))
vi.mock("@/lib/artifact-drafts", () => ({ suspendOtherArtifactDrafts: vi.fn(async () => {}), finishArtifactDraftIdentity: vi.fn(), captureArtifactDrafts: vi.fn(async () => []), removeCapturedArtifactDrafts: vi.fn(async () => {}), captureLegacyLocalDrafts: vi.fn(() => []), removeCapturedLegacyLocalDrafts: vi.fn() }))
vi.mock("@/lib/document-queue", () => ({ suspendOtherDocumentDrafts: vi.fn(async () => {}), captureDocumentDrafts: vi.fn(async () => []), removeCapturedDocumentDrafts: vi.fn(async () => {}) }))
vi.mock("@/lib/document-draft-sign-out", () => ({ sweepSignOuts: vi.fn(async () => {}), clearSignOut: vi.fn(async () => {}), recordSignOut: vi.fn(async () => {}) }))
import { AuthProvider, sessionEndDraftRetry, sessionRetryPolicy, useAuth } from "@/hooks/use-auth"
import { AUTH_CHANNEL, AUTH_EVENT, _resetRefreshInflightForTesting } from "@/lib/api-fetch"
import { PendingSheetDraftCapture } from "@/lib/local-draft-seal"
import { setWorkspaceRequestSession } from "@/lib/workspace-availability"

// Another tab reports that a session ended. It may be the session of the account before, answered late there, so
// this tab leaves only when its own session is over.
class Channel {
  static open: Channel[] = []
  onmessage: ((event: { data: unknown }) => void) | null = null
  closed = false
  constructor(readonly name: string) { Channel.open.push(this) }
  postMessage(data: unknown) {
    for (const other of Channel.open) if (other !== this && other.name === this.name && !other.closed) queueMicrotask(() => { if (!other.closed) other.onmessage?.({ data }) })
  }
  close() { this.closed = true }
}
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
const user = (id: string) => ({ user: { id, name: id, email: `${id}@example.test` }, expires: "2099-01-01" })
const realPolicy = { ...sessionRetryPolicy }
/** What the browser's shared cookies stand for right now. */
let cookies: { human: string | null; access: boolean }
let down: boolean
let sessionReads: number
let refreshes: number
/** While set, a session read is answered only when the test says so, with what the test says. */
let heldReads: ((response: Response) => void)[] | null
let answerLate!: (response: Response) => void
let replace: ReturnType<typeof vi.spyOn>

function network(input: RequestInfo | URL) {
  const path = String(input)
  if (path.endsWith("/api/v1/me/late")) return new Promise<Response>((resolve) => { answerLate = resolve })
  if (down) return Promise.reject(new TypeError("offline"))
  if (path.endsWith("/api/auth/session")) { sessionReads++; if (heldReads) return new Promise<Response>((resolve) => { heldReads!.push(resolve) }); return Promise.resolve(json(cookies.human && cookies.access ? user(cookies.human) : {})) }
  if (path.endsWith("/api/auth/token/refresh")) { refreshes++; cookies.access = cookies.human !== null; return Promise.resolve(cookies.human ? json({}) : json({ error: "session_revoked" }, 401)) }
  if (path.endsWith("/api/auth/csrf")) return Promise.resolve(json({ csrfToken: "token" }))
  return Promise.resolve(json({}))
}

beforeEach(() => {
  Channel.open = []; down = false; heldReads = null; document.documentElement.removeAttribute("data-return-check"); sessionReads = 0; refreshes = 0
  vi.stubGlobal("BroadcastChannel", Channel)
  vi.stubGlobal("fetch", vi.fn(network))
  _resetRefreshInflightForTesting()
  Object.assign(sessionRetryPolicy, { baseMs: 1, capMs: 2 })
  window.history.replaceState({}, "", "/")
  replace = vi.spyOn(window.location, "replace").mockImplementation(() => {})
})
afterEach(() => { vi.restoreAllMocks(); setWorkspaceRequestSession(null); Object.assign(sessionRetryPolicy, realPolicy); vi.unstubAllGlobals(); vi.resetModules() })

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 40)) })
async function tabOf(human: string) {
  cookies = { human, access: true }
  const view = renderHook(() => useAuth(), { wrapper: AuthProvider })
  await waitFor(() => expect(view.result.current.session?.user.id).toBe(human))
  return view.result
}
const said = (reason = "session_revoked") => act(async () => { new Channel(AUTH_CHANNEL).postMessage({ type: "session-expired", reason }) })

it("keeps the second account's tab when the first account's request is refused late in another tab", async () => {
  // The other tab has its own copy of the module, as a real one does: its account did not change there.
  vi.resetModules()
  const other = await import("@/lib/api-fetch")
  ;(await import("@/lib/workspace-availability")).setWorkspaceRequestSession("alice")
  const late = other.apiFetch("/api/v1/me/late")
  const bob = await tabOf("bob")
  // Both tabs share this test's window. What the other one tells itself is not for this one.
  const dispatch = window.dispatchEvent.bind(window)
  vi.spyOn(window, "dispatchEvent").mockImplementation((event) => event.type === AUTH_EVENT || dispatch(event))
  await act(async () => { answerLate(json({ error: "session_revoked" }, 401)); expect((await late).status).toBe(401) })
  await settle()
  expect(replace).not.toHaveBeenCalled()
  expect(bob.current.session?.user.id).toBe("bob")
})

it("keeps the tab when only its access cookie ran out", async () => {
  const bob = await tabOf("bob")
  cookies.access = false
  await said("session_expired"); await settle()
  expect(replace).not.toHaveBeenCalled()
  expect(bob.current.session?.user.id).toBe("bob")
})

it("leaves when its own session is over, with the reason", async () => {
  await tabOf("bob")
  cookies.human = null
  await said()
  await waitFor(() => expect(replace).toHaveBeenCalledTimes(1))
  expect(String(replace.mock.calls[0][0])).toMatch(/^\/login\?reason=revoked/)
})

it("signs nobody out while the server cannot be asked, and still follows the next message", async () => {
  const bob = await tabOf("bob")
  down = true
  await said(); await settle()
  expect(replace).not.toHaveBeenCalled()
  expect(bob.current.status).toBe("authenticated")
  down = false; cookies.human = null
  await said()
  await waitFor(() => expect(replace).toHaveBeenCalledTimes(1))
})

it("asks again when a message arrives during the check", async () => {
  await tabOf("bob")
  const before = sessionReads
  await said()
  cookies.human = null
  await said()
  await waitFor(() => expect(replace).toHaveBeenCalledTimes(1))
  expect(sessionReads).toBeGreaterThan(before)
})

it("opens as the account that is signed in now when the tab still shows the one before", async () => {
  const tab = await tabOf("alice")
  cookies.human = "bob"
  await said()
  await waitFor(() => expect(tab.current.session?.user.id).toBe("bob"))
  expect(replace).not.toHaveBeenCalled()
})

it("asks again after a return when a failed refresh took the first answer's place", async () => {
  Object.assign(sessionRetryPolicy, { unreachableRetryMs: 30 })
  const tab = await tabOf("alice")
  const { suspendOtherDocumentDrafts } = await import("@/lib/document-queue")
  let go!: () => void
  vi.mocked(suspendOtherDocumentDrafts).mockImplementationOnce(() => new Promise<void>((resolve) => { go = resolve }))
  cookies.human = "bob"
  await act(async () => { window.dispatchEvent(Object.assign(new Event("pageshow"), { persisted: true })) })
  await waitFor(() => expect(go).toBeTypeOf("function"))
  expect(document.documentElement.hasAttribute("data-return-check")).toBe(true)
  down = true
  await act(async () => { await tab.current.refresh() })
  go(); down = false
  await waitFor(() => expect(tab.current.session?.user.id).toBe("bob"))
  await waitFor(() => expect(document.documentElement.hasAttribute("data-return-check")).toBe(false))
})

const HIDDEN = () => document.documentElement.hasAttribute("data-return-check")
const comeBack = () => act(async () => { window.dispatchEvent(Object.assign(new Event("pageshow"), { persisted: true })) })
/** The page came back and its question waits for an answer; everything asked later is answered at once. */
async function heldReturn() {
  heldReads = []
  await comeBack()
  await waitFor(() => expect(heldReads).toHaveLength(1))
  const [answer] = heldReads!
  heldReads = null
  return (body: unknown) => act(async () => { answer(json(body)); await new Promise((resolve) => setTimeout(resolve, 40)) })
}

// What replaces the question asked after a return, and its answer arriving late.
const newer: [string, (tab: Awaited<ReturnType<typeof tabOf>>) => Promise<void>][] = [
  ["a refresh", (tab) => act(async () => { await tab.current.refresh() })],
  ["another tab's message", () => said()],
]
for (const [what, accept] of newer) {
  it(`keeps the account that ${what} accepted when the return's answer names the one before`, async () => {
    const tab = await tabOf("alice")
    const answer = await heldReturn()
    cookies.human = "bob"
    await accept(tab)
    await waitFor(() => expect(tab.current.session?.user.id).toBe("bob"))
    await answer(user("alice"))
    expect(tab.current.session?.user.id).toBe("bob")
    expect([HIDDEN(), replace.mock.calls.length]).toEqual([false, 0])
  })

  it(`does not leave the account that ${what} accepted when the return's answer names nobody`, async () => {
    const tab = await tabOf("alice")
    const answer = await heldReturn()
    cookies.human = "bob"
    await accept(tab)
    await waitFor(() => expect(tab.current.session?.user.id).toBe("bob"))
    cookies.human = null // Late for the first account: neither the read nor the refresh finds its session.
    await answer({})
    expect(tab.current.session?.user.id).toBe("bob")
    expect([HIDDEN(), replace.mock.calls.length]).toEqual([false, 0])
  })
}

it("keeps the page hidden when a transition from before the return ends after it", async () => {
  const tab = await tabOf("alice")
  const { suspendOtherDocumentDrafts } = await import("@/lib/document-queue")
  let go!: () => void
  vi.mocked(suspendOtherDocumentDrafts).mockImplementationOnce(() => new Promise<void>((resolve) => { go = resolve }))
  let done!: Promise<void>
  await act(async () => { done = tab.current.refresh() })
  await waitFor(() => expect(go).toBeTypeOf("function"))
  const answer = await heldReturn()
  await act(async () => { go(); await done })
  expect(HIDDEN()).toBe(true)
  await answer(user("bob"))
  await waitFor(() => expect(tab.current.session?.user.id).toBe("bob"))
  expect(HIDDEN()).toBe(false)
})

it("does not go to sign in after a newer sign-in finished while the old session was being put away", async () => {
  const tab = await tabOf("alice")
  const { sweepSignOuts } = await import("@/lib/document-draft-sign-out")
  let go!: () => void
  vi.mocked(sweepSignOuts).mockImplementationOnce(() => new Promise<void>((resolve) => { go = resolve }))
  await act(async () => { window.dispatchEvent(new CustomEvent(AUTH_EVENT, { detail: { reason: "session_expired" } })) })
  await waitFor(() => expect(go).toBeTypeOf("function"))
  cookies.human = "bob"
  await act(async () => { await tab.current.refresh() })
  await act(async () => { go() })
  await settle()
  expect(replace).not.toHaveBeenCalled()
  expect(tab.current.session?.user.id).toBe("bob")
})

it("offers no recovery of a sign-out that a newer sign-in replaced", async () => {
  const tab = await tabOf("alice")
  const { suspendOtherDocumentDrafts } = await import("@/lib/document-queue")
  let fail!: (reason: Error) => void
  vi.mocked(suspendOtherDocumentDrafts).mockImplementationOnce(() => new Promise<void>((_resolve, reject) => { fail = reject }))
  let out!: Promise<boolean | void>
  await act(async () => { out = tab.current.signOut() })
  await waitFor(() => expect(fail).toBeTypeOf("function"))
  cookies.human = "bob"
  await act(async () => { await tab.current.refresh() })
  await act(async () => { fail(new Error("storage")); expect(await out).toBe(false) })
  expect(document.querySelector("[role=alertdialog]")).toBeNull()
  expect(tab.current.session?.user.id).toBe("bob")
})

it("does not take a session that a newer read accepted for the one that just signed in", async () => {
  const tab = await tabOf("alice")
  const { clearSignOut } = await import("@/lib/document-draft-sign-out")
  vi.mocked(clearSignOut).mockClear()
  heldReads = []
  let entered!: Promise<unknown>
  await act(async () => { entered = tab.current.signIn("bob@example.test", "password") })
  await waitFor(() => expect(heldReads).toHaveLength(1))
  const [answer] = heldReads
  heldReads = null
  await act(async () => { await tab.current.refresh() })
  await act(async () => { answer(json(user("bob"))); await entered })
  expect(clearSignOut).not.toHaveBeenCalled()
})

// What starts between an answer and the check of whether it still counts, not only what it changes.
it("renews nothing for a session read that names nobody after another account was accepted", async () => {
  const tab = await tabOf("alice")
  heldReads = []
  let first!: Promise<void>
  await act(async () => { first = tab.current.refresh() })
  await waitFor(() => expect(heldReads).toHaveLength(1))
  const [answer] = heldReads
  heldReads = null
  cookies.human = "bob"
  await act(async () => { await tab.current.refresh() })
  const [reads, renewed] = [sessionReads, refreshes]
  await act(async () => { answer(json({})); await first })
  await settle()
  expect([sessionReads, refreshes]).toEqual([reads, renewed])
  expect(tab.current.session?.user.id).toBe("bob")
})

it("renews nothing for a sign-out message that another account outran", async () => {
  const tab = await tabOf("alice")
  heldReads = []
  await act(async () => { new Channel(AUTH_CHANNEL).postMessage({ type: "signout", human: "alice" }) })
  await waitFor(() => expect(heldReads).toHaveLength(1))
  const [answer] = heldReads
  heldReads = null
  cookies.human = "bob"
  await act(async () => { await tab.current.refresh() })
  await act(async () => { answer(json({})) })
  await settle()
  expect([refreshes, replace.mock.calls.length, tab.current.session?.user.id]).toEqual([0, 0, "bob"])
})

it("does not go to the signed-out page after a newer sign-in finished while the sign-out was being swept", async () => {
  const tab = await tabOf("alice")
  const { sweepSignOuts } = await import("@/lib/document-draft-sign-out")
  let go!: () => void
  vi.mocked(sweepSignOuts).mockImplementationOnce(() => new Promise<void>((resolve) => { go = resolve }))
  cookies.human = null
  await act(async () => { new Channel(AUTH_CHANNEL).postMessage({ type: "signout", human: "alice" }) })
  await waitFor(() => expect(go).toBeTypeOf("function"))
  cookies = { human: "bob", access: true }
  await act(async () => { await tab.current.refresh() })
  await act(async () => { go() })
  await settle()
  expect(replace).not.toHaveBeenCalled()
  expect(tab.current.session?.user.id).toBe("bob")
})

it("does not put away the new account's work when an old expiry was waiting to try again", async () => {
  const tab = await tabOf("alice")
  const { suspendOtherDocumentDrafts } = await import("@/lib/document-queue")
  const delays = sessionEndDraftRetry.delaysMs
  sessionEndDraftRetry.delaysMs = [400]
  try {
    vi.mocked(suspendOtherDocumentDrafts).mockRejectedValueOnce(new PendingSheetDraftCapture())
    await act(async () => { window.dispatchEvent(new CustomEvent(AUTH_EVENT, { detail: { reason: "session_expired" } })) })
    cookies.human = "bob"
    await act(async () => { await tab.current.refresh() })
    expect(tab.current.session?.user.id).toBe("bob")
    vi.mocked(suspendOtherDocumentDrafts).mockClear()
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 600)) })
    expect(vi.mocked(suspendOtherDocumentDrafts).mock.calls).toEqual([])
    expect(replace).not.toHaveBeenCalled()
  } finally { sessionEndDraftRetry.delaysMs = delays }
})

it("sweeps no sign-out for a transition that another account outran", async () => {
  const tab = await tabOf("alice")
  const { suspendOtherDocumentDrafts } = await import("@/lib/document-queue")
  const { sweepSignOuts } = await import("@/lib/document-draft-sign-out")
  let go!: () => void
  vi.mocked(suspendOtherDocumentDrafts).mockImplementationOnce(() => new Promise<void>((resolve) => { go = resolve }))
  let first!: Promise<void>
  await act(async () => { first = tab.current.refresh() })
  await waitFor(() => expect(go).toBeTypeOf("function"))
  cookies.human = "bob"
  await act(async () => { await tab.current.refresh() })
  vi.mocked(sweepSignOuts).mockClear()
  await act(async () => { go(); await first })
  expect(sweepSignOuts).not.toHaveBeenCalled()
  expect(tab.current.session?.user.id).toBe("bob")
})

it("does not ask to delete drafts for a sign-out that another account outran", async () => {
  const tab = await tabOf("alice")
  const { captureDocumentDrafts } = await import("@/lib/document-queue")
  const ask = vi.fn(() => false)
  vi.stubGlobal("confirm", ask)
  let captured!: (rows: Awaited<ReturnType<typeof captureDocumentDrafts>>) => void
  vi.mocked(captureDocumentDrafts).mockImplementationOnce(() => new Promise((resolve) => { captured = resolve }))
  let out!: Promise<boolean | void>
  await act(async () => { out = tab.current.signOut() })
  cookies.human = "bob"
  await act(async () => { await tab.current.refresh() })
  await act(async () => { captured([{ revision: "r" } as never]); expect(await out).toBe(false) })
  expect(ask).not.toHaveBeenCalled()
  expect(tab.current.session?.user.id).toBe("bob")
})

it("puts nothing away when a failed sign-out is tried again while a newer session is being read", async () => {
  const tab = await tabOf("alice")
  const { suspendOtherDocumentDrafts } = await import("@/lib/document-queue")
  vi.mocked(suspendOtherDocumentDrafts).mockRejectedValueOnce(new Error("storage"))
  await act(async () => { expect(await tab.current.signOut()).toBe(false) })
  const again = document.querySelector<HTMLButtonElement>("[role=alertdialog] button")!
  heldReads = []
  cookies.human = "bob"
  let newer!: Promise<void>
  await act(async () => { newer = tab.current.refresh() })
  await waitFor(() => expect(heldReads).toHaveLength(1))
  vi.mocked(suspendOtherDocumentDrafts).mockClear()
  await act(async () => { again.click() })
  await settle()
  expect(suspendOtherDocumentDrafts).not.toHaveBeenCalled()
  await act(async () => { heldReads![0](json(user("bob"))); await newer })
  expect(replace).not.toHaveBeenCalled()
  expect(tab.current.session?.user.id).toBe("bob")
})
