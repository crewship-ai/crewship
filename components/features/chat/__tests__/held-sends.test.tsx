import { expect, it } from "vitest"
import { render, screen } from "@testing-library/react"
import { HeldSends } from "../held-sends"

const send = (id: string, content: string, onScreen = false) => ({ id, sessionId: "chat-1", content, onScreen })

it("says what is not confirmed and shows the text that stands nowhere else", () => {
  const view = render(<HeldSends sends={[]} />)
  expect(screen.queryByRole("status")).toBeNull()
  view.rerender(<HeldSends sends={[send("a", "Pay invoice 42", true), send("b", "And the second one")]} />)
  expect(screen.getByRole("status")).toHaveTextContent("2 of your messages are not confirmed as sent.")
  expect(screen.getByText("And the second one")).toBeInTheDocument()
  expect(screen.queryByText("Pay invoice 42")).toBeNull()
})
