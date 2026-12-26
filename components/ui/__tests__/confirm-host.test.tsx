import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { StrictMode, useLayoutEffect } from "react"
import { afterEach, describe, expect, it, vi } from "vitest"

import { ConfirmHost, NEXT_QUESTION_MS, askConfirm, confirmHostMounted } from "../confirm-host"

// One in-page confirmation for code that cannot render its own dialog — a
// navigation guard, a hook shared with another team's editor. It answers a
// promise; without a mounted host the caller falls back to its own path.

afterEach(() => cleanup())

describe("ConfirmHost", () => {
  it("is not mounted until the shell renders it", () => {
    expect(confirmHostMounted()).toBe(false)
    const { unmount } = render(<ConfirmHost />)
    expect(confirmHostMounted()).toBe(true)
    unmount()
    expect(confirmHostMounted()).toBe(false)
  })

  it("resolves true on confirm and false on cancel", async () => {
    render(<ConfirmHost />)
    let yes!: Promise<boolean>
    act(() => { yes = askConfirm({ title: "Leave this page?", description: "Unsaved changes are lost.", confirmLabel: "Leave" }) })
    expect(await screen.findByRole("alertdialog", { name: "Leave this page?" })).toHaveTextContent("Unsaved changes are lost.")
    fireEvent.click(screen.getByRole("button", { name: "Leave" }))
    await expect(yes).resolves.toBe(true)
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())

    let no!: Promise<boolean>
    act(() => { no = askConfirm({ title: "Leave this page?", confirmLabel: "Leave", cancelLabel: "Keep editing" }) })
    fireEvent.click(await screen.findByRole("button", { name: "Keep editing" }))
    await expect(no).resolves.toBe(false)
  })

  it("gives the keyboard back to where it was, unless something else took it", async () => {
    render(<><textarea aria-label="Document" /><input aria-label="Elsewhere" /><ConfirmHost /></>)
    const field = screen.getByLabelText("Document"), elsewhere = screen.getByLabelText("Elsewhere")
    field.focus()
    act(() => { void askConfirm({ title: "Leave?", confirmLabel: "Leave", cancelLabel: "Keep editing" }) })
    fireEvent.click(await screen.findByRole("button", { name: "Keep editing" }))
    await waitFor(() => expect(document.activeElement).toBe(field))

    act(() => { void askConfirm({ title: "Leave?", confirmLabel: "Leave", cancelLabel: "Keep editing" }).then(() => elsewhere.focus()) })
    fireEvent.click(await screen.findByRole("button", { name: "Leave" }))
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)) })
    expect(document.activeElement).toBe(elsewhere)
  })

  /** Asks and keeps what was answered. */
  function ask(title: string, more: Partial<Parameters<typeof askConfirm>[0]> = {}) {
    const asked = { answer: undefined as boolean | undefined }
    act(() => { void askConfirm({ title, confirmLabel: "Yes", cancelLabel: "No", ...more }).then((ok) => { asked.answer = ok }) })
    return asked
  }
  const settle = () => act(async () => { await new Promise((r) => setTimeout(r, 0)) })
  const answer = async (title: string, label: "Yes" | "No") => {
    await screen.findByRole("alertdialog", { name: title })
    fireEvent.click(screen.getByRole("button", { name: label }))
    await settle()
  }

  it("asks one question after another and answers none by itself", async () => {
    render(<ConfirmHost />)
    const save = ask("Save changes?")
    const leave = ask("Leave?")
    expect(await screen.findByRole("alertdialog", { name: "Save changes?" })).toBeInTheDocument()
    expect(save.answer).toBeUndefined()
    await answer("Save changes?", "Yes")
    expect(save.answer).toBe(true)
    expect(leave.answer).toBeUndefined()
    await answer("Leave?", "No")
    expect(leave.answer).toBe(false)
  })

  it("does not take a confirm for the answer to the question that follows from it", async () => {
    render(<ConfirmHost />)
    const second = { answer: undefined as boolean | undefined }
    act(() => { void askConfirm({ title: "First?", confirmLabel: "Yes" }).then(() => askConfirm({ title: "Second?", confirmLabel: "Yes" })).then((ok) => { second.answer = ok }) })
    await answer("First?", "Yes")
    expect(second.answer).toBeUndefined()
    await answer("Second?", "Yes")
    expect(second.answer).toBe(true)
  })

  it("leaves time between two questions, so a double click answers one", async () => {
    render(<ConfirmHost />)
    ask("First?")
    const second = ask("Second?")
    await answer("First?", "Yes")
    expect(screen.queryByRole("alertdialog", { name: "Second?" })).toBeNull()
    await act(async () => { await new Promise((r) => setTimeout(r, NEXT_QUESTION_MS + 50)) })
    expect(screen.getByRole("alertdialog", { name: "Second?" })).toBeInTheDocument()
    expect(second.answer).toBeUndefined()
    await answer("Second?", "No")
  })

  it("asks once about the last of several with the same key, in the older one's place", async () => {
    render(<ConfirmHost />)
    const first = ask("Leave?", { replaceKey: "leave" })
    const other = ask("Save?")
    const last = ask("Leave?", { replaceKey: "leave" })
    await settle()
    expect(first.answer).toBe(false)
    await answer("Leave?", "Yes")
    expect(last.answer).toBe(true)
    await answer("Save?", "No")
    expect(other.answer).toBe(false)
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())
  })

  it("answers every question \"no\" when the last host is gone, and shows none of them later", async () => {
    const { unmount } = render(<ConfirmHost />)
    const signal = new AbortController()
    const removed = vi.spyOn(signal.signal, "removeEventListener")
    const a = ask("Shown?"), b = ask("Waiting?", { signal: signal.signal })
    await screen.findByRole("alertdialog", { name: "Shown?" })
    unmount()
    await settle()
    expect([a.answer, b.answer]).toEqual([false, false])
    expect(removed).toHaveBeenCalledWith("abort", expect.any(Function))
    render(<ConfirmHost />)
    await act(async () => { await new Promise((r) => setTimeout(r, NEXT_QUESTION_MS + 50)) })
    expect(screen.queryByRole("alertdialog")).toBeNull()
  })

  it("does not bring up the next question when the host goes in the pause between two", async () => {
    const { unmount } = render(<ConfirmHost />)
    ask("First?")
    const second = ask("Second?")
    await answer("First?", "Yes")
    unmount()
    render(<ConfirmHost />)
    // Mounted again at once: the question still waits for its turn.
    expect(await screen.findByRole("alertdialog", { name: "Second?" })).toBeInTheDocument()
    expect(second.answer).toBeUndefined()
    await answer("Second?", "No")
    const third = ask("Third?")
    cleanup()
    await settle()
    expect(third.answer).toBe(false)
    render(<ConfirmHost />)
    await act(async () => { await new Promise((r) => setTimeout(r, NEXT_QUESTION_MS + 50)) })
    expect(screen.queryByRole("alertdialog")).toBeNull()
  })

  it("keeps a question asked while StrictMode mounts the host twice", async () => {
    const asked = { answer: undefined as boolean | undefined }
    function Asks() {
      useLayoutEffect(() => {
        if (once.current) return
        once.current = true
        void askConfirm({ title: "Kept?", confirmLabel: "Yes" }).then((ok) => { asked.answer = ok })
      }, [])
      return null
    }
    const once = { current: false }
    render(<StrictMode><ConfirmHost /><Asks /></StrictMode>)
    await settle()
    expect(asked.answer).toBeUndefined()
    await answer("Kept?", "Yes")
    expect(asked.answer).toBe(true)
  })

  it("withdraws a question whose subject is gone, shown or waiting", async () => {
    render(<ConfirmHost />)
    const shown = new AbortController(), later = new AbortController()
    const a = ask("Shown?", { signal: shown.signal }), b = ask("Later?", { signal: later.signal }), c = ask("Stays?")
    act(() => { later.abort(); shown.abort() })
    await settle()
    expect([a.answer, b.answer, c.answer]).toEqual([false, false, undefined])
    await answer("Stays?", "Yes")
    expect(c.answer).toBe(true)
    expect(ask("Gone already?", { signal: shown.signal })).toBeDefined()
    await settle()
    expect(screen.queryByRole("alertdialog", { name: "Gone already?" })).toBeNull()
  })
})
