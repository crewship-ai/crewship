import { act, fireEvent, render, renderHook, screen } from "@testing-library/react"
import { useLayoutEffect, useState } from "react"
import { afterEach, expect, it, vi } from "vitest"
import { CreateSurface, CreateSurfaceHeader } from "@/components/layout/create-surface"
import { later, LaterArtifactDetail, LaterFolderSettingsDialog, LaterNewArtifactDialog, LaterNewDocumentDialog, LaterShareDialog, useFetchLater } from "../later"

const Detail = ({ name }: { name: string }) => <p>Detail of {name}</p>
const failed = (retry: () => void) => <button type="button" onClick={retry}>Try again</button>
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

it("waits for the code once, then renders at once with the same props", async () => {
  let arrive!: (code: typeof Detail) => void
  const load = vi.fn(() => new Promise<typeof Detail>(resolve => { arrive = resolve }))
  const Part = later(load)
  const view = render(<Part name="Plan" waiting={<p>Loading</p>} />)
  expect(screen.getByText("Loading")).toBeTruthy()
  await act(async () => arrive(Detail))
  expect(screen.getByText("Detail of Plan")).toBeTruthy()
  view.unmount()
  render(<Part name="Budget" waiting={<p>Loading</p>} />)
  expect(screen.getByText("Detail of Budget")).toBeTruthy()
  expect(load).toHaveBeenCalledTimes(1)
})

it("says when the code did not arrive, and trying again fetches it again", async () => {
  const load = vi.fn<() => Promise<typeof Detail>>().mockRejectedValueOnce(new Error("offline")).mockResolvedValue(Detail)
  const Part = later(load), onFailed = vi.fn()
  render(<Part name="Plan" failed={failed} onFailed={onFailed} />)
  fireEvent.click(await screen.findByRole("button", { name: "Try again" }))
  expect(await screen.findByText("Detail of Plan")).toBeTruthy()
  expect(onFailed).toHaveBeenCalledTimes(1)
})

it("reloads only when the server answers, never into the browser's own error page", async () => {
  const reload = vi.fn(), answer = vi.fn<() => Promise<Response>>()
  vi.stubGlobal("location", { ...window.location, reload })
  vi.stubGlobal("fetch", answer)
  const Part = later<{ name: string }>(() => Promise.reject(new Error("gone")))
  render(<Part name="Plan" failed={failed} />)
  const again = async () => fireEvent.click(await screen.findByRole("button", { name: "Try again" }))
  answer.mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce(new Response("", { status: 502 }))
  for (const tries of [1, 2]) {
    await again()
    await vi.waitFor(() => expect(answer).toHaveBeenCalledTimes(tries))
    expect(await screen.findByRole("button", { name: "Try again" })).toBeTruthy()
  }
  expect(reload).not.toHaveBeenCalled()
  // It answers, but no longer has these files: it was updated since this page opened.
  answer.mockResolvedValueOnce(new Response("page"))
  await again()
  await vi.waitFor(() => expect(reload).toHaveBeenCalledTimes(1))
})

it("shows code that arrived after it was drawn and before its effect ran", () => {
  let arrive = () => {}
  const Part = later(() => ({ then: (ok: (code: typeof Detail) => void) => { arrive = () => ok(Detail); return Promise.resolve() } }) as unknown as Promise<typeof Detail>)
  void Part.start()
  // Layout effects run between the two.
  const Between = () => { useLayoutEffect(() => arrive(), []); return null }
  render(<><Part name="Plan" waiting={<p>Loading</p>} /><Between /></>)
  expect(screen.getByText("Detail of Plan")).toBeTruthy()
})

it("fetches the rest only after the list is shown, and the detail at once for an artifact's own address", async () => {
  vi.useFakeTimers()
  const parts = [LaterArtifactDetail, LaterNewArtifactDialog, LaterNewDocumentDialog, LaterShareDialog, LaterFolderSettingsDialog].map(part => vi.spyOn(part, "start").mockResolvedValue())
  const { rerender, unmount } = renderHook(({ listed, detail }) => useFetchLater(listed, detail), { initialProps: { listed: false, detail: false } })
  await vi.advanceTimersByTimeAsync(20_000)
  expect(parts.map(start => start.mock.calls.length)).toEqual([0, 0, 0, 0, 0])
  rerender({ listed: true, detail: false })
  await vi.advanceTimersByTimeAsync(1_000)
  expect(parts.map(start => start.mock.calls.length)).toEqual([0, 0, 0, 0, 0])
  await vi.advanceTimersByTimeAsync(10_000)
  expect(parts.map(start => start.mock.calls.length)).toEqual([1, 1, 1, 1, 1])
  unmount()
  renderHook(() => useFetchLater(false, true))
  expect(parts.map(start => start.mock.calls.length)).toEqual([2, 1, 1, 1, 1])
})

it("moves the focus into a dialog that came late, and back to its button when it closes", async () => {
  let arrive!: (code: typeof Dialog) => void
  const Dialog = ({ onClose }: { onClose: () => void }) => <CreateSurface open onOpenChange={open => { if (!open) onClose() }} restoreOpenerFocus>
    <CreateSurfaceHeader title="Folder settings" onClose={onClose} />
  </CreateSurface>
  const Late = later(() => new Promise<typeof Dialog>(resolve => { arrive = resolve }))
  const Page = () => {
    const [open, setOpen] = useState(false)
    return <><button type="button" onClick={() => setOpen(true)}>Open</button>{open && <Late waiting={<p role="status">Loading…</p>} onClose={() => setOpen(false)} />}</>
  }
  render(<Page />)
  const button = screen.getByRole("button", { name: "Open" })
  button.focus()
  fireEvent.click(button)
  expect(screen.getByRole("status").textContent).toBe("Loading…")
  expect(document.activeElement).toBe(button)
  await act(async () => arrive(Dialog))
  const dialog = await screen.findByRole("dialog")
  await vi.waitFor(() => expect(dialog.contains(document.activeElement)).toBe(true))
  fireEvent.keyDown(dialog, { key: "Escape" })
  await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  await vi.waitFor(() => expect(document.activeElement).toBe(button))
})
