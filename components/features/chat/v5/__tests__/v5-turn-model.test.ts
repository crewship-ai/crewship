import { describe, expect, it } from "vitest"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"
import { activityRows, endOfTurnMeta, isInterruptedTurn, isStoppedTurn, liveMeta, liveStatusLabel, replyText, reportedTokens } from "../thread/v5-turn-model"

const at = new Date("2026-12-02T10:00:00Z")
const part = (p: Partial<TurnPart> & Pick<TurnPart, "id" | "type">): TurnPart => ({ content: "", timestamp: at, ...p })
const read = (id: string, file: string, done = true): TurnPart[] => [
  part({ id, type: "tool_call", content: "Read", metadata: { tool_name: "Read", tool_id: id, input: { file_path: `/work/${file}` } } }),
  ...(done ? [part({ id: `${id}-r`, type: "tool_result", content: "rows: 42", metadata: { tool_id: id } })] : []),
]
const turn = (parts: TurnPart[], extra: Partial<ChatTurn> = {}): ChatTurn => ({ id: "t1", role: "assistant", parts, timestamp: at, ...extra } as ChatTurn)

describe("v5 turn model", () => {
  it("lists every tool step as a quiet row, past tense once finished", () => {
    const rows = activityRows(turn([...read("a", "Loan book.xlsx"), ...read("b", "notes.md")]))
    expect(rows.map((r) => r.label)).toEqual(["Read the workbook", "Read notes.md"])
    expect(rows.every((r) => r.state !== "running")).toBe(true)
    expect(rows[0].detail).toBe("rows: 42")
  })

  it("says what the agent is doing now while it runs", () => {
    const live = turn(read("a", "notes.md", false), { isStreaming: true })
    expect(liveStatusLabel(live)).toBe("Reading notes.md…")
    expect(liveStatusLabel(undefined)).toBe("Working on it…")
    expect(liveStatusLabel(turn([part({ id: "x", type: "text", content: "Hi" })], { isStreaming: true }))).toBe("Working on it…")
  })

  it("puts elapsed seconds and reported tokens on the working line", () => {
    expect(liveMeta(8_000, 308)).toBe("8 s · 308 tokens")
    expect(liveMeta(8_000)).toBe("8 s")
    expect(liveMeta(3_000, 1_500)).toBe("3 s · 1.5k tokens")
  })

  it("draws the end-of-turn line from the run result, leaving out what was not reported", () => {
    const result = part({ id: "r", type: "result", metadata: { model: "claude-sonnet-4-5", duration_ms: 12_000, usage: { input_tokens: 1000, output_tokens: 234 }, total_cost_usd: 0.042 } })
    const line = endOfTurnMeta(turn([result]))
    expect(line).toMatch(/12 s · 1\.2k tokens · \$0\.04$/)
    expect(reportedTokens(turn([result]))).toBe(1234)
    expect(endOfTurnMeta(turn([part({ id: "r", type: "result", metadata: {} })]))).toBeNull()
    expect(endOfTurnMeta(turn([]))).toBeNull()
  })

  it("adds steps and model retries the run reports, and hides them when absent or zero", () => {
    const meta = { duration_ms: 15_000, total_cost_usd: 0.04 }
    expect(endOfTurnMeta(turn([part({ id: "r", type: "result", metadata: { ...meta, steps: 3, retries: 2 } })]))).toBe("15 s · 3 steps · 2 retries · $0.04")
    expect(endOfTurnMeta(turn([part({ id: "r", type: "result", metadata: { ...meta, steps: 1, retries: 1 } })]))).toBe("15 s · 1 step · 1 retry · $0.04")
    expect(endOfTurnMeta(turn([part({ id: "r", type: "result", metadata: { ...meta, steps: 0, retries: "x" } })]))).toBe("15 s · $0.04")
  })

  it("tells Stopped (metadata.interrupted or cancelled) from Interrupted (restart)", () => {
    expect(isStoppedTurn(turn([], { metadata: { interrupted: true } }))).toBe(true)
    expect(isStoppedTurn(turn([], { turnState: "cancelled" }))).toBe(true)
    expect(isStoppedTurn(turn([], { turnState: "cancelled", isStreaming: true }))).toBe(false)
    expect(isInterruptedTurn(turn([], { turnState: "interrupted" }))).toBe(true)
    expect(isInterruptedTurn(turn([], { turnState: "interrupted", metadata: { interrupted: true } }))).toBe(false)
    expect(isStoppedTurn(turn([], { turnState: "completed" }))).toBe(false)
  })

  it("copies only the reply text", () => {
    expect(replyText(turn([part({ id: "a", type: "text", content: "One " }), ...read("b", "x.md"), part({ id: "c", type: "text", content: "two" })]))).toBe("One\n\ntwo")
  })
})
