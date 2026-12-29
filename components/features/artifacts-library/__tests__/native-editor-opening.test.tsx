import { act, fireEvent, cleanup, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"

const m = vi.hoisted(() => ({ answer: (_: unknown) => {}, fail: () => {}, status: (_: unknown) => {}, early: undefined as unknown, take: vi.fn(), discard: vi.fn(), start: vi.fn(), asked: 0, hosted: 0, realtime: new Map<string, (event: { payload: Record<string, unknown> }) => void>(), preview: { state: "none" } as unknown }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "human" } } }), useIsInstanceAdmin: () => false }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: () => new Promise((resolve, reject) => { m.asked++; m.answer = value => resolve(new Response(JSON.stringify(value))); m.fail = () => reject(new TypeError("Failed to fetch")) }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: (type: string, tell: (event: { payload: Record<string, unknown> }) => void) => { m.realtime.set(type, tell) } }))
vi.mock("@/lib/mooring/native-read-loss", () => ({ verifyNativeReadLoss: () => Promise.resolve(false) }))
vi.mock("@/components/features/pages/native-early-open", () => ({ startEarlyOpen: (target: unknown) => { m.start(target); return { take: m.take, discard: m.discard } } }))
vi.mock("@/hooks/use-content-preview", () => ({ useContentPreview: () => m.preview }))
const host = (props: { onStatus: (status: unknown) => void; earlyOpen: unknown }) => { m.hosted++; m.status = props.onStatus; m.early = props.earlyOpen; return <div>host</div> }
vi.mock("@/components/features/pages/native-craft-editor-host", () => ({ NativeCraftEditorHost: (props: Parameters<typeof host>[0]) => host(props) }))
vi.mock("@/components/features/pages/file-craft-editor-host", () => ({ FileCraftEditorHost: (props: Parameters<typeof host>[0]) => host(props) }))
vi.mock("@/components/features/pages/native-craft-preview", () => ({ NativeCraftPreview: () => <div>shared preview</div> }))
vi.mock("@/components/features/pages/native-craft-reader-history", () => ({ NativeCraftReaderHistory: () => null }))
import { ArtifactNativeEditor } from "../native-editor"

const picture = { state: "ready", picture: { kind: "word", src: "data:image/jpeg;base64,AAAA" } }
const status = (part: Partial<NativeCraftHostStatus>) => act(() => m.status({ ready: false, dirty: false, canEdit: true, editing: false, holder: null, holderIsMe: false, openProposals: 0, recoveredDrafts: 0, ...part }))
const answer = (value: unknown) => act(async () => { m.answer(value); await vi.advanceTimersByTimeAsync(0) })
const drawn = () => document.querySelector("[data-opening-preview]")
const show = (props = {}) => render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={<p>saved text</p>} {...props} />)
beforeEach(() => { vi.useFakeTimers(); vi.clearAllMocks(); m.asked = 0; m.hosted = 0; m.preview = picture })
afterEach(() => { cleanup(); vi.useRealTimers() })

it("shows the last preview from the click until the editor has drawn, on one surface", async () => {
  show()
  const surface = screen.getByTestId("opening-surface")
  expect(m.start).toHaveBeenCalledWith({ workspaceId: "w", pageId: "p", chatId: undefined })
  expect(drawn()).not.toBeNull()
  await answer({ enabled: true, can_edit: true })
  status({ opening: true })
  expect(screen.getByTestId("opening-surface")).toBe(surface)
  expect(m.early).toEqual({ take: m.take, discard: m.discard })
  expect(m.discard).not.toHaveBeenCalled()
  status({ ready: true })
  expect(screen.queryByTestId("opening-surface")).toBeNull()
  // A later wait of the open editor is its own; the old preview does not come back over it.
  status({ opening: true })
  expect(drawn()).toBeNull()
})

it("keeps the look before the last save on the screen while its own picture is still being made", async () => {
  m.preview = { state: "pending", retryAfterMs: 2000, last: picture }
  show()
  expect(drawn()?.querySelector("img")?.getAttribute("src")).toBe("data:image/jpeg;base64,AAAA")
  await answer({ enabled: true, can_edit: true })
  status({ opening: true })
  expect(drawn()).not.toBeNull()
  status({ ready: true })
  expect(drawn()).toBeNull()
})

it("says one line, and only after a moment", async () => {
  show()
  await answer({ enabled: true, can_edit: true })
  expect(screen.queryByText(/Opening|Connecting/)).toBeNull()
  act(() => { vi.advanceTimersByTime(399) })
  expect(screen.queryByText("Opening…")).toBeNull()
  act(() => { vi.advanceTimersByTime(1) })
  expect(screen.getAllByText(/Opening|Connecting/)).toHaveLength(1)
  // The host says in its own words what takes long.
  status({ opening: "noted" })
  expect(screen.queryByText("Opening…")).toBeNull()
})

