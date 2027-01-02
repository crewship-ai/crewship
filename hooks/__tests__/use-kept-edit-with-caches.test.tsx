import React, { useState } from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query"

vi.mock("@/lib/artifact-drafts", () => ({ suspendOtherArtifactDrafts: vi.fn(async () => {}), finishArtifactDraftIdentity: vi.fn(), captureArtifactDrafts: vi.fn(async () => []), removeCapturedArtifactDrafts: vi.fn(async () => {}), captureLegacyLocalDrafts: vi.fn(() => []), removeCapturedLegacyLocalDrafts: vi.fn() }))
vi.mock("@/lib/document-queue", () => ({ suspendOtherDocumentDrafts: vi.fn(async () => {}), captureDocumentDrafts: vi.fn(async () => []), removeCapturedDocumentDrafts: vi.fn(async () => {}) }))
import { AuthProvider, sessionRetryPolicy } from "@/hooks/use-auth"
import { useKeptEdit } from "@/hooks/use-kept-edit"
import { reportSessionChanged, setRequestSessionTag } from "@/lib/workspace-availability"

// Another person's sign-in empties what was read for the first one. Their unsaved
// edit is not such a thing: it waits for them, and nobody else sees either.
const answer = (body: unknown) => ({ ok: true, status: 200, headers: new Headers(), json: async () => body }) as unknown as Response
const real = { ...sessionRetryPolicy }
let who: { id: string; tag: string }
let reads: string[]

function Editor() {
  // As in the page editor, what is edited is known only once the page is read.
  const page = useQuery({ queryKey: ["page", "p"], staleTime: Infinity, queryFn: async () => { reads.push(who.id); return { id: "p", readBy: who.id } } }).data
  const [text, setText] = useState("")
  const { edit, settle } = useKeptEdit<string>(page ? ["w", page.id] : null, text || null)
  return <>
    <p>read by {page?.readBy ?? "nobody"}</p>
    <input aria-label="text" value={text} onChange={e => setText(e.target.value)} />
    {edit !== null && <button onClick={() => { setText(edit); settle() }}>kept: {edit}</button>}
  </>
}

beforeEach(() => {
  who = { id: "alice", tag: "a1" }; reads = []
  Object.assign(sessionRetryPolicy, { baseMs: 1, capMs: 2, unreachableRetryMs: 60_000 })
  vi.stubGlobal("fetch", async (input: unknown) => answer(String(input).endsWith("/token/refresh") ? {} : { user: { id: who.id, name: who.id, email: `${who.id}@b.test` }, expires: "2099-01-01", session_tag: who.tag }))
})
afterEach(() => {
  cleanup(); vi.unstubAllGlobals(); Object.assign(sessionRetryPolicy, real); setRequestSessionTag(null, null)
  document.documentElement.removeAttribute("data-return-check")
})

const become = async (id: string, tag: string) => {
  const before = who.tag
  who = { id, tag }
  await act(async () => { reportSessionChanged(before) })
  await waitFor(() => expect(screen.getByText(`read by ${id}`)).toBeTruthy())
}

it("empties the person's lists and keeps their unsaved edit for them alone", async () => {
  render(<QueryClientProvider client={new QueryClient()}><AuthProvider><Editor /></AuthProvider></QueryClientProvider>)
  await screen.findByText("read by alice")
  fireEvent.change(screen.getByLabelText("text"), { target: { value: "words of alice" } })

  await become("bob", "b1")
  expect(document.body.innerHTML).not.toContain("alice")
  expect((screen.getByLabelText("text") as HTMLInputElement).value).toBe("")

  await become("alice", "a2")
  expect(reads).toEqual(["alice", "bob", "alice"])
  fireEvent.click(await screen.findByRole("button", { name: "kept: words of alice" }))
  expect((screen.getByLabelText("text") as HTMLInputElement).value).toBe("words of alice")
})
