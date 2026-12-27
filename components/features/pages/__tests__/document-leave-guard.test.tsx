import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { ConfirmHost } from "@/components/ui/confirm-host"
import { navigationAllowed } from "@/hooks/use-navigation-guard"
import { toast } from "@/lib/toast"
import { BACK_TO_TYPING_MS, keepTyping } from "../ask-editor-to-leave"
import { DocumentLeaveGuard, type LeaveRoutine } from "../document-leave-guard"
import type { NativeCraftHostStatus } from "../native-craft-editor-host"

const router = vi.hoisted(() => ({ push: vi.fn() }))
vi.mock("next/navigation", () => ({ useRouter: () => router }))

const clean = { ready: true, phase: "saved", dirty: false, canEdit: true, editing: true, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0 } as NativeCraftHostStatus
let report: (status: NativeCraftHostStatus) => void

beforeEach(() => { router.push.mockReset(); window.__crewshipHistoryGuards = new Set(); window.history.replaceState({}, "", "/artifacts/a1") })
afterEach(() => { cleanup(); fireEvent.pointerDown(document.body); delete window.__crewshipHistoryGuards; window.history.replaceState({}, "", "/") })

function opened(leave: LeaveRoutine, off = false, onStayed?: () => void) {
  render(<><ConfirmHost /><a href="/chat">Chat</a><DocumentLeaveGuard off={off} onStayed={onStayed}>{guard => {
    guard.leaveRef.current = leave
    report = guard.onStatus
    return <p>editor</p>
  }}</DocumentLeaveGuard></>)
}
const back = () => {
  window.history.replaceState({}, "", "/artifacts")
  return [...window.__crewshipHistoryGuards!].every(guard => guard(new PopStateEvent("popstate")))
}

it("lets a document nobody can type in go at once", () => {
  const leave = vi.fn<LeaveRoutine>()
  opened(leave)
  act(() => report({ ...clean, editing: false }))
  expect(back()).toBe(true)
  expect(navigationAllowed(vi.fn())).toBe(true)
  expect(leave).not.toHaveBeenCalled()
})

it("asks an editor that reported nothing yet, and goes without a question when it has nothing new", async () => {
  const leave = vi.fn<LeaveRoutine>(async () => ({ state: "released" }))
  opened(leave)
  act(() => report(clean))
  const retry = vi.fn()
  expect(navigationAllowed(retry)).toBe(false)
  await waitFor(() => expect(retry).toHaveBeenCalledOnce())
  expect(leave).toHaveBeenCalledOnce()
  expect(screen.queryByRole("alertdialog")).toBeNull()
})

it("asks the person when an editor that can be typed in does not answer, and gives the focus back", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
  try {
    opened(vi.fn<LeaveRoutine>(() => { (document.activeElement as HTMLElement).blur(); return new Promise(() => {}) }))
    act(() => report(clean))
    const link = screen.getByRole("link", { name: "Chat" })
    link.focus()
    const retry = vi.fn()
    expect(navigationAllowed(retry)).toBe(false)
    await act(async () => { await vi.advanceTimersByTimeAsync(22_200) })
    fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
    await act(async () => { await vi.advanceTimersByTimeAsync(400) })
    expect(retry).not.toHaveBeenCalled()
    expect(document.activeElement).toBe(link)
  } finally { vi.useRealTimers() }
})

it.each([["in the question's own time", 0], ["once the edit access is back", 400]])("puts the keyboard into the document after Keep editing, %s", async (_, locked) => {
  const field = document.createElement("textarea")
  document.body.append(field)
  try {
    const free = { at: Infinity }
    const leave: LeaveRoutine = Object.assign(async () => ({ state: "unsaved", reason: "save-refused" }) as const, {
      focusEditor: () => { if (performance.now() < free.at) return "locked"; field.focus(); return document.activeElement === field ? "document" : "elsewhere" },
    })
    opened(leave)
    act(() => report(clean))
    screen.getByRole("link", { name: "Chat" }).focus()
    act(() => { navigationAllowed(vi.fn()) })
    const keep = await screen.findByRole("button", { name: "Keep editing" })
    free.at = performance.now() + locked
    fireEvent.click(keep)
    await waitFor(() => expect(document.activeElement).toBe(field), { timeout: locked + 300 })
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 400)) })
    expect(document.activeElement).toBe(field)
  } finally { field.remove() }
})

