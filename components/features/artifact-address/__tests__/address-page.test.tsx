import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const mock = vi.hoisted(() => ({ fetch: vi.fn(), access: "trusted", target: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: mock.fetch }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } } }) }))
vi.mock("@/hooks/use-access-mode", () => ({ useAccessMode: () => mock.access }))
vi.mock("@/components/features/chat/artifact-context/projects/artifact-viewer-context", () => ({
  ArtifactViewerProvider: ({ workspaceId, target, children }: { workspaceId: string; target: unknown; children: React.ReactNode }) => { mock.target(workspaceId, target); return children },
}))
vi.mock("@/components/features/chat/artifact-context/viewer/artifact-viewer-panel", () => ({
  ArtifactViewerPanel: ({ render }: { render: (parts: unknown) => React.ReactNode }) => render({
    data: { name: "Sales overview" }, previewKind: "app-kit", screens: ["a", "b"], screen: "a", labelOf: (path: string) => path, setScreen: () => {}, canvasRef: { current: null }, preview: <p>THE APP</p>,
  }),
}))
vi.mock("@/components/features/artifacts-library/shared-artifact-preview", () => ({
  SharedArtifactPreview: ({ id, version, full }: { id: string; version: number; full?: boolean }) => <p>guest {id} v{version} {full ? "full" : "card"}</p>,
}))

import { useAppStore } from "@/lib/store"
import { ArtifactAddressPage } from "../address-page"

const answer = (body: unknown, status = 200) => mock.fetch.mockImplementation(async () => Response.json(body, { status }))
const target = (version: number) => ({ page_id: "p1", workspace_id: "ws2", version })
const open = () => render(<QueryClientProvider client={new QueryClient()}><ArtifactAddressPage name="sales" fallback={<p>LIBRARY</p>} /></QueryClientProvider>)

beforeEach(() => { mock.access = "trusted"; mock.target.mockReset(); mock.fetch.mockReset(); useAppStore.setState({ fullArea: false }) })
afterEach(cleanup)

it("opens the shared version in the address's own workspace, without navigation", async () => {
  answer(target(4))
  const { unmount } = open()
  expect(await screen.findByText("THE APP")).toBeInTheDocument()
  expect(mock.fetch.mock.calls[0][0]).toBe("/api/v1/artifact-addresses/sales")
  expect(mock.target).toHaveBeenCalledWith("ws2", { slug: "@p1", version: 4 })
  expect(useAppStore.getState().fullArea).toBe(true)
  expect(document.title).toBe("Sales overview")
  expect(screen.queryByRole("navigation", { name: "Screens" })).toBeNull()
  unmount()
  expect(useAppStore.getState().fullArea).toBe(false)
})

it("leaves a name that opens nothing to the older links, with navigation", async () => {
  answer({ error: "artifact not found" }, 404)
  open()
  expect(await screen.findByText("LIBRARY")).toBeInTheDocument()
  expect(useAppStore.getState().fullArea).toBe(false)
})

it("tells the owner that nothing is shared yet and leads to the draft", async () => {
  answer(target(0))
  open()
  expect(await screen.findByRole("heading", { name: "Nothing is shared yet" })).toBeInTheDocument()
  expect(screen.getByRole("link", { name: "Open the draft" })).toHaveAttribute("href", "/artifacts/p1?workspace_id=ws2")
})

it("gives a guest the static view of the same version", async () => {
  mock.access = "restricted"
  answer(target(4))
  open()
  expect(await screen.findByText("guest p1 v4 full")).toBeInTheDocument()
})

it("does not take a failure for a missing address", async () => {
  answer({ error: "down" }, 500)
  open()
  const again = await screen.findByRole("button", { name: "Try again" })
  expect(screen.queryByText("LIBRARY")).toBeNull()
  answer(target(4))
  fireEvent.click(again)
  await waitFor(() => expect(screen.getByText("THE APP")).toBeInTheDocument())
})
