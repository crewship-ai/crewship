import { useState } from "react"
import { fireEvent, render, screen, within } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"
import { AgentModelSettings } from "../agent-model-settings"
import { initialAgentDraft, type AgentDraft } from "../types"

vi.mock("../../canvas/config-model", () => ({ ConfigModel: ({ value }: { value: string }) => <div data-testid="model">{value}</div> }))

function Harness({ initial }: { initial?: Partial<AgentDraft> }) {
  const [draft, setDraft] = useState<AgentDraft>({ ...initialAgentDraft(null), cliAdapter: "CLAUDE_CODE" as const, ...initial })
  return <><AgentModelSettings draft={draft} setDraft={setDraft} workspaceId="ws1" /><output data-testid="draft">{JSON.stringify(draft)}</output></>
}
const draft = () => JSON.parse(screen.getByTestId("draft").textContent || "{}")

describe("Agent model settings", () => {
  it("switches provider, runner and model together when selecting OpenAI", () => {
    render(<Harness />)
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Model provider" })).getByRole("radio", { name: "OpenAI" }))
    expect(draft()).toMatchObject({ cliAdapter: "CODEX_CLI", llmProvider: "OPENAI" })
    expect(draft().llmModel).not.toContain("claude")
    expect(draft().llmModel).not.toBe("")
  })

  it("offers only the runners that can run the provider's models", () => {
    render(<Harness />)
    const runners = within(screen.getByRole("radiogroup", { name: "Agent runner" })).getAllByRole("radio").map((r) => r.textContent)
    expect(runners).toHaveLength(2)
    expect(runners[0]).toMatch(/^Claude Code/)
    expect(runners[1]).toMatch(/^OpenCode/)
  })

  it("leaves OpenCode for a provider OpenCode cannot run", () => {
    render(<Harness initial={{ cliAdapter: "OPENCODE" }} />)
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Model provider" })).getByRole("radio", { name: "Cursor" }))
    expect(draft()).toMatchObject({ llmProvider: "CURSOR", cliAdapter: "CURSOR_CLI" })
    expect(screen.queryByRole("radiogroup", { name: "Agent runner" })).toBeNull()
    expect(screen.getByText(/set by Cursor/)).toBeInTheDocument()
  })

  it("keeps OpenCode when changing its provider and converts minutes only at the API boundary", () => {
    render(<Harness />)
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Agent runner" })).getByRole("radio", { name: /^OpenCode/ }))
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Model provider" })).getByRole("radio", { name: "OpenAI" }))
    fireEvent.click(screen.getByRole("radio", { name: "Set a limit" }))
    fireEvent.change(screen.getByLabelText("Limit in minutes"), { target: { value: "15" } })
    expect(draft()).toMatchObject({ cliAdapter: "OPENCODE", llmProvider: "OPENAI", timeoutSeconds: 900 })
  })

  it("has no run time limit until one is set, and can go back to none", () => {
    render(<Harness />)
    const limit = within(screen.getByRole("radiogroup", { name: "Run time limit" }))
    expect(draft().timeoutSeconds).toBe(0)
    expect(limit.getByRole("radio", { name: "No limit" })).toHaveAttribute("aria-checked", "true")
    expect(screen.getByText(/Routine steps still stop after 30 minutes unless the routine sets its own time\./)).toBeInTheDocument()
    expect(screen.queryByLabelText("Limit in minutes")).toBeNull()
    fireEvent.click(limit.getByRole("radio", { name: "Set a limit" }))
    expect(screen.getByLabelText("Limit in minutes")).toHaveValue(30)
    // An emptied field is not "no limit".
    fireEvent.change(screen.getByLabelText("Limit in minutes"), { target: { value: "" } })
    expect(draft().timeoutSeconds).toBe(60)
    fireEvent.change(screen.getByLabelText("Limit in minutes"), { target: { value: "480" } })
    expect(draft().timeoutSeconds).toBe(28800)
    fireEvent.click(limit.getByRole("radio", { name: "No limit" }))
    expect(draft().timeoutSeconds).toBe(0)
  })

  it("shows the limit an agent already has", () => {
    render(<Harness initial={{ timeoutSeconds: 5400 }} />)
    expect(screen.getByRole("radio", { name: "Set a limit" })).toHaveAttribute("aria-checked", "true")
    expect(screen.getByLabelText("Limit in minutes")).toHaveValue(90)
  })

  it.each([
    ["OpenCode Go", "OPENCODE_GO", "opencode-go/"],
    ["OpenCode Zen", "OPENCODE", "opencode/"],
    ["Z.AI Coding Plan", "ZAI_CODING_PLAN", "zai-coding-plan/"],
  ])("selects the correct runner and billing namespace for %s", (label, provider, prefix) => {
    render(<Harness />)
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Model provider" })).getByRole("radio", { name: label }))
    expect(draft()).toMatchObject({ cliAdapter: "OPENCODE", llmProvider: provider })
    expect(draft().llmModel.startsWith(prefix)).toBe(true)
    expect(screen.queryByRole("radiogroup", { name: "Agent runner" })).toBeNull()
    expect(screen.getByText(new RegExp(`set by ${label}`))).toBeInTheDocument()
  })

  it("supports arrow-key selection with a single radio tab stop", () => {
    render(<Harness />)
    const group = screen.getByRole("radiogroup", { name: "Model provider" })
    const anthropic = within(group).getByRole("radio", { name: "Anthropic" })
    anthropic.focus()
    fireEvent.keyDown(anthropic, { key: "ArrowRight" })
    expect(within(group).getByRole("radio", { name: "OpenAI" })).toHaveFocus()
    expect(draft()).toMatchObject({ llmProvider: "OPENAI", cliAdapter: "CODEX_CLI" })
    expect(within(group).getAllByRole("radio").filter(radio => radio.tabIndex === 0)).toHaveLength(1)
  })

  it("keeps a custom model id when the runner changes but the provider does not (#5376)", () => {
    render(<Harness initial={{ llmProvider: "OPENAI", cliAdapter: "CODEX_CLI", llmModel: "gpt-7-preview" }} />)
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Agent runner" })).getByRole("radio", { name: /^OpenCode/ }))
    expect(draft()).toMatchObject({ cliAdapter: "OPENCODE", llmProvider: "OPENAI", llmModel: "gpt-7-preview" })
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Model provider" })).getByRole("radio", { name: "OpenAI" }))
    expect(draft().llmModel).toBe("gpt-7-preview")
  })

  it("replaces a custom model id when the provider changes", () => {
    render(<Harness initial={{ llmProvider: "OPENAI", cliAdapter: "CODEX_CLI", llmModel: "gpt-7-preview" }} />)
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Model provider" })).getByRole("radio", { name: "Anthropic" }))
    expect(draft()).toMatchObject({ llmProvider: "ANTHROPIC", cliAdapter: "CLAUDE_CODE" })
    expect(draft().llmModel).toBe("claude-sonnet-5-5")
  })
})
