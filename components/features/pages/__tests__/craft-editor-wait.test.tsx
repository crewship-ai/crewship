import { act, cleanup, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { ArtifactNativeEditor } from "@/components/features/artifacts-library/native-editor"

const m = vi.hoisted(() => ({ fetch: vi.fn(), admin: false }))
// The parallel read and the surface over the opening have their own tests.
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))
vi.mock("@/components/features/pages/native-early-open", () => ({ startEarlyOpen: () => undefined }))
vi.mock("@/hooks/use-content-preview", () => ({ useContentPreview: () => ({ state: "none" }) }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "human" } } }), useIsInstanceAdmin: () => m.admin }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: m.fetch }))
vi.mock("@/lib/mooring/native-read-loss", () => ({ verifyNativeReadLoss: () => Promise.resolve(false) }))
vi.mock("@/components/features/pages/native-craft-editor-host", () => ({ NativeCraftEditorHost: () => <div>host</div> }))
vi.mock("@/components/features/pages/file-craft-editor-host", () => ({ FileCraftEditorHost: () => <div>file host</div> }))
vi.mock("@/components/features/pages/native-craft-preview", () => ({ NativeCraftPreview: () => <div>preview</div> }))
vi.mock("@/components/features/pages/native-craft-reader-history", () => ({ NativeCraftReaderHistory: () => null }))

const answer = (fields: Record<string, unknown>) => m.fetch.mockImplementation(() => Promise.resolve(new Response(JSON.stringify(
  { enabled: true, can_edit: true, preview_enabled: true, application: "gridcraft", applications: { gridcraft: "open" }, ...fields }))))
const pass = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
/** In steps, so that each answer is rendered and plans the next question. */
const minutes = async (n: number) => { for (let s = 0; s < n * 60; s++) await pass(1_000) }
const hide = (hidden: boolean) => act(async () => {
  Object.defineProperty(document, "hidden", { configurable: true, value: hidden })
  document.dispatchEvent(new Event("visibilitychange"))
})
const open = async (props: Partial<React.ComponentProps<typeof ArtifactNativeEditor>> = {}) => {
  render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} {...props} />)
  await pass(0)
}

beforeEach(() => { vi.useFakeTimers(); m.admin = false })
afterEach(() => { cleanup(); vi.useRealTimers(); vi.clearAllMocks(); Reflect.deleteProperty(document, "hidden") })

it("says the editor is getting ready, then opens the document by itself", async () => {
  answer({ editor_state: "preparing" })
  await open()
  expect(screen.getByRole("status")).toHaveTextContent("Sheet is getting ready")
  expect(screen.getByText(/Your document is safe and opens here by itself/)).toBeInTheDocument()
  expect(screen.queryByText("host")).toBeNull()
  answer({})
  await pass(5_000)
  expect(screen.getByText("host")).toBeInTheDocument()
  expect(screen.queryByText(/getting ready/)).toBeNull()
  await minutes(5)
  expect(m.fetch).toHaveBeenCalledTimes(2)
})

it("opens an earlier Word document automatically when its own profile becomes ready", async () => {
  const word = { application: "wordcraft", applications: { wordcraft: "open" } }
  answer({ ...word, editor_state: "preparing" })
  await open()
  expect(screen.getByRole("status")).toHaveTextContent("Word is getting ready")
  await pass(5_000)
  expect(screen.queryByText("host")).toBeNull()
  answer(word)
  await pass(7_500)
  expect(screen.getByText("host")).toBeInTheDocument()
  expect(m.fetch).toHaveBeenCalledTimes(3)
})

it("tells its surroundings why the editor waits, and when it no longer does", async () => {
  const onAvailability = vi.fn()
  answer({ editor_state: "preparing" })
  await open({ onAvailability })
  expect(onAvailability).toHaveBeenLastCalledWith("readonly", "preparing")
  answer({ editor_state: "failed" })
  await pass(5_000)
  expect(onAvailability).toHaveBeenLastCalledWith("readonly", "failed")
  answer({})
  await pass(60_000)
  expect(onAvailability).toHaveBeenLastCalledWith("enabled", undefined)
})

