import { fireEvent, render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"

vi.mock("@/components/ai-elements/message", () => ({ MessageResponse: ({ children }: { children: string }) => <div data-testid="md">{children}</div> }))
vi.mock("@/hooks/use-smooth-text", () => ({ useSmoothText: (text: string) => text }))
vi.mock("../../artifact-context/sheet/sheet-run-audit", () => ({ useSheetRunAudit: () => [] }))
vi.mock("../../artifact/inline-run-images", () => ({ InlineRunImages: () => null }))
vi.mock("../../messages/message-sheets", () => ({ MessageSheets: () => null }))

import { V5Turn } from "../thread/v5-turn"
import { composeMessageWithAttachments } from "@/lib/attachment-message"

const at = new Date("2026-12-02T10:00:00Z")
const base = { isLast: true, agentId: "a1", agentName: "Ledger", chatId: "c1", workspaceId: "w1", executionProfile: "trusted" as const, onCopy: async () => true }
const user = (content: string, extra: Partial<ChatTurn> = {}): ChatTurn =>
  ({ id: "u1", role: "user", parts: [{ id: "p", type: "text", content, timestamp: at } as TurnPart], timestamp: at, ...extra } as ChatTurn)

describe("V9 edit the last message", () => {
  it("an older message (no handler) has no pencil", () => {
    render(<V5Turn {...base} turn={user("Hello")} />)
    expect(screen.queryByRole("button", { name: "Edit message" })).toBeNull()
  })

  it("the pencil is hidden until hover or focus, and always shown on a touch screen", () => {
    render(<V5Turn {...base} turn={user("Hello")} onEditMessage={vi.fn()} />)
    const pencil = screen.getByRole("button", { name: "Edit message" })
    expect(pencil.className).toContain("opacity-0")
    expect(pencil.className).toContain("group-hover/user:opacity-100")
    expect(pencil.className).toContain("focus-visible:opacity-100")
    expect(pencil.className).toContain("coarse:opacity-100")
    expect(pencil.className).toContain("coarse:size-[44px]")
  })

  it("opens an inline box with the text, saves the change and closes", () => {
    const onEdit = vi.fn()
    render(<V5Turn {...base} turn={user("Summarise Q3")} onEditMessage={onEdit} />)
    fireEvent.click(screen.getByRole("button", { name: "Edit message" }))
    const box = screen.getByRole("textbox", { name: "Edited message" })
    expect(box).toHaveValue("Summarise Q3")
    expect(box).toHaveFocus()
    expect(screen.queryByTestId("v5-user-bubble")).toBeNull()
    // Unchanged or empty text cannot be saved.
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled()
    fireEvent.change(box, { target: { value: "   " } })
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled()
    fireEvent.change(box, { target: { value: "Summarise Q4 " } })
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    expect(onEdit).toHaveBeenCalledWith("Summarise Q4")
    expect(screen.queryByTestId("v5-edit-box")).toBeNull()
  })

  it("Cancel and Escape leave the message as it was; Ctrl+Enter saves", () => {
    const onEdit = vi.fn()
    render(<V5Turn {...base} turn={user("Hello")} onEditMessage={onEdit} />)
    fireEvent.click(screen.getByRole("button", { name: "Edit message" }))
    fireEvent.change(screen.getByRole("textbox", { name: "Edited message" }), { target: { value: "Changed" } })
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }))
    expect(screen.getByTestId("v5-user-bubble")).toHaveTextContent("Hello")

    fireEvent.click(screen.getByRole("button", { name: "Edit message" }))
    fireEvent.keyDown(screen.getByRole("textbox", { name: "Edited message" }), { key: "Escape" })
    expect(screen.getByTestId("v5-user-bubble")).toHaveTextContent("Hello")
    expect(onEdit).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole("button", { name: "Edit message" }))
    const box = screen.getByRole("textbox", { name: "Edited message" })
    fireEvent.change(box, { target: { value: "Hello there" } })
    fireEvent.keyDown(box, { key: "Enter", ctrlKey: true })
    expect(onEdit).toHaveBeenCalledWith("Hello there")
  })

  it("edits the typed text and keeps the attachments", () => {
    const onEdit = vi.fn()
    const content = composeMessageWithAttachments("Check this", [{ name: "Loan book.xlsx", status: "ready", path: "attachments/Loan book.xlsx" }])
    render(<V5Turn {...base} turn={user(content)} onEditMessage={onEdit} />)
    fireEvent.click(screen.getByRole("button", { name: "Edit message" }))
    const box = screen.getByRole("textbox", { name: "Edited message" })
    expect(box).toHaveValue("Check this")
    fireEvent.change(box, { target: { value: "Check this sheet" } })
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    expect(onEdit).toHaveBeenCalledWith(composeMessageWithAttachments("Check this sheet", [{ name: "Loan book.xlsx", status: "ready", path: "attachments/Loan book.xlsx" }]))
  })

  it("someone else's message in a group has no pencil", () => {
    render(<V5Turn {...base} turn={user("Hi", { authorUserId: "u2" })} resolveAuthorName={() => "Eva"} onEditMessage={vi.fn()} />)
    expect(screen.queryByRole("button", { name: "Edit message" })).toBeNull()
  })
})
