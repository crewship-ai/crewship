import { fireEvent, render, renderHook, screen, waitFor } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import type { ChatTurn } from "@/hooks/use-chat"
import type { ContextReport } from "@/lib/chat-v5-api"

const { apiFetch } = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch }))

import { answerVersionChains, useAnswerVersions, versionsReadKey, type VersionedMessage } from "../thread/use-answer-versions"
import { V5VersionSwitch } from "../thread/v5-version-switch"
import { SUMMARY_DIVIDER_TEXT, V5SummaryDivider, summaryDividerIndex } from "../thread/v5-summary-divider"
import { V5ContextMeter, contextMeterText, formatTokens } from "../composer/v5-context-meter"
import { parseContextReport } from "@/lib/chat-v5-api"

const ts = "2026-12-02T10:00:00Z"
const msg = (id: string, role: string, run_id?: string, superseded?: VersionedMessage["superseded"]): VersionedMessage =>
  ({ id, role, content: id, ts, run_id, ...(superseded ? { superseded } : {}) })
const report = (extra: Partial<ContextReport> = {}): ContextReport => ({
  history_messages: 18, summarized_messages: 2, dropped_messages: 0, summarized: true, summary_available: true,
  history_tokens: 4100, history_budget_tokens: 18000, prompt_tokens: 9200, window_tokens: 200000, model: "m", measured_tokens: 0, measured_scope: "", ...extra,
})
const turn = (id: string, role: ChatTurn["role"], runId?: string): ChatTurn => ({ id, role, runId, parts: [], timestamp: new Date(ts), isStreaming: false } as ChatTurn)
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })

beforeEach(() => { apiFetch.mockReset() })

describe("answer versions (V8)", () => {
  it("chains answer-again replacements back from the live answer, oldest first", () => {
    const chains = answerVersionChains([
      msg("q", "user"),
      msg("a1", "assistant", "r1", { reason: "answer_again", by_run_id: "r2" }),
      msg("a2", "assistant", "r2", { reason: "answer_again", by_run_id: "r3" }),
      msg("a3", "assistant", "r3"),
    ])
    expect(chains.get("r3")?.map((m) => m.id)).toEqual(["a1", "a2"])
    expect(chains.size).toBe(1)
  })

  it("leaves out answers an edit replaced: their question is gone", () => {
    const chains = answerVersionChains([
      msg("q1", "user", undefined, { reason: "edit", by_run_id: "r2" }),
      msg("a1", "assistant", "r1", { reason: "edit", by_run_id: "r2" }),
      msg("q2", "user"),
      msg("a2", "assistant", "r2"),
    ])
    expect(chains.size).toBe(0)
  })

  it("chains the replaced answers alone onto the live runs of the thread", () => {
    // A ?versions=superseded read: the live a3 is not in it, the thread has it.
    const chains = answerVersionChains([
      msg("a1", "assistant", "r1", { reason: "answer_again", by_run_id: "r2" }),
      msg("a2", "assistant", "r2", { reason: "answer_again", by_run_id: "r3" }),
    ], ["r3", "r9"])
    expect(chains.get("r3")?.map((m) => m.id)).toEqual(["a1", "a2"])
    expect(chains.size).toBe(1)
    expect(answerVersionChains([msg("a1", "assistant", "r1", { reason: "answer_again", by_run_id: "r2" })]).size).toBe(0)
  })

  it("reads only the replaced answers, not the whole conversation again", async () => {
    apiFetch.mockResolvedValueOnce(json(200, { messages: [msg("a1", "assistant", "r1", { reason: "answer_again", by_run_id: "r2" })] }))
    const turns = [turn("q", "user"), turn("a2", "assistant", "r2")]
    const { result } = renderHook(() => useAnswerVersions({ sessionId: "c1", workspaceId: "w1", turns, isStreaming: false, enabled: true }))
    await waitFor(() => expect(result.current.get("r2")?.map((t) => t.id)).toEqual(["a1"]))
    expect(apiFetch).toHaveBeenCalledTimes(1)
    expect(apiFetch).toHaveBeenCalledWith("/api/v1/chats/c1/messages?workspace_id=w1&versions=superseded")
  })

  it("re-reads only on open and when the newest answer was replaced without a new question", () => {
    expect(versionsReadKey([turn("q", "user"), turn("a", "assistant", "r1")])).toEqual({ questions: 1, lastRun: "r1" })
  })

  it("switches versions with ‹ › and says which one is shown", () => {
    const onSelect = vi.fn()
    render(<V5VersionSwitch index={1} count={2} onSelect={onSelect} />)
    expect(screen.getByTestId("v5-version-switch")).toHaveTextContent("2 / 2")
    expect(screen.getByRole("button", { name: "Next version" })).toBeDisabled()
    fireEvent.click(screen.getByRole("button", { name: "Previous version" }))
    expect(onSelect).toHaveBeenCalledWith(0)
  })

  it("draws nothing for a single version", () => {
    const { container } = render(<V5VersionSwitch index={0} count={1} onSelect={vi.fn()} />)
    expect(container).toBeEmptyDOMElement()
  })
})

