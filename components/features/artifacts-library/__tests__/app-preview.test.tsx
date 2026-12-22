// An App's card shows its first page without the author's code, only when that page has something to show.
// That the frame removes the author's code is checked in Chromium (artifact-static-preview.browser.test.ts): happy-dom cannot run DOMPurify.
import { act, cleanup, render, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const apiFetch = vi.hoisted(() => vi.fn())
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))
vi.mock("@/lib/api-fetch", async original => ({ ...(await original<object>()), apiFetch }))
import { parseContentPreview, type AppPagePreview } from "@/hooks/use-content-preview"
import { readablePage } from "../app-preview"
import { ContentPreview } from "../content-preview"

const PAGE = `<link rel="stylesheet" href="site.css"><h1>Pricing for a team of twelve people</h1><img src="photos/a.png" alt="Team"><img src="photos/gone.png"><script>window.ran = true</script>`
const file = (path: string, content: string) => ({ path, content, media_type: path.endsWith(".css") ? "text/css" : "text/html" })
const page = (html: string, over: Partial<AppPagePreview> = {}): AppPagePreview => ({ entrypoint: "index.html", files: [file("index.html", html), file("site.css", "h1{color:teal}")], images: [{ path: "photos/a.png", media_type: "image/png", content: "aGk=" }], ...over })
const answer = (body: unknown, over = {}) => ({ state: "ready", kind: "app", version: "3", renderer: "app/1", body, ...over })

let show: (visible: boolean) => void
beforeEach(() => {
  vi.stubGlobal("IntersectionObserver", class { constructor(cb: (entries: { isIntersecting: boolean }[]) => void) { show = visible => act(() => cb([{ isIntersecting: visible }])) } observe() {} disconnect() {} })
  apiFetch.mockReset()
})
afterEach(() => { cleanup(); vi.unstubAllGlobals() })
const card = () => render(<QueryClientProvider client={new QueryClient()}><ContentPreview workspaceId="w" pageRef="@p1" revision="1" fallback={<i>drawing</i>} /></QueryClientProvider>)

it.each([
  ["a page with text", PAGE, true],
  ["a page its code fills", "<div id=root></div><script>let a = 'long enough text in a script'</script>", false],
  ["a page whose form takes the name of a method", `<form name="querySelectorAll"></form>${PAGE}`, true],
  ["an empty page", "", false],
])("%s", (_, html, shown) => { expect(readablePage(page(html)) !== null).toBe(shown) })

it("reads the small preview only while the card is on the screen, and shows it inert in the viewer's own sandbox", async () => {
  apiFetch.mockImplementation(async () => Response.json(answer(page(PAGE))))
  const { container } = card()
  expect(apiFetch).not.toHaveBeenCalled()
  show(true)
  await vi.waitFor(() => expect(container.querySelector("iframe")).not.toBeNull())
  expect(apiFetch.mock.calls.map(call => call[0])).toEqual(["/api/v1/pages/%40p1/preview?workspace_id=w"])
  const frame = container.querySelector("iframe")!, drawn = frame.getAttribute("srcdoc")!
  expect(frame.getAttribute("sandbox")).toBe("allow-scripts")
  expect(drawn).toContain("Pricing for a team")
  expect(drawn).toContain("h1{color:teal}")
  expect(drawn).toContain("data:image/png;base64,aGk=")
  expect(frame.closest("[inert]")).not.toBeNull()
  show(false)
  expect(container.querySelector("iframe")).toBeNull()
})

it.each([
  ["refused", () => new Response(null, { status: 404 })],
  ["too large", () => Response.json({ state: "unsupported", kind: "app", version: "3" })],
])("keeps the drawing when the preview is %s", async (_, reply) => {
  apiFetch.mockImplementation(async () => reply())
  const { container } = card()
  show(true)
  await vi.waitFor(() => expect(apiFetch).toHaveBeenCalledOnce())
  expect(await screen.findByText("drawing")).toBeInTheDocument()
  expect(container.querySelector("iframe")).toBeNull()
})

it("draws Slides for a deck the catalog took for an App", async () => {
  apiFetch.mockImplementation(async () => Response.json({ state: "unsupported", kind: "slides", version: "1" }))
  card()
  show(true)
  await vi.waitFor(() => expect(screen.queryByText("drawing")).toBeNull())
})

it("takes only a well-formed page, and only raster pictures", () => {
  expect(parseContentPreview(answer({ entrypoint: "index.html", files: [{ path: "index.html" }] }))).toEqual({ state: "none" })
  const parsed = parseContentPreview(answer(page(PAGE, { images: [{ path: "a.svg", media_type: "image/svg+xml", content: "aGk=" }, { path: "b.png", media_type: "image/png", content: '" onerror="x' }] })))
  expect(parsed).toMatchObject({ state: "ready", page: { images: [] } })
})
