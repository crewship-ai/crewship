import { describe, it, expect, vi } from "vitest"
import React from "react"
import { render, screen, cleanup, fireEvent, within } from "@testing-library/react"
import { sha256Hex } from "@/lib/slides/sha256"
import { registerSheetUndo } from "@/lib/mooring/native-undo"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"

// AssistantTurn leans on heavy ai-elements components (motion/react inside
// Reasoning, portal logic in Tool/CodeBlock). Replace them with thin probes
// so the tests focus on the dispatch logic this file actually owns, rather
// than the primitives those libraries already cover.
vi.mock("@/components/ai-elements/message", () => ({
  Message: ({ children, from }: { children: React.ReactNode; from: string }) => (
    <div data-testid="message" data-from={from}>{children}</div>
  ),
  MessageContent: ({ children, className }: { children: React.ReactNode; className?: string }) => (
    <div data-testid="message-content" className={className}>{children}</div>
  ),
  MessageResponse: ({ children }: { children: React.ReactNode }) => (
    <div data-testid="message-response">{children}</div>
  ),
  MessageActions: ({ children }: { children: React.ReactNode }) => (
    <div data-testid="message-actions">{children}</div>
  ),
  MessageAction: ({ children, tooltip, onClick }: {
    children: React.ReactNode
    tooltip: string
    onClick?: () => void
  }) => (
    <button data-testid={`action-${tooltip.toLowerCase().replace(/ /g, "-")}`} onClick={onClick}>
      {children}
    </button>
  ),
}))

vi.mock("@/components/ai-elements/reasoning", () => ({
  Reasoning: ({ children, isStreaming }: { children: React.ReactNode; isStreaming?: boolean }) => (
    <div data-testid="reasoning" data-streaming={String(!!isStreaming)}>{children}</div>
  ),
  ReasoningTrigger: () => <span data-testid="reasoning-trigger" />,
  ReasoningContent: ({ children }: { children: React.ReactNode }) => (
    <div data-testid="reasoning-content">{children}</div>
  ),
}))

// The smooth-reveal animation is covered by hooks/__tests__/use-smooth-text;
// here it would make streaming parts render progressively across frames,
// which is noise for dispatch assertions. Identity-mock it.
vi.mock("@/hooks/use-smooth-text", () => ({
  useSmoothText: (text: string) => text,
}))

vi.mock("@/components/ai-elements/tool", () => ({
  Tool: ({ children }: { children: React.ReactNode }) => <div data-testid="tool">{children}</div>,
  ToolContent: ({ children }: { children: React.ReactNode }) => <div data-testid="tool-content">{children}</div>,
  ToolHeader: ({ title, state, statusLabel }: { title?: string; state?: string; statusLabel?: string }) => <div data-testid="tool-header" data-state={state} data-label={statusLabel ?? ""}>{title}</div>,
}))

vi.mock("@/components/ai-elements/code-block", () => ({
  CodeBlock: ({ code }: { code: string }) => <pre data-testid="code-block">{code}</pre>,
}))

vi.mock("@/components/features/chat/status-indicator", () => ({
  StatusIndicator: ({ content }: { content: string }) => (
    <div data-testid="status-indicator">{content}</div>
  ),
}))

// TurnFeedbackActions calls useSession() to namespace the feedback
// store by user (privacy fix for the per-user persisted state). The
// real useAuth/useSession require an AuthProvider; tests don't have
// one and shouldn't — the feedback wiring is an implementation detail
// for these dispatch-logic tests. Stub useSession to a fixed identity
// so the component renders without throwing.
vi.mock("@/hooks/use-auth", () => ({
  useSession: () => ({
    data: { user: { id: "test-user", name: "Test", email: "t@e.com" }, expires: "" },
    status: "authenticated" as const,
  }),
}))

vi.mock("../reactions/turn-reactions", () => ({ TurnReactions: () => null }))

