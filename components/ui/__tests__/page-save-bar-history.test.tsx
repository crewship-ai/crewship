// Back and Forward of the browser are a way out of a page with unsaved edits
// too: they ask the bar's own question, like a link does.
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { useState } from "react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

vi.mock("next/navigation", () => ({ useRouter: () => ({ push: vi.fn() }) }))
vi.mock("sonner", () => ({ toast: { error: vi.fn() } }))

import { HISTORY_NAVIGATION_GUARD_SCRIPT } from "@/lib/navigation-history-guard"
import { PageSaveBar, PageSaveProvider, usePageSave, usePageSaveFailed } from "../page-save-bar"

const left = vi.fn()
const save = vi.fn(() => new Promise<void>((done) => { setTimeout(done, 0) }))

function Field() {
  const [stored, setStored] = useState("stored")
  const [text, setText] = useState("stored")
  const [saving, setSaving] = useState(false)
  usePageSave({
    label: "Settings",
    count: text === stored ? 0 : 1,
    saving,
    save: async () => { setSaving(true); try { await save(); setStored(text) } finally { setSaving(false) } },
    discard: () => setText(stored),
  })
  return <input aria-label="Name" value={text} onChange={(e) => setText(e.target.value)} />
}

function open(props: { guardLeaving?: boolean; placeKeys?: readonly string[] } = {}) {
  render(<PageSaveProvider {...props}><Field /><PageSaveBar /></PageSaveProvider>)
}
const edit = () => fireEvent.change(screen.getByLabelText("Name"), { target: { value: "typed" } })
/** What the browser does on Back: the address first, then the event. */
function traverse(url: string) {
  window.history.replaceState({}, "", url)
  act(() => { window.dispatchEvent(new PopStateEvent("popstate")) })
}
const question = () => screen.queryByRole("alertdialog")

