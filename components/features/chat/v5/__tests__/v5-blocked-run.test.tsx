import { fireEvent, render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"

vi.mock("@/components/ai-elements/message", () => ({ MessageResponse: ({ children }: { children: string }) => <div>{children}</div> }))
vi.mock("@/hooks/use-smooth-text", () => ({ useSmoothText: (text: string) => text }))
vi.mock("../../artifact-context/sheet/sheet-run-audit", () => ({ useSheetRunAudit: () => [] }))
vi.mock("../../artifact/inline-run-images", () => ({ InlineRunImages: () => null }))
vi.mock("../../messages/message-sheets", () => ({ MessageSheets: () => null }))
vi.mock("@/hooks/use-chat-decision-answer", () => ({ useChatDecisionAnswer: () => ({ answer: vi.fn(), submit: vi.fn(), recovery: null, reviewConflict: vi.fn(), message: "" }) }))

// The real actions row reads the feedback store and auth; this test needs what the turn passes to it.
vi.mock("../thread/v5-turn-actions", () => ({ V5TurnActions: ({ onAnswerAgain, failed }: { onAnswerAgain?: () => void; failed?: boolean }) =>
  <div data-testid="actions" data-failed={failed ? "true" : "false"}>{onAnswerAgain && <button type="button" onClick={onAnswerAgain}>Answer again</button>}</div> }))

import { V5Turn, isHeldRunNote } from "../thread/v5-turn"
import { V5TurnCards } from "../cards"
import { approvalRef, cardCtx } from "./card-fixtures"

const at = new Date("2026-12-02T10:00:00Z")
const part = (p: Partial<TurnPart> & Pick<TurnPart, "id" | "type">): TurnPart => ({ content: "", timestamp: at, ...p })
const base = { isLast: true, agentId: "a1", agentName: "Order review clerk", chatId: "c1", workspaceId: "w1", executionProfile: "trusted" as const, onCopy: async () => true }

describe("one cause, one message: a run that cannot start", () => {
  it("a pending approval waits for the credential instead of offering a second, half-actionable block", () => {
    const ref = approvalRef({ allowed_actions: ["view", "reject"] })
    const { rerender } = render(<V5TurnCards triggerMessageId="trigger-1" ctx={cardCtx({ decisions: [ref], runBlocked: "missing_credential", agentName: "Order review clerk" })} />)
    expect(screen.getByTestId("v5-approval-waits")).toHaveTextContent("This run also needs approval. You can allow it once a model credential is added and Order review clerk can run.")
    expect(screen.queryByRole("button", { name: "Deny" })).toBeNull()
    expect(screen.queryByRole("button", { name: "Allow once" })).toBeNull()

    // Once the run can start, the card is back with its actions.
    rerender(<V5TurnCards triggerMessageId="trigger-1" ctx={cardCtx({ decisions: [approvalRef()], runBlocked: null, agentName: "Order review clerk" })} />)
    expect(screen.queryByTestId("v5-approval-waits")).toBeNull()
    expect(screen.getByRole("button", { name: "Allow once" })).toBeInTheDocument()
  })
})

describe("V7 Answer again after a failed run", () => {
  it("a live error turn offers Answer again and nothing to rate", () => {
    const onAnswerAgain = vi.fn()
    render(<V5Turn {...base} onAnswerAgain={onAnswerAgain} turn={{ id: "e1", role: "assistant", timestamp: at, isStreaming: false, parts: [part({ id: "x", type: "error", content: "The model is unavailable right now." })] } as ChatTurn} />)
    expect(screen.getByText("The model is unavailable right now.")).toBeInTheDocument()
    // Only Answer again: a failed run has no answer to rate.
    expect(screen.getByTestId("actions")).toHaveAttribute("data-failed", "true")
    fireEvent.click(screen.getByRole("button", { name: "Answer again" }))
    expect(onAnswerAgain).toHaveBeenCalledOnce()
  })

  it("the saved error row (a system turn after the reload) offers it too, only when it is last", () => {
    const onAnswerAgain = vi.fn()
    const turn = { id: "err-1", role: "system", timestamp: at, isStreaming: false, parts: [part({ id: "x", type: "error", content: "The model is unavailable right now." })] } as ChatTurn
    const { rerender } = render(<V5Turn {...base} onAnswerAgain={onAnswerAgain} turn={turn} />)
    fireEvent.click(screen.getByRole("button", { name: "Answer again" }))
    expect(onAnswerAgain).toHaveBeenCalledOnce()
    rerender(<V5Turn {...base} isLast={false} onAnswerAgain={onAnswerAgain} turn={turn} />)
    expect(screen.queryByRole("button", { name: "Answer again" })).toBeNull()
  })
})

describe("a held run's system note in the v5 thread", () => {
  const note = (metadata: Record<string, unknown>) => ({ id: "notrun-m1", role: "system", timestamp: at, isStreaming: false, metadata,
    parts: [part({ id: "x", type: "error", content: "This agent can’t run yet: no model credential. Your message is kept and will be answered after that." })] }) as ChatTurn

  it("renders nothing and offers no Send again: the block above the composer is the one place", () => {
    const run = vi.fn()
    const { container } = render(<V5Turn {...base} onAnswerAgain={vi.fn()} sendAgain={{ run }}
      turn={note({ reason: "model_credential_missing", status: "not_run", waiting_for_credential: true })} />)
    expect(screen.queryByRole("alert")).toBeNull()
    expect(screen.queryByText(/can’t run yet/)).toBeNull()
    expect(screen.queryByRole("button", { name: "Send again" })).toBeNull()
    expect(screen.queryByRole("button", { name: "Answer again" })).toBeNull()
    expect(container.querySelector('[data-role="system"]')).toBeNull()
  })

  it("covers the credential reason without the flag and a budget hold, not an expired wait or other notes", () => {
    expect(isHeldRunNote({ waiting_for_credential: true })).toBe(true)
    expect(isHeldRunNote({ not_run_reason: "model_credential_missing" })).toBe(true)
    expect(isHeldRunNote({ reason: "budget_reached" })).toBe(true)
    expect(isHeldRunNote({ reason: "model_credential_missing", credential_wait_expired: true, waiting_for_credential: false })).toBe(false)
    expect(isHeldRunNote({ status: "not_run", not_run_reason: "author_busy" })).toBe(false)
    expect(isHeldRunNote(undefined)).toBe(false)
  })

  it("a busy agent's not-run note still shows with Send again", () => {
    const run = vi.fn()
    render(<V5Turn {...base} sendAgain={{ run }} turn={note({ status: "not_run", not_run_reason: "author_busy" })} />)
    fireEvent.click(screen.getByRole("button", { name: "Send again" }))
    expect(run).toHaveBeenCalledOnce()
  })
})
