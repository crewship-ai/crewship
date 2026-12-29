import { readFileSync } from "node:fs"
import { fireEvent, render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

vi.mock("@/components/layout/sub-bar", () => ({
  SubBar: ({ title, section, actions, leading }: { title: string; section?: React.ReactNode; actions?: React.ReactNode; leading?: React.ReactNode }) => <div data-testid="sub-bar" data-title={title}>{leading}<span data-testid="sub-bar-title">{section ?? title}</span>{actions}</div>,
  SubBarBack: ({ label, onClick }: { label: string; onClick: () => void }) => <button type="button" aria-label={label} onClick={onClick} />,
}))

// The SecondaryPanel remembers its fold per user; the layout passes it explicitly here.
vi.mock("@/hooks/use-user-preference", () => ({ useUserPreference: (_k: string, d: unknown) => [d, () => {}] }))

import { ChatV5Layout } from "../chat-v5-layout"
import { V5Composer } from "../composer/v5-composer"

const base = { list: <nav>List</nav>, conversation: <main>Thread</main>, onNewChat: vi.fn(), collapsed: false, onStepChange: vi.fn(), step: "thread" as const }

describe("ChatV5Layout", () => {
  it("has a primary New chat button without a shortcut label, and ⇧⌘O still works", () => {
    const onNewChat = vi.fn()
    render(<ChatV5Layout {...base} compact={false} onNewChat={onNewChat} />)
    const button = screen.getByTestId("v5-new-chat")
    expect(button).toHaveTextContent(/^New chat$/)
    expect(button).toHaveAttribute("title", "New chat")
    fireEvent.click(button)
    fireEvent.keyDown(window, { key: "O", code: "KeyO", shiftKey: true, metaKey: true })
    fireEvent.keyDown(window, { key: "o", code: "KeyO", metaKey: true })
    fireEvent.keyDown(window, { key: "o", shiftKey: true, ctrlKey: true })
    expect(onNewChat).toHaveBeenCalledTimes(3)
  })

  it("on desktop the list is the section's SecondaryPanel (full height, like Issues); folded, the panel draws its rail", () => {
    const onCollapsedChange = vi.fn()
    const { rerender } = render(<ChatV5Layout {...base} compact={false} onCollapsedChange={onCollapsedChange} />)
    const panel = screen.getByText("List").closest("aside")!
    expect(panel).toHaveAttribute("data-slot", "secondary-panel")
    expect(panel).toHaveAttribute("data-panel-id", "chat")
    expect(panel).toHaveAttribute("data-collapsed", "false")
    expect(screen.getByText("Thread")).toBeInTheDocument()
    rerender(<ChatV5Layout {...base} compact={false} collapsed onCollapsedChange={onCollapsedChange} />)
    expect(document.querySelector('[data-panel-id="chat"]')).toHaveAttribute("data-collapsed", "true")
    fireEvent.click(screen.getByRole("button", { name: "Show Conversations" }))
    expect(onCollapsedChange).toHaveBeenCalledWith(false)
  })

  it("on a phone the list and the thread are two steps with a back control", () => {
    const onStepChange = vi.fn()
    const { rerender } = render(<ChatV5Layout {...base} compact step="thread" onStepChange={onStepChange} threadTitle="Ledger" />)
    expect(screen.queryByText("List")).toBeNull()
    const back = screen.getByRole("button", { name: "Back to conversations" })
    fireEvent.click(back)
    expect(onStepChange).toHaveBeenCalledWith("list")
    rerender(<ChatV5Layout {...base} compact step="list" onStepChange={onStepChange} />)
    expect(screen.getByText("List")).toBeInTheDocument()
    expect(screen.queryByText("Thread")).toBeNull()
  })

  it("a phone has one top row: back, the agent's name and New chat as an icon (09)", () => {
    const onStepChange = vi.fn()
    const onNewChat = vi.fn()
    const { rerender } = render(<ChatV5Layout {...base} compact phone step="thread" onStepChange={onStepChange} onNewChat={onNewChat} threadTitle="Scout" />)
    // The back control and the name live in the top bar; no second back row under it.
    expect(screen.getAllByRole("button", { name: "Back to conversations" })).toHaveLength(1)
    expect(screen.getByRole("button", { name: "Back to conversations" }).closest("[data-testid=sub-bar]")).not.toBeNull()
    expect(screen.getByTestId("sub-bar-title")).toHaveTextContent("Scout")
    // The agent is the bar's section under the area title "Chat": a title that
    // differs from the area would make SubBar draw a second row with the name.
    expect(screen.getByTestId("sub-bar")).toHaveAttribute("data-title", "Chat")
    // New chat is an icon with a name, not a labelled button that clips at the edge.
    expect(screen.getByTestId("v5-new-chat")).toHaveAccessibleName("New chat")
    expect(screen.getByTestId("v5-new-chat")).not.toHaveTextContent("New chat")
    fireEvent.click(screen.getByTestId("v5-new-chat"))
    expect(onNewChat).toHaveBeenCalledOnce()
    fireEvent.click(screen.getByRole("button", { name: "Back to conversations" }))
    expect(onStepChange).toHaveBeenCalledWith("list")
    rerender(<ChatV5Layout {...base} compact phone step="list" onStepChange={onStepChange} />)
    expect(screen.getByTestId("sub-bar-title")).toHaveTextContent("Chat")
    expect(screen.queryByRole("button", { name: "Back to conversations" })).toBeNull()
  })
})

describe("V5Composer", () => {
  it("tells the toasts how tall it is, so on a phone they stay above it", () => {
    vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} })
    const height = vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockReturnValue(148)
    const root = document.documentElement
    const { unmount } = render(<V5Composer isStreaming={false}><textarea aria-label="Message" /></V5Composer>)
    expect(root.style.getPropertyValue("--composer-h")).toBe("148px")
    unmount()
    expect(root.style.getPropertyValue("--composer-h")).toBe("")
    height.mockRestore()
    vi.unstubAllGlobals()
    const lifts = [...readFileSync("app/globals.css", "utf8").matchAll(/^ +:root \{ --toast-lift: ([^;]+);/gm)].map((m) => m[1])
    expect(lifts).toEqual([expect.stringContaining("var(--composer-h")])
  })

  it("carries the footer with the model on the right", () => {
    render(<V5Composer agentName="Ledger" modelLabel="Sonnet 4.5" isStreaming={false}><textarea aria-label="Message" /></V5Composer>)
    expect(screen.getByTestId("v5-composer-footer")).toHaveTextContent("Ledger is AI and can make mistakes")
    expect(screen.getByText("Sonnet 4.5")).toBeInTheDocument()
  })

  it("never cuts the AI sentence (C10): the model label truncates first and the footer wraps when narrow", () => {
    render(<V5Composer agentName="Jamie" modelLabel="Claude Haiku 4.5" isStreaming={false}><textarea aria-label="Message" /></V5Composer>)
    const sentence = screen.getByTestId("v5-ai-disclaimer")
    expect(sentence).toHaveTextContent(/^Jamie is AI and can make mistakes$/)
    expect(sentence.className).not.toMatch(/\btruncate\b/)
    expect(screen.getByTestId("v5-composer-footer").className).toMatch(/\bflex-wrap\b/)
    const model = screen.getByTestId("v5-model-label")
    expect(model.className).toMatch(/\btruncate\b/)
    expect(model).toHaveAttribute("title", "Claude Haiku 4.5")
  })

  it("explains a second message during a run instead of dropping it silently", () => {
    const { rerender } = render(<V5Composer agentName="Ledger" isStreaming><textarea aria-label="Message" defaultValue="And Q4?" /></V5Composer>)
    fireEvent.keyDown(screen.getByRole("textbox", { name: "Message" }), { key: "Enter" })
    expect(screen.getByTestId("v5-busy-note")).toHaveTextContent("Ledger is still answering.")
    rerender(<V5Composer agentName="Ledger" isStreaming={false}><textarea aria-label="Message" defaultValue="And Q4?" /></V5Composer>)
    expect(screen.queryByTestId("v5-busy-note")).toBeNull()
  })

  it("Shift+Enter and an empty box say nothing", () => {
    render(<V5Composer isStreaming><textarea aria-label="Message" defaultValue="" /></V5Composer>)
    fireEvent.keyDown(screen.getByRole("textbox"), { key: "Enter" })
    fireEvent.keyDown(screen.getByRole("textbox"), { key: "Enter", shiftKey: true })
    expect(screen.queryByTestId("v5-busy-note")).toBeNull()
  })
})

describe("v5 palette shortcuts", () => {
  it("relabels real palette rows: ⌥0 toggles the panel, ⌥1 opens Artifacts", async () => {
    const { V5_PALETTE_SHORTCUTS } = await import("../v5-slots")
    const { CLIENT_COMMAND_IDS } = await import("../../composer/slash-palette")
    expect(V5_PALETTE_SHORTCUTS).toEqual({ "toggle-drawer": "⌥0", "open-artifacts": "⌥1" })
    for (const id of Object.keys(V5_PALETTE_SHORTCUTS)) expect(CLIENT_COMMAND_IDS).toContain(id)
  })
})
