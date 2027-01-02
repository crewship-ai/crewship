import { render as rtlRender, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import type { ReactElement } from "react"
import { describe, expect, it, vi } from "vitest"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"

vi.mock("@/components/ai-elements/message", () => ({ MessageResponse: ({ children }: { children: string }) => <div>{children}</div> }))
vi.mock("@/hooks/use-smooth-text", () => ({ useSmoothText: (text: string) => text }))
vi.mock("../../artifact-context/sheet/sheet-run-audit", () => ({ useSheetRunAudit: () => [] }))
vi.mock("../../artifact/inline-run-images", () => ({ InlineRunImages: () => null }))
vi.mock("../../messages/message-sheets", () => ({ MessageSheets: () => null }))
vi.mock("@/hooks/use-chat-decision-answer", () => ({ useChatDecisionAnswer: () => ({ answer: vi.fn(), submit: vi.fn(), recovery: null, reviewConflict: vi.fn(), message: "" }) }))
vi.mock("../thread/v5-turn-actions", () => ({ V5TurnActions: () => null }))
vi.mock("@/lib/chat-v5-api", async (importOriginal) => ({ ...(await importOriginal<object>()), fetchRoutineCostEstimate: vi.fn(() => new Promise(() => {})) }))

import { V5Turn } from "../thread/v5-turn"
import { foldedProposalAttempts, routineProposalFromPart } from "../cards/proposal-model"
import { cardCtx } from "./card-fixtures"

const render = (ui: ReactElement) => rtlRender(<QueryClientProvider client={new QueryClient()}>{ui}</QueryClientProvider>)
const at = new Date("2026-12-03T10:53:30Z")
const draftInput = { slug: "weekly-chat-summary", draft: { document: { name: "Weekly chat summary", trigger: { kind: "schedule", cron: "0 8 * * 1" } } } }
// The dev3 run: three saves the server refused, then one it saved.
const refused = JSON.stringify([{ type: "text", text: JSON.stringify({ error: "draft document slug and definition required" }) }])
const saved = JSON.stringify([{ type: "text", text: JSON.stringify({ editor_url: "/routines?draft=weekly-chat-summary&draft_id=d1&workspace=w1" }) }])
const call = (id: string): TurnPart => ({ id, type: "tool_call", content: "mcp__crewship-routines__save_routine_draft", timestamp: at,
  metadata: { tool_name: "mcp__crewship-routines__save_routine_draft", tool_use_id: id, input: draftInput } } as TurnPart)
const result = (id: string, content: string, isError = false): TurnPart => ({ id: `${id}-r`, type: "tool_result", content, timestamp: at,
  metadata: { tool_use_id: id, ...(isError ? { is_error: true } : {}) } } as TurnPart)
const turnOf = (parts: TurnPart[]): ChatTurn => ({ id: "a1", role: "assistant", timestamp: at, isStreaming: false, parts } as ChatTurn)
const base = { isLast: true, agentId: "a1", agentName: "Sam", chatId: "c1", workspaceId: "w1", executionProfile: "trusted" as const, onCopy: async () => true }

describe("a routine draft the agent retried", () => {
  it("shows only the saved routine card, not one failure card per refused attempt", () => {
    const parts = ["t1", "t2", "t3"].flatMap(id => [call(id), result(id, refused, true)]).concat([call("t4"), result("t4", saved)])
    render(<V5Turn {...base} cards={cardCtx({ agentName: "Sam" })} turn={turnOf(parts)} />)
    const cards = screen.getAllByTestId("v5-routine-card")
    expect(cards).toHaveLength(1)
    expect(cards[0]).toHaveTextContent("Weekly chat summary")
    expect(screen.queryByText(/wasn’t saved/)).toBeNull()
  })

  it("with no saved attempt shows one failure card with the server's reason and no Ask again", () => {
    const parts = ["t1", "t2", "t3"].flatMap(id => [call(id), result(id, refused, true)])
    render(<V5Turn {...base} cards={cardCtx({ agentName: "Sam" })} turn={turnOf(parts)} />)
    const cards = screen.getAllByTestId("v5-routine-card")
    expect(cards).toHaveLength(1)
    expect(cards[0]).toHaveTextContent("The routine draft wasn’t saved")
    expect(cards[0]).toHaveTextContent("Reason: draft document slug and definition required")
    expect(screen.queryByText(/Ask again/)).toBeNull()
  })

  it("folds failed attempts before a saved or running one, else all but the last failure", () => {
    const attempts = (states: Array<"refused" | "saved" | "running">) => states.map((s, i) => ({
      call: call(`t${i}`), result: s === "running" ? undefined : result(`t${i}`, s === "saved" ? saved : refused, s === "refused"),
    }))
    expect([...foldedProposalAttempts(attempts(["refused", "refused", "saved"]))]).toEqual(["t0", "t1"])
    expect([...foldedProposalAttempts(attempts(["refused", "running"]), true)]).toEqual(["t0"])
    expect([...foldedProposalAttempts(attempts(["refused", "refused"]))]).toEqual(["t0"])
    expect(foldedProposalAttempts(attempts(["saved"])).size).toBe(0)
    expect(routineProposalFromPart(call("x"), result("x", "boom\nstack", true))!.reason).toBe("boom")
  })
})