it("leaves the keyboard where the person puts it after Keep editing", async () => {
  const focusEditor = vi.fn(() => "locked" as const)
  opened(Object.assign(async () => ({ state: "unsaved", reason: "save-refused" }) as const, { focusEditor }))
  act(() => report(clean))
  act(() => { navigationAllowed(vi.fn()) })
  fireEvent.click(await screen.findByRole("button", { name: "Keep editing" }))
  await waitFor(() => expect(focusEditor).toHaveBeenCalled())
  fireEvent.pointerDown(screen.getByRole("link", { name: "Chat" }))
  const asked = focusEditor.mock.calls.length
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 200)) })
  expect(focusEditor).toHaveBeenCalledTimes(asked)
})

describe("getting the keyboard back once the person stays", () => {
  let now = 0
  const shown = vi.fn(() => "visible" as DocumentVisibilityState)
  beforeEach(() => {
    now = 0
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] })
    vi.spyOn(performance, "now").mockImplementation(() => now)
    shown.mockReturnValue("visible")
    vi.spyOn(document, "visibilityState", "get").mockImplementation(shown)
  })
  afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks() })
  /** One tick of the page's timer, `later` ms after the last one. */
  const tick = (later: number) => { now += later; vi.advanceTimersToNextTimer() }

  it("gives up by the clock when a paused page's tick comes late", () => {
    const focusEditor = vi.fn(() => "locked" as const)
    keepTyping(focusEditor)
    tick(20)
    expect(focusEditor).toHaveBeenCalledTimes(2)
    tick(BACK_TO_TYPING_MS + 1_000)
    expect(focusEditor).toHaveBeenCalledTimes(2)
    expect(vi.getTimerCount()).toBe(0)
  })

  it("ends when the page is put away, and does not start again on return", () => {
    const focusEditor = vi.fn(() => "locked" as const)
    keepTyping(focusEditor)
    shown.mockReturnValue("hidden")
    document.dispatchEvent(new Event("visibilitychange"))
    shown.mockReturnValue("visible")
    document.dispatchEvent(new Event("visibilitychange"))
    expect(vi.getTimerCount()).toBe(0)
    expect(focusEditor).toHaveBeenCalledTimes(1)
  })

  it("says that nothing can be typed yet, until it can", () => {
    const loading = vi.spyOn(toast, "loading").mockReturnValue("wait"), dismiss = vi.spyOn(toast, "dismiss")
    const focusEditor = vi.fn<() => "locked" | "document">(() => "locked")
    keepTyping(focusEditor)
    tick(20)
    expect(loading).not.toHaveBeenCalled()
    tick(200); tick(20)
    expect(loading).toHaveBeenCalledExactlyOnceWith("You can’t type yet. Getting your edit access back…")
    focusEditor.mockReturnValue("document")
    tick(20)
    expect(dismiss).toHaveBeenCalledWith("wait")
  })
})

it("does not wait for the edit access once the editor confirmed its save, but does wait for that", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
  try {
    let kept: (() => void) | undefined
    opened(vi.fn<LeaveRoutine>(confirmed => { kept = confirmed; return new Promise(() => {}) }))
    act(() => report(clean))
    const retry = vi.fn()
    expect(navigationAllowed(retry)).toBe(false)
    await act(async () => { await vi.advanceTimersByTimeAsync(100) })
    act(() => report({ ...clean, dirty: true, phase: "saving" }))
    await act(async () => { await vi.advanceTimersByTimeAsync(9000) })
    expect(retry).not.toHaveBeenCalled()
    expect(screen.queryByRole("alertdialog")).toBeNull()
    act(() => { report({ ...clean, editing: false }); kept!() })
    await act(async () => { await vi.advanceTimersByTimeAsync(150) })
    expect(retry).toHaveBeenCalledOnce()
    expect(screen.queryByRole("alertdialog")).toBeNull()
  } finally { vi.useRealTimers() }
})

