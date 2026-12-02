import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, fireEvent, render, screen } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import type { ChatTurn } from "@/hooks/use-chat"

const state = vi.hoisted(() => ({ reduced: false, submit: vi.fn(), reset: vi.fn(), byTurn: {} as Record<string, Record<string, boolean>> }))
vi.mock("motion/react", async (orig) => ({ ...(await orig<typeof import("motion/react")>()), useReducedMotionConfig: () => state.reduced }))
vi.mock("@/hooks/use-auth", () => ({ useSession: () => ({ data: { user: { id: "u1" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useCurrentWorkspaceId: () => "w1" }))
vi.mock("@/stores/feedback-store", () => {
  const store = { setUser: vi.fn(), userId: "u1", get byTurn() { return state.byTurn }, submit: state.submit, reset: state.reset }
  return { feedbackTurnKey: (id: string, ws?: string) => `${ws}:${id}`, useFeedbackStore: (sel: (s: typeof store) => unknown) => sel(store) }
})

import { V5Sail } from "../thread/v5-sail"
import { V5Working } from "../thread/v5-working"
import { V5Activity } from "../thread/v5-activity"
import { ANSWER_AGAIN_TOOLTIP, V5TurnActions } from "../thread/v5-turn-actions"
import { RESTRICTED_ATTACHMENT_NOTE, V5Attachments, attachmentType, formatBytes } from "../thread/v5-attachments"
import { V5JumpToLatest } from "../thread/v5-jump-to-latest"
import { V5RunAnnouncer } from "../thread/v5-run-announcer"
import { V5AgentCard } from "../thread/v5-agent-card"
import { V5ThreadHeader } from "../thread/v5-thread-header"
import { needsPendingMark } from "../thread/v5-thread"
import { liveMeta, reportedTokens } from "../thread/v5-turn-model"

const at = new Date("2026-12-02T10:00:00Z")
const turn = (extra: Partial<ChatTurn> = {}): ChatTurn => ({ id: "t1", role: "assistant", parts: [], timestamp: at, ...extra } as ChatTurn)
const agent = { id: "a1", name: "Ledger", slug: "ledger", status: "IDLE", role_title: "Analyst", llm_model: null, crew: { name: "Finance", slug: "finance", color: null } } as const

beforeEach(() => { state.reduced = false; state.byTurn = {}; vi.clearAllMocks() })

describe("V4 working mark", () => {
  it("animates the sails while running and holds them still under reduced motion", () => {
    const { rerender } = render(<V5Sail running />)
    expect(screen.getByTestId("v5-sail")).toHaveAttribute("data-running", "true")
    state.reduced = true
    rerender(<V5Sail running key="r" />)
    expect(screen.getByTestId("v5-sail")).toHaveAttribute("data-running", "false")
    expect(screen.getByTestId("v5-sail").querySelectorAll("path")).toHaveLength(3)
  })

  it("shows one muted status line, elapsed time and tokens; never a live region", () => {
    vi.useFakeTimers({ now: at.getTime() + 8_000 })
    state.reduced = true
    render(<V5Working label="Reading Loan book.xlsx…" startedAt={at} tokens={308} />)
    expect(screen.getByText("Reading Loan book.xlsx…")).toBeInTheDocument()
    expect(screen.getByText("8 s · 308 tokens")).toBeInTheDocument()
    expect(screen.getByTestId("v5-working").closest("[aria-live]")).toBeNull()
    vi.useRealTimers()
  })

  it("ticks every second while the run works", () => {
    vi.useFakeTimers({ now: at.getTime() })
    state.reduced = true
    render(<V5Working label="Working on it…" startedAt={at} />)
    expect(screen.getByText("1 s")).toBeInTheDocument()
    act(() => { vi.advanceTimersByTime(8_000) })
    expect(screen.getByText("8 s")).toBeInTheDocument()
    act(() => { vi.advanceTimersByTime(65_000) })
    expect(screen.getByText("1 min 13 s")).toBeInTheDocument()
    vi.useRealTimers()
  })

  it("counts from this browser's moment when the server's start time is ahead of its clock", () => {
    vi.useFakeTimers({ now: at.getTime() })
    state.reduced = true
    // The server stamped the message 7 s in this browser's future (clock skew); it used to read "1 s" throughout.
    const { rerender } = render(<V5Working label="Working on it…" startedAt={new Date(at.getTime() + 7_000)} />)
    act(() => { vi.advanceTimersByTime(9_000) })
    expect(screen.getByText("9 s")).toBeInTheDocument()
    // The saved message's time replacing the local one does not restart the count.
    rerender(<V5Working label="Working on it…" startedAt={new Date(at.getTime() + 8_000)} />)
    act(() => { vi.advanceTimersByTime(1_000) })
    expect(screen.getByText("10 s")).toBeInTheDocument()
    vi.useRealTimers()
  })

  it("says Stopping… once Stop is pressed", () => {
    render(<V5Working label="Working on it…" stopping />)
    expect(screen.getByTestId("v5-stopping")).toHaveTextContent("Stopping…")
  })
})

describe("V5 activity", () => {
  it("folds steps into one row with a count and opens into rows with chevrons", () => {
    render(<V5Activity rows={[
      { id: "1", kind: "thinking", label: "Thought for 3 seconds", state: "succeeded", detail: "Plan the read" },
      { id: "2", kind: "tool", label: "Read Loan book.xlsx", state: "succeeded" },
      { id: "3", kind: "tool", label: "Ran analysis", state: "succeeded", detail: "ok" },
    ]} />)
    const fold = screen.getByRole("button", { name: /Ran analysis · 3 steps/ })
    expect(fold).toHaveAttribute("aria-expanded", "false")
    fireEvent.click(fold)
    expect(screen.getByRole("list", { name: "Steps" })).toBeInTheDocument()
    const thought = screen.getByRole("button", { name: /Thought for 3 seconds/ })
    fireEvent.click(thought)
    expect(screen.getByText("Plan the read")).toBeInTheDocument()
  })

  it("renders nothing without steps", () => {
    const { container } = render(<V5Activity rows={[]} />)
    expect(container).toBeEmptyDOMElement()
  })
})

describe("V7 actions and V6 line", () => {
  it("copies, votes through the feedback store and offers Answer again with the fixed tooltip", async () => {
    const onCopy = vi.fn(async () => true)
    const onAnswerAgain = vi.fn()
    render(<V5TurnActions turn={turn()} text="Hello" onCopy={onCopy} onAnswerAgain={onAnswerAgain} meta="Sonnet 4.5 · 12 s" chatId="c1" />)
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Copy" })) })
    expect(onCopy).toHaveBeenCalledWith("Hello")
    expect(screen.getByRole("button", { name: "Copied" })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Good response" }))
    expect(state.submit).toHaveBeenCalledWith("t1", "helpful", expect.objectContaining({ workspaceId: "w1", chatId: "c1" }))
    fireEvent.click(screen.getByRole("button", { name: "Answer again" }))
    expect(onAnswerAgain).toHaveBeenCalledOnce()
    expect(screen.getByTestId("v5-turn-meta")).toHaveTextContent("Sonnet 4.5 · 12 s")
    expect(ANSWER_AGAIN_TOOLTIP).toBe("Runs your last message again. Files or actions from the previous answer stay as they are.")
  })

  it("has no Answer again on an earlier turn", () => {
    render(<V5TurnActions turn={turn()} text="Hello" onCopy={async () => true} />)
    expect(screen.queryByRole("button", { name: "Answer again" })).toBeNull()
  })

  it("undoes a vote already given", () => {
    state.byTurn = { "w1:t1": { not_helpful: true } }
    render(<V5TurnActions turn={turn()} text="" onCopy={async () => true} />)
    const bad = screen.getByRole("button", { name: "Bad response" })
    expect(bad).toHaveAttribute("aria-pressed", "true")
    fireEvent.click(bad)
    expect(state.reset).toHaveBeenCalledWith("t1", "not_helpful", { workspaceId: "w1" })
  })
})

describe("V15 attachments", () => {
  const files = [{ path: "attachments/Loan book.xlsx", name: "Loan book.xlsx", size: 48_000 }, { path: "attachments/p.png", name: "p.png", previewUrl: "blob:x" }]
  it("shows name, type and size; a trusted click opens the file", () => {
    const onOpen = vi.fn()
    render(<V5Attachments files={files} executionProfile="trusted" onOpenAttachment={onOpen} />)
    expect(screen.getByText("XLSX · 48 KB")).toBeInTheDocument()
    expect(screen.getByRole("img", { name: "p.png" })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Open Loan book.xlsx" }))
    expect(onOpen).toHaveBeenCalledWith("attachments/Loan book.xlsx")
  })

  it("a restricted chat explains why a file does not open", () => {
    render(<V5Attachments files={files} executionProfile="restricted" />)
    fireEvent.click(screen.getByRole("button", { name: /Loan book.xlsx · can’t open here/ }))
    expect(screen.getByText(RESTRICTED_ATTACHMENT_NOTE)).toBeInTheDocument()
  })

  it("formats type and size", () => {
    expect(attachmentType("a.tar.gz")).toBe("GZ")
    expect(attachmentType("README")).toBe("File")
    expect(formatBytes(2_400_000)).toBe("2.4 MB")
  })
})

describe("V12 and announcements", () => {
  it("jump to latest names how many messages arrived", () => {
    const onJump = vi.fn()
    render(<V5JumpToLatest newCount={2} onJump={onJump} />)
    fireEvent.click(screen.getByRole("button", { name: "Jump to latest · 2 new messages" }))
    expect(onJump).toHaveBeenCalledOnce()
  })

  it("announces start and finish once, politely", () => {
    const { rerender } = render(<V5RunAnnouncer streaming={false} agentName="Ledger" />)
    const region = screen.getByTestId("v5-run-announcer")
    expect(region).toHaveAttribute("aria-live", "polite")
    rerender(<V5RunAnnouncer streaming agentName="Ledger" />)
    expect(region).toHaveTextContent("Ledger is working.")
    rerender(<V5RunAnnouncer streaming={false} agentName="Ledger" />)
    expect(region).toHaveTextContent("Ledger finished the reply.")
  })

  it("counts tokens from usage a part or a runtime message reports, none when unknown", () => {
    expect(reportedTokens({ parts: [{ type: "text", content: "", metadata: { message: { usage: { input_tokens: 200, output_tokens: 108 } } } }] as never })).toBe(308)
    expect(reportedTokens({ parts: [{ type: "text", content: "", metadata: { usage: { total_tokens: 41 } } }] as never })).toBe(41)
    expect(reportedTokens({ parts: [{ type: "text", content: "" }] as never })).toBeUndefined()
    expect(liveMeta(8_000, 308)).toBe(`${liveMeta(8_000)} · 308 tokens`)
    expect(liveMeta(8_000)).not.toMatch(/tokens/)
  })

  it("draws a pending mark only until the reply has its own row", () => {
    expect(needsPendingMark([turn({ role: "user" })], true)).toBe(true)
    expect(needsPendingMark([turn({ isStreaming: true })], true)).toBe(false)
    expect(needsPendingMark([turn({ role: "user" })], false)).toBe(false)
  })
})

describe("V2 header and V3 agent card", () => {
  it("shows the agent, crew, session and lock, and opens the card from the name", () => {
    // The card reads its details when it opens (v5-agent-card-live.test); no id here, so it reads nothing.
    render(<QueryClientProvider client={new QueryClient()}><V5ThreadHeader agent={{ ...agent, id: "", llm_model: "claude-sonnet-4-5", _count: { skills: 2 } } as never} sessionTitle="Q3 review" isPrivate onNewSession={() => {}} /></QueryClientProvider>)
    expect(screen.getByTestId("v5-session-title")).toHaveTextContent("Q3 review")
    expect(screen.getByText("Private session")).toBeInTheDocument()
    // Copy link is an icon button (01): its name lives in aria-label and the tooltip, no visible text.
    expect(screen.getByRole("button", { name: "Copy link" })).toHaveAttribute("title", "Copy link")
    expect(screen.getByRole("button", { name: "Copy link" })).not.toHaveTextContent("Copy link")
    expect(screen.getByRole("button", { name: "More" })).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /side panel/ })).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "About Ledger" }))
    expect(screen.getByTestId("v5-agent-card")).toBeInTheDocument()
  })

  it("says Working under the name while the agent answers, otherwise the crew", () => {
    const { rerender } = render(<V5ThreadHeader agent={{ ...agent, crew: { name: "Research crew", slug: "research" } } as never} sessionTitle="Q3 review" />)
    expect(screen.getByTestId("v5-header-status")).toHaveTextContent("Research crew")
    rerender(<V5ThreadHeader agent={{ ...agent, crew: { name: "Research crew", slug: "research" } } as never} sessionTitle="Q3 review" running />)
    expect(screen.getByTestId("v5-header-status")).toHaveTextContent("Working")
  })

  it("the session title is a button that renames when renaming is offered", () => {
    const onRename = vi.fn()
    render(<V5ThreadHeader agent={agent as never} sessionTitle="Q3 review" onRename={onRename} />)
    fireEvent.click(screen.getByTestId("v5-session-title"))
    expect(onRename).toHaveBeenCalledOnce()
  })

  it("the card leaves out what the roster does not carry", () => {
    render(<V5AgentCard agent={agent as never} />)
    expect(screen.queryByText("Model")).toBeNull()
    expect(screen.queryByText("Tools")).toBeNull()
    expect(screen.queryByText("Memory")).toBeNull()
    expect(screen.getByRole("link", { name: "Open in Crews" })).toHaveAttribute("href", "/crews?agent=ledger")
  })

  it("the card shows model, runtime, tools and memory when known", () => {
    const onNew = vi.fn()
    render(<V5AgentCard agent={{ ...agent, llm_model: "claude-sonnet-4-5", cli_adapter: "CLAUDE_CODE", cli_version: "2.1", tools: ["Read", "Bash"], memory_count: 4 } as never} onNewSession={onNew} />)
    expect(screen.getByText("Model")).toBeInTheDocument()
    expect(screen.getByText(/2\.1/)).toBeInTheDocument()
    expect(screen.getByText("Bash")).toBeInTheDocument()
    expect(screen.getByText("4 things Ledger remembers")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "New session" }))
    expect(onNew).toHaveBeenCalledOnce()
  })
})