it("leaves the words to surroundings that say them", () => {
  show({ openingText: false })
  act(() => { vi.advanceTimersByTime(5_000) })
  expect(screen.queryByText("Opening…")).toBeNull()
})

it.each([
  ["preview only", { enabled: false, preview_enabled: true }, "shared preview"],
  ["read only", { enabled: true, can_edit: false }, "saved text"],
  ["off", { enabled: false }, "saved text"],
])("drops the document that was read and its preview when the answer is %s", async (_, value, shown) => {
  show()
  await answer(value)
  expect(m.discard).toHaveBeenCalled()
  expect(screen.queryByText("host")).toBeNull()
  expect(screen.queryByTestId("opening-surface")).toBeNull()
  expect(drawn()).toBeNull()
  expect(screen.getByText(shown)).toBeInTheDocument()
})

it("drops them when the answer never came, and when the person leaves first", async () => {
  const view = show()
  await act(async () => { m.fail(); await vi.advanceTimersByTimeAsync(0) })
  expect(m.discard).toHaveBeenCalled()
  expect(drawn()).toBeNull()
  view.unmount(); m.discard.mockClear()
  show().unmount()
  expect(m.discard).toHaveBeenCalled()
})

it("removes the preview at once when its own answer says the person may not read", () => {
  const view = show()
  expect(drawn()).not.toBeNull()
  m.preview = { state: "none" }
  view.rerender(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} />)
  expect(drawn()).toBeNull()
})

it("removes the surface when the host ends in an error", async () => {
  show()
  await answer({ enabled: true, can_edit: true, application: "pdfcraft" })
  status({ opening: true })
  expect(drawn()).not.toBeNull()
  status({})
  expect(screen.queryByTestId("opening-surface")).toBeNull()
})

it("reads nothing ahead for a file that is read first", () => {
  show({ readFirst: <p>reader</p> })
  expect(m.start).not.toHaveBeenCalled()
})

it("gives what was read to the host of a file the server names, also to a person who may only look", async () => {
  show({ application: "pdfcraft" })
  await answer({ enabled: false, preview_enabled: true, application: "pdfcraft" })
  expect(screen.getByText("host")).toBeInTheDocument()
  expect(m.discard).not.toHaveBeenCalled()
})

it("reads nothing for an editor that is still being prepared, and drops what was read before the answer", async () => {
  show()
  await answer({ enabled: true, can_edit: true, editor_state: "preparing" })
  expect(m.discard).toHaveBeenCalled()
  expect(screen.queryByTestId("opening-surface")).toBeNull()
  m.start.mockClear()
  await act(async () => { await vi.advanceTimersByTimeAsync(5_000) })
  expect(m.start).not.toHaveBeenCalled()
  await answer({ enabled: true, can_edit: true })
  expect(screen.getByText("host")).toBeInTheDocument()
})

it("keeps the opening message off the top of a drawn preview", () => {
  show()
  fireEvent.load(drawn()!.querySelector("img")!)
  act(() => vi.advanceTimersByTime(400))
  expect(screen.getByRole("status")).toHaveClass("bottom-3")
  expect(screen.getByRole("status")).toHaveTextContent("Opening…")
})

const codePath = (digest: string) => `/_editor/b/${digest.repeat(64)}/editor.wasm`
const credentiallessMissing = !("credentialless" in HTMLIFrameElement.prototype)
function watchCode() {
  if (credentiallessMissing) Object.defineProperty(HTMLIFrameElement.prototype, "credentialless", { configurable: true, value: false })
  const fetchCode = vi.fn(async () => new Response("code"))
  vi.stubGlobal("fetch", fetchCode)
  return fetchCode
}
afterEach(() => {
  vi.unstubAllGlobals()
  if (credentiallessMissing) delete (HTMLIFrameElement.prototype as { credentialless?: boolean }).credentialless
})

it.each(["gridcraft", "wordcraft"])("prepares %s once after permission while the early open is pending", async application => {
  const fetchCode = watchCode()
  const path = codePath(application === "gridcraft" ? "a" : "b")
  const allowed = { enabled: true, can_edit: true, application, editor_code: path }
  show()
  expect(m.start).toHaveBeenCalledOnce()
  expect(fetchCode).not.toHaveBeenCalled()
  await answer(allowed)
  expect(fetchCode).toHaveBeenCalledWith(path, expect.objectContaining({ credentials: "omit" }))
  cleanup()
  show()
  await answer(allowed)
  expect(fetchCode).toHaveBeenCalledOnce()
  expect(m.start).toHaveBeenCalledTimes(2)
  cleanup()
  show()
  await answer({ ...allowed, editor_code: codePath(application === "gridcraft" ? "c" : "d") })
  expect(fetchCode).toHaveBeenCalledTimes(2)
})