it("goes within 200 ms when the editor has nothing to save, although the edit access is slow to go back", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
  try {
    opened(vi.fn<LeaveRoutine>(kept => { report({ ...clean, editing: false }); kept!(); return new Promise(() => {}) }))
    act(() => report(clean))
    const retry = vi.fn()
    navigationAllowed(retry)
    await act(async () => { await vi.advanceTimersByTimeAsync(200) })
    expect(retry).toHaveBeenCalledOnce()
  } finally { vi.useRealTimers() }
})

it("does not take a locked editor for a saved one: it waits for the read-out, asks once, and a second press does not slip past", async () => {
  let finish!: (outcome: Awaited<ReturnType<LeaveRoutine>>) => void
  opened(vi.fn<LeaveRoutine>(() => new Promise(resolve => { finish = resolve })))
  act(() => report(clean))
  const retry = vi.fn(), second = vi.fn()
  act(() => { expect(navigationAllowed(retry)).toBe(false) })
  // The edit access is lost meanwhile, and the last key has not been reported.
  act(() => report({ ...clean, editing: false, holderIsMe: false }))
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 400)) })
  expect(retry).not.toHaveBeenCalled()
  expect(navigationAllowed(second)).toBe(false)
  await act(async () => finish({ state: "unsaved", reason: "local-only" }))
  fireEvent.click(await screen.findByRole("button", { name: "Keep editing" }))
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())
  expect(retry).not.toHaveBeenCalled()
  expect(second).not.toHaveBeenCalled()
})

it.each([["nothing reported", clean, 22_100], ["a change", { ...clean, dirty: true }, 22_100], ["a save on its way", { ...clean, dirty: true, phase: "saving" }, 90_100]])("tells the routine to stop once it is no longer waited for (%s)", async (_name, status, ms) => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
  try {
    const routine = vi.fn<LeaveRoutine>(() => new Promise(() => {}))
    opened(routine)
    act(() => report(status as NativeCraftHostStatus))
    act(() => { navigationAllowed(vi.fn()) })
    await act(async () => { await vi.advanceTimersByTimeAsync(ms - 1_000) })
    expect(routine.mock.calls[0][1]!.aborted).toBe(false)
    await act(async () => { await vi.advanceTimersByTimeAsync(1_100) })
    expect(routine.mock.calls[0][1]!.aborted).toBe(true)
  } finally { vi.useRealTimers() }
})

it("says that it is saving almost at once when Back is pressed with a change", async () => {
  const loading = vi.spyOn(toast, "loading").mockReturnValue("t1"), dismiss = vi.spyOn(toast, "dismiss").mockReturnValue("t1")
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
  try {
    let finish!: (outcome: Awaited<ReturnType<LeaveRoutine>>) => void
    opened(vi.fn<LeaveRoutine>(() => new Promise(resolve => { finish = resolve })))
    act(() => report({ ...clean, dirty: true }))
    const retry = vi.fn()
    act(() => { navigationAllowed(retry) })
    await act(async () => { await vi.advanceTimersByTimeAsync(250) })
    expect(loading).toHaveBeenCalledExactlyOnceWith("Saving your changes…", undefined)
    await act(async () => { finish({ state: "released" }); await vi.advanceTimersByTimeAsync(50) })
    expect(retry).toHaveBeenCalledOnce()
    expect(dismiss).toHaveBeenCalledExactlyOnceWith("t1")
  } finally { vi.useRealTimers(); loading.mockRestore(); dismiss.mockRestore() }
})

