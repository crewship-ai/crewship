import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const apiFetch = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch }))

import { parseContentPreview } from "@/hooks/use-content-preview"
import { ContentPreview } from "../content-preview"

const ready = { state: "ready", kind: "sheet", version: "2", renderer: "sheet/1", body: { sheet: "Budget", rows: [["Rent", "25%"], ["Total", "2025-12-22"]], truncated: true } }
const pending = { state: "pending", kind: "sheet", version: "2", retry_after_ms: 1000 }

let show: () => void
beforeEach(() => {
  const observers = new Set<IntersectionObserverCallback>()
  vi.stubGlobal("IntersectionObserver", class {
    constructor(private readonly callback: IntersectionObserverCallback) {}
    observe() { observers.add(this.callback) }
    disconnect() { observers.delete(this.callback) }
  })
  show = () => act(() => { for (const callback of [...observers]) callback([{ isIntersecting: true } as IntersectionObserverEntry], {} as IntersectionObserver) })
})
afterEach(() => { cleanup(); vi.useRealTimers(); vi.unstubAllGlobals(); apiFetch.mockReset() })

const card = (props: Partial<React.ComponentProps<typeof ContentPreview>> = {}) =>
  <ContentPreview workspaceId="ws 1" pageRef="@page/1" fallback={<i>icon</i>} waiting={<i>waiting</i>} className="h-[104px]" {...props} />
function open(props?: Partial<React.ComponentProps<typeof ContentPreview>>) {
  const client = new QueryClient()
  const wrap = (node: React.ReactNode) => <QueryClientProvider client={client}>{node}</QueryClientProvider>
  const view = render(wrap(card(props)))
  return { ...view, client, update: (next: Partial<React.ComponentProps<typeof ContentPreview>>) => view.rerender(wrap(card(next))) }
}

describe("ContentPreview", () => {
  it("asks only once the card is on the screen, then draws the cells as text", async () => {
    apiFetch.mockImplementation(async () => Response.json(ready))
    const { container } = open()
    expect(screen.getByText("waiting")).toBeInTheDocument()
    expect(apiFetch).not.toHaveBeenCalled()
    show()
    expect(await screen.findByText("25%")).toBeInTheDocument()
    expect(apiFetch).toHaveBeenCalledTimes(1)
    expect(apiFetch.mock.calls[0][0]).toBe("/api/v1/pages/%40page%2F1/preview?workspace_id=ws+1")
    // The card around it is the control, and names itself.
    expect(container.querySelectorAll("a,button,input,img,iframe,[tabindex]")).toHaveLength(0)
    expect(container.querySelector("[data-content-preview]")).toHaveAttribute("aria-hidden", "true")
  })

  it("keeps the frame the same in every state", async () => {
    apiFetch.mockImplementation(async () => Response.json(ready))
    const { container } = open()
    const frame = container.querySelector("[data-content-preview]")!
    const before = frame.className
    show()
    await screen.findByText("Rent")
    expect(container.querySelector("[data-content-preview]")).toBe(frame)
    expect(frame.className).toBe(before)
    // The cells are laid over the frame, so they cannot stretch it.
    expect(container.querySelector("[data-sheet-preview]")!.className).toContain("absolute inset-0")
  })

  it.each([
    ["unsupported", () => Response.json({ state: "unsupported", kind: "sheet", version: "2" })],
    ["failed", () => Response.json({ state: "failed", kind: "sheet", version: "2" })],
    ["a kind it cannot draw", () => Response.json({ ...ready, kind: "word" })],
    ["not found", () => new Response(null, { status: 404 })],
    ["not JSON", () => new Response("<html>")],
  ])("shows the icon for %s", async (_name, answer) => {
    apiFetch.mockImplementation(async () => answer())
    open()
    show()
    expect(await screen.findByText("icon")).toBeInTheDocument()
    expect(apiFetch).toHaveBeenCalledTimes(1)
  })

  it("asks again while the preview is being made", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    apiFetch.mockImplementationOnce(async () => Response.json(pending)).mockImplementation(async () => Response.json(ready))
    open()
    show()
    await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(1))
    expect(screen.getByText("waiting")).toBeInTheDocument()
    await act(() => vi.advanceTimersByTimeAsync(1100))
    expect(await screen.findByText("Rent")).toBeInTheDocument()
    await act(() => vi.advanceTimersByTimeAsync(60_000))
    expect(apiFetch).toHaveBeenCalledTimes(2)
  })

  it("does not ask forever", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    apiFetch.mockImplementation(async () => Response.json(pending))
    open()
    show()
    await act(() => vi.advanceTimersByTimeAsync(120_000))
    expect(apiFetch).toHaveBeenCalledTimes(10)
  })

  it("takes the content off the screen when a later request is refused", async () => {
    apiFetch.mockImplementationOnce(async () => Response.json(ready)).mockImplementation(async () => new Response(null, { status: 404 }))
    const { client } = open()
    show()
    await screen.findByText("Rent")
    await act(() => client.invalidateQueries({ queryKey: ["content-preview"] }))
    expect(await screen.findByText("icon")).toBeInTheDocument()
    expect(screen.queryByText("Rent")).toBeNull()
  })

  it("asks again when the content changed", async () => {
    apiFetch.mockImplementation(async () => Response.json(ready))
    const { update } = open({ revision: "1" })
    show()
    await screen.findByText("Rent")
    update({ revision: "2" })
    await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(2))
  })

  it("keeps the icon where the browser cannot tell what is on the screen", () => {
    vi.stubGlobal("IntersectionObserver", undefined)
    open()
    expect(screen.getByText("icon")).toBeInTheDocument()
    expect(apiFetch).not.toHaveBeenCalled()
  })
})

describe("parseContentPreview", () => {
  it.each([null, "x", {}, { state: "ready", kind: "sheet" }, { ...ready, body: { rows: [] } }, { ...ready, body: { rows: [[1]] } }, { ...ready, body: { rows: ["ab"] } }])("draws nothing from %j", value => {
    expect(parseContentPreview(value)).toEqual({ state: "none" })
  })
  it("bounds the wait", () => {
    expect(parseContentPreview({ state: "pending", retry_after_ms: 0 })).toEqual({ state: "pending", retryAfterMs: 1000 })
    expect(parseContentPreview({ state: "pending", retry_after_ms: 1e9 })).toEqual({ state: "pending", retryAfterMs: 30_000 })
  })
})
