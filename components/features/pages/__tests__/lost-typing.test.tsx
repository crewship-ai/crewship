import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { ConfirmHost } from "@/components/ui/confirm-host"
import { navigationAllowed } from "@/hooks/use-navigation-guard"
import { toast } from "@/lib/toast"
import { HandoverDocument } from "../document-handover"
import { DocumentLeaveGuard, type LeaveRoutine } from "../document-leave-guard"
import { LOST_MS, LOST_TYPING, LostTypingOwner, refuseKey } from "../lost-typing"
import { LEFT_STAYS_MS, type NativeCraftHostStatus } from "../native-craft-editor-host"

const router = vi.hoisted(() => ({ push: vi.fn() }))
const session = vi.hoisted(() => ({ person: "ann" as string | undefined }))
vi.mock("next/navigation", () => ({ useRouter: () => router }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: session.person ? { user: { id: session.person } } : null, status: "authenticated" }) }))

const clean = { ready: true, phase: "saved", dirty: false, canEdit: true, editing: true, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0 } as NativeCraftHostStatus
/** The notices that are on the screen, each with an id of its own as from sonner. */
const notices = new Set<unknown>()
let index = 0, clock = 0, answer: ((outcome: Awaited<ReturnType<LeaveRoutine>>) => void) | undefined, view: ReturnType<typeof render>

const go = (path: string) => window.history.replaceState({ __crewshipHistoryIndex: ++index }, "", path)
const wait = (ms = 50) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
const info = () => vi.mocked(toast.info)

const leave: LeaveRoutine = () => new Promise(resolve => { answer = resolve })
function Document({ off, beside }: { off?: boolean; beside?: boolean }) {
  const guard = <DocumentLeaveGuard off={off}>{guard => {
    guard.leaveRef.current = leave
    return <div data-testid="native-editor" tabIndex={-1}><button onClick={() => guard.onStatus(clean)}>ready</button></div>
  }}</DocumentLeaveGuard>
  return beside ? <HandoverDocument of={{ mark } as never} id="word_1">{guard}</HandoverDocument> : guard
}
const mark = () => {}
const page = (document: boolean, props: { off?: boolean; beside?: boolean } = {}) => <><LostTypingOwner /><ConfirmHost /><a href="/chat">Chat</a><input aria-label="Search" />
  {document ? <Document {...props} /> : <p>next page</p>}</>

function open(props: { off?: boolean; beside?: boolean } = {}) {
  view = render(page(true, props))
  fireEvent.click(screen.getByText("ready"))
  screen.getByRole("link", { name: "Chat" }).focus()
}
/** Asks to leave as a link does, and goes there once the document lets it. */
function goes(path = "/chat") {
  let gone = false
  const retry = () => { gone = true; go(path); view.rerender(page(false)) }
  act(() => { if (navigationAllowed(retry)) retry() })
  return () => gone
}
const key = (at: Element, init: KeyboardEventInit = { key: "a" }) => { fireEvent.keyDown(at, init) }
const link = () => screen.getByRole("link", { name: "Chat" })
/** What the editor answers, once it was asked, which takes a moment. */
async function answers(outcome: Awaited<ReturnType<LeaveRoutine>>) {
  for (let tries = 0; !answer && tries < 100; tries++) await wait(10)
  const asked = answer!; answer = undefined
  await act(async () => { asked(outcome) }); await wait()
}
const letGo = () => answers({ state: "released" })

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "performance"] })
  // The questions remember when the last one was answered: the clock goes on from one test to the next.
  vi.advanceTimersByTime(clock += 1_000_000)
  session.person = "ann"; answer = undefined; notices.clear(); go("/artifacts/a1")
  vi.spyOn(toast, "info").mockImplementation(() => { const id = `lost-${notices.size}-${info().mock.calls.length}`; notices.add(id); return id })
  vi.spyOn(toast, "dismiss").mockImplementation(id => { notices.delete(id); return id as string })
  vi.spyOn(toast, "getToasts").mockImplementation(() => [...notices].map(id => ({ id })) as never)
})
afterEach(() => { cleanup(); vi.useRealTimers(); vi.restoreAllMocks(); window.history.replaceState({}, "", "/") })

it.each([
  ["on the link that was pressed", () => key(link())],
  ["on the page", () => key(document.body)],
  ["on the empty surface of the document", () => key(screen.getByTestId("native-editor"))],
])("tells once, on the next page, of what was typed %s", async (_name, type) => {
  open(); const gone = goes()
  type(); type(); await wait()
  expect(info(), "not before the next page is there").not.toHaveBeenCalled()
  await letGo()
  expect(gone()).toBe(true); expect(info()).toHaveBeenCalledExactlyOnceWith(LOST_TYPING, { duration: LOST_MS })
  await wait(LOST_MS - 200); expect(notices.size).toBe(1)
})

it("tells of a key that the locked document refused, which can't tell of it any more", async () => {
  open(); goes()
  window.addEventListener("keydown", refuseKey, { capture: true, once: true })
  key(screen.getByTestId("native-editor")); await letGo()
  expect(info()).toHaveBeenCalledOnce()
})