it("shows that it is waiting once a large document takes a second to read, and leaves without a question", async () => {
  const loading = vi.spyOn(toast, "loading").mockReturnValue("t1"), dismiss = vi.spyOn(toast, "dismiss").mockReturnValue("t1")
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
  try {
    let finish!: (outcome: Awaited<ReturnType<LeaveRoutine>>) => void
    opened(vi.fn<LeaveRoutine>(() => new Promise(resolve => { finish = resolve })))
    act(() => report(clean))
    const retry = vi.fn()
    act(() => { navigationAllowed(retry) })
    await act(async () => { await vi.advanceTimersByTimeAsync(800) })
    expect(loading).not.toHaveBeenCalled()
    await act(async () => { await vi.advanceTimersByTimeAsync(8200) })
    expect(loading).toHaveBeenCalledExactlyOnceWith("Checking for unsaved changes…", undefined)
    expect(screen.queryByRole("alertdialog")).toBeNull()
    act(() => report({ ...clean, dirty: true, phase: "saving" }))
    await act(async () => { await vi.advanceTimersByTimeAsync(100) })
    expect(loading).toHaveBeenLastCalledWith("Saving your changes…", { id: "t1" })
    expect(dismiss).not.toHaveBeenCalled()
    await act(async () => { finish({ state: "released" }); await vi.advanceTimersByTimeAsync(50) })
    expect(retry).toHaveBeenCalledOnce()
    expect(dismiss).toHaveBeenCalledExactlyOnceWith("t1")
  } finally { vi.useRealTimers(); loading.mockRestore(); dismiss.mockRestore() }
})

it("asks nothing any more once the editor is gone", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
  try {
    opened(vi.fn<LeaveRoutine>(() => new Promise(() => {})))
    act(() => report(clean))
    act(() => { navigationAllowed(vi.fn()) })
    cleanup()
    render(<ConfirmHost />)
    await act(async () => { await vi.advanceTimersByTimeAsync(23_000) })
    expect(screen.queryByRole("alertdialog")).toBeNull()
  } finally { vi.useRealTimers() }
})

it("holds leaving while an editor that lost its edit access is still read out", () => {
  opened(vi.fn<LeaveRoutine>(() => new Promise(() => {})))
  act(() => report({ ...clean, editing: false, holderIsMe: false, retiring: true }))
  expect(navigationAllowed(vi.fn())).toBe(false)
})

it.each([["a change not saved yet", { ...clean, dirty: true }], ["a save on its way", { ...clean, phase: "saving" }]])("saves %s before a link leaves, without asking", async (_name, status) => {
  let finish!: (outcome: Awaited<ReturnType<LeaveRoutine>>) => void
  opened(vi.fn<LeaveRoutine>(() => new Promise(resolve => { finish = resolve })))
  act(() => report(status))
  fireEvent.click(screen.getByRole("link", { name: "Chat" }))
  expect(router.push).not.toHaveBeenCalled()
  await act(async () => finish({ state: "released" }))
  await waitFor(() => expect(router.push).toHaveBeenCalledWith("/chat"))
  expect(screen.queryByRole("alertdialog")).toBeNull()
})

it("holds Back and asks when the app cannot be asked to save; Keep editing stays", async () => {
  const stayed = vi.fn()
  opened(async () => ({ state: "unsaved", reason: "not-saved-in-app" }), false, stayed)
  act(() => report({ ...clean, dirty: true }))
  const go = vi.spyOn(window.history, "back").mockImplementation(() => {})
  expect(back()).toBe(false)
  fireEvent.click(await screen.findByRole("button", { name: "Keep editing" }))
  await waitFor(() => expect(screen.queryByRole("button", { name: "Keep editing" })).toBeNull())
  expect(go).not.toHaveBeenCalled()
  // What covers the document can make room for it.
  expect(stayed).toHaveBeenCalledOnce()
  // Asked again the next time, and Leave without saving goes.
  expect(back()).toBe(false)
  fireEvent.click(await screen.findByRole("button", { name: "Leave without saving" }))
  await waitFor(() => expect(go).toHaveBeenCalledOnce())
  expect(stayed).toHaveBeenCalledOnce()
  expect(back()).toBe(true)
})

