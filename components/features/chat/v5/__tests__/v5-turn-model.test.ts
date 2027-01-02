import { readFileSync } from "node:fs"
import { describe, expect, it } from "vitest"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"
import { activityRows, endOfTurnMeta, isInterruptedTurn, isStoppedTurn, liveMeta, liveStatusLabel, replyText, reportedTokens, WAIT_STATUSES } from "../thread/v5-turn-model"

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

  it("reads only explicit memory decisions on a finished activity from the right tool", () => {
    const cap = JSON.stringify({ rejected: true, kind: "cap", detail: { current_entries: "private" } })
    const unknown = JSON.stringify({ error_code: "memory_mutation_unknown", reason: "private" })
    const row = (name: string, output: string) => activityRows(turn([
      part({ id: "p", type: "activity", activity: { kind: "tool", name, state: "failed", output } }),
    ]))[0]
    expect(row("memory.write", cap).label).toBe("This write exceeded the memory limit")
    expect(row("crewship-memory_memory_append_daily", JSON.stringify({ content: [{ type: "text", text: unknown }] })))
      .toMatchObject({ label: "This write is unconfirmed", state: "unknown" })
    const block = { type: "text", text: cap }
    for (const other of [
      row("mcp__other__memory_write", cap), row("memory.read", unknown),
      row("memory.write", "Not saved: memory full"), row("memory.write", '{"kind":"cap"}'),
      row("memory.write", '{"rejected":true,"kind":"scrubber"}'),
      row("memory.write", JSON.stringify({ content: [block, { type: "text", text: unknown }] })),
      row("memory.write", JSON.stringify({ isError: false, content: [block] })),
      row("memory.write", '{"tool":"memory.append_daily","error_code":"memory_mutation_unknown"}'),
      row("memory.write", '{"rejected":true,"kind":"cap","code":"memory_mutation_unknown"}'),
    ]) {
      expect(other.label).not.toContain("This write")
      expect(other.state).toBe("failed")
    }
  })

  it("fails a Codex retry the host refuses with a conflict or an error, without a limit label or detail", () => {
    const envelope = (body: Record<string, unknown>) => JSON.stringify({ isError: true, structured_content: null, content: [{ type: "text", text: JSON.stringify(body) }] })
    const call = (id: string) => part({ id, type: "tool_call", metadata: { tool_name: "mcp__crewship-memory__memory_write", tool_id: id } })
    const result = (id: string, body: Record<string, unknown>) => part({ id: `${id}-r`, type: "tool_result", content: envelope(body), metadata: { tool_id: id } })
    for (const conflict of ["memory_conflict", "operation_conflict", undefined]) {
      const rows = activityRows(turn([
        call("first"), result("first", { error_code: "memory_mutation_unknown", reason: "private" }),
        // undefined: the host's 500, {"error":"memory mutation failed"} with no code.
        call("retry"), result("retry", conflict ? { error_code: conflict, reason: "private conflict" } : { error: "memory mutation failed" }),
      ]))
      expect(rows.map((r) => r.id)).toEqual(["first", "retry"])
      expect(rows[0]).toMatchObject({ label: "This write is unconfirmed", state: "unknown" })
      expect(rows[1].state).toBe("failed")
      expect(rows[1].label).not.toContain("This write")
      expect(rows[1].detail).toBeUndefined()
    }
  })

  it("does not attribute an adjacent result without a matching ID", () => {
    const rows = activityRows(turn([
      part({ id: "a", type: "tool_call", metadata: { tool_name: "memory.write", tool_id: "a" } }),
      part({ id: "r", type: "tool_result", content: '{"rejected":true,"kind":"cap"}', metadata: { is_error: true } }),
    ]))
    expect(rows[0].label).not.toContain("This write")
    expect(rows[0].detail).toBeUndefined()
  })

  it("says what the agent is doing now while it runs", () => {
    const live = turn(read("a", "notes.md", false), { isStreaming: true })
    expect(liveStatusLabel(live)).toBe("Reading notes.md…")
    expect(liveStatusLabel(undefined)).toBe("Working on it…")
    expect(liveStatusLabel(turn([part({ id: "x", type: "text", content: "Hi" })], { isStreaming: true }))).toBe("Working on it…")
  })

  it("says why a start waits, and stops saying it once the work begins", () => {
    const status = (content: string) => part({ id: "s", type: "status", content })
    const label = (...parts: TurnPart[]) => liveStatusLabel(turn(parts, { isStreaming: true }))
    for (const wait of ["Waiting for host capacity — memory is in use; waiting 2m0s so far", ...WAIT_STATUSES.slice(1)]) {
      expect(label(status(wait))).toBe(wait)
      expect(label(status(wait), part({ id: "x", type: "text", content: "Hi" }))).toBe("Working on it…")
      expect(label(status(wait), ...read("a", "notes.md", false))).toBe("Reading notes.md…")
    }
    for (const internal of ["Container ready", "Starting agent...", "thinking_tokens", "task_progress"]) {
      expect(label(status(internal))).toBe("Working on it…")
    }
  })

  it("uses the words the server sends", () => {
    const server = readFileSync("internal/chatbridge/bridge.go", "utf8")
    const sink = server.slice(server.indexOf("func capacityHoldSink("), server.indexOf("func (b *Bridge) crewStarter()"))
    for (const wait of WAIT_STATUSES) expect(sink).toContain(`"${wait}`)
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

  it("copies text that arrived in pieces as it was written, with no break", () => {
    const text = (id: string, content: string) => part({ id, type: "text", content })
    expect(replyText(turn([text("a", "hello "), text("b", "world")]))).toBe("hello world")
    expect(replyText(turn([text("a", "hello "), part({ id: "s", type: "status", content: "Working" }), text("b", "world")]))).toBe("hello world")
    expect(replyText(turn([text("a", "hello "), part({ id: "g", type: "activity", content: "Read", parent_tool_call_id: "agent" }), text("b", "world")]))).toBe("hello world")
    expect(replyText(turn([text("a", "One.\n"), part({ id: "t", type: "thinking", content: "" }), text("b", "\nTwo"), text("c", " more")]))).toBe("One.\n\nTwo more")
  })
})
