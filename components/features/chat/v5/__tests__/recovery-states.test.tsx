import { describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { HistoryLoadError, historyLoadErrorDetails } from "../states/history-load-error"
import { ConversationUnavailable } from "../states/conversation-unavailable"
import { runStateView } from "@/hooks/use-run-state"
import { parseChatRunState } from "@/lib/chat-run-state"
import { V5StopNotice } from "../states/v5-run-states"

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
  it("never says working or stopped about a run nobody can speak for", () => {
    const view = (raw: object, isStreaming = false) => runStateView({ runState: parseChatRunState(raw), isStreaming })
    expect(view({ status: "running", held_reason: "needs_reconciliation" })).toMatchObject({ kind: "held" })
    expect(view({ status: "running", held_reason: "needs_reconciliation", stop_state: "refused" })).toMatchObject({ kind: "held", stopState: "refused" })
    expect(view({ status: "running", stop_state: "unconfirmed" }, true)).toMatchObject({ kind: "held", stopState: "unconfirmed" })
    expect(view({ status: "stopped", stop_state: "command_may_finish" })).toEqual({ kind: "stopped", label: "Stopped", stopState: "command_may_finish" })
    expect(view({ status: "running", stop_state: "something new" })).toMatchObject({ kind: "working" })
  })
  it("says that an agent outlived a restart only when the server found it", () => {
    const view = (raw: object, isStreaming = false) => runStateView({ runState: parseChatRunState(raw), isStreaming })
    expect(view({ status: "running", survived_restart: "reply_lost" })).toEqual({ kind: "held", label: "The agent or its command is still working", survivedRestart: "reply_lost" })
    expect(view({ status: "running", held_reason: "needs_reconciliation", survived_restart: "reply_unknown" })).toMatchObject({ kind: "held", survivedRestart: "reply_unknown" })
    expect(view({ status: "running", survived_restart: "reply_lost" }, true)).toMatchObject({ kind: "working" })
    expect(view({ status: "running", held_reason: "needs_reconciliation", survived_restart: "something new" })).toEqual({ kind: "held", label: "The agent may still be working" })
    const { rerender } = render(<V5StopNotice survivedRestart="reply_lost" />)
    expect(screen.getByText("Crewship restarted. The agent, or a command it started, is still working.")).toBeInTheDocument()
    expect(screen.getByText(/The reply will be lost/)).toBeInTheDocument()
    rerender(<V5StopNotice survivedRestart="reply_unknown" />)
    expect(screen.getByText("Crewship restarted. The agent is still working.")).toBeInTheDocument()
    expect(screen.getByText(/may be incomplete or lost/)).toBeInTheDocument()
    rerender(<V5StopNotice survivedRestart="reply_lost" stopState="refused" />)
    expect(screen.getByText("The stop did not reach the agent.")).toBeInTheDocument()
  })
  it.each([
    ["refused", "The stop did not reach the agent.", /may still be running\. Press Stop to try again\..*cancelled separately/],
    ["not_allowed", "You can’t stop this run.", /Only the person who sent the message, or a workspace owner or admin/],
    ["unsupported", "Stopping this agent is not verified on this server.", /may still be running/],
    ["unconfirmed", "The stop could not be confirmed.", /may still be running/],
    ["command_may_finish", "The agent has stopped.", /may still finish, with its effects/],
    [undefined, "Crewship lost track of this run.", /may still be running/],
  ] as const)("explains the stop state %s", (state, title, body) => {
    render(<V5StopNotice stopState={state} />)
    expect(screen.getByText(title)).toBeInTheDocument()
    expect(screen.getByText(body)).toBeInTheDocument()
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