vi.mock("../artifact/inline-run-images", () => ({ InlineRunImages: ({ agentId, workspaceId, runId }: { agentId: string; workspaceId: string; runId: string }) => <div data-testid="run-images">{`${agentId}:${workspaceId}:${runId}`}</div> }))
const bus = vi.hoisted(() => ({ publish: vi.fn(), audit: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: bus.audit, broadcastSessionExpired: vi.fn() }))
vi.mock("@/lib/mooring/native-agent-version", async () => ({ ...await vi.importActual("@/lib/mooring/native-agent-version"), publishAgentVersion: bus.publish }))
vi.mock("@/hooks/use-pages", () => ({ usePage: (workspaceId?: string) => workspaceId ? { page: { id: "pg_1", slug: "plan", name: "Quarterly plan", artifactKind: "sheet" }, loading: false, notFound: false } : { page: null, loading: false, notFound: false } }))

import { AssistantTurn } from "../assistant-turn"
import { SheetPanelProvider } from "../artifact-context/sheet/sheet-panel-context"

let n = 0
const part = (type: TurnPart["type"], metadata: Record<string, unknown> = {}, content = ""): TurnPart => ({ id: `p${++n}`, type, content, metadata, timestamp: new Date("2026-11-25T10:00:00Z") })
const turn = (parts: TurnPart[], isStreaming = false): ChatTurn => ({ id: "t", role: "assistant", parts, isStreaming, timestamp: new Date("2026-11-25T10:00:00Z") })
const tool = "mcp__crewship__craft_sheet_apply"
const apply = (id: string) => part("tool_call", { tool_id: id, tool_name: tool, input: {} }, tool)
const applied = (id: string) => part("tool_result", { tool_id: id }, JSON.stringify({ page_id: "pg_1", slug: "plan", version: 2, base_version: 1, content_hash: "sha256:" + "a".repeat(64), changed_cells: 1 }))
const nativeOperation = "msg_1795890000000000000_0123456789abcdef:gridcraft-mcp:" + "d".repeat(64)
const nativeHash = "sha256:" + "c".repeat(64)
const nativeCall = (id: string, name = "mcp__gridcraft__write_range") => part("tool_call", { tool_id: id, tool_name: name }, name)
function nativeResult(id: string, version = 2, baseVersion = 1, isError = false) {
  return part("tool_result", { tool_use_id: id }, JSON.stringify({
    isError,
    content: [{ type: "text", text: JSON.stringify({
      page_id: "pg_1", slug: "plan", version, base_version: baseVersion, changed_cells: 570,
      operation_id: nativeOperation, undoable: version > baseVersion, commands_omitted: true, content_hash: nativeHash,
      summary: { cells_changed: 570, sheets: ["L"], ranges: ["L!B2:B571"] },
      receipt: {
        workspaceId: "ws-1", pageId: "pg_1", applicationId: "gridcraft", enginePin: "e".repeat(64),
        baseVersion: String(baseVersion), version: String(version), generation: "1", sessionId: "session",
        editorRevision: "revision", contentHash: nativeHash, candidateHash: nativeHash,
        durability: "node", issuedBy: "crewship", phase: "committed",
        ...(version === baseVersion ? { unchanged: true } : {}),
      },
    }) }],
  }))
}
const el = (t: ChatTurn) => <AssistantTurn turn={t} onCopy={async () => true} onFileClick={() => {}} />