describe("summary divider (V13)", () => {
  it("sits before the first message the agent reads in full", () => {
    const turns = [turn("q1", "user"), turn("a1", "assistant"), turn("s", "system"), turn("q2", "user"), turn("a2", "assistant")]
    expect(summaryDividerIndex(turns, report({ summarized_messages: 2 }))).toBe(3)
    expect(summaryDividerIndex(turns, report({ summarized_messages: 9 }))).toBe(0)
    expect(summaryDividerIndex(turns, report({ summarized: false }))).toBeNull()
    expect(summaryDividerIndex(turns, null)).toBeNull()
  })

  it("opens the kept summary on request", async () => {
    apiFetch.mockResolvedValueOnce(json(200, { available: true, summary: "They agreed on a red zeppelin.", summarized_messages: 2 }))
    render(<V5SummaryDivider target={{ agentId: "a1", chatId: "c1", workspaceId: "w1" }} report={report()} />)
    fireEvent.click(screen.getByRole("button", { name: new RegExp(SUMMARY_DIVIDER_TEXT) }))
    expect(apiFetch).toHaveBeenCalledWith("/api/v1/agents/a1/chats/c1/context-summary?workspace_id=w1")
    expect(await screen.findByTestId("v5-summary-text")).toHaveTextContent("They agreed on a red zeppelin.")
    expect(screen.getByRole("button", { name: new RegExp(SUMMARY_DIVIDER_TEXT) })).toHaveAttribute("aria-expanded", "true")
  })

  it("says so when the summary was withheld", async () => {
    apiFetch.mockResolvedValueOnce(json(200, { available: false }))
    render(<V5SummaryDivider target={{ agentId: "a1", chatId: "c1" }} report={report()} />)
    fireEvent.click(screen.getByRole("button"))
    await waitFor(() => expect(screen.getByText("The summary is not available.")).toBeInTheDocument())
  })

  it("is a plain divider when no summary was kept", () => {
    render(<V5SummaryDivider target={{ agentId: "a1", chatId: "c1" }} report={report({ summary_available: false })} />)
    expect(screen.getByTestId("v5-summary-divider")).toHaveTextContent(SUMMARY_DIVIDER_TEXT)
    expect(screen.queryByRole("button")).toBeNull()
  })
})

describe("context meter (V14)", () => {
  it("shows the share of the window and spells it out", () => {
    render(<V5ContextMeter report={report()} />)
    const meter = screen.getByTestId("v5-context-meter")
    expect(meter).toHaveTextContent("5% of memory used")
    expect(meter).toHaveAccessibleName("About 9.2k of 200k tokens of context (5%). Older messages are summarised for the agent. Estimated from the last run.")
  })

  it("shows the token estimate when the window is unknown, and nothing without a report", () => {
    expect(contextMeterText(report({ window_tokens: 0, summarized: false }))).toBe("About 9.2k tokens of context. The model's window size is not known, so there is no percentage. Estimated from the last run.")
    // No window: the meter shows the token count in an empty ring, never a percentage.
    const unknown = render(<V5ContextMeter report={report({ window_tokens: 0, summarized: false, measured_tokens: 41000, measured_scope: "call" })} />)
    const meter = unknown.getByTestId("v5-context-meter")
    expect(meter).toHaveTextContent(/^41k$/)
    expect(meter.textContent).not.toContain("%")
    expect(meter.querySelectorAll("circle")).toHaveLength(1)
    expect(meter).toHaveAccessibleName("41k tokens of context. The model's window size is not known, so there is no percentage. Measured on the model's last call.")
    unknown.unmount()
    const { container } = render(<V5ContextMeter report={null} />)
    expect(container).toBeEmptyDOMElement()
    expect(formatTokens(640)).toBe("640")
    expect(formatTokens(12000)).toBe("12k")
  })

  it("prefers the runtime's per-call figure over the estimate, and keeps the estimate for a Codex turn sum", () => {
    expect(contextMeterText(report({ measured_tokens: 50000, measured_scope: "call", summarized: false }))).toBe("50k of 200k tokens of context (25%). Measured on the model's last call.")
    expect(contextMeterText(report({ measured_tokens: 50000, measured_scope: "turn", summarized: false }))).toBe("About 9.2k of 200k tokens of context (5%). Estimated from the last run.")
    expect(parseContextReport({ prompt_tokens: 10, measured_tokens: 30, measured_scope: "call" })).toMatchObject({ measured_tokens: 30, measured_scope: "call" })
    expect(parseContextReport({ prompt_tokens: 10, measured_scope: "other" })).toMatchObject({ measured_tokens: 0, measured_scope: "" })
  })

  it("parses a report from event metadata and rejects other values", () => {
    expect(parseContextReport({ prompt_tokens: 10, window_tokens: 100, summarized: true })).toMatchObject({ prompt_tokens: 10, window_tokens: 100, summarized: true, history_messages: 0 })
    expect(parseContextReport({ foo: 1 })).toBeNull()
    expect(parseContextReport(null)).toBeNull()
  })
})
