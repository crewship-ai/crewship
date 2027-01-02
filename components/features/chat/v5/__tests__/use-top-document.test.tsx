import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { useDrawerStore } from "@/stores/drawer-store"
import type { V5AttachmentTarget } from "../panel/attachment-preview"
import { useTopDocument } from "../panel/use-top-document"

const file = (id: string): V5AttachmentTarget => ({ path: `attachments/${id}`, name: id, contentType: "x", src: "/x",
  craft: { id, chatId: "c1", filename: id, size: 1, contentType: "x", createdAt: "", storage: "output", path: `attachments/${id}` } })
let api: ReturnType<typeof useTopDocument>
let canClose = true
function Host({ session = "c1" }: { session?: string }) {
  api = useTopDocument(session)
  return <div data-v5-document-host="">
    {api.target && <button type="button" aria-label="Back to files" onClick={() => { if (canClose) api.closed() }}>{api.target.name}</button>}
  </div>
}
const show = (id: string) => act(() => api.show(file(id)))
const shown = () => screen.queryByRole("button")?.textContent ?? null

beforeEach(() => { canClose = true; useDrawerStore.setState({ open: false, activeTab: "artifacts" }) })
afterEach(() => { cleanup(); vi.useRealTimers() })

it("opens another file after the panel was closed over the first", () => {
  render(<Host />)
  show("a.xlsx")
  act(() => useDrawerStore.getState().setOpen(false))
  show("b.docx")
  expect(shown()).toBe("b.docx")
  expect(useDrawerStore.getState().open).toBe(true)
})

it("brings a document that cannot close back in sight, and opens the waiting file once it closes", () => {
  render(<Host />)
  show("a.xlsx")
  canClose = false
  act(() => useDrawerStore.getState().setOpen(false))
  show("b.docx")
  expect(shown()).toBe("a.xlsx")
  expect(useDrawerStore.getState().open).toBe(true)
  canClose = true
  fireEvent.click(screen.getByRole("button"))
  expect(shown()).toBe("b.docx")
  fireEvent.click(screen.getByRole("button"))
  expect(shown()).toBeNull()
})

it("forgets a waiting file when the person chose to stay, but not for an answer given in an earlier opening", () => {
  render(<Host />)
  show("a.xlsx")
  const earlier = api.stayed
  canClose = false
  show("b.docx")
  act(() => api.stayed())
  canClose = true
  fireEvent.click(screen.getByRole("button"))
  expect(shown()).toBeNull()
  show("a.xlsx")
  canClose = false
  show("b.docx")
  act(() => earlier())
  canClose = true
  fireEvent.click(screen.getByRole("button"))
  expect(shown()).toBe("b.docx")
})

it("forgets a waiting file after a minute, and when the same file is asked for again", () => {
  vi.useFakeTimers()
  render(<Host />)
  show("a.xlsx")
  canClose = false
  show("b.docx")
  vi.advanceTimersByTime(61_000)
  canClose = true
  fireEvent.click(screen.getByRole("button"))
  expect(shown()).toBeNull()
  show("a.xlsx")
  canClose = false
  show("b.docx"); show("a.xlsx")
  canClose = true
  fireEvent.click(screen.getByRole("button"))
  expect(shown()).toBeNull()
})

it("waits as long as it takes for a document that is saving to close", () => {
  vi.useFakeTimers()
  render(<Host />)
  show("a.xlsx")
  act(() => api.leaving(true))
  show("b.docx")
  vi.advanceTimersByTime(300_000)
  fireEvent.click(screen.getByRole("button"))
  expect(shown()).toBe("b.docx")
})

it("shows nothing of one chat in another, and leaves a tab that cannot show a document", () => {
  const { rerender } = render(<Host />)
  act(() => useDrawerStore.getState().setActiveTab("work" as never))
  show("a.xlsx")
  expect(useDrawerStore.getState().activeTab).toBe("artifacts")
  rerender(<Host session="c2" />)
  expect(shown()).toBeNull()
})

it("lets a document of the agent close before the next one opens", () => {
  render(<Host />)
  act(() => api.show({ page: { id: "p1", chatId: "c1" }, path: "page:p1", name: "Offer", contentType: "", src: "" }))
  canClose = false
  show("b.docx")
  expect(shown()).toBe("Offer")
  canClose = true
  fireEvent.click(screen.getByRole("button"))
  expect(shown()).toBe("b.docx")
})

it("keeps the existing attachment editor when Open names its page", () => {
  render(<Host />)
  show("brief.docx")
  act(() => api.bind("brief.docx", "pg_2"))
  const editor = api.target
  act(() => api.show({ path: "page:pg_2", name: "Brief", page: { id: "pg_2", chatId: "c1" }, contentType: "", src: "" }))
  expect(api.target).toBe(editor)
})