// A turn can be drawn outside the project viewer provider. A Sheet the agent changed must still show.
describe("Sheet card without artifact projects", () => {
  beforeEach(() => { cleanup(); bus.publish.mockReset(); bus.audit.mockReset() })

  it("shows the card, opens the panel and hands the version to the open editor", () => {
    const panel = { open: vi.fn(), noteChanged: vi.fn(), activePageId: null }
    render(<SheetPanelProvider workspaceId="ws-1" value={panel}>{el(turn([apply("a"), applied("a")], true))}</SheetPanelProvider>)
    expect(screen.getByTestId("sheet-chat-card").textContent).toContain("Quarterly plan")
    expect(panel.noteChanged).toHaveBeenCalledWith("pg_1")
    expect(bus.publish).toHaveBeenCalledWith(expect.objectContaining({ pageId: "pg_1", version: "2", baseVersion: "1" }))
  })

  it("shows the card without a side pane too (a phone), linking to the Sheet", () => {
    render(<SheetPanelProvider workspaceId="ws-1" value={null}>{el(turn([apply("a"), applied("a")]))}</SheetPanelProvider>)
    expect(screen.getByRole("link", { name: "Open Quarterly plan" }).getAttribute("href")).toContain("pg_1")
  })

  it.each([true, false])("shows the committed formula change after a no-op (streaming: %s)", async streaming => {
    const noOp = part("tool_result", { tool_use_id: "prefix" }, JSON.stringify({
      page_id: "pg_1", slug: "plan", version: 1, base_version: 1, operation_id: "prefix-no-op", undoable: false,
      summary: { cells_changed: 0, sheets: [], ranges: [] }, receipt: { unchanged: true },
    }))
    const contentHash = "sha256:" + "b".repeat(64)
    const formula = part("tool_result", { tool_use_id: "formula" }, JSON.stringify({
      page_id: "pg_1", slug: "plan", version: 2, base_version: 1, operation_id: "replace-L-loan-b-col-002", undoable: true,
      content_hash: contentHash, commands_omitted: true,
      summary: { cells_changed: 570, sheets: ["L"], ranges: ["L!B2:B571"] },
    }))
    const undo = vi.fn(async () => Response.json({ version: 3 }, { status: 201 }))
    const unregisterUndo = registerSheetUndo("pg_1", undo)
    try {
      render(<SheetPanelProvider workspaceId="ws-1" value={null}>{el(turn([
        apply("prefix"), noOp, part("text", {}, "Trying the formula prefix."), apply("formula"), formula,
      ], streaming))}</SheetPanelProvider>)

      const card = screen.getByTestId("sheet-chat-card")
      expect(card).toHaveTextContent("Updated Quarterly plan · 570 cells")
      expect(card).toHaveTextContent("Version 2")
      expect(bus.publish).toHaveBeenCalledExactlyOnceWith({
        pageId: "pg_1", version: "2", baseVersion: "1", contentHash, commandsOmitted: true,
      })
      fireEvent.click(within(card).getByRole("button", { name: "Undo" }))
      expect(await within(card).findByText("Undone")).toBeVisible()
      expect(undo).toHaveBeenCalledExactlyOnceWith("replace-L-loan-b-col-002")
    } finally {
      unregisterUndo()
    }
  })

  it("shows the native workbook receipt and restores its Undo status after reload", async () => {
    const undo = vi.fn(async () => Response.json({ version: "3", restored: 570, skipped: 0 }, { status: 201 }))
    const unregister = registerSheetUndo("pg_1", undo)
    const changed = turn([nativeCall("write"), nativeResult("write")])
    const chat = <SheetPanelProvider workspaceId="ws-1" value={null}>{el(changed)}</SheetPanelProvider>
    try {
      bus.audit.mockResolvedValueOnce(new Response(null, { status: 404 }))
      const { unmount } = render(chat)
      const card = screen.getByTestId("sheet-chat-card")
      expect(card).toHaveTextContent("Updated Quarterly plan · 570 cells")
      expect(card).toHaveTextContent("Version 2 in L!B2:B571")
      expect(bus.publish).toHaveBeenCalledExactlyOnceWith({
        pageId: "pg_1", version: "2", baseVersion: "1", contentHash: nativeHash, commandsOmitted: true,
      })
      fireEvent.click(within(card).getByRole("button", { name: "Undo" }))
      expect(await within(card).findByText("Undone")).toBeVisible()
      expect(undo).toHaveBeenCalledExactlyOnceWith(nativeOperation)
      unmount()

      bus.audit.mockResolvedValueOnce(Response.json({ version: "3", restored: 570, skipped: 0 }))
      render(chat)
      const reloadedCard = screen.getByTestId("sheet-chat-card")
      expect(await within(reloadedCard).findByText("Undone")).toBeVisible()
      expect(within(reloadedCard).queryByRole("button", { name: "Undo" })).toBeNull()
      expect(bus.audit).toHaveBeenLastCalledWith(
        `/api/v1/pages/%40pg_1/craft/document/undo?workspace_id=ws-1&operation_id=${encodeURIComponent(nativeOperation)}`,
        expect.objectContaining({ cache: "no-store" }),
      )
      expect(undo).toHaveBeenCalledTimes(1)
    } finally {
      unregister()
    }
  })

  it.each(["mcp__gridcraft__set_cell", "mcp__gridcraft__clear_range", "mcp__gridcraft__replace_in_range"])("keeps the latest committed Sheet version with %s", name => {
    render(<SheetPanelProvider workspaceId="ws-1" value={null}>{el(turn([
      nativeCall("new", name), nativeResult("new", 3, 2),
      apply("older"), applied("older"),
      nativeCall("no-op"), nativeResult("no-op", 4, 4),
    ], true))}</SheetPanelProvider>)

    const card = screen.getByTestId("sheet-chat-card")
    expect(card).toHaveTextContent("Version 3")
    expect(within(card).getByRole("button", { name: "Undo" })).toBeVisible()
    expect(bus.publish).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ version: "3" }))
  })

  it.each([
    ["read", "mcp__gridcraft__read_range", false, 2],
    ["other server", "mcp__other__write_range", false, 2],
    ["bare tool", "write_range", false, 2],
    ["errored envelope", "mcp__gridcraft__write_range", true, 2],
    ["no-op", "mcp__gridcraft__write_range", false, 1],
  ] as const)("keeps a %s result in the ordinary activity", (_, name, isError, version) => {
    render(<SheetPanelProvider workspaceId="ws-1" value={null}>{el(turn([
      nativeCall("ordinary", name), nativeResult("ordinary", version, 1, isError),
    ]))}</SheetPanelProvider>)

    expect(screen.queryByTestId("sheet-chat-card")).toBeNull()
    expect(screen.getByTestId("turn-activity")).toHaveTextContent("1 step")
    expect(bus.publish).not.toHaveBeenCalled()
  })

  it.each([
    ["mcp__gridcraft__write_range", false],
    ["mcp__gridcraft__set_cell", true],
  ] as const)("shows the storage refusal for %s in Details", (name, metadataError) => {
    const content = [{ type: "text", text: JSON.stringify({ reason: "storage_headroom", error: "private disk diagnostic" }) }]
    const refused = part(
      "tool_result",
      { tool_use_id: "disk-full", ...(metadataError ? { is_error: true } : {}) },
      JSON.stringify(metadataError ? content : { isError: true, content }),
    )
    render(<SheetPanelProvider workspaceId="ws-1" value={null}>{el(turn([nativeCall("disk-full", name), refused]))}</SheetPanelProvider>)

    const card = screen.getByTestId("sheet-refusal")
    const summary = within(card).getByText("Details")
    const details = summary.closest("details")!
    expect(details).toHaveTextContent("The server doesn't have enough space to save. Nothing was changed.")
    expect(card).not.toHaveTextContent("private disk diagnostic")
    expect(within(card).queryByRole("button", { name: "Undo" })).toBeNull()
    expect(bus.publish).not.toHaveBeenCalled()
  })

  const refusedFor = (id: string, reason: string) => part("tool_result", { tool_use_id: id, is_error: true }, JSON.stringify({ reason, error: "x" }))
  const shownIn = (t: ChatTurn) => {
    const { unmount } = render(<SheetPanelProvider workspaceId="ws-1" value={null}>{el(t)}</SheetPanelProvider>)
    const count = { saved: screen.queryAllByTestId("sheet-chat-card").length, refused: screen.queryAllByTestId("sheet-refusal").length }
    unmount()
    return count
  }

  it("shows one card for a change the agent sent again after a refusal it could repair", () => {
    const attempts = [apply("a"), refusedFor("a", "formula_not_allowed"), apply("b"), refusedFor("b", "invalid_request")]
    expect(shownIn(turn([...attempts, apply("c"), applied("c")]))).toEqual({ saved: 1, refused: 0 })
    // None was saved, or only before the refusal: each refusal keeps its card.
    expect(shownIn(turn(attempts))).toEqual({ saved: 0, refused: 2 })
    expect(shownIn(turn([apply("c"), applied("c"), ...attempts]))).toEqual({ saved: 1, refused: 2 })
  })

  it("keeps the refusal when the turn saved several Sheets, as it does not say which one it was", () => {
    const other = part("tool_result", { tool_id: "c" }, JSON.stringify({ page_id: "pg_2", slug: "other", version: 2, base_version: 1, content_hash: "sha256:" + "a".repeat(64) }))
    expect(shownIn(turn([apply("a"), applied("a"), apply("b"), refusedFor("b", "stale"), apply("c"), other]))).toEqual({ saved: 2, refused: 1 })
  })

  it.each(["cells_changed", "fidelity_loss", "not_attached"])("keeps a refusal for %s although a later change was saved", reason => {
    expect(shownIn(turn([apply("a"), refusedFor("a", reason), apply("b"), applied("b")]))).toEqual({ saved: 1, refused: 1 })
  })

  it("keeps a confirmed change and its Undo alongside a later workbook refusal in history", () => {
    const confirmed = part("tool_result", { tool_use_id: "saved" }, JSON.stringify({
      page_id: "pg_1", version: 2, base_version: 1, operation_id: "saved-operation", undoable: true,
      content_hash: "sha256:" + "a".repeat(64),
      summary: { cells_changed: 1, sheets: ["Data"], ranges: ["Data!B2"] },
    }))
    const refused = part("tool_result", { tool_use_id: "refused", is_error: true }, JSON.stringify({
      reason: "fidelity_loss", error: "private engine details", page_id: "private-page", undoable: true,
    }))
    render(<SheetPanelProvider workspaceId="ws-1" value={null}>{el(turn([apply("saved"), confirmed, apply("refused"), refused]))}</SheetPanelProvider>)

    const savedCard = screen.getByTestId("sheet-chat-card")
    expect(savedCard).toHaveTextContent("Version 2")
    expect(within(savedCard).getByRole("button", { name: "Undo" })).toBeVisible()
    const refusal = screen.getByTestId("sheet-refusal")
    expect(refusal).toHaveTextContent("Couldn’t update the Sheet. Nothing was saved.")
    expect(refusal).not.toHaveTextContent(/private engine details|private-page/)
    expect(within(refusal).queryByRole("button", { name: "Undo" })).toBeNull()
    expect(bus.publish).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ pageId: "pg_1", version: "2" }))
  })

  it.each([false, true])("recovers one refusal from the run audit with a missing result or call (%s)", async hasCall => {
    const request = "safe-audit-request"
    bus.audit.mockResolvedValue(Response.json({
      status: "omitted",
      sheet_apply: [{
        id: "invocation",
        request_key: sha256Hex(new TextEncoder().encode(request)),
        state: "refused",
        reason: "fidelity_loss",
        parts: [{ code: "package_edit", count: 1, part: "worksheet", element: "formula", check: "invalid_shared_group" }],
      }],
    }))
    const parts = hasCall ? [part("tool_call", { tool_id: "lost", tool_name: tool, input: { request_id: request } }, tool)] :
      [part("text", {}, "The requested Sheet did not change.")]
    render(<SheetPanelProvider workspaceId="ws-1" value={null}>
      <AssistantTurn turn={{ ...turn(parts), runId: "run-1" }} workspaceId="ws-1" chatId="chat-1"
        onCopy={async () => true} onFileClick={() => {}} />
    </SheetPanelProvider>)
    expect(await screen.findByTestId("sheet-refusal")).toHaveTextContent("Invalid shared formula group")
    expect(screen.queryByTestId("sheet-update-unconfirmed")).toBeNull()
    expect(bus.audit).toHaveBeenCalledWith(expect.stringContaining("audit?sheet_only=1"), expect.anything())
  })

  it("shows an unconfirmed update for an uncertain result or a recorded call without a result", () => {
    const uncertain = part("tool_result", { tool_use_id: "uncertain", is_error: true }, JSON.stringify({ reason: "engine_failed" }))
    render(<SheetPanelProvider workspaceId="ws-1" value={null}>{el(turn([apply("uncertain"), uncertain, apply("unfinished")]))}</SheetPanelProvider>)

    expect(screen.getAllByTestId("sheet-update-unconfirmed")).toHaveLength(2)
    expect(screen.getAllByText("The Sheet update wasn’t confirmed.")).toHaveLength(2)
    expect(screen.queryByText(/Nothing was saved/)).toBeNull()
    expect(screen.queryByRole("button", { name: "Undo" })).toBeNull()
    expect(bus.publish).not.toHaveBeenCalled()
  })

  it("leaves project tools as ordinary steps", () => {
    const name = "mcp__crewship__artifact_publish"
    render(<SheetPanelProvider workspaceId="ws-1" value={null}>{el(turn([part("tool_call", { tool_id: "b", tool_name: name, input: { slug: "x" } }, name)]))}</SheetPanelProvider>)
    expect(screen.queryByTestId("artifact-tool-card")).toBeNull()
    expect(screen.getByTestId("turn-activity").textContent).toContain("1 step")
  })

  it("keeps the ordinary step where a chat shows no Sheets", () => {
    render(el(turn([apply("a"), applied("a")])))
    expect(screen.queryByTestId("artifact-tool-card")).toBeNull()
    expect(screen.getByTestId("turn-activity").textContent).toContain("1 step")
  })
})

