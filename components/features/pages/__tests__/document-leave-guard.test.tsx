import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { ConfirmHost } from "@/components/ui/confirm-host"
import { navigationAllowed } from "@/hooks/use-navigation-guard"
import { DocumentLeaveGuard, type LeaveRoutine } from "../document-leave-guard"
import type { NativeCraftHostStatus } from "../native-craft-editor-host"

const router = vi.hoisted(() => ({ push: vi.fn() }))
vi.mock("next/navigation", () => ({ useRouter: () => router }))

const clean = { ready: true, phase: "saved", dirty: false, canEdit: true, editing: true, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0 } as NativeCraftHostStatus
let report: (status: NativeCraftHostStatus) => void

beforeEach(() => { router.push.mockReset(); window.__crewshipHistoryGuards = new Set(); window.history.replaceState({}, "", "/artifacts/a1") })
afterEach(() => { cleanup(); delete window.__crewshipHistoryGuards; window.history.replaceState({}, "", "/") })

function opened(leave: LeaveRoutine, off = false) {
  render(<><ConfirmHost /><a href="/chat">Chat</a><DocumentLeaveGuard off={off}>{guard => {
    guard.leaveRef.current = leave
    report = guard.onStatus
    return <p>editor</p>
  }}</DocumentLeaveGuard></>)
}
const back = () => {
  window.history.replaceState({}, "", "/artifacts")
  return [...window.__crewshipHistoryGuards!].every(guard => guard(new PopStateEvent("popstate")))
}

it("lets a document with nothing unsaved go at once", () => {
  const leave = vi.fn<LeaveRoutine>()
  opened(leave)
  act(() => report(clean))
  expect(back()).toBe(true)
  expect(navigationAllowed(vi.fn())).toBe(true)
  expect(leave).not.toHaveBeenCalled()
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
  opened(async () => ({ state: "unsaved", reason: "not-saved-in-app" }))
  act(() => report({ ...clean, dirty: true }))
  const go = vi.spyOn(window.history, "back").mockImplementation(() => {})
  expect(back()).toBe(false)
  fireEvent.click(await screen.findByRole("button", { name: "Keep editing" }))
  await waitFor(() => expect(screen.queryByRole("button", { name: "Keep editing" })).toBeNull())
  expect(go).not.toHaveBeenCalled()
  // Asked again the next time, and Leave without saving goes.
  expect(back()).toBe(false)
  fireEvent.click(await screen.findByRole("button", { name: "Leave without saving" }))
  await waitFor(() => expect(go).toHaveBeenCalledOnce())
  expect(back()).toBe(true)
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
