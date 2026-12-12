import { fireEvent, render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

import { parseQueueState } from "@/lib/chat-v5-api"
import { V5RunHeldContext } from "../composer/run-held"
import { V5Queue } from "../composer/v5-queue"

function queue(reason?: string, state = "paused", chatId = "chat-a") {
  return parseQueueState({
    chat_id: chatId, paused: state === "paused",
    items: [{ id: "q1", chat_id: chatId, user_id: "author", content: "Next", state, not_run_reason: reason }],
  })!
}

describe("paused chat queue messages", () => {
  it.each([
    ["author_busy", "Your previous message was still running."],
    ["authority_required", "confirm your access again"],
    ["authority_revoked", "Restore access"],
  ])("explains %s only to the author", (reason, hint) => {
    const props = { state: queue(reason), onSendNow: vi.fn(), onRemove: vi.fn() }
    const { rerender } = render(<V5Queue {...props} userId="author" />)
    expect(screen.getByTestId("v5-queue-item")).toHaveTextContent(hint)
    rerender(<V5Queue {...props} userId="other" />)
    expect(screen.getByTestId("v5-queue-item")).toHaveTextContent("Only the author")
    expect(screen.getByTestId("v5-queue")).not.toHaveTextContent(hint)
    expect(screen.queryByRole("button")).toBeNull()
  })

  it.each([undefined, "private-server-detail", "constructor"])("keeps a pause generic for %s", (reason) => {
    const state = queue(reason)
    expect(state.items[0]).not.toHaveProperty("notRunReason")
    render(<V5Queue state={state} userId="author" onSendNow={vi.fn()} onRemove={vi.fn()} />)
    expect(screen.getByTestId("v5-queue-item")).toHaveTextContent("Choose Send now to resume")
    if (reason) expect(screen.getByTestId("v5-queue")).not.toHaveTextContent(reason)
  })

  it("resumes only the paused message and clears stale guidance on a held queue", () => {
    const props = { userId: "author", onSendNow: vi.fn(), onRemove: vi.fn() }
    const view = (state: ReturnType<typeof queue>) => (
      <V5RunHeldContext.Provider value="missing_credential">
        <V5Queue {...props} state={state} />
      </V5RunHeldContext.Provider>
    )
    const { rerender } = render(view(queue()))
    fireEvent.click(screen.getByRole("button", { name: "Send now" }))
    expect(props.onSendNow).toHaveBeenCalledExactlyOnceWith("q1")
    const held = queue("authority_revoked", "queued", "chat-b")
    expect(held.items[0]).not.toHaveProperty("notRunReason")
    rerender(view(held))
    expect(screen.queryByRole("button", { name: "Send now" })).toBeNull()
    expect(screen.getByTestId("v5-queue")).toHaveTextContent("Runs once the agent can run")
    expect(screen.getByTestId("v5-queue")).not.toHaveTextContent("Restore access")
  })
})

describe("queue receipt time", () => {
  function renderItem(created_at?: string) {
    const state = parseQueueState({ chat_id: "c", items: [{ id: "q", state: "queued", content: "Next", created_at }] })!
    return render(<V5Queue state={state} userId="author" onSendNow={vi.fn()} onRemove={vi.fn()} />)
  }

  it("shows a zoned server time with the message and scopes order to this chat", () => {
    renderItem("2026-12-12T00:02:03.456789123+01:00")
    const time = screen.getByTestId("v5-queue-item").querySelector("time")
    expect(time).toHaveAttribute("datetime", "2026-12-11T23:02:03.456Z")
    expect(time).toHaveTextContent(/^Received .*\d\d:\d\d:\d\d \S+/)
    expect(screen.getByTestId("v5-queue")).toHaveTextContent("Queue order applies to this chat only.")
  })

  it.each([undefined, "invalid", "2026-02-30T12:00:00Z", "2026-12-12T12:00:00", "0001-01-01T00:00:00Z", "1970-01-01T00:00:00Z"])(
    "keeps the message without a clock for %s", (at) => {
      renderItem(at)
      const row = screen.getByTestId("v5-queue-item")
      expect(row).toHaveTextContent("Next")
      expect(row.querySelector("time")).toBeNull()
    },
  )
})
