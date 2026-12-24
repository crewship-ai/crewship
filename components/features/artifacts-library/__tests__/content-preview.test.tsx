import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const apiFetch = vi.hoisted(() => vi.fn())
const realtime = vi.hoisted(() => new Map<string, (event: { payload: Record<string, unknown> }) => void>())
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: (type: string, callback: (event: { payload: Record<string, unknown> }) => void) => { realtime.set(type, callback) } }))
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch }))

import { parseContentPreview } from "@/hooks/use-content-preview"
import { ContentPreview } from "../content-preview"

const ready = { state: "ready", kind: "sheet", version: "2", renderer: "sheet/1", body: { sheet: "Budget", rows: [["Rent", "25%"], ["Total", "2025-12-22"]], truncated: true } }
const pending = { state: "pending", kind: "sheet", version: "2", retry_after_ms: 1000 }

let show: (visible?: boolean) => void
const announce = (type: string, payload: Record<string, unknown> = {}) => act(async () => { realtime.get(type)!({ payload }) })
beforeEach(() => {
  const observers = new Set<IntersectionObserverCallback>()
  vi.stubGlobal("IntersectionObserver", class {
    constructor(private readonly callback: IntersectionObserverCallback) {}
    observe() { observers.add(this.callback) }
    disconnect() { observers.delete(this.callback) }
  })
  show = (visible = true) => act(() => { for (const callback of [...observers]) callback([{ isIntersecting: visible } as IntersectionObserverEntry], {} as IntersectionObserver) })
})
afterEach(() => { cleanup(); vi.useRealTimers(); vi.unstubAllGlobals(); apiFetch.mockReset(); realtime.clear() })

const card = (props: Partial<React.ComponentProps<typeof ContentPreview>> = {}) =>
  <ContentPreview workspaceId="ws 1" pageRef="@page/1" fallback={<i>icon</i>} waiting={<i>waiting</i>} className="h-[104px]" {...props} />
function open(props?: Partial<React.ComponentProps<typeof ContentPreview>>) {
  const client = new QueryClient()
  const wrap = (node: React.ReactNode) => <QueryClientProvider client={client}>{node}</QueryClientProvider>
  const view = render(wrap(card(props)))
  return { ...view, client, update: (next: Partial<React.ComponentProps<typeof ContentPreview>>) => view.rerender(wrap(card(next))) }
}

