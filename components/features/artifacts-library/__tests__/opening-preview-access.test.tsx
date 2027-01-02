import { notifyManager, QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const apiFetch = vi.hoisted(() => vi.fn())
const human = vi.hoisted(() => ({ id: "ann" }))
const realtime = vi.hoisted(() => new Map<string, Set<(event: { payload: Record<string, unknown> }) => void>>())
vi.mock("@/hooks/use-realtime", async () => {
  const { useEffect } = await import("react")
  return { useRealtimeEventSafe: (type: string, callback: (event: { payload: Record<string, unknown> }) => void) => useEffect(() => {
    const all = realtime.get(type) ?? new Set()
    realtime.set(type, all.add(callback))
    return () => { all.delete(callback) }
  }) }
})
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ status: "authenticated", data: { user: { id: human.id } } }), useIsInstanceAdmin: () => false }))
vi.mock("@/lib/mooring/native-read-loss", () => ({ verifyNativeReadLoss: () => Promise.resolve(false) }))
vi.mock("@/components/features/pages/native-early-open", () => ({ startEarlyOpen: () => ({ take: () => undefined, discard: () => {} }) }))
vi.mock("@/components/features/pages/native-craft-editor-host", () => ({ NativeCraftEditorHost: () => <div>host</div> }))
vi.mock("@/components/features/pages/file-craft-editor-host", () => ({ FileCraftEditorHost: () => <div>host</div> }))
import { useContentPreview } from "@/hooks/use-content-preview"
import { ArtifactNativeEditor } from "../native-editor"

// The real hook with a real QueryClient: a card of the same document is on the
// screen and holds its preview while the document is being opened.
const sheet = (cell: string) => () => Response.json({ state: "ready", kind: "sheet", body: { sheet: "Budget", rows: [[cell]] } })
const refused = () => new Response(null, { status: 403 })
let asked: { signal: AbortSignal; answer: (response: () => Response) => Promise<void> }[] = []
/** Everything the opening put on the screen, however briefly. */
let shown: string[] = []
let watch: MutationObserver
let client: QueryClient

function Card() {
  const answer = useContentPreview("w", "@p")
  return <p data-testid="card">{answer?.state === "ready" && "sheet" in answer ? answer.sheet.rows[0][0] : "icon"}</p>
}
const opening = () => document.querySelector("[data-opening-preview]")?.textContent
/** The change asks the server again; done once that question is out. */
const announce = async (type: string, payload = {}) => {
  const before = asked.length
  await act(async () => { for (const callback of [...realtime.get(type) ?? []]) callback({ payload }) })
  await questions(before + 1)
}
/** Until the page has asked `count` times. What it shows while it waits is on the screen by then. */
const questions = async (count: number) => { await waitFor(() => expect(asked.length).toBeGreaterThanOrEqual(count)); await told() }
/** Until every observer heard what the queries know so far: this waits in the same line as their news. */
const told = () => act(() => new Promise<void>(done => notifyManager.schedule(() => done())))

function start() {
  client = new QueryClient()
  const tree = (open: boolean, card = true) => <QueryClientProvider client={client}>{card && <Card />}{open && <ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} />}</QueryClientProvider>
  const view = render(tree(false))
  return { show: (open: boolean, card = true) => view.rerender(tree(open, card)) }
}

beforeEach(() => {
  asked = []; shown = []; human.id = "ann"; realtime.clear()
  apiFetch.mockImplementation((url: string, init: { signal: AbortSignal }) => new Promise((resolve, reject) => {
    if (!url.includes("/preview?")) return // the editor's own answer never comes here
    init.signal.addEventListener("abort", () => reject(init.signal.reason))
    asked.push({ signal: init.signal, answer: async response => {
      const waiting = client.isFetching()
      await act(async () => { resolve(response()) })
      // An answer nobody waits for any more changes nothing; any other one has been read to its end.
      if (!init.signal.aborted) await waitFor(() => expect(client.isFetching()).toBeLessThan(waiting))
      await told()
    } })
  }))
  watch = new MutationObserver(() => { const now = opening(); if (now !== undefined) shown.push(now) })
  watch.observe(document.body, { childList: true, subtree: true, characterData: true })
})
afterEach(() => { watch.disconnect(); cleanup() })

it("never shows what a card holds before the server refuses this opening", async () => {
  const view = start()
  await questions(1)
  await asked[0].answer(sheet("Salary 1"))
  expect(screen.getByTestId("card")).toHaveTextContent("Salary 1")
  view.show(true)
  expect(opening()).toBeUndefined()
  await questions(2)
  expect(opening()).toBeUndefined()
  expect(asked).toHaveLength(2)
  await asked[1].answer(refused)
  expect(screen.getByTestId("opening-surface")).toBeInTheDocument()
  expect(shown).toEqual([])
})

it("shows the preview once the server answered this opening, and the next opening waits again", async () => {
  const view = start()
  await questions(1)
  await asked[0].answer(sheet("Salary 1"))
  view.show(true)
  await questions(2)
  await asked[1].answer(sheet("Salary 2"))
  expect(opening()).toBe("Salary 2")
  // Closed and opened again in one step, before any cache could let go.
  view.show(false); view.show(true)
  expect(opening()).toBeUndefined()
  await questions(3)
  expect(opening()).toBeUndefined()
  await asked.at(-1)!.answer(refused)
  expect(opening()).toBeUndefined()
})

it("does not carry a preview over to another person", async () => {
  const view = start()
  await questions(1)
  await asked[0].answer(sheet("Salary 1"))
  view.show(true)
  await questions(2)
  await asked[1].answer(sheet("Salary 1"))
  expect(opening()).toBe("Salary 1")
  human.id = "bob"
  shown = []
  view.show(true)
  expect(opening()).toBeUndefined()
  await questions(3)
  await asked.at(-1)!.answer(refused)
  expect(shown).toEqual([])
})

it.each([["page.access_recheck", { page_id: "p" }], ["page.access_recheck", {}], ["realtime.reconnected", {}]])("hides the preview on %s %j until it is confirmed again", async (type, payload) => {
  const view = start()
  await questions(1)
  await asked[0].answer(sheet("Salary 1"))
  view.show(true)
  await questions(2)
  await asked[1].answer(sheet("Salary 1"))
  expect(opening()).toBe("Salary 1")
  await announce(type, payload)
  expect(opening()).toBeUndefined()
  await asked.at(-1)!.answer(sheet("Salary 1"))
  expect(opening()).toBe("Salary 1")
})

it("drops an answer that was asked for before access changed", async () => {
  const view = start()
  view.show(true, false)
  await questions(1)
  const early = asked.at(-1)!
  await announce("page.access_recheck", { page_id: "p" })
  expect(early.signal.aborted).toBe(true)
  await early.answer(sheet("Salary 1"))
  expect(opening()).toBeUndefined()
  await asked.at(-1)!.answer(refused)
  expect(shown).toEqual([])
})