it("tells its surroundings that nothing can be edited when the document is deleted or not this person's", async () => {
  const onAvailability = vi.fn()
  // What the server answers then: 200, and no application.
  answer({ enabled: false, can_edit: false, preview_enabled: false, application: undefined })
  await open({ onAvailability })
  expect(onAvailability).toHaveBeenLastCalledWith("disabled", undefined)
  expect(screen.queryByText("host")).toBeNull()
})

it("asks ever less often", async () => {
  answer({ editor_state: "preparing" })
  await open()
  await minutes(1)
  expect(m.fetch.mock.calls.length).toBeGreaterThanOrEqual(5)
  await minutes(4)
  const before = m.fetch.mock.calls.length
  await minutes(5)
  expect(m.fetch.mock.calls.length - before).toBe(10)
})

it("asks nothing in the background and at once when the page is back", async () => {
  answer({ editor_state: "preparing" })
  await open()
  await hide(true)
  await minutes(10)
  expect(m.fetch).toHaveBeenCalledTimes(1)
  answer({})
  await hide(false)
  await pass(0)
  expect(screen.getByText("host")).toBeInTheDocument()
})

it("keeps waiting when the server does not answer for a while", async () => {
  answer({ editor_state: "preparing" })
  await open()
  m.fetch.mockImplementation(() => Promise.reject(new TypeError("network")))
  await minutes(1)
  expect(screen.getByText("Sheet is getting ready")).toBeInTheDocument()
  answer({})
  await pass(30_000)
  expect(screen.getByText("host")).toBeInTheDocument()
})

it("sends a member to an administrator when the installation failed", async () => {
  answer({ editor_state: "failed" })
  await open()
  expect(screen.getByText("Your document is safe. An administrator needs to finish installing Sheet. After that, the document opens here by itself.")).toBeInTheDocument()
  expect(screen.queryByRole("link")).toBeNull()
  expect(document.body.textContent).not.toMatch(/craftpkg/)
  answer({})
  await pass(60_000)
  expect(screen.getByText("host")).toBeInTheDocument()
})

it("tells an administrator what to do", async () => {
  m.admin = true
  answer({ editor_state: "failed" })
  await open()
  expect(screen.getByRole("link", { name: "Open Admin, Artifacts" })).toHaveAttribute("href", "/admin?tab=artifacts")
  expect(screen.getByText(/crewship-craft-gridcraft\.craftpkg/)).toBeInTheDocument()
})

it("says when the application is off and its editor is not installed", async () => {
  answer({ editor_state: "off", can_edit: false, edit_refusal: "app_disabled", applications: { gridcraft: "closed" } })
  await open()
  expect(screen.getByText("Sheet is turned off on this server")).toBeInTheDocument()
  expect(screen.queryByText(/You can read this document/)).toBeNull()
})

it("lets a phone read a PDF meanwhile, but not a drawing", async () => {
  answer({ editor_state: "preparing", application: "pdfcraft" })
  await open({ application: "pdfcraft", readFirst: <div>saved PDF</div> })
  expect(screen.getByText("saved PDF")).toBeInTheDocument()
  cleanup()
  answer({ editor_state: "preparing", application: "cadcraft" })
  await open({ application: "cadcraft", readFirst: <div>saved drawing</div> })
  expect(screen.queryByText("saved drawing")).toBeNull()
  expect(screen.getByText("CAD is getting ready")).toBeInTheDocument()
})

it("does not promise a file to someone who needs Edit to open it", async () => {
  answer({ editor_state: "preparing", enabled: false, can_edit: false, application: undefined })
  await open({ application: "cadcraft" })
  expect(screen.getByRole("alert")).toHaveTextContent("You need Edit access")
})

it("says a Word document needs a version of Word the server lacks, not that Word itself is unfinished", async () => {
  answer({ editor_state: "failed", application: "wordcraft", applications: { wordcraft: "open" } })
  await open()
  expect(screen.getByText("Your document is safe. It needs a version of Word that isn’t on this server. An administrator can add it. After that, the document opens here by itself.")).toBeInTheDocument()
  expect(screen.queryByText(/finish installing/)).toBeNull()
  cleanup()
  m.admin = true
  await open()
  expect(screen.getByText(/If the card says Word is ready, this document needs an earlier Word version\. The server log says why/)).toBeInTheDocument()
})
