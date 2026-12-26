import { useState } from "react"
import { describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { createdUnseen } from "@/lib/uncertain-write"
import { RoutineFolderDialog } from "../routine-folder-dialog"

const LATE = "Saved. What you changed meanwhile is not saved yet."
const field = () => screen.getByRole("textbox")
const type = (value: string) => fireEvent.change(field(), { target: { value } })
const press = (name: string) => fireEvent.click(screen.getByRole("button", { name }))

/** A save that answers once `land` is called; later ones answer at once. */
function slowSave(result: { id: string } | null, onLand?: (name: string) => void) {
  let land!: () => void
  let gate: Promise<void> | null = new Promise<void>((resolve) => { land = resolve })
  const save = vi.fn(async (name: string, _madeId?: string): Promise<string | { id: string } | null> => {
    await gate
    gate = null
    onLand?.(name)
    return result
  })
  return { save, land: () => act(async () => { land(); await new Promise((r) => setTimeout(r, 0)) }) }
}

describe("typing a folder name while it is being saved", () => {
  it("keeps the newer name and renames the folder just created", async () => {
    const { save, land } = slowSave({ id: "f1" })
    const close = vi.fn()
    render(<RoutineFolderDialog open onOpenChange={close} onCreate={save} />)
    type("First")
    press("Create folder")
    type("Later")
    await land()
    expect(close).not.toHaveBeenCalled()
    expect(field()).toHaveValue("Later")
    expect(screen.getByText(LATE)).toBeInTheDocument()

    press("Save")
    await waitFor(() => expect(close).toHaveBeenCalledWith(false))
    expect(save.mock.calls).toEqual([["First"], ["Later", "f1"]])
  })

  it.each([
    ["a newer name", "Later"],
    ["the old name put back", "Ops"],
  ])("a rename keeps %s when the list shows the saved one", async (_, later) => {
    const close = vi.fn()
    let show!: (name: string) => void
    const { save, land } = slowSave(null, (name) => show(name))
    function Menu() {
      const [name, setName] = useState("Ops")
      show = setName
      return <RoutineFolderDialog open onOpenChange={close} onCreate={save} initialName={name} primaryLabel="Save" />
    }
    render(<Menu />)
    type("First")
    press("Save")
    type(later)
    await land()
    expect(close).not.toHaveBeenCalled()
    expect(field()).toHaveValue(later)

    press("Save")
    await waitFor(() => expect(close).toHaveBeenCalledWith(false))
    expect(save).toHaveBeenLastCalledWith(later)
  })

  it("closing during a rename asks before it drops the old name put back, and the question goes once it is saved", async () => {
    const { save, land } = slowSave(null)
    function Menu() {
      const [open, setOpen] = useState(true)
      return <RoutineFolderDialog open={open} onOpenChange={setOpen} onCreate={save} initialName="Ops" primaryLabel="Save" />
    }
    render(<Menu />)
    type("First")
    press("Save")
    type("Ops")
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" })
    expect(await screen.findByText("Discard this?")).toBeInTheDocument()
    press("Keep editing")
    type("First")
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" })
    expect(await screen.findByText("Discard this?")).toBeInTheDocument()
    await land()
    await waitFor(() => expect(screen.queryByText("Discard this?")).not.toBeInTheDocument())
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument()
  })

  it("sends the old name again after a rename nobody confirmed", async () => {
    const save = vi.fn(async (_name: string): Promise<string | null> => null).mockResolvedValueOnce("We couldn’t confirm the change.")
    render(<RoutineFolderDialog open onOpenChange={vi.fn()} onCreate={save} initialName="Ops" primaryLabel="Save" />)
    type("First")
    press("Save")
    await screen.findByText("We couldn’t confirm the change.")
    type("Ops")
    press("Save")
    await waitFor(() => expect(save).toHaveBeenLastCalledWith("Ops"))
  })

  it("does not create a second folder when nobody knows how the first one ended", async () => {
    const save = vi.fn(async (_name: string): Promise<{ id: string }> => { throw createdUnseen("folder", "the folder list") })
    render(<RoutineFolderDialog open onOpenChange={vi.fn()} onCreate={save} />)
    type("First")
    press("Create folder")
    expect(await screen.findByText(/Check the folder list before creating it again/)).toBeInTheDocument()
    type("Later")
    expect(screen.getByRole("button", { name: "Create folder" })).toBeDisabled()
    expect(screen.getByText(/Check the folder list before creating it again/)).toBeInTheDocument()
    expect(save).toHaveBeenCalledTimes(1)
  })
})