it("ignores denied, waiting, malformed and stale editor hints", async () => {
  const fetchCode = watchCode()
  const allowed = { enabled: true, can_edit: true, application: "gridcraft", editor_code: codePath("e") }
  for (const change of [{ enabled: false }, { can_edit: false }, { editor_state: "preparing" }, { editor_code: "/editor.wasm" }]) {
    show()
    await answer({ ...allowed, ...change })
    cleanup()
  }
  show()
  cleanup()
  await answer(allowed)
  expect(fetchCode).not.toHaveBeenCalled()
})

const announce = (type: string, payload: Record<string, unknown> = {}) => act(async () => { m.realtime.get(type)!({ payload }) })
const YES = { enabled: true, can_edit: true, application: "pdfcraft" }, NO = { enabled: false }

it.each([["page.access_recheck", { page_id: "p" }], ["page.access_recheck", {}], ["realtime.reconnected", {}]])("opens no editor with an answer from before %s %j", async (type, payload) => {
  show()
  const old = m.answer
  await announce(type, payload)
  expect(m.asked).toBe(2)
  await act(async () => { old(YES); await vi.advanceTimersByTimeAsync(0) })
  expect(screen.queryByText("host")).toBeNull()
  await answer(NO)
  expect(screen.queryByText("host")).toBeNull()
  expect(screen.getByText("saved text")).toBeInTheDocument()
})

it("does not use an answer that comes in the same moment as the change of access", async () => {
  show()
  await act(async () => { m.realtime.get("page.access_recheck")!({ payload: { page_id: "p" } }); m.answer(YES); for (let i = 0; i < 20; i++) await Promise.resolve() })
  // Not even for the one render before the new question.
  expect(m.hosted).toBe(0)
})

it("asks again while the editor is being prepared, and leaves the waiting screen", async () => {
  show()
  await answer({ ...YES, editor_state: "preparing" })
  await announce("page.access_recheck", { page_id: "p" })
  expect(m.asked).toBe(2)
  expect(screen.queryByTestId("opening-surface")).toBeNull()
  await answer(NO)
  expect(screen.getByText("saved text")).toBeInTheDocument()
})

it("keeps what is read during the new question, and opens no editor with the earlier yes", async () => {
  const props = { workspaceId: "w", pageId: "p", fallback: <p>saved text</p> }
  const view = render(<ArtifactNativeEditor {...props} readFirst={<p>reader</p>} />)
  await answer(YES)
  await announce("page.access_recheck", { page_id: "p" })
  expect(m.asked).toBe(2)
  expect(screen.getByText("reader")).toBeInTheDocument()
  // Edit, before the new answer.
  view.rerender(<ArtifactNativeEditor {...props} />)
  expect(screen.queryByText("host")).toBeNull()
  await answer(YES)
  expect(screen.getByText("host")).toBeInTheDocument()
})

it("takes the document away from a reader the new answer refuses", async () => {
  show({ readFirst: <p>reader</p> })
  await answer(YES)
  await announce("page.access_recheck", { page_id: "p" })
  await answer(NO)
  expect(screen.queryByText("reader")).toBeNull()
})

it("leaves an open editor and its unsaved work alone, and another page's change too", async () => {
  show()
  await announce("page.access_recheck", { page_id: "other" })
  expect(m.asked).toBe(1)
  await answer(YES)
  await announce("page.access_recheck", { page_id: "p" })
  await announce("realtime.reconnected")
  expect(m.asked).toBe(1)
  expect(screen.getByText("host")).toBeInTheDocument()
})

it("keeps what is read when the new question fails, and asks once more on Edit", async () => {
  const props = { workspaceId: "w", pageId: "p", fallback: <p>saved text</p> }
  const view = render(<ArtifactNativeEditor {...props} readFirst={<p>reader</p>} />)
  await answer(YES)
  await announce("realtime.reconnected")
  await act(async () => { m.fail(); await vi.advanceTimersByTimeAsync(0) })
  expect(screen.getByText("reader")).toBeInTheDocument()
  view.rerender(<ArtifactNativeEditor {...props} />)
  await act(async () => {})
  expect(m.asked).toBe(3)
  expect(screen.queryByText("host")).toBeNull()
  await answer(NO)
  expect(screen.queryByText("host")).toBeNull()
  expect(screen.getByText("saved text")).toBeInTheDocument()
})
