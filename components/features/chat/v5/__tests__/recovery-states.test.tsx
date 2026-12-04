import { describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { HistoryLoadError, historyLoadErrorDetails } from "../states/history-load-error"
import { ConversationUnavailable } from "../states/conversation-unavailable"
import { runStateView } from "@/hooks/use-run-state"

describe("HistoryLoadError", () => {
  const at = new Date("2026-12-02T10:00:00Z")
  it("says the conversation could not load and that messages are safe, with Try again", () => {
    const retry = vi.fn()
    render(<HistoryLoadError onRetry={retry} requestId="req_1" at={at} />)
    expect(screen.getByRole("alert")).toHaveTextContent("Couldn’t load this conversation.")
    expect(screen.getByText("Your messages are safe.")).toBeInTheDocument()
    expect(screen.queryByText(/req_1/)).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Try again" }))
    expect(retry).toHaveBeenCalledTimes(1)
  })

  it("copies the request id and time only", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true })
    render(<HistoryLoadError onRetry={vi.fn()} requestId="req_1" at={at} />)
    fireEvent.click(screen.getByRole("button", { name: "Copy details" }))
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("Request ID: req_1\nTime: 2026-12-02T10:00:00.000Z"))
    expect(historyLoadErrorDetails(undefined, at)).toBe("Request ID: unavailable\nTime: 2026-12-02T10:00:00.000Z")
  })

  it("does not claim safety for anything but a read error", () => {
    render(<HistoryLoadError onRetry={vi.fn()} at={at} readError={false} />)
    expect(screen.queryByText("Your messages are safe.")).toBeNull()
  })
})

describe("ConversationUnavailable", () => {
  it("keeps the deleted-or-no-access wording neutral and offers Back to chats", () => {
    const back = vi.fn()
    render(<ConversationUnavailable onBack={back} />)
    expect(screen.getByText("This conversation isn’t available.")).toBeInTheDocument()
    expect(screen.getByText("It may have been deleted, or you don’t have access.")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Back to chats" }))
    expect(back).toHaveBeenCalledTimes(1)
    expect(screen.queryByRole("button", { name: "New chat" })).toBeNull()
  })

  it("offers New chat first when the page can start one", () => {
    const start = vi.fn()
    render(<ConversationUnavailable onBack={vi.fn()} onNewChat={start} />)
    const buttons = screen.getAllByRole("button").map(b => b.textContent)
    expect(buttons).toEqual(["New chat", "Back to chats"])
    fireEvent.click(screen.getByRole("button", { name: "New chat" }))
    expect(start).toHaveBeenCalledTimes(1)
  })
})

describe("runStateView", () => {
  it("maps server run states to the chat's lines", () => {
    expect(runStateView({ runState: null })).toEqual({ kind: "none" })
    expect(runStateView({ runState: null, isStreaming: true })).toMatchObject({ kind: "working", label: "Agent is working" })
    expect(runStateView({ runState: { status: "running", partialSaved: false } })).toMatchObject({ kind: "working" })
    expect(runStateView({ runState: { status: "stopped", partialSaved: false } })).toEqual({ kind: "stopped", label: "Stopped" })
    expect(runStateView({ runState: { status: "completed", partialSaved: false } })).toEqual({ kind: "none" })
  })
  it("claims a saved partial only when the server confirmed it", () => {
    expect(runStateView({ runState: { status: "interrupted", partialSaved: true }, agentName: "Ada" })).toEqual({
      kind: "interrupted", label: "This reply was interrupted before Ada finished.", savedNote: "Everything above is saved.", canContinue: true,
    })
    expect(runStateView({ runState: { status: "interrupted", partialSaved: false }, canSend: false })).toEqual({
      kind: "interrupted", label: "This reply was interrupted before the agent finished.", savedNote: undefined, canContinue: false,
    })
  })
})
