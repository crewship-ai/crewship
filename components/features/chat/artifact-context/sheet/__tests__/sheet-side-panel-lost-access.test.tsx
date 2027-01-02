import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, cleanup, fireEvent, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"

vi.mock("@/hooks/use-auth", async original => ({ ...await original<object>(), useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "human-1" } } }) }))

import { usePage } from "@/hooks/use-pages"
import { SheetSidePanel } from "../sheet-side-panel"

// The page query and the editor's availability question are the real ones; only the server is played.
const server = { page: 200, editing: 200, reads: 0 }
const answer = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })
const PAGE = { id: "pg_1", slug: "pg_1", name: "Quarterly plan", panels: [] }

/** Another part of the chat reads the page first, as the Sheet's card does. */
function Card() {
  return <p data-testid="card">{usePage("ws1", "@pg_1").page?.name ?? ""}</p>
}

async function openAfterReading(lose: () => void) {
  // As in the app, what was read counts as fresh for half a minute.
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: 30_000 } } })
  const view = (panel: boolean) => <QueryClientProvider client={client}>
    <Card />
    {panel && <SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={vi.fn()} />}
  </QueryClientProvider>
  const { rerender } = render(view(false))
  await waitFor(() => expect(screen.getByTestId("card")).toHaveTextContent("Quarterly plan"))
  expect(server.reads).toBe(1)
  lose()
  rerender(view(true))
}

describe("a Sheet whose access ends after its page was read", () => {
  beforeEach(() => {
    Object.assign(server, { page: 200, editing: 200, reads: 0 })
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input instanceof Request ? input.url : input)
      if (url.includes("/craft/availability")) return server.editing === 200 ? answer(200, { enabled: false }) : answer(server.editing, { error: "refused" })
      if (/\/api\/v1\/pages\/[^/]+\?/.test(url)) { server.reads++; return server.page === 200 ? answer(200, PAGE) : answer(server.page, { error: "refused" }) }
      return answer(404, { error: "not found" })
    }))
  })
  afterEach(() => { cleanup(); vi.unstubAllGlobals() })

  it.each([
    [403, 200], [404, 200], [410, 200],
    [403, 403], [404, 404], [410, 410],
  ])("says that it is not available when the page now answers %s and the editor question %s", async (page, editing) => {
    await openAfterReading(() => { server.page = page; server.editing = editing })
    expect(await screen.findByText("This Sheet is not available to you. It was deleted, or you no longer have access.")).toBeInTheDocument()
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Not available$/)
    expect(server.reads, "asked once more, not over and over").toBe(2)
    server.page = 200
    server.editing = 200
    fireEvent.click(screen.getByRole("button", { name: "Try again" }))
    await waitFor(() => expect(screen.queryByText(/not available to you/)).toBeNull())
  })

  it("keeps to the editor's own sentence while the page can still be read", async () => {
    await openAfterReading(() => {})
    expect(await screen.findByText(/Editing is not available here right now/)).toBeInTheDocument()
    await waitFor(() => expect(server.reads).toBe(2))
    expect(screen.queryByText(/not available to you/)).toBeNull()
  })
})
