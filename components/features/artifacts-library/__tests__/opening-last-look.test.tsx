import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const apiFetch = vi.hoisted(() => vi.fn())
const human = vi.hoisted(() => ({ id: "ann" as string | null }))
const recheck = vi.hoisted(() => new Set<(event: { payload: Record<string, unknown> }) => void>())
vi.mock("@/hooks/use-realtime", async () => {
  const { useEffect } = await import("react")
  return { useRealtimeEventSafe: (type: string, callback: (event: { payload: Record<string, unknown> }) => void) => useEffect(() => {
    if (type !== "page.access_recheck") return
    recheck.add(callback)
    return () => { recheck.delete(callback) }
  }) }
})
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => human.id ? { status: "authenticated", data: { user: { id: human.id } } } : { status: "unauthenticated", data: null }, useIsInstanceAdmin: () => false }))
vi.mock("@/lib/mooring/native-read-loss", () => ({ verifyNativeReadLoss: () => Promise.resolve(false) }))
vi.mock("@/components/features/pages/native-early-open", () => ({ startEarlyOpen: () => ({ take: () => undefined, discard: () => {} }) }))
vi.mock("@/components/features/pages/native-craft-editor-host", () => ({ NativeCraftEditorHost: () => <div>host</div> }))
vi.mock("@/components/features/pages/file-craft-editor-host", () => ({ FileCraftEditorHost: () => <div>host</div> }))
import { ArtifactNativeEditor } from "../native-editor"

// The document was just saved: its picture is still being made, and the server
// answers with the one before. Each kind of document gets the same treatment.
const JPEG = { media_type: "image/jpeg", content: "AAAA" }
const pending = (kind: string, body: unknown) => () => Response.json({ state: "pending", kind, version: "3", retry_after_ms: 2000, last: { version: "2", body } })
let asked: { url: string; answer: (response: Response) => void }[] = []
const drawn = () => document.querySelector("[data-opening-preview]")
const tree = (client: QueryClient) => <QueryClientProvider client={client}><ArtifactNativeEditor workspaceId="w" pageId="p" fallback={<p>closed</p>} /></QueryClientProvider>
function open() {
  const client = new QueryClient(), view = render(tree(client))
  return { again: () => view.rerender(tree(client)), leave: view.unmount }
}
const questions = (count: number) => waitFor(() => expect(asked).toHaveLength(count))
const answer = (response: Response) => act(async () => { asked.at(-1)!.answer(response) })

beforeEach(() => {
  asked = []; human.id = "ann"; recheck.clear()
  apiFetch.mockImplementation((url: string) => new Promise(resolve => { if (url.includes("/preview?")) asked.push({ url, answer: resolve }) }))
})
afterEach(cleanup)

it.each(["sheet", "word", "cad", "fig", "presentation"])("shows the look before of a %s, once the server answered this opening", async kind => {
  const body = kind === "sheet" ? { sheet: "Budget", rows: [["Before"]] } : JPEG
  open()
  await questions(1)
  expect(asked[0].url).toContain("last=1")
  expect(drawn()).toBeNull()
  await answer(pending(kind, body)())
  await waitFor(() => expect(drawn()).not.toBeNull())
  if (kind === "sheet") expect(drawn()).toHaveTextContent("Before")
  else expect(drawn()!.querySelector("img")).toHaveAttribute("src", "data:image/jpeg;base64,AAAA")
})

it("says that the latest version is still loading, and lets nobody click or type into the one before", async () => {
  open()
  await questions(1)
  await screen.findByText("Opening…")
  await answer(pending("word", JPEG)())
  expect(await screen.findByText("Earlier preview – loading the latest version…")).toHaveAttribute("role", "status")
  expect(screen.queryByText("Opening…")).toBeNull()
  expect(drawn()).toHaveAttribute("inert")
  expect(drawn()!.contains(screen.getByText("Earlier preview – loading the latest version…"))).toBe(false)
  // The picture of the latest version is asked for soon, and the one before is not sent again.
  await questions(2)
  expect(asked[0].url).not.toContain("held=")
  expect(asked[1].url).toContain("held=2")
  await answer(pending("word", undefined)())
  await questions(3)
  expect(drawn()).not.toBeNull()
  await answer(Response.json({ state: "ready", kind: "word", version: "3", body: { ...JPEG, content: "BBBB" } }))
  await waitFor(() => expect(drawn()!.querySelector("img")).toHaveAttribute("src", "data:image/jpeg;base64,BBBB"))
  expect(screen.queryByText("Earlier preview – loading the latest version…")).toBeNull()
})

it("detaches the earlier image before the shared picture decodes", async () => {
  open()
  await questions(1)
  await answer(pending("word", JPEG)())
  await waitFor(() => expect(drawn()?.querySelector("img")).toBeInTheDocument())
  const earlier = drawn()!.querySelector("img")
  await questions(2)
  await answer(Response.json({ state: "ready", kind: "word", version: "1", body: { ...JPEG, content: "BBBB" } }))
  await waitFor(() => expect(drawn()?.querySelector("img")).toHaveAttribute("src", "data:image/jpeg;base64,BBBB"))
  expect(earlier).not.toBeInTheDocument()
})

it("never displays an earlier PDF even if the response includes one", async () => {
  open()
  await questions(1)
  await answer(pending("pdf", JPEG)())
  await questions(2)
  expect(drawn()).toBeNull()
  expect(asked[1].url).not.toContain("held=")
})

// No event says so: the person may still read the shared version, so the answer stays a pending 200.
it.each([
  ["nothing earlier any more", {}],
  ["another earlier version without its look", { last: { version: "1" } }],
])("takes it away when the next answer has %s", async (_, rest) => {
  open()
  await questions(1)
  await answer(pending("word", JPEG)())
  await waitFor(() => expect(drawn()).not.toBeNull())
  await questions(2)
  expect(drawn()).not.toBeNull()
  await answer(Response.json({ state: "pending", kind: "word", version: "1", retry_after_ms: 2000, ...rest }))
  await waitFor(() => expect(drawn()).toBeNull())
  expect(screen.queryByText("Earlier preview – loading the latest version…")).toBeNull()
  await questions(3)
  expect(asked[2].url).not.toContain("held=")
  await answer(pending("word", undefined)())
  await questions(4)
  expect(drawn()).toBeNull()
})

it("takes it away as soon as access may have changed, and for good when the server refuses", async () => {
  open()
  await questions(1)
  await answer(pending("word", JPEG)())
  await waitFor(() => expect(drawn()).not.toBeNull())
  await act(async () => { for (const callback of [...recheck]) callback({ payload: { page_id: "p" } }) })
  await waitFor(() => expect(drawn()).toBeNull())
  await questions(2)
  const seen: boolean[] = [], watch = new MutationObserver(() => { seen.push(drawn() !== null) })
  watch.observe(document.body, { childList: true, subtree: true })
  await answer(new Response(null, { status: 404 }))
  await act(() => new Promise(done => setTimeout(done, 50)))
  watch.disconnect()
  expect(seen).not.toContain(true)
  expect(drawn()).toBeNull()
})

it("keeps nothing after signing out, nor for the next opening", async () => {
  const view = open()
  await questions(1)
  await answer(pending("word", JPEG)())
  await waitFor(() => expect(drawn()).not.toBeNull())
  human.id = null
  view.again()
  expect(drawn()).toBeNull()
  human.id = "ann"
  view.again()
  expect(drawn()).toBeNull()
  await questions(2)
  expect(drawn()).toBeNull()
})
