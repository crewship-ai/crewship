import { fireEvent, render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"

vi.mock("@/components/ai-elements/message", () => ({ MessageResponse: ({ children }: { children: string }) => <div data-testid="md">{children}</div> }))
vi.mock("@/hooks/use-smooth-text", () => ({ useSmoothText: (text: string) => text }))
vi.mock("../../artifact-context/sheet/sheet-run-audit", () => ({ useSheetRunAudit: () => [] }))
vi.mock("../../artifact/inline-run-images", () => ({ InlineRunImages: () => null }))
vi.mock("../../messages/message-sheets", () => ({ MessageSheets: () => null }))
vi.mock("../thread/v5-turn-actions", () => ({ V5TurnActions: ({ onAnswerAgain, meta }: { onAnswerAgain?: () => void; meta?: string | null }) => <div data-testid="actions">{onAnswerAgain && <button type="button" onClick={onAnswerAgain}>Answer again</button>}{meta}</div> }))

import { V5Turn } from "../thread/v5-turn"
import { composeMessageWithAttachments } from "@/lib/attachment-message"

const at = new Date("2026-12-02T10:00:00Z")
const part = (p: Partial<TurnPart> & Pick<TurnPart, "id" | "type">): TurnPart => ({ content: "", timestamp: at, ...p })
const base = { isLast: true, agentId: "a1", agentName: "Ledger", chatId: "c1", workspaceId: "w1", executionProfile: "trusted" as const, onCopy: async () => true }
const t = (extra: Partial<ChatTurn>): ChatTurn => ({ id: "t1", role: "assistant", parts: [], timestamp: at, ...extra } as ChatTurn)

describe("V5Turn", () => {
  it("draws the person's message as a right bubble with its attachment card", () => {
    const content = composeMessageWithAttachments("Check this", [{ name: "Loan book.xlsx", status: "ready", path: "attachments/Loan book.xlsx" }])
    const onOpen = vi.fn()
    render(<V5Turn {...base} turn={t({ role: "user", parts: [part({ id: "u", type: "text", content })] })} onOpenAttachment={onOpen} />)
    expect(screen.getByTestId("v5-user-bubble")).toHaveTextContent(/^Check this$/)
    expect(screen.getByTestId("v5-user-bubble").className).toContain("rounded-[var(--bubble-radius)]")
    fireEvent.click(screen.getByRole("button", { name: "Open Loan book.xlsx" }))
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

  it("puts Send again under a not-run note", () => {
    const run = vi.fn()
    render(<V5Turn {...base} sendAgain={{ run }} turn={t({ role: "system", parts: [part({ id: "s", type: "status", content: "Not run: the agent was busy." })] })} />)
    fireEvent.click(screen.getByRole("button", { name: "Send again" }))
    expect(run).toHaveBeenCalledOnce()
  })
})