it("does not call a save unsaved that may still finish", async () => {
  opened(async () => ({ state: "unsaved", reason: "save-unconfirmed" }))
  act(() => report({ ...clean, dirty: true }))
  expect(navigationAllowed(vi.fn())).toBe(false)
  const asks = await screen.findByRole("alertdialog")
  expect(asks).toHaveTextContent("We couldn't confirm the save. It may still finish.")
  expect(asks).toHaveTextContent("If you leave now, you may lose changes.")
  expect(asks).not.toHaveTextContent(/not saved/)
  fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())
})

it("asks when the leave routine fails, and holds a search result or a workspace switch the same way", async () => {
  opened(async () => { throw Error("offline") })
  act(() => report({ ...clean, dirty: true }))
  const retry = vi.fn()
  expect(navigationAllowed(retry)).toBe(false)
  fireEvent.click(await screen.findByRole("button", { name: "Leave without saving" }))
  await waitFor(() => expect(retry).toHaveBeenCalledOnce())
})

it("stays out of the way where the surface around the editor guards leaving", () => {
  opened(vi.fn<LeaveRoutine>(), true)
  act(() => report({ ...clean, dirty: true }))
  expect(back()).toBe(true)
})

// Last: the confirmation host remembers when it was answered, and this clock runs ahead: from here on each test starts later than the one before.
it.each([["with an unsaved change", { ...clean, dirty: true }, 23_000], ["in the middle of a save", { ...clean, dirty: true, phase: "saving" }, 91_000]])("never keeps the person in an editor that broke down %s: they are asked and can leave", async (_name, status, ms) => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] })
  try {
    opened(vi.fn<LeaveRoutine>(() => new Promise(() => {})))
    act(() => report(status as NativeCraftHostStatus))
    const retry = vi.fn()
    expect(navigationAllowed(retry)).toBe(false)
    await act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    expect(retry).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: "Leave anyway" }))
    await act(async () => { await vi.advanceTimersByTimeAsync(400) })
    expect(retry).toHaveBeenCalledOnce()
  } finally { vi.useRealTimers() }
})

it.each([["is confirmed", { state: "released" }, 100_000], ["is refused", { state: "unsaved", reason: "save-refused" }, 300_000]] as const)("still knows on the next try that a save given up on is under way, and leaves nowhere when it %s late", async (_name, late, from) => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] })
  try {
    vi.advanceTimersByTime(from)
    let finish!: (outcome: Awaited<ReturnType<LeaveRoutine>>) => void
    const leave = vi.fn<LeaveRoutine>().mockImplementationOnce(() => new Promise(resolve => { finish = resolve })).mockResolvedValue({ state: "busy" })
    opened(leave)
    act(() => report({ ...clean, dirty: true, phase: "saving" }))
    const retry = vi.fn(), pass = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    const asks = () => screen.getByRole("alertdialog"), keep = async () => { fireEvent.click(screen.getByRole("button", { name: "Keep editing" })); await pass(400) }
    expect(navigationAllowed(retry)).toBe(false)
    await pass(91_000)
    expect(asks()).toHaveTextContent("It may still finish.")
    await keep()
    // Typed on: the editor says no more than that there is a change, while that save is still under way.
    act(() => report({ ...clean, dirty: true, phase: "dirty" }))
    expect(back()).toBe(false)
    await pass(1_000)
    expect(leave).toHaveBeenCalledTimes(2)
    expect(asks()).toHaveTextContent("We couldn't confirm the save. It may still finish.")
    expect(screen.queryByRole("button", { name: "Leave without saving" })).toBeNull()
    await keep()
    finish(late)
    await pass(1_000)
    expect(retry).not.toHaveBeenCalled()
    expect(screen.queryByRole("alertdialog")).toBeNull()
    // It ended: what is new now is known not to be saved.
    expect(back()).toBe(false)
    await pass(1_000)
    expect(asks()).toHaveTextContent("Changes not saved yet are lost if you leave now.")
    await keep()
  } finally { vi.useRealTimers() }
})