describe("ContentPreview", () => {
  it("asks only whether the content changed when it holds one, and still loses it with access", async () => {
    const held = () => apiFetch.mock.calls.at(-1)![1].headers?.["If-None-Match"]
    const reply = (response: () => Response) => apiFetch.mockImplementation(async () => response())
    const back = async (calls: number) => {
      await act(async () => { document.dispatchEvent(new Event("visibilitychange")); window.dispatchEvent(new Event("visibilitychange")) })
      await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(calls))
    }
    reply(() => Response.json(ready, { headers: { ETag: '"one"' } }))
    open()
    show()
    await screen.findByText("Rent")
    expect(held()).toBeUndefined()
    reply(() => new Response(null, { status: 304 }))
    await back(2)
    expect(held()).toBe('"one"')
    expect(screen.getByText("Rent")).toBeInTheDocument()
    reply(() => Response.json({ ...ready, body: { sheet: "Budget", rows: [["Lease"]] } }, { headers: { ETag: '"two"' } }))
    await back(3)
    expect(held()).toBe('"one"')
    await screen.findByText("Lease")
    reply(() => new Response(null, { status: 404 }))
    await back(4)
    expect(held()).toBe('"two"')
    expect(await screen.findByText("icon")).toBeInTheDocument()
    expect(screen.queryByText("Lease")).toBeNull()
  })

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

  it.each(["word", "pdf", "cad", "fig", "presentation"])("draws a picture of a %s, and its icon when the picture is broken", async kind => {
    apiFetch.mockImplementation(async () => Response.json({ state: "ready", kind, version: "2", body: { media_type: "image/jpeg", content: "AAAA", width: 4, height: 3 } }))
    const { container } = open()
    show()
    await waitFor(() => expect(container.querySelector("[data-picture-preview]")).not.toBeNull())
    const picture = container.querySelector("img")!
    expect(picture).toHaveAttribute("src", "data:image/jpeg;base64,AAAA")
    expect(picture).toHaveAttribute("alt", "")
    fireEvent.error(picture)
    expect(await screen.findByText("icon")).toBeInTheDocument()
    expect(container.querySelector("img")).toBeNull()
  })

  it.each([
    ["an SVG", { media_type: "image/svg+xml", content: "AAAA" }],
    ["markup", { media_type: "image/jpeg", content: "<svg onload=x>" }],
    ["another address", { media_type: "image/jpeg", content: "AA,https://example.test/x" }],
    ["nothing", { media_type: "image/jpeg", content: "" }],
    ["no body", undefined],
  ])("takes no picture from %s", (_name, body) => {
    expect(parseContentPreview({ state: "ready", kind: "pdf", version: "1", body })).toEqual({ state: "none" })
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
    await act(() => vi.advanceTimersByTimeAsync(50_000))
    expect(apiFetch).toHaveBeenCalledTimes(2)
  })

  it("shows the icon after a while, asks more slowly, and draws a preview that comes late", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    apiFetch.mockImplementation(async () => Response.json(pending))
    open()
    show()
    await act(() => vi.advanceTimersByTimeAsync(120_000))
    expect(apiFetch).toHaveBeenCalledTimes(13)
    expect(screen.getByText("icon")).toBeInTheDocument()
    show(false)
    await act(() => vi.advanceTimersByTimeAsync(120_000))
    expect(apiFetch).toHaveBeenCalledTimes(13)
    apiFetch.mockImplementation(async () => Response.json(ready))
    show()
    await act(() => vi.advanceTimersByTimeAsync(31_000))
    expect(await screen.findByText("Rent")).toBeInTheDocument()
  })

  it.each([
    ["the server says access may have changed", () => announce("page.access_recheck", { page_id: "page/1" })],
    ["it says so for every page", () => announce("page.access_recheck")],
    ["the connection came back", () => announce("realtime.reconnected")],
    ["a minute passed", () => act(() => vi.advanceTimersByTimeAsync(61_000))],
    ["the person returns to the tab", () => act(async () => { document.dispatchEvent(new Event("visibilitychange")); window.dispatchEvent(new Event("visibilitychange")) })],
  ])("takes the cells off an open card when access ended and %s", async (_name, happen) => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    apiFetch.mockImplementationOnce(async () => Response.json(ready)).mockImplementation(async () => new Response(null, { status: 404 }))
    open()
    show()
    await screen.findByText("Rent")
    await happen()
    expect(await screen.findByText("icon")).toBeInTheDocument()
    expect(screen.queryByText("Rent")).toBeNull()
    // A refusal is final until something says otherwise.
    await act(() => vi.advanceTimersByTimeAsync(300_000))
    expect(apiFetch).toHaveBeenCalledTimes(2)
  })

  it("leaves the cards of other pages alone, unless it knows only a slug", async () => {
    apiFetch.mockImplementation(async () => Response.json(ready))
    const { update } = open()
    show()
    await screen.findByText("Rent")
    await announce("page.access_recheck", { page_id: "other" })
    expect(apiFetch).toHaveBeenCalledTimes(1)
    update({ pageRef: "budget" })
    await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(2))
    await screen.findByText("Rent")
    await announce("page.access_recheck", { page_id: "other" })
    await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(3))
  })

  it("holds nothing and asks nothing while the card is off the screen", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    apiFetch.mockImplementation(async () => Response.json(ready))
    open()
    show()
    await screen.findByText("Rent")
    show(false)
    expect(screen.queryByText("Rent")).toBeNull()
    await act(() => vi.advanceTimersByTimeAsync(300_000))
    expect(apiFetch).toHaveBeenCalledTimes(1)
    show()
    expect(await screen.findByText("Rent")).toBeInTheDocument()
    expect(apiFetch).toHaveBeenCalledTimes(2)
  })

  it("recovers by itself after one failed request", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    apiFetch.mockImplementationOnce(async () => new Response(null, { status: 500 })).mockImplementation(async () => Response.json(ready))
    open()
    show()
    expect(await screen.findByText("icon")).toBeInTheDocument()
    await act(() => vi.advanceTimersByTimeAsync(5100))
    expect(await screen.findByText("Rent")).toBeInTheDocument()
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