describe("a document that finishes closing late", () => {
  it("leaves a document opened meanwhile in another chat, and is gone from its own", () => {
    const { rerender } = render(<Host session="A" />)
    show("a.pdf")
    const late = api.closed
    rerender(<Host session="B" />)
    show("b.pdf")
    let end: unknown
    act(() => { end = late() })
    expect(end).toBe("elsewhere")
    expect(shown()).toBe("b.pdf")
    rerender(<Host session="A" />)
    expect(shown()).toBeNull()
  })

  it("is gone from its own chat when nothing was opened in the other", () => {
    const { rerender } = render(<Host session="A" />)
    show("a.pdf")
    const late = api.closed
    rerender(<Host session="B" />)
    act(() => { late() })
    rerender(<Host session="A" />)
    expect(shown()).toBeNull()
  })

  it.each([["the same document", null, "a.pdf"], ["another document", "c.pdf", "c.pdf"]])("leaves %s of the next visit to the same chat", (_, opened, stays) => {
    const { rerender } = render(<Host session="A" />)
    show("a.pdf")
    const late = api.closed, current = api.current
    expect(current()).toBe(true)
    rerender(<Host session="B" />)
    expect(current()).toBe(false)
    rerender(<Host session="A" />)
    if (opened) { act(() => api.clear()); show(opened) }
    expect(current()).toBe(false)
    let end: unknown
    act(() => { end = late() })
    expect(end).toBe("superseded")
    expect(shown()).toBe(stays)
  })

  it("leaves the next opening in the same visit, also of the same file", () => {
    render(<Host />)
    show("a.pdf")
    const late = api.closed
    act(() => api.clear())
    show("a.pdf")
    let end: unknown
    act(() => { end = late() })
    // Not noted as closed by the person either.
    expect(end).toBe("superseded")
    expect(shown()).toBe("a.pdf")
  })

  it("leaves the file waiting in another chat in its queue", () => {
    const { rerender } = render(<Host session="A" />)
    show("a.pdf")
    const late = api.closed
    rerender(<Host session="B" />)
    show("b.pdf")
    canClose = false
    show("c.pdf")
    act(() => { late() })
    canClose = true
    fireEvent.click(screen.getByRole("button"))
    expect(shown()).toBe("c.pdf")
  })
})

describe("a closing ends with all that belongs to it", () => {
  /** A document on top that began to close: for b.docx, or (`own`) because the person closed it. */
  function begun(own = false) {
    const page = render(<Host />)
    show("a.docx"); canClose = false
    if (!own) show("b.docx")
    let signal!: AbortSignal
    act(() => { signal = api.leaving(true)! })
    return { ...page, signal }
  }
  /** What opens once it is closed. */
  const after = () => { act(() => { api.closed() }); return shown() }

  it.each([
    ["the panel is closed", () => api.panelClosed(), true, null],
    ["the person stays, asked by whoever", () => api.stayed(), true, null],
    ["it stays by its own answer", () => { api.leaving(false) }, false, null],
    ["what waits is given up for something else", () => api.dropNext(), false, null],
    ["it waited too long", () => api.cancelNext(true), false, null],
    ["its own Close is pressed meanwhile", () => api.cancelNext(), false, null],
  ] as [string, () => void, boolean, string | null][])("closing for another file: %s", (_, happens, takenBack, opens) => {
    const { signal } = begun()
    act(happens)
    expect(signal.aborted).toBe(takenBack)
    expect(api.opensNext).toBe(false)
    expect(after()).toBe(opens)
  })
  it.each([
    ["the panel is closed", () => api.panelClosed()],
    ["the person stays, asked by whoever", () => api.stayed()],
    ["it waited too long", () => api.cancelNext(true)],
  ] as [string, () => void][])("closing by its own Close goes on: %s", (_, happens) => {
    const { signal } = begun(true)
    show("b.docx")
    act(happens)
    expect(signal.aborted).toBe(false); expect(api.opensNext).toBe(false)
    expect(after()).toBeNull()
  })
  it("what ran out of time can still be taken back, and no more once its own Close was pressed", () => {
    const { signal } = begun()
    act(() => api.cancelNext(true)); act(() => api.panelClosed())
    expect(signal.aborted).toBe(true)
    cleanup()
    const own = begun()
    act(() => api.cancelNext()); act(() => api.panelClosed())
    expect(own.signal.aborted).toBe(false)
  })
  it("asked again it is the same closing, and a new one after the last was taken back", () => {
    const { signal } = begun()
    let again: AbortSignal | undefined
    act(() => { again = api.leaving(true) })
    expect(again).toBe(signal)
    act(() => api.panelClosed()); act(() => { again = api.leaving(true) })
    expect(again).not.toBe(signal); expect(again?.aborted).toBe(false)
  })
  it("says it closes for the Sheet under it only while that is so", () => {
    render(<Host />); show("a.docx"); canClose = false
    expect(api.toSheet()).toBe(false)
    act(() => api.replace(() => {}, () => { api.leaving(true) }, true, true))
    expect(api.toSheet()).toBe(true)
    act(() => api.cancelNext(true)); expect(api.toSheet(), "also once it waited too long").toBe(true)
    show("b.docx"); expect(api.toSheet()).toBe(false)
    act(() => api.replace(() => {}, () => {}, true, true)); expect(api.toSheet()).toBe(true)
    act(() => { api.leaving(false) }); expect(api.toSheet()).toBe(false)
  })
  it("one that began in an earlier stay holds up nothing on return", () => {
    const { rerender } = begun(true)
    const late = api.leaving
    rerender(<Host session="c2" />); rerender(<Host />)
    canClose = true
    show("b.docx"); expect(shown()).toBe("b.docx")
    canClose = false; show("c.docx")
    let signal!: AbortSignal
    act(() => { signal = api.leaving(true)! })
    act(() => { late(false) })
    expect(api.opensNext, "nor does its answer end the next one").toBe(true); expect(signal.aborted).toBe(false)
  })
})
