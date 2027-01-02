import { expect, it, vi } from "vitest"
import { fireEvent, render, screen } from "@testing-library/react"
import { AgentDrawer } from "../frame/agent-drawer"

it("keeps the next instruction typed while the first was being sent", async () => {
  let answer!: (ok: boolean) => void
  const send = vi.fn(() => new Promise<boolean>((resolve) => { answer = resolve }))
  render(<AgentDrawer open support={{ edit: { path: "test", send } }} canEdit kindNoun="document"
    registered={{ propose: false, edit: false }} modeTarget={() => () => {}} />)
  const box = screen.getByLabelText("What should the agent do?")
  fireEvent.change(box, { target: { value: "Fix the title" } })
  fireEvent.click(screen.getByRole("button", { name: "Start editing" }))
  expect(send).toHaveBeenCalledWith("Fix the title", "all")
  fireEvent.change(box, { target: { value: "And the footer" } })
  answer(true)
  await screen.findByText("Sent to the agent.")
  expect(box).toHaveValue("And the footer")
})