it.each([
  ["nothing", () => {}],
  ["a shortcut that was used", () => { window.addEventListener("keydown", event => event.preventDefault(), { once: true }); key(document.body) }],
  ["a search", () => key(screen.getByLabelText("Search"))],
  ["the space bar and an arrow", () => { key(document.body, { key: " " }); key(document.body, { key: "ArrowDown" }) }],
])("says nothing after %s", async (_name, type) => {
  open(); const gone = goes(); type(); await letGo(); await wait(1_000)
  expect(gone()).toBe(true); expect(info()).not.toHaveBeenCalled()
})

it("says nothing of what was typed before leaving, or on the next page", async () => {
  open(); key(document.body); const gone = goes(); await letGo(); key(document.body); await wait(1_000)
  expect(gone()).toBe(true)
  expect(info()).not.toHaveBeenCalled()
})

it("listens to no keys any more once the document went", async () => {
  open()
  const watching = new Set<unknown>(), add = window.addEventListener, remove = window.removeEventListener
  vi.spyOn(window, "addEventListener").mockImplementation((...args: Parameters<typeof add>) => { if (/^keydown|^composition/.test(args[0])) watching.add(args[1]); add.apply(window, args) })
  vi.spyOn(window, "removeEventListener").mockImplementation((...args: Parameters<typeof remove>) => { watching.delete(args[1]); remove.apply(window, args) })
  const gone = goes(); expect(watching.size).toBeGreaterThan(0)
  await letGo(); expect(gone()).toBe(true); expect(watching.size).toBe(0)
})

it("tells on the same page once that can be typed in again, when it did not go after all", async () => {
  open(); act(() => { navigationAllowed(vi.fn()) })
  key(link()); await letGo(); await wait(LEFT_STAYS_MS - 200)
  expect(info()).not.toHaveBeenCalled()
  await wait(200); expect(info()).toHaveBeenCalledOnce()
})

it("takes the notice back when a slow page comes after all, and does not tell again there", async () => {
  open(); act(() => { navigationAllowed(vi.fn()) })
  key(link()); await letGo(); await wait(LEFT_STAYS_MS); expect(notices.size).toBe(1)
  go("/chat"); view.rerender(page(false)); await wait(250)
  expect(screen.getByText("next page")).toBeInTheDocument(); expect(notices.size).toBe(0)
  await wait(60_000); expect(info()).toHaveBeenCalledOnce()
})

it("says nothing of a key pressed after that, whether the page goes later or not", async () => {
  open(); act(() => { navigationAllowed(vi.fn()) }); await letGo(); await wait(LEFT_STAYS_MS)
  key(document.body); await wait(60_000); expect(info()).not.toHaveBeenCalled()
  go("/chat"); view.rerender(page(false)); await wait(1_000); expect(info()).not.toHaveBeenCalled()
})

it.each([["signs out", undefined], ["is another one", "bob"]])("says nothing when the person %s in the moment the document goes", async (_name, next) => {
  open(); act(() => { navigationAllowed(() => { session.person = next; go("/login"); view.rerender(page(false)) }) })
  key(link()); await letGo(); await wait(1_000)
  expect(screen.getByText("next page")).toBeInTheDocument(); expect(info()).not.toHaveBeenCalled()
})

/** The person answers the question with Keep editing. */
async function stays() {
  await answers({ state: "unsaved", reason: "local-only" })
  fireEvent.click(screen.getByRole("button", { name: "Keep editing" })); await wait(500)
}
it("tells a person who stays once, and leaves to the document what that refused itself", async () => {
  open(); goes(); key(link()); await wait(); await stays()
  expect(info()).toHaveBeenCalledOnce()
  goes(); window.addEventListener("keydown", refuseKey, { capture: true, once: true })
  key(screen.getByTestId("native-editor")); await wait(); await stays()
  expect(info()).toHaveBeenCalledOnce()
})

it("carries nothing over from one departure to the next", async () => {
  open(); goes(); key(link()); await wait(); await stays(); expect(info()).toHaveBeenCalledOnce()
  const gone = goes(); await letGo()
  expect(gone()).toBe(true); expect(info()).toHaveBeenCalledOnce()
})

it.each([
  ["goes on to another page", () => go("/issues")],
  ["goes on within the same page", () => go("/chat?session=2")],
  ["signs out", () => { session.person = undefined; view.rerender(page(false)) }],
  ["is another one", () => { session.person = "bob"; view.rerender(page(false)) }],
])("takes the notice back when the person %s", async (_name, moves) => {
  open(); goes(); key(link()); await letGo(); expect(notices.size).toBe(1)
  act(moves); await wait(250)
  expect(notices.size).toBe(0); expect(info()).toHaveBeenCalledOnce()
})

it("keeps the notice when the next page only completes its own address", async () => {
  open(); goes(); key(link()); await letGo()
  window.history.replaceState({ __crewshipHistoryIndex: index }, "", "/chat?session=1"); await wait(1_000)
  expect(notices.size).toBe(1)
})

it.each([["beside a chat, where the panel tells of it", { beside: true }], ["where the surface around it guards leaving", { off: true }]])("says nothing %s", async (_name, props) => {
  open(props); goes(); key(document.body)
  if (!("off" in props)) await letGo()
  await wait(1_000); expect(info()).not.toHaveBeenCalled()
})
