// A project's card shows its first page without the author's code, only when that page has something to show.
import { act, cleanup, render, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { ArtifactFile } from "@/components/features/chat/artifact-context/projects/types"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/components/features/chat/artifact-context/projects/client", async original => ({ ...(await original<object>()), fetchArtifactProject: request }))
vi.mock("@/hooks/use-auth", async original => ({ ...(await original<object>()), useSessionSafe: () => ({ data: { user: { id: "u1" } }, status: "authenticated" }) }))
import { AppPreview, firstPage } from "../app-preview"

const file = (path: string, content: string): ArtifactFile => ({ path, content, media_type: path.endsWith(".html") ? "text/html" : "application/json" }) as ArtifactFile
const project = (...files: ArtifactFile[]) => ({ manifest: { version: 3, entrypoint: "index.html", files }, attached_files: [] }) as never
const PAGE = "<h1>Pricing for a team of twelve people</h1><script>window.ran = true</script>"

let show: (visible: boolean) => void
beforeEach(() => {
  vi.stubGlobal("IntersectionObserver", class { constructor(cb: (entries: { isIntersecting: boolean }[]) => void) { show = visible => act(() => cb([{ isIntersecting: visible }])) } observe() {} disconnect() {} })
  request.mockReset()
})
afterEach(() => { cleanup(); vi.unstubAllGlobals() })
const card = () => render(<QueryClientProvider client={new QueryClient()}><AppPreview workspaceId="w" pageRef="@p1" revision="1" fallback={<i>drawing</i>} /></QueryClientProvider>)

it.each([
  ["a page with text", [file("index.html", PAGE)], true],
  ["an app with its own code and readable text", [file("index.html", PAGE), file("interactive.json", "{}")], true],
  ["a page its code fills", [file("index.html", "<div id=root></div><script>let a = 'long enough text in a script'</script>")], false],
  ["a page filled from data", [file("index.html", PAGE), file("dashboard.json", "{}")], false],
  ["a deck", [file("index.html", PAGE), file("deck.json", "{}")], false],
])("%s", (_, files, shown) => { expect(firstPage(project(...files)) !== null).toBe(shown) })

it("reads nothing until the card is on the screen, then shows the page inert, in the viewer's own sandbox", async () => {
  request.mockResolvedValue(project(file("index.html", PAGE)))
  const { container } = card()
  expect(request).not.toHaveBeenCalled()
  show(true)
  await vi.waitFor(() => expect(container.querySelector("iframe")).not.toBeNull())
  const frame = container.querySelector("iframe")!
  expect(frame.getAttribute("sandbox")).toBe("allow-scripts")
  expect(frame.getAttribute("srcdoc")).toContain("Pricing for a team")
  expect(frame.closest("[inert]")).not.toBeNull()
  show(false)
  expect(container.querySelector("iframe")).toBeNull()
})

it("keeps the drawing when the page may not be read", async () => {
  request.mockRejectedValue(new Error("no"))
  const { container } = card()
  show(true)
  await vi.waitFor(() => expect(request).toHaveBeenCalledOnce())
  expect(screen.getByText("drawing")).toBeInTheDocument()
  expect(container.querySelector("iframe")).toBeNull()
})
