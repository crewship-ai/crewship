import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { WordHandoverBar, WordImportDroppedNotice } from "./native-craft-word-notices"

afterEach(() => cleanup())

it("offers Save and hand over and Keep editing when the agent asks", () => {
  const handOver = vi.fn(), keep = vi.fn()
  render(<WordHandoverBar name="Riley" pending={false} onHandOver={handOver} onKeepEditing={keep} />)
  expect(screen.getByRole("alert").textContent).toContain("Riley wants to edit")
  fireEvent.click(screen.getByRole("button", { name: "Save and hand over" }))
  fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
  expect(handOver).toHaveBeenCalledTimes(1)
  expect(keep).toHaveBeenCalledTimes(1)
})

it("disables both while a hand-over runs", () => {
  render(<WordHandoverBar name="Riley" pending onHandOver={() => {}} onKeepEditing={() => {}} />)
  for (const b of screen.getAllByRole("button")) expect((b as HTMLButtonElement).disabled).toBe(true)
})

it("tells the person what the import left out, and nothing when it left out nothing", () => {
  const { container, rerender } = render(<WordImportDroppedNotice dropped={[]} />)
  expect(container.textContent).toBe("")
  rerender(<WordImportDroppedNotice dropped={[{ part: "word/document.xml", namespaces: ["urn:x-zz"] }]} />)
  expect(screen.getByRole("status").textContent).toContain("can't keep")
  expect(screen.getByRole("status").textContent).toContain("word/document.xml: urn:x-zz")
})
