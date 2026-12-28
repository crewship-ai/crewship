import React, { useState } from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"

vi.mock("@/lib/artifact-drafts", () => ({ suspendOtherArtifactDrafts: vi.fn(async () => {}), finishArtifactDraftIdentity: vi.fn(), captureArtifactDrafts: vi.fn(async () => []), removeCapturedArtifactDrafts: vi.fn(async () => {}), captureLegacyLocalDrafts: vi.fn(() => []), removeCapturedLegacyLocalDrafts: vi.fn() }))
vi.mock("@/lib/document-queue", () => ({ suspendOtherDocumentDrafts: vi.fn(async () => {}), captureDocumentDrafts: vi.fn(async () => []), removeCapturedDocumentDrafts: vi.fn(async () => {}) }))
import { AuthProvider, sessionRetryPolicy } from "@/hooks/use-auth"
import { useKeptEdit } from "@/hooks/use-kept-edit"
import { AUTH_EVENT } from "@/lib/api-fetch"
import { reportSessionChanged, setRequestSessionTag } from "@/lib/workspace-availability"

// The browser asks before it leaves a page with an unsaved edit, and "stay" keeps the page. `replace` returning
// without leaving is what the page sees then.
const answer = (status: number, body: unknown) => ({ ok: status < 400, status, headers: new Headers(), json: async () => body }) as unknown as Response
let who: { id: string; tag: string } | null | "down"
const real = { ...sessionRetryPolicy }, realLocation = window.location
let left: { url: string; hidden: boolean }[]
const hidden = () => document.documentElement.hasAttribute("data-return-check")

function Form() {
  const [text, setText] = useState("")
  const { edit, settle } = useKeptEdit<string>(["w", "p"], text || null)
  return <><input aria-label="text" value={text} onChange={e => setText(e.target.value)} />{edit !== null && <button onClick={() => { setText(edit); settle() }}>kept: {edit}</button>}</>
}

beforeEach(() => {
  who = { id: "alice", tag: "a1" }; left = []
  Object.assign(sessionRetryPolicy, { baseMs: 1, capMs: 2, unreachableRetryMs: 60_000 })
  vi.stubGlobal("fetch", async (input: unknown) => {
    if (who === "down") throw new TypeError("offline")
    if (String(input).endsWith("/token/refresh")) return answer(who ? 200 : 401, {})
    return answer(200, who ? { user: { id: who.id, name: who.id, email: `${who.id}@b.test` }, expires: "2099-01-01", session_tag: who.tag } : {})
  })
  Object.defineProperty(window, "location", { configurable: true, value: { ...realLocation, href: "http://localhost/artifacts/p?edit=1", origin: "http://localhost", pathname: "/artifacts/p", search: "?edit=1", replace: (url: string) => { left.push({ url, hidden: hidden() }) } } })
})
afterEach(() => {
  cleanup(); vi.unstubAllGlobals(); Object.assign(sessionRetryPolicy, real); setRequestSessionTag(null, null)
  document.documentElement.removeAttribute("data-return-check")
  Object.defineProperty(window, "location", { configurable: true, value: realLocation })
})

async function typeAndEnd() {
  render(<AuthProvider><Form /></AuthProvider>)
  await waitFor(() => expect(hidden()).toBe(false))
  await act(async () => { await new Promise(r => setTimeout(r, 20)) })
  fireEvent.change(screen.getByLabelText("text"), { target: { value: "words of alice" } })
  who = null
  await act(async () => { window.dispatchEvent(new CustomEvent(AUTH_EVENT, { detail: { reason: "expired" } })) })
}
const offered = async () => {
  await screen.findByText("You are signed out", undefined, { timeout: 3000 })
  expect(screen.getByText(/Signing in with another account can drop it too/)).toBeTruthy()
  expect(screen.getByRole("link", { name: "Sign in in a new tab" })).toBeTruthy()
}
async function stayWithAnEdit() {
  await typeAndEnd()
  await waitFor(() => expect(left).toHaveLength(1))
  await offered()
}
const check = () => act(async () => { fireEvent.click(screen.getByRole("button", { name: "I have signed in" })); await new Promise(r => setTimeout(r, 60)) })

it("is hidden before the browser asks, stays hidden, and does not ask again", async () => {
  await stayWithAnEdit()
  expect(left[0]).toMatchObject({ hidden: true })
  expect(left[0].url).toContain("/login?reason=expired")
  await check()
  await act(async () => { window.dispatchEvent(new CustomEvent(AUTH_EVENT, { detail: { reason: "expired" } })); await new Promise(r => setTimeout(r, 200)) })
  expect(hidden()).toBe(true)
  expect(left).toHaveLength(1)
  expect(screen.getByText("You are signed out")).toBeTruthy()
})

it("gives the edit back to the same person only", async () => {
  await stayWithAnEdit()
  who = { id: "bob", tag: "b1" }
  await check()
  await waitFor(() => expect(hidden()).toBe(false))
  expect(document.body.innerHTML).not.toContain("words of alice")
  expect((screen.getByLabelText("text") as HTMLInputElement).value).toBe("")
  who = { id: "alice", tag: "a2" }
  await act(async () => { reportSessionChanged("b1"); await new Promise(r => setTimeout(r, 60)) })
  fireEvent.click(await screen.findByRole("button", { name: "kept: words of alice" }))
  expect((screen.getByLabelText("text") as HTMLInputElement).value).toBe("words of alice")
})

it("does not hide the page while nobody can say who is signed in", async () => {
  render(<AuthProvider><Form /></AuthProvider>)
  await act(async () => { await new Promise(r => setTimeout(r, 20)) })
  fireEvent.change(screen.getByLabelText("text"), { target: { value: "words of alice" } })
  who = "down"
  await act(async () => { window.dispatchEvent(new Event("online")); await new Promise(r => setTimeout(r, 60)) })
  expect(hidden()).toBe(false)
  expect(left).toHaveLength(0)
  expect((screen.getByLabelText("text") as HTMLInputElement).value).toBe("words of alice")
})

const refuse = (tag: string) => act(async () => { reportSessionChanged(tag); await new Promise(r => setTimeout(r, 60)) })
const text = () => (screen.getByLabelText("text") as HTMLInputElement).value

it("gives the edit back when the same person signs in and the page is drawn anew in one step", async () => {
  await stayWithAnEdit()
  who = { id: "alice", tag: "a2" }
  await check()
  await waitFor(() => expect(hidden()).toBe(false))
  fireEvent.click(screen.getByRole("button", { name: "kept: words of alice" }))
  expect(text()).toBe("words of alice")
})

for (const order of ["after the person stayed", "before the page could leave"]) for (const next of ["alice", "bob"]) {
  it(`keeps offering to sign in after a late refusal ${order}, then ${next} signs in`, async () => {
    if (order === "after the person stayed") { await stayWithAnEdit(); await refuse("a1"); await refuse("a1") }
    else {
      // The refusal comes while the hidden page is being painted.
      const paint = vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => { queueMicrotask(() => reportSessionChanged("a1")); return 0 })
      await typeAndEnd()
      await act(async () => { await new Promise(r => setTimeout(r, 150)) })
      paint.mockRestore()
      await waitFor(() => expect(left).toHaveLength(1), { timeout: 3000 })
    }
    expect(hidden()).toBe(true)
    await offered()
    who = { id: next, tag: "n1" }
    await check()
    await waitFor(() => expect(hidden()).toBe(false))
    expect(document.body.innerHTML.includes("words of alice")).toBe(next === "alice")
  })
}
