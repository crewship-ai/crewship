import { render, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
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
vi.mock("@/hooks/use-pages", () => ({ usePage: () => ({ page: { id: "pg_1", slug: "plan", name: "Quarterly plan", artifactKind: "sheet" }, loading: false, notFound: false }) }))

import { SheetPanelProvider } from "../../artifact-context/sheet/sheet-panel-context"
import { V5Turn } from "../thread/v5-turn"
import { cardCtx } from "./card-fixtures"

const at = new Date("2026-12-23T20:53:30Z")
const tool = "mcp__crewship__craft_sheet_apply"
const attempt = (id: string, content: object, refused: boolean): TurnPart[] => [
  { id, type: "tool_call", content: tool, timestamp: at, metadata: { tool_name: tool, tool_use_id: id, input: {} } } as TurnPart,
  { id: `${id}-r`, type: "tool_result", content: JSON.stringify(content), timestamp: at, metadata: { tool_use_id: id, ...(refused ? { is_error: true } : {}) } } as TurnPart,
]
const refused = attempt("a", { reason: "invalid_request", error: "x" }, true)
const saved = attempt("b", { page_id: "pg_1", slug: "plan", version: 2, base_version: 1, content_hash: "sha256:" + "a".repeat(64) }, false)
const show = (parts: TurnPart[]) => render(<QueryClientProvider client={new QueryClient()}>
  <SheetPanelProvider workspaceId="w1" value={null}><V5Turn isLast agentId="a1" agentName="Sam" chatId="c1" workspaceId="w1" executionProfile="trusted" onCopy={async () => true} cards={cardCtx({ agentName: "Sam" })}
    turn={{ id: "t1", role: "assistant", timestamp: at, isStreaming: false, parts } as ChatTurn} /></SheetPanelProvider>
</QueryClientProvider>)

describe("a Sheet change the agent sent again", () => {
  it("shows the saved change only", () => {
    show([...refused, ...saved])
    expect(screen.getAllByTestId("sheet-chat-card")).toHaveLength(1)
    expect(screen.queryByTestId("sheet-refusal")).toBeNull()
    // The refused attempt is still a step of the answer.
    expect(screen.getByTestId("v5-activity")).toHaveTextContent("2 steps")
  })

  it("shows the refusal when none was saved", () => {
    show(refused)
    expect(screen.getByTestId("sheet-refusal")).toHaveTextContent("Couldn’t update the Sheet")
  })
})