// The server's own answer, as craft_call gives it when a file of the chat would be seen by owners and administrators.
describe("a question about a file of the chat", () => {
  beforeEach(() => { cleanup(); bus.audit.mockReset() })

  it.each([false, true])("shows the files, the document and who will see them, with Confirm and Cancel (MCP envelope: %s)", async envelope => {
    const summary = "Add “photo.jpg” and “logo.png” to the original “Offer”? Workspace owners and administrators can open it, but not this chat."
    const outcome = JSON.stringify({
      status: "needs_confirmation", app: "wordcraft", page_id: "pg_1", tool: "insert_blocks", base_version: 1, request_id: "one",
      confirmation: { id: "cfm_9f01e64f20f57df5b138ee3d1d643b75", summary, tool: "insert_blocks", page_id: "pg_1", base_version: 1, expires_at: new Date(Date.now() + 600_000).toISOString() },
    })
    bus.audit.mockImplementation(async () => Response.json({ state: "pending" }))
    const name = "mcp__crewship-routines__craft_call"
    const asked = turn([part("tool_call", { tool_id: "q", tool_name: name, input: {} }, name), part("tool_result", { tool_id: "q" }, envelope ? JSON.stringify({ content: [{ type: "text", text: outcome }] }) : outcome)])
    render(<SheetPanelProvider workspaceId="ws-1" value={null}><AssistantTurn turn={asked} workspaceId="ws-1" agentId="a" chatId="c" onCopy={async () => true} onFileClick={() => {}} /></SheetPanelProvider>)
    expect(await screen.findByRole("button", { name: "Confirm" })).toBeTruthy()
    expect(screen.getByRole("button", { name: "Cancel" })).toBeTruthy()
    expect(screen.getByText(summary)).toBeTruthy()
    expect(screen.getByText("The agent needs your confirmation")).toBeTruthy()
  })
})