describe("browser Back with unsaved edits", () => {
  let back: ReturnType<typeof vi.spyOn>
  beforeEach(() => {
    left.mockReset()
    save.mockClear()
    window.history.replaceState({}, "", "/things?id=1&tab=settings")
    window.addEventListener("popstate", left)
    back = vi.spyOn(window.history, "back").mockImplementation(() => traverse("/things"))
  })
  afterEach(() => {
    window.removeEventListener("popstate", left)
    back.mockRestore()
    cleanup()
  })

  it("goes at once while nothing is pending", () => {
    open()
    traverse("/things")
    expect(left).toHaveBeenCalledTimes(1)
    expect(question()).toBeNull()
  })

  it("asks first; Stay keeps the page and the text, and the next Back asks again", async () => {
    open()
    edit()
    traverse("/things")
    expect(left).not.toHaveBeenCalled()
    expect(question()).toHaveTextContent("Leave with 1 unsaved change?")
    window.history.replaceState({}, "", "/things?id=1&tab=settings")
    fireEvent.click(screen.getByRole("button", { name: "Stay" }))
    await waitFor(() => expect(question()).toBeNull())
    expect(screen.getByLabelText("Name")).toHaveValue("typed")
    expect(back).not.toHaveBeenCalled()
    traverse("/things")
    expect(left).not.toHaveBeenCalled()
    expect(question()).not.toBeNull()
  })

  it("Discard goes on, without asking twice", () => {
    open()
    edit()
    traverse("/things")
    fireEvent.click(screen.getByRole("button", { name: "Discard" }))
    expect(back).toHaveBeenCalledTimes(1)
    expect(left).toHaveBeenCalledTimes(1)
    expect(question()).toBeNull()
    expect(screen.getByLabelText("Name")).toHaveValue("stored")
  })

  it("Save and leave stores the text, then goes", async () => {
    open()
    edit()
    traverse("/things")
    fireEvent.click(screen.getByRole("button", { name: "Save and leave" }))
    await waitFor(() => expect(back).toHaveBeenCalledTimes(1))
    expect(save).toHaveBeenCalledTimes(1)
    expect(left).toHaveBeenCalledTimes(1)
  })

  it("Save and leave goes for a card that does not report its saving", async () => {
    function Plain() {
      const [stored, setStored] = useState("stored")
      const [text, setText] = useState("stored")
      usePageSave({ label: "Access", count: text === stored ? 0 : 1, save: async () => { await save(); setStored(text) }, discard: () => setText(stored) })
      return <input aria-label="Name" value={text} onChange={(e) => setText(e.target.value)} />
    }
    render(<PageSaveProvider><Plain /><PageSaveBar /></PageSaveProvider>)
    edit()
    traverse("/things")
    fireEvent.click(screen.getByRole("button", { name: "Save and leave" }))
    await waitFor(() => expect(back).toHaveBeenCalledTimes(1))
  })

  it("stays when the save is refused", async () => {
    save.mockRejectedValueOnce(new Error("no"))
    open()
    edit()
    traverse("/things")
    fireEvent.click(screen.getByRole("button", { name: "Save and leave" }))
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1))
    await act(async () => { await new Promise((r) => setTimeout(r, 20)) })
    expect(back).not.toHaveBeenCalled()
    expect(screen.getByLabelText("Name")).toHaveValue("typed")
  })

  describe("stays after a refused save, also when the old value is back by then", () => {
    /** A save the test answers; `report` tells the bar itself instead of rejecting. */
    function Slow({ label, answer, report }: { label: string; answer: Promise<void>; report?: boolean }) {
      const [stored, setStored] = useState("stored")
      const [text, setText] = useState("stored")
      const failed = usePageSaveFailed()
      usePageSave({
        label,
        count: text === stored ? 0 : 1,
        save: async () => {
          const sent = text
          try { await answer; setStored(sent) } catch (e) { if (report) failed(); else throw e }
        },
        discard: () => setText(stored),
      })
      return <input aria-label={label} value={text} onChange={(e) => setText(e.target.value)} />
    }
    const write = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } })
    const settle = () => act(async () => { await new Promise((r) => setTimeout(r, 20)) })
    const answerable = () => {
      let yes!: () => void, no!: (e: Error) => void
      const answer = new Promise<void>((resolve, reject) => { yes = resolve; no = reject })
      return { answer, yes, no: () => no(new Error("403")) }
    }

    it.each([["rejected", false], ["reported by the card", true]])("%s", async (_name, report) => {
      const a = answerable()
      render(<PageSaveProvider><Slow label="Memory" answer={a.answer} report={report} /><PageSaveBar /></PageSaveProvider>)
      write("Memory", "8 GB")
      traverse("/things")
      fireEvent.click(screen.getByRole("button", { name: "Save and leave" }))
      await settle()
      write("Memory", "stored")
      await act(async () => a.no())
      await settle()
      expect(back).not.toHaveBeenCalled()
    })

    it.each(["first", "last"])("one of two cards, refused %s", async (when) => {
      const good = answerable(), bad = answerable()
      render(<PageSaveProvider><Slow label="Good" answer={good.answer} /><Slow label="Bad" answer={bad.answer} /><PageSaveBar /></PageSaveProvider>)
      write("Good", "new")
      write("Bad", "new")
      traverse("/things")
      fireEvent.click(screen.getByRole("button", { name: "Save and leave" }))
      await settle()
      write("Bad", "stored")
      for (const step of when === "first" ? [bad.no, good.yes] : [good.yes, bad.no]) {
        await act(async () => step())
        await settle()
      }
      expect(back).not.toHaveBeenCalled()
      expect(screen.getByLabelText("Good")).toHaveValue("new")
    })

    it("the next Save and leave goes again", async () => {
      save.mockRejectedValueOnce(new Error("403"))
      open()
      edit()
      traverse("/things")
      fireEvent.click(screen.getByRole("button", { name: "Save and leave" }))
      await settle()
      expect(back).not.toHaveBeenCalled()
      window.history.replaceState({}, "", "/things?id=1&tab=settings")
      traverse("/things")
      fireEvent.click(screen.getByRole("button", { name: "Save and leave" }))
      await waitFor(() => expect(back).toHaveBeenCalledTimes(1))
    })
  })

  it("lets a closing overlay's own entry go: the address is the same", () => {
    open()
    edit()
    traverse("/things?id=1&tab=settings")
    expect(left).toHaveBeenCalledTimes(1)
    expect(question()).toBeNull()
  })

  it("does not ask between addresses that keep the same thing open", () => {
    open({ placeKeys: ["id"] })
    edit()
    traverse("/things?id=1")
    expect(left).toHaveBeenCalledTimes(1)
    expect(question()).toBeNull()
    traverse("/things?id=2")
    expect(left).toHaveBeenCalledTimes(1)
    expect(question()).not.toBeNull()
  })

  it("leaves it to a page that asks its own question", () => {
    open({ guardLeaving: false })
    edit()
    traverse("/things")
    expect(left).toHaveBeenCalledTimes(1)
    expect(question()).toBeNull()
  })
})

// The same through the dispatcher the app installs in its head, over the
// history of the test browser: real entries, a real Back.
describe("browser Back through the app's history dispatcher", () => {
  it("Stay stays on the entry, Discard goes one entry back", async () => {
    window.history.replaceState({}, "", "/things")
    window.eval(HISTORY_NAVIGATION_GUARD_SCRIPT)
    window.history.pushState({}, "", "/things?id=1&tab=settings")
    const here = () => window.location.pathname + window.location.search
    open()
    edit()
    window.history.back()
    await waitFor(() => expect(question()).not.toBeNull())
    await waitFor(() => expect(here()).toBe("/things?id=1&tab=settings"))
    fireEvent.click(screen.getByRole("button", { name: "Stay" }))
    await waitFor(() => expect(question()).toBeNull())
    expect(screen.getByLabelText("Name")).toHaveValue("typed")
    window.history.back()
    await waitFor(() => expect(question()).not.toBeNull())
    await waitFor(() => expect(here()).toBe("/things?id=1&tab=settings"))
    fireEvent.click(screen.getByRole("button", { name: "Discard" }))
    await waitFor(() => expect(here()).toBe("/things"))
    expect(question()).toBeNull()
    cleanup()
  })
})
