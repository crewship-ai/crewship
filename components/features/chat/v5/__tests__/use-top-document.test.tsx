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
