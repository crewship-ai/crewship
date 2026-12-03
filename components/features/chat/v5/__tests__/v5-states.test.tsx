import { fireEvent, render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"
import { V5InterruptedBlock, V5ModelRetry, V5StoppedLabel, modelRetryText } from "../states/v5-run-states"
import { CREDENTIAL_KEPT_SEND_AGAIN, CREDENTIAL_KEPT_WILL_ANSWER, V5BudgetReached, V5MissingCredential } from "../states/v5-run-blocked"
import { V5AttachmentFailedChip } from "../states/v5-attachment-failed"
import { V5EmptySession } from "../states/v5-empty-session"
import { V5ConnectionLostBar } from "../states/v5-connection-lost"
import { v5RunBlock } from "../states/v5-run-preflight"
import type { ChatRunPreflight } from "../../run-preflight"

describe("v5 run states", () => {
  it("labels a stopped reply", () => {
    render(<V5StoppedLabel />)
    expect(screen.getByTestId("v5-stopped")).toHaveTextContent("Stopped")
  })

  it("says a reply was interrupted and offers Continue; 'saved' only when the server confirmed it", () => {
    const onContinue = vi.fn()
    const { rerender } = render(<V5InterruptedBlock agentName="Ledger" onContinue={onContinue} />)
    expect(screen.getByText("This reply was interrupted before Ledger finished.")).toBeInTheDocument()
    expect(screen.queryByText("Everything above is saved.")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Continue" }))
    expect(onContinue).toHaveBeenCalledOnce()
    rerender(<V5InterruptedBlock agentName="Ledger" partialSaved onContinue={onContinue} />)
    expect(screen.getByText("Everything above is saved.")).toBeInTheDocument()
  })

  it("renders the model retry line from props", () => {
    const retry = { runtime: "Claude Code", reason: "503 · overloaded", retryInSeconds: 4, attempt: 2, maxAttempts: 5 }
    expect(modelRetryText(retry)).toBe("Claude Code can’t reach the model API (503 · overloaded). Retrying in 4 s · attempt 2 of 5")
    render(<V5ModelRetry retry={retry} />)
    expect(screen.getByRole("status")).toHaveTextContent("Retrying in 4 s · attempt 2 of 5")
  })

  it("missing credential: neutral kept sentence by default, the 'answered' one only behind the prop; actions by role", () => {
    const { rerender } = render(<V5MissingCredential agentName="Ledger" crewName="Finance" messageKept canManage />)
    // Title and body on separate lines (reference 07).
    expect(screen.getByText("Ledger can’t run yet")).toBeInTheDocument()
    expect(screen.getByText("Finance has no model credential. Add one, or ask an admin.")).toBeInTheDocument()
    expect(screen.getByText(CREDENTIAL_KEPT_SEND_AGAIN)).toBeInTheDocument()
    expect(screen.getByRole("link", { name: "Add credential" })).toBeInTheDocument()
    rerender(<V5MissingCredential agentName="Ledger" crewName="Finance" messageKept willAnswerAfter canManage={false} onAskAdmin={() => {}} />)
    expect(screen.getByText(CREDENTIAL_KEPT_WILL_ANSWER)).toBeInTheDocument()
    expect(screen.queryByRole("link", { name: "Add credential" })).toBeNull()
    expect(screen.getByRole("button", { name: "Ask an admin" })).toBeInTheDocument()
  })

  it("budget reached: Raise budget for admins, Ask an admin otherwise", () => {
    const { rerender } = render(<V5BudgetReached agentName="Ledger" canManage />)
    expect(screen.getByText("Ledger reached its budget.")).toBeInTheDocument()
    expect(screen.getByRole("link", { name: "Raise budget" })).toBeInTheDocument()
    rerender(<V5BudgetReached agentName="Ledger" canManage={false} onAskAdmin={() => {}} />)
    expect(screen.getByRole("button", { name: "Ask an admin" })).toBeInTheDocument()
  })

  it("reads the preflight in the order a person fixes it", () => {
    const base = { scope: "configured_chat_agent", agent_id: "a", model: "m", payer: { state: "ready", category: "", label: "" }, budgets: [], gate: { configured_mode: "", predicted_mode: "", rule_matches: false, blocking: false, reason: "" }, estimate_usd: null, estimate_state: "unknown", constraints: [] } satisfies ChatRunPreflight as ChatRunPreflight
    expect(v5RunBlock(undefined)).toBeNull()
    expect(v5RunBlock({ ...base, budgets: [] })).toBeNull()
    expect(v5RunBlock({ ...base, payer: { ...base.payer, state: "missing" }, gate: { ...base.gate, blocking: true } })).toBe("missing_credential")
    expect(v5RunBlock({ ...base, budgets: [{ id: "b", scope: "crew", window: "month", mode: "hard", state: "exceeded" }] })).toBe("budget_reached")
    expect(v5RunBlock({ ...base, gate: { ...base.gate, blocking: true } })).toBe("approval")
  })

  it("attachment failed chip: Retry and Remove", () => {
    const onRetry = vi.fn(); const onRemove = vi.fn()
    render(<V5AttachmentFailedChip name="Q3.xlsx" onRetry={onRetry} onRemove={onRemove} />)
    fireEvent.click(screen.getByRole("button", { name: "Retry Q3.xlsx" }))
    fireEvent.click(screen.getByRole("button", { name: "Remove Q3.xlsx" }))
    expect(onRetry).toHaveBeenCalledOnce()
    expect(onRemove).toHaveBeenCalledOnce()
  })

  it("new empty session: greeting, description and at most three suggestions", () => {
    const onPick = vi.fn()
    render(<V5EmptySession agent={{ name: "Ledger", slug: "ledger", description: "Keeps the books." }} suggestions={["One", "Two", "Three", "Four"]} onPick={onPick} />)
    expect(screen.getByRole("heading", { name: "What should Ledger work on?" })).toBeInTheDocument()
    expect(screen.getByText("Keeps the books.")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Four" })).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Two" }))
    expect(onPick).toHaveBeenCalledWith("Two")
  })

  it("connection lost bar with Retry now", () => {
    const onRetry = vi.fn()
    render(<V5ConnectionLostBar onRetry={onRetry} />)
    expect(screen.getByText("Connection lost. Reconnecting…")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Retry now" }))
    expect(onRetry).toHaveBeenCalledOnce()
  })
})

describe("BACKEND-2 lines", () => {
  it("names the runtime and says only what the runtime told", async () => {
    const { modelRetryInfo } = await import("../states/v5-model-retry-live")
    const { modelRetryText } = await import("../states/v5-run-states")
    const now = new Date("2026-12-02T10:00:00Z")
    expect(modelRetryText(modelRetryInfo({ runtime: "opencode", attempt: 3, maxAttempts: 0, reason: "retrying", status: 0, retryAt: new Date("2026-12-02T10:00:04Z") }, now)))
      .toBe("OpenCode can’t reach the model API (retrying). Retrying in 4 s · attempt 3")
    expect(modelRetryText(modelRetryInfo({ runtime: "codex", attempt: 0, maxAttempts: 0, reason: "reconnecting", status: 0 }, now)))
      .toBe("Codex can’t reach the model API (reconnecting). Retrying now")
  })
})
