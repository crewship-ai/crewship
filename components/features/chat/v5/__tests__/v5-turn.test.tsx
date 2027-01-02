import { act, fireEvent, render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"

vi.mock("@/components/ai-elements/message", () => ({ MessageResponse: ({ children }: { children: string }) => <div data-testid="md">{children}</div> }))
vi.mock("@/hooks/use-smooth-text", () => ({ useSmoothText: (text: string) => text }))
vi.mock("../../artifact-context/sheet/sheet-run-audit", () => ({ useSheetRunAudit: () => [] }))
vi.mock("../../artifact/inline-run-images", () => ({ InlineRunImages: () => null }))
vi.mock("../thread/v5-run-files", () => ({ V5RunFiles: ({ runId, fallback }: { runId: string; fallback?: React.ReactNode }) => <div data-testid="run-files" data-run={runId}>{fallback}</div> }))
vi.mock("../../messages/message-sheets", () => ({ MessageSheets: () => null }))
vi.mock("@/hooks/use-chat-decision-answer", () => ({ useChatDecisionAnswer: () => ({ answer: vi.fn(), recovery: null, reviewConflict: vi.fn(), message: "" }) }))
vi.mock("../thread/v5-turn-actions", () => ({ V5TurnActions: ({ onAnswerAgain, meta }: { onAnswerAgain?: () => void; meta?: string | null }) => <div data-testid="actions">{onAnswerAgain && <button type="button" onClick={onAnswerAgain}>Answer again</button>}{meta}</div> }))

import { useCraftAgentActivity } from "@/lib/craft-agent-activity"
vi.mock("../../run-preflight", () => ({ useChatRunPreflight: () => ({}) }))
vi.mock("../composer/v5-composer", () => ({ V5Composer: () => null }))
vi.mock("../thread/v5-thread-header", () => ({ V5ThreadHeader: () => null }))
vi.mock("../thread/v5-routine-origin", () => ({ V5RoutineOrigin: () => null }))
import { V5ChatPanelSurface, type V5ChatPanelSurfaceProps } from "../v5-chat-panel-surface"
import { useAppPublishing } from "../../artifact-context/projects/app-activity"
import { V5Turn } from "../thread/v5-turn"
import { messagesToTurns } from "@/hooks/use-chat"
import { composeMessageWithAttachments } from "@/lib/attachment-message"
import { askRef, cardCtx } from "./card-fixtures"

const at = new Date("2026-12-02T10:00:00Z")
const part = (p: Partial<TurnPart> & Pick<TurnPart, "id" | "type">): TurnPart => ({ content: "", timestamp: at, ...p })
const base = { isLast: true, agentId: "a1", agentName: "Ledger", chatId: "c1", workspaceId: "w1", executionProfile: "trusted" as const, onCopy: async () => true }
const t = (extra: Partial<ChatTurn>): ChatTurn => ({ id: "t1", role: "assistant", parts: [], timestamp: at, ...extra } as ChatTurn)

it("hides Word and App activity while disconnected even if the run keeps streaming", () => {
  const turn = t({ isStreaming: true, parts: [
    part({ id: "c", type: "tool_call", content: "craft_call", metadata: { tool_name: "craft_call", input: { doc: "doc", tool: "insert_table" } } }),
    part({ id: "p", type: "tool_call", content: "artifact_publish", metadata: { input: { slug: "weekly", base_version: 2 } } }),
  ] })
  const props: V5ChatPanelSurfaceProps = {
    ...base, agentSlug: "ledger", agentMeta: null, sessionId: "c1", sessionKind: "direct", currentUserId: "u",
    canChat: true, isPrivate: true, turns: [turn], turnKeys: ["t1"], isStreaming: true, runStarted: false, stopping: false,
    historyLoading: false, historyDenied: false, virtual: false, pinNonce: 0, lastUserTurnId: null,
    connectionStatus: "connected", runView: { kind: "working", label: "" }, onFileClick: vi.fn(),
    renderEntityCards: () => null, resolveAuthorName: () => null, suggestions: [], onPickSuggestion: vi.fn(),
    suggestionsDisabled: false, onCommands: vi.fn(), onExport: vi.fn(), credentialWillAnswerAfter: false,
    verifiedChatReadScope: true, unavailable: null, sharedRestrictedChat: false, threadFooter: null,
    aboveComposer: null, composer: null, overlays: null,
  }
  function Activity() {
    const word = useCraftAgentActivity("doc", "wordcraft", "w1")
    const app = useAppPublishing("w1", "weekly", 2, [], new Map())
    return <span data-testid="activity">{word}{app}</span>
  }
  const show = (status: string) => <><Activity /><V5ChatPanelSurface {...props} connectionStatus={status} /></>
  const view = render(show("connected"))
  const activity = screen.getByTestId("activity")
  expect(activity).toHaveTextContent("Ledger is adding a table")
  expect(activity).toHaveTextContent("saving the app")
  view.rerender(show("disconnected"))
  expect(activity).toBeEmptyDOMElement()
  view.rerender(show("connected"))
  expect(activity).toHaveTextContent("Ledger is adding a table")
  expect(activity).toHaveTextContent("saving the app")
})

it.each([["one’s own private chat, also begun before", true, true, true], ["a shared chat", false, true, false], ["a private chat one may only read", true, false, false]])("explains who can open it above the message box in %s", (_, isPrivate, canChat, says) => {
  localStorage.clear()
  const props: V5ChatPanelSurfaceProps = {
    ...base, agentSlug: "ledger", agentMeta: null, sessionId: "c1", sessionKind: "direct", currentUserId: "u-explained",
    canChat, isPrivate, turns: [t({})], turnKeys: ["t1"], isStreaming: false, runStarted: false, stopping: false,
    historyLoading: false, historyDenied: false, virtual: false, pinNonce: 0, lastUserTurnId: null,
    connectionStatus: "connected", runView: { kind: "working", label: "" }, onFileClick: vi.fn(),
    renderEntityCards: () => null, resolveAuthorName: () => null, suggestions: [], onPickSuggestion: vi.fn(),
    suggestionsDisabled: false, onCommands: vi.fn(), onExport: vi.fn(), credentialWillAnswerAfter: false,
    verifiedChatReadScope: true, unavailable: null, sharedRestrictedChat: false, threadFooter: null,
    aboveComposer: null, composer: null, overlays: null,
  }
  render(<V5ChatPanelSurface {...props} />)
  expect(Boolean(screen.queryByRole("region", { name: "Who can see this chat" }))).toBe(says)
})

describe("V5Turn", () => {
  it("says the answer is ready when only a background command keeps the run going", () => {
    vi.useFakeTimers()
    try {
      const answer = part({ id: "x", type: "text", content: "Started it." })
      const result = part({ id: "r", type: "result", metadata: { is_error: false } })
      const ready = "The answer is ready. A command is still running in the background."
      const { rerender } = render(<V5Turn {...base} turn={t({ isStreaming: true, parts: [answer, result] })} />)
      // A run normally ends right after its result: nothing flashes by.
      expect(screen.queryByText(ready)).toBeNull()
      act(() => { vi.advanceTimersByTime(3000) })
      expect(screen.getByText(ready)).toBeInTheDocument()
      // The agent went on working.
      rerender(<V5Turn {...base} turn={t({ isStreaming: true, parts: [answer, result, part({ id: "c", type: "tool_call", content: "Read" })] })} />)
      expect(screen.queryByText(ready)).toBeNull()
      rerender(<V5Turn {...base} turn={t({ isStreaming: false, parts: [answer, result] })} />)
      expect(screen.queryByText(ready)).toBeNull()
    } finally { vi.useRealTimers() }
  })

  it("does not call an answer ready without a result or after an error", () => {
    vi.useFakeTimers()
    try {
      const answer = part({ id: "x", type: "text", content: "Half" })
      const { rerender } = render(<V5Turn {...base} turn={t({ isStreaming: true, parts: [answer] })} />)
      act(() => { vi.advanceTimersByTime(5000) })
      expect(screen.queryByText(/The answer is ready/)).toBeNull()
      rerender(<V5Turn {...base} turn={t({ isStreaming: true, parts: [answer, part({ id: "r", type: "result", metadata: { is_error: true } })] })} />)
      act(() => { vi.advanceTimersByTime(5000) })
      expect(screen.queryByText(/The answer is ready/)).toBeNull()
    } finally { vi.useRealTimers() }
  })

  it.each(["interrupted", "stopped", "stopping"] as const)("clears the current step on %s even with stale streaming data", state => {
    const turn = t({ isStreaming: true, parts: [part({ id: "c", type: "tool_call", content: "craft_call",
      metadata: { tool_name: "craft_call", input: { doc: "doc", tool: "insert_table" } } })] })
    function Activity() { return <span data-testid="step">{useCraftAgentActivity("doc", "wordcraft", "w1")}</span> }
    const show = (end: boolean) => <><Activity /><V5Turn {...base} turn={turn} stopping={end && state === "stopping"}
      runView={end && state === "interrupted" ? { kind: state, label: "", canContinue: false } : end && state === "stopped" ? { kind: state, label: "" } : { kind: "working", label: "" }} /></>
    const view = render(show(false))
    expect(screen.getByTestId("step")).toHaveTextContent("Ledger is adding a table")
    view.rerender(show(true))
    expect(screen.getByTestId("step")).toBeEmptyDOMElement()
  })

  it("shows Crewship's network continuation as a notice, and the same words typed by a person as their bubble", () => {
    const words = "The requested network access is active. Continue the work that was waiting for it."
    const { unmount } = render(<V5Turn {...base} turn={t({ id: "msg_network_cq_1", role: "user", parts: [part({ id: "u", type: "text", content: words })] })} />)
    expect(screen.getByTestId("network-continuation").textContent).toMatch(/approved site is available\. Ledger continues/)
    expect(screen.queryByTestId("v5-user-bubble")).toBeNull()
    unmount()
    render(<V5Turn {...base} turn={t({ id: "msg_1765062000000000000_0123456789abcdef", role: "user", parts: [part({ id: "u", type: "text", content: words })] })} />)
    expect(screen.queryByTestId("network-continuation")).toBeNull()
    expect(screen.getByTestId("v5-user-bubble").textContent).toContain(words)
  })

  it("draws the person's message as a right bubble with its attachment card", () => {
    const content = composeMessageWithAttachments("Check this", [{ name: "Loan book.xlsx", status: "ready", path: "attachments/Loan book.xlsx" }])
    const onOpen = vi.fn()
    render(<V5Turn {...base} turn={t({ role: "user", parts: [part({ id: "u", type: "text", content })] })} onOpenAttachment={onOpen} />)
    expect(screen.getByTestId("v5-user-bubble")).toHaveTextContent(/^Check this$/)
    expect(screen.getByTestId("v5-user-bubble").className).toContain("rounded-[var(--bubble-radius)]")
    fireEvent.click(screen.getByRole("button", { name: /^Open Loan book\.xlsx · XLSX/ }))
    expect(onOpen).toHaveBeenCalledWith("attachments/Loan book.xlsx")
  })

  it("flows the answer on the page with its actions and the end-of-turn line", () => {
    const onAnswerAgain = vi.fn()
    render(<V5Turn {...base} onAnswerAgain={onAnswerAgain} turn={t({ parts: [
      part({ id: "x", type: "text", content: "Here is the summary." }),
      part({ id: "r", type: "result", metadata: { duration_ms: 4000 } }),
    ] })} />)
    expect(screen.getByTestId("md")).toHaveTextContent("Here is the summary.")
    expect(screen.getByTestId("md").closest("[class*=bubble-user]")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Answer again" }))
    expect(onAnswerAgain).toHaveBeenCalledOnce()
    expect(screen.getByTestId("actions")).toHaveTextContent("4 s")
  })

  it("keeps memory outcomes on their own steps after reload, without exposing tool output or failing the reply", () => {
    const [turn] = messagesToTurns([{ id: "saved", role: "assistant", content: "Updated.", timestamp: at, parts: [
      { type: "tool_call", tool_name: "mcp__crewship-memory__memory_write", tool_id: "a", content: "" },
      { type: "tool_call", tool_name: "crewship-memory.memory.append_daily", tool_id: "b", content: "",
        metadata: { transport: "mcp", mcp_server: "crewship-memory", mcp_tool: "memory.append_daily" } },
      { type: "tool_result", tool_id: "b", metadata: { transport: "mcp", tool_use_id: "b" }, content: JSON.stringify({
        isError: true, structured_content: null, content: [{ type: "text", text: '{"code":"memory_mutation_unknown","reason":"private error"}' }],
      }) },
      { type: "tool_result", tool_id: "a", metadata: { is_error: true }, content: '{"rejected":true,"kind":"cap","detail":{"current_entries":"private entries"}}' },
      { type: "tool_call", tool_name: "crewship-memory.memory.append_daily", tool_id: "retry", content: "" },
      { type: "tool_result", tool_id: "retry", content: "private output" },
      { type: "text", content: "Updated." },
    ] }])
    render(<V5Turn {...base} turn={turn} />)
    expect(screen.getByTestId("md")).toHaveTextContent("Updated.")
    expect(screen.getByTestId("v5-activity")).not.toHaveTextContent("This write")
    fireEvent.click(screen.getByRole("button", { name: /Show steps/ }))
    const steps = screen.getAllByRole("listitem")
    expect(steps[0]).toHaveTextContent("This write exceeded the memory limit")
    expect(steps[1]).toHaveTextContent("This write is unconfirmed")
    expect(steps[1]).not.toHaveTextContent(/failed|rejected/)
    expect(steps[2]).not.toHaveTextContent("This write")
    expect(screen.getByTestId("v5-activity")).not.toHaveTextContent("private")
    expect(screen.getByTestId("v5-activity").querySelectorAll("[aria-controls]")).toHaveLength(1)
  })

  it("shows the working mark on the live turn instead of actions", () => {
    render(<V5Turn {...base} turn={t({ isStreaming: true, parts: [part({ id: "x", type: "text", content: "Partial", isStreaming: true })] })} />)
    expect(screen.getByTestId("v5-working")).toBeInTheDocument()
    expect(screen.queryByTestId("actions")).toBeNull()
  })

  it("labels a stopped reply (metadata.interrupted) and keeps its actions", () => {
    render(<V5Turn {...base} turn={t({ metadata: { interrupted: true }, parts: [part({ id: "x", type: "text", content: "Half" })] })} />)
    expect(screen.getByTestId("v5-stopped")).toBeInTheDocument()
    expect(screen.getByTestId("actions")).toBeInTheDocument()
  })

  it("offers Continue on a reply cut off by a restart", () => {
    const onContinue = vi.fn()
    render(<V5Turn {...base} onContinue={onContinue} turn={t({ turnState: "interrupted", parts: [part({ id: "x", type: "text", content: "Half" })] })} />)
    expect(screen.getByText("This reply was interrupted before Ledger finished.")).toBeInTheDocument()
    expect(screen.queryByText("Everything above is saved.")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Continue" }))
    expect(onContinue).toHaveBeenCalledOnce()
  })

  it("offers a file the agent created through onFileClick", () => {
    const onFileClick = vi.fn()
    render(<V5Turn {...base} onFileClick={onFileClick} turn={t({ parts: [part({ id: "x", type: "text", content: "File created: `reports/q3.pdf`" })] })} />)
    fireEvent.click(screen.getByRole("button", { name: /File created: reports\/q3\.pdf/ }))
    expect(onFileClick).toHaveBeenCalledWith("reports/q3.pdf")
  })

  it("lists the files of a finished reply in a trusted chat only", () => {
    const turn = t({ runId: "run1", parts: [part({ id: "x", type: "text", content: "Done." })] })
    const { rerender } = render(<V5Turn {...base} turn={turn} />)
    expect(screen.getByTestId("run-files")).toHaveAttribute("data-run", "run1")
    rerender(<V5Turn {...base} turn={{ ...turn, isStreaming: true }} />)
    expect(screen.queryByTestId("run-files")).toBeNull()
    rerender(<V5Turn {...base} executionProfile="restricted" turn={turn} />)
    expect(screen.queryByTestId("run-files")).toBeNull()
  })

  it("follows the server's run state on the last turn: interrupted, saved, Continue only when the person may send", () => {
    const onContinue = vi.fn()
    const turn = t({ parts: [part({ id: "x", type: "text", content: "Half" })] })
    const { rerender } = render(<V5Turn {...base} onContinue={onContinue} runView={{ kind: "interrupted", label: "", savedNote: "Everything above is saved.", canContinue: true }} turn={turn} />)
    expect(screen.getByText("Everything above is saved.")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Continue" }))
    expect(onContinue).toHaveBeenCalledOnce()
    rerender(<V5Turn {...base} onContinue={onContinue} runView={{ kind: "interrupted", label: "", canContinue: false }} turn={turn} />)
    expect(screen.queryByRole("button", { name: "Continue" })).toBeNull()
    expect(screen.queryByText("Everything above is saved.")).toBeNull()
    rerender(<V5Turn {...base} runView={{ kind: "stopped", label: "Stopped" }} turn={turn} />)
    expect(screen.getByTestId("v5-stopped")).toBeInTheDocument()
    rerender(<V5Turn {...base} isLast={false} runView={{ kind: "stopped", label: "Stopped" }} turn={turn} />)
    expect(screen.queryByTestId("v5-stopped")).toBeNull()
  })

  it("puts Send again under a not-run note", () => {
    const run = vi.fn()
    render(<V5Turn {...base} sendAgain={{ run }} turn={t({ role: "system", parts: [part({ id: "s", type: "status", content: "Not run: the agent was busy." })] })} />)
    fireEvent.click(screen.getByRole("button", { name: "Send again" }))
    expect(run).toHaveBeenCalledOnce()
  })

  describe("v5 cards", () => {
    const todo = (id: string, steps: string[]) => part({ id, type: "tool_call", content: "TodoWrite", metadata: { tool_name: "TodoWrite", tool_call_id: id, input: { todos: steps.map((content) => ({ content, status: "pending" })) } } })

    it("draws the newest plan as a card and keeps it out of the activity row", () => {
      render(<V5Turn {...base} cards={cardCtx()} turn={t({ runId: "run-1", parts: [todo("p1", ["Old"]), todo("p2", ["Read the book", "Write the summary"]), part({ id: "x", type: "text", content: "Done." })] })} />)
      expect(screen.getAllByTestId("v5-plan-card")).toHaveLength(1)
      expect(screen.getByTestId("v5-plan-card")).toHaveTextContent("Write the summary")
      expect(screen.queryByText("Old")).toBeNull()
    })

    it("mounts the exchange's question after the last turn only", () => {
      const ctx = cardCtx({ decisions: [askRef()] })
      const turn = t({ runId: "run-1", parts: [part({ id: "x", type: "text", content: "One question first." })] })
      const { rerender } = render(<V5Turn {...base} cards={ctx} turn={turn} />)
      expect(screen.queryByTestId("v5-question-card")).toBeNull()
      rerender(<V5Turn {...base} cards={ctx} turn={turn} exchangeEnd triggerMessageId="trigger-1" />)
      expect(screen.getByTestId("v5-question-card")).toBeInTheDocument()
    })

    it("renders nothing for ask_person and leaves other tools to the activity row", () => {
      render(<V5Turn {...base} cards={cardCtx()} turn={t({ parts: [part({ id: "a", type: "tool_call", content: "ask_person", metadata: { tool_name: "mcp__crewship-notify__ask_person" } }), part({ id: "x", type: "text", content: "Asked." })] })} />)
      expect(screen.queryByText(/ask_person/)).toBeNull()
      expect(screen.getByTestId("md")).toHaveTextContent("Asked.")
    })

    it("without a card context the turn renders as before", () => {
      render(<V5Turn {...base} turn={t({ parts: [todo("p2", ["Read the book"]), part({ id: "x", type: "text", content: "Done." })] })} />)
      expect(screen.queryByTestId("v5-plan-card")).toBeNull()
    })
  })
})

it("offers to take a message that was not confirmed back, and says nothing on an ordinary one", () => {
  const onTakeBack = vi.fn()
  const own = t({ id: "own", role: "user", parts: [part({ id: "p", type: "text", content: "hello" })], unconfirmed: true })
  const view = render(<V5Turn {...base} turn={own} onTakeBack={onTakeBack} />)
  expect(screen.getByRole("status")).toHaveTextContent("Not confirmed. Check the chat before you send it again.")
  fireEvent.click(screen.getByRole("button", { name: "Move to message box" }))
  expect(onTakeBack).toHaveBeenCalledWith("own")
  view.rerender(<V5Turn {...base} turn={{ ...own, unconfirmed: undefined }} onTakeBack={onTakeBack} />)
  expect(screen.queryByText(/Not confirmed/)).toBeNull()
})

it("keeps a historical not-run note without a live alert or CLI instructions", () => {
  const turn = t({ role: "system", id: "notrun-msg", parts: [part({ id: "p", type: "error", content: "Your message was saved but did not run. The agent is held by a run the server lost track of (work item demo, waiting for reconciliation). Check it with `crewship work get demo`." })] })
  render(<V5Turn {...base} turn={turn} />)
  expect(screen.getByText(/Message saved/)).toBeVisible()
  expect(screen.queryByRole("alert")).toBeNull()
  expect(screen.queryByText(/crewship work get/)).toBeNull()
})
