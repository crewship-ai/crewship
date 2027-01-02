import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const state = vi.hoisted(() => ({ file: vi.fn(), draw: vi.fn() }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-dashboard-data", () => ({ useArtifactDashboardData: () => ({ collections: [], pending: false }) }))
vi.mock("@/components/features/chat/artifact-context/projects/client", async original => ({ ...await original<object>(), fetchArtifactFile: state.file }))
// The test environment has no WebGL.
vi.mock("@/lib/pages/app-kit/model-scene", () => ({ drawModel: state.draw }))

import { checkApp } from "@/lib/pages/app-kit/check"
import AppKitView from "../app-kit-view"

const attached = (path: string, media_type: string, inline: boolean, digit: string) => ({ path, sha256: digit.repeat(64), size: 2048, media_type, inline })
const PICTURE = attached("garden.png", "image/png", true, "a"), MODEL = attached("garden.glb", "model/gltf-binary", false, "b")
const scene = () => ({ turn: vi.fn(), move: vi.fn(), reset: vi.fn(), dispose: vi.fn() })

function open(files = [PICTURE, MODEL], image: object | null = { file: "garden.png", alt: "The garden from above" }) {
  const block = { id: "garden", type: "model", title: "Garden", file: "garden.glb", ...(image && { image }) }
  const sources = [{ path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "T", screens: [{ id: "s", title: "S", blocks: [block] }] }) }]
  return render(<QueryClientProvider client={new QueryClient()}>
    <AppKitView check={checkApp(sources)} pageId="p1" files={sources} screen="" onScreen={() => {}} source={{ workspaceId: "w", slug: "@p1", version: 3, files }} />
  </QueryClientProvider>)
}
const model = () => screen.findByRole("application", { name: "3D model: Garden" })
const asked = () => state.file.mock.calls.map(call => call[3])

beforeEach(() => {
  vi.stubGlobal("IntersectionObserver", undefined)
  vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: vi.fn(() => "blob:picture"), revokeObjectURL: vi.fn() }))
  state.file.mockImplementation(async () => new ArrayBuffer(4))
})
afterEach(() => { cleanup(); vi.unstubAllGlobals(); state.file.mockReset(); state.draw.mockReset() })

it("turns and zooms the model by buttons and keys", async () => {
  const drawn = scene()
  state.draw.mockResolvedValue(drawn)
  open()
  fireEvent.click(await screen.findByRole("button", { name: "Turn left" }))
  expect(drawn.turn).toHaveBeenLastCalledWith(-1 / 12, 0)
  fireEvent.click(screen.getByRole("button", { name: "Closer" }))
  expect(drawn.move).toHaveBeenLastCalledWith(0.8)
  fireEvent.keyDown(await model(), { key: "ArrowDown" })
  expect(drawn.turn).toHaveBeenLastCalledWith(0, 1 / 24)
  fireEvent.keyDown(await model(), { key: "Home" })
  expect(drawn.reset).toHaveBeenCalledTimes(1)
  expect(screen.getByText("Drag to turn the model.")).toBeInTheDocument()
  expect(state.draw.mock.calls[0][2].inPage).toBe(true)
})

it("moves to the whole screen and back, and gives up each drawing", async () => {
  const drawings = [scene(), scene(), scene()]
  for (const drawn of drawings) state.draw.mockResolvedValueOnce(drawn)
  const { unmount } = open()
  fireEvent.click(await screen.findByRole("button", { name: "Full screen" }))
  const dialog = await screen.findByRole("dialog", { name: "Garden" })
  await within(dialog).findByRole("button", { name: "Turn left" })
  expect(drawings[0].dispose).toHaveBeenCalledTimes(1)
  expect(state.draw.mock.calls[1][2].inPage).toBe(false)
  fireEvent.click(within(dialog).getByRole("button", { name: "Close" }))
  await screen.findByRole("button", { name: "Full screen" })
  expect(drawings[1].dispose).toHaveBeenCalledTimes(1)
  // Read once for all three.
  expect(asked().filter(sha => sha === MODEL.sha256)).toHaveLength(1)
  unmount()
  expect(drawings[2].dispose).toHaveBeenCalledTimes(1)
})

it("keeps the picture where the model cannot be drawn", async () => {
  state.draw.mockRejectedValue(new Error("no WebGL"))
  open()
  expect(await screen.findByText(/This device cannot show the 3D model/)).toBeInTheDocument()
  expect(await screen.findByRole("img", { name: "The garden from above" })).toBeInTheDocument()
  expect(screen.queryByRole("application")).toBeNull()
})

it("never reads a file the server did not accept as a model", async () => {
  open([PICTURE, { ...MODEL, media_type: "application/octet-stream" }])
  expect(screen.getByText(/The 3D model is not available/)).toBeInTheDocument()
  await waitFor(() => expect(asked()).toEqual([PICTURE.sha256]))
  expect(state.draw).not.toHaveBeenCalled()
})

it("loads the viewer only near the screen and takes the model down when it leaves", async () => {
  const watched: ((visible: boolean) => void)[] = []
  vi.stubGlobal("IntersectionObserver", class {
    constructor(callback: (entries: object[]) => void) { watched.push(visible => callback([{ isIntersecting: visible }])) }
    observe() {} disconnect() {}
  })
  const report = (visible: boolean) => watched.forEach(tell => tell(visible))
  const drawn = scene()
  state.draw.mockResolvedValue(drawn)
  open()
  expect(state.file).not.toHaveBeenCalled()
  act(() => report(true))
  await screen.findByRole("button", { name: "Turn left" })
  act(() => report(false))
  await waitFor(() => expect(drawn.dispose).toHaveBeenCalledTimes(1))
  expect(screen.queryByRole("application")).toBeNull()
})

it("offers the file where a model without a picture cannot be drawn", async () => {
  state.draw.mockRejectedValue(new Error("no WebGL"))
  open([MODEL], null)
  expect((await screen.findByText(/This device cannot show the 3D model/)).textContent).toBe("This device cannot show the 3D model.")
  expect(screen.getByRole("button", { name: "Download file" })).toBeInTheDocument()
})

it("draws a model without a picture", async () => {
  state.draw.mockResolvedValue(scene())
  open([MODEL], null)
  expect(await model()).toBeInTheDocument()
  expect(asked()).toEqual([MODEL.sha256])
  expect(screen.queryByRole("button", { name: "Download file" })).toBeNull()
})
