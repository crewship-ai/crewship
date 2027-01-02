import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const apiFetch = vi.hoisted(() => vi.fn())
const realtime = vi.hoisted(() => new Map<string, (event: { payload: Record<string, unknown> }) => void>())
vi.mock("@/hooks/use-realtime", async original => ({ ...(await original<typeof import("@/hooks/use-realtime")>()), useRealtimeEventSafe: (type: string, callback: (event: { payload: Record<string, unknown> }) => void) => { realtime.set(type, callback) } }))
vi.mock("@/lib/api-fetch", async original => ({ ...(await original<typeof import("@/lib/api-fetch")>()), apiFetch }))

import { ContentPreview } from "../content-preview"

const panel = (id: string, label: string) => ({
  id, schema: "status.v1", title: `Title ${id}`, owner: "crew/ops", producer: "script/x", sla_seconds: 3600, span: 12, state: "fresh",
  actions: [{ id: "go", label: "Run it now", routine: "r" }], data: { items: [{ name: "Memory", state: "ok", label }] }, produced_at: new Date().toISOString(),
})
const answer = (label: string, count = 1) => new Response(JSON.stringify({ id: "p", slug: "lab", name: "Lab", panels: Array.from({ length: count }, (_, i) => panel(`p${i}`, label)) }))
let show: () => void
beforeEach(() => {
  let seen: IntersectionObserverCallback
  vi.stubGlobal("IntersectionObserver", class { constructor(callback: IntersectionObserverCallback) { seen = callback } observe() {} disconnect() {} })
  show = () => act(() => seen([{ isIntersecting: true } as IntersectionObserverEntry], {} as IntersectionObserver))
})
afterEach(() => { cleanup(); vi.unstubAllGlobals(); apiFetch.mockReset(); realtime.clear() })
const open = () => render(<QueryClientProvider client={new QueryClient()}><ContentPreview panels workspaceId="ws 1" pageRef="@p" fallback={<i>icon</i>} /></QueryClientProvider>)

it("draws the page's own panels, without its buttons, only once the card is on the screen", async () => {
  apiFetch.mockImplementation(async () => answer("348 MB", 9))
  const { container } = open()
  expect(apiFetch).not.toHaveBeenCalled()
  show()
  expect((await screen.findAllByText("348 MB", {}, { timeout: 5000 })).length).toBe(6)
  expect(apiFetch.mock.calls[0][0]).toBe("/api/v1/pages/%40p?workspace_id=ws+1")
  expect(container.querySelector("button")).toBeNull()
  expect(container.querySelector("[data-panels-preview]")).toHaveAttribute("inert")
})

it("goes back to the drawing when the reader may no longer see the page", async () => {
  apiFetch.mockImplementation(async () => answer("348 MB"))
  open(); show()
  await screen.findByText("348 MB", {}, { timeout: 5000 })
  apiFetch.mockImplementation(async () => new Response("{}", { status: 404 }))
  await act(async () => { realtime.get("page.access_recheck")!({ payload: { page_id: "p" } }) })
  await waitFor(() => expect(screen.queryByText("348 MB")).toBeNull())
  expect(screen.getByText("icon")).toBeInTheDocument()
})
