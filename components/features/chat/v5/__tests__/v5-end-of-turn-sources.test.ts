import { act, renderHook } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"

const socket = vi.hoisted(() => ({ message: (_value: unknown) => {}, send: vi.fn() }))
vi.mock("@/hooks/use-websocket", () => ({
  useWebSocket: (options: { onMessage: (value: unknown) => void }) => { socket.message = options.onMessage; return { status: "connected", send: socket.send } },
  encodedByteLength: (s: string) => new TextEncoder().encode(s).length, WS_MAX_OUTBOUND_FRAME_BYTES: 65536,
}))
vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...(await importOriginal<object>()), apiFetch: vi.fn() }))

import { apiFetch } from "@/lib/api-fetch"
import { messagesToTurns, useChat, type ChatMessage } from "@/hooks/use-chat"
import { loadChatHistory, withRunResult, type HistoryMessage } from "@/hooks/use-chat-history"
import { activityRows, endOfTurnMeta } from "../thread/v5-turn-model"

/** The result metadata as internal/chatbridge streams and saves it (Claude Code, Haiku). */
const RESULT_META = {
  run_id: "run-1", trigger_message_id: "m-user",
  subtype: "success", model: "claude-haiku-4-5", duration_ms: 15_000, total_cost_usd: 0.04,
  usage: { input_tokens: 12, cache_creation_input_tokens: 300, cache_read_input_tokens: 900, output_tokens: 40 },
  steps: 3, retries: 1,
}

/** As chat-panel maps a history message for loadHistory. */
const toChatMessage = (m: HistoryMessage): ChatMessage => ({
  id: m.id, role: m.role as ChatMessage["role"], content: m.content, parts: m.parts, runId: m.run_id, timestamp: new Date(m.ts), metadata: m.metadata,
})

afterEach(() => { vi.mocked(apiFetch).mockReset() })

describe("V6 end-of-reply line, history path", () => {
  it("reads the saved run_results after a reload", async () => {
    vi.mocked(apiFetch).mockResolvedValue(new Response(JSON.stringify({ messages: [
      { id: "m-user", role: "user", content: "Confirm the order review", ts: "2026-12-03T10:00:00Z" },
      { id: "m-reply", role: "assistant", content: "Confirmed.", run_id: "run-1", ts: "2026-12-03T10:00:15Z",
        parts: [{ type: "text", content: "Confirmed." }],
        run_results: [{ type: "result", content: "Confirmed.", metadata: RESULT_META }] },
    ] }), { status: 200 }))
    const read = await loadChatHistory({ sessionSegment: "s", workspaceId: "w", sourceWasConfirmed: () => true, isCancelled: () => false, attempts: 1 })
    expect(read?.kind).toBe("ok")
    const turns = messagesToTurns(read!.kind === "ok" ? read!.messages.map(toChatMessage) : [])
    const reply = turns.at(-1)!
    expect(endOfTurnMeta(reply)).toContain("15 s · 3 steps · 1 retry")
    // The result text is not drawn a second time.
    expect(reply.parts.filter((part) => part.type === "text")).toHaveLength(1)
  })

  it("leaves messages without a saved result or without parts as they were", () => {
    const plain: HistoryMessage = { id: "a", role: "assistant", content: "x", ts: "2026-12-03T10:00:00Z", parts: [{ type: "text", content: "x" }] }
    expect(withRunResult(plain)).toBe(plain)
    const legacy: HistoryMessage = { id: "b", role: "assistant", content: "x", ts: "2026-12-03T10:00:00Z", run_results: [{ type: "result", content: "", metadata: RESULT_META }] }
    expect(withRunResult(legacy)).toBe(legacy)
  })
})

describe("V6 end-of-reply line, live path", () => {
  it.each(["Claude", "Codex"])("matches the live %s memory result by tool_use_id before the turn ends", (adapter) => {
    const hook = renderHook(() => useChat({ sessionId: "s", wsUrl: "ws://test", getToken: async () => null }))
    act(() => hook.result.current.loadHistory([]))
    const name = adapter === "Codex" ? "crewship-memory.memory.write" : "mcp__crewship-memory__memory_write"
    const cap = '{"rejected":true,"kind":"cap","message":"private"}'
    const frame = (seq: number, type: string, content: string, metadata: Record<string, unknown>) =>
      act(() => socket.message({ type: "chat_event", channel: "session:s", seq, payload: { type, content, metadata: { run_id: "run-1", ...metadata } } }))
    const call = { tool_name: name, tool_id: "call" }
    if (adapter === "Codex") {
      frame(1, "tool_call", name, { ...call, transport: "mcp", mcp_server: "crewship-memory", mcp_tool: "memory.write" })
      const content = [{ type: "text", text: cap }]
      frame(2, "tool_result", JSON.stringify({ content, structured_content: null, isError: true }), { tool_use_id: "call", transport: "mcp" })
    } else {
      frame(1, "tool_call", name, call)
      frame(2, "tool_result", cap, { tool_use_id: "call", is_error: true })
    }
    const live = hook.result.current.turns.at(-1)!
    expect(live.isStreaming).toBe(true)
    const [row] = activityRows(live)
    expect(row).toMatchObject({ label: "This write exceeded the memory limit", state: "failed" })
    expect(row.detail).toBeUndefined()
  })

  it("reads the result frame the server streams, and keeps it after the history reload", () => {
    const hook = renderHook(() => useChat({ sessionId: "s", wsUrl: "ws://test", getToken: async () => null }))
    act(() => hook.result.current.loadHistory([]))
    // chatbridge streamFn frames: {type, content, metadata{run_id, trigger_message_id, …}} on session:s, with a transport seq.
    const frame = (seq: number, type: string, content: string, metadata: Record<string, unknown> = {}) =>
      act(() => socket.message({ type: "chat_event", channel: "session:s", seq, payload: { type, content, metadata: { run_id: "run-1", trigger_message_id: "m-user", ...metadata } } }))
    frame(1, "text", "Confirmed.")
    frame(2, "result", "Confirmed.", RESULT_META)
    frame(3, "done", "")
    const live = hook.result.current.turns.at(-1)!
    expect(live.role).toBe("assistant")
    expect(endOfTurnMeta(live)).toContain("15 s · 3 steps · 1 retry")

    // The reload after done swaps in the saved message, which now carries its result.
    const saved = withRunResult({ id: "m-reply", role: "assistant", content: "Confirmed.", run_id: "run-1", ts: "2026-12-03T10:00:15Z",
      parts: [{ type: "text", content: "Confirmed." }], run_results: [{ type: "result", content: "Confirmed.", metadata: RESULT_META }] })
    act(() => hook.result.current.loadHistory([
      { id: "m-user", role: "user", content: "Confirm the order review", timestamp: new Date("2026-12-03T10:00:00Z") },
      toChatMessage(saved),
    ]))
    expect(endOfTurnMeta(hook.result.current.turns.at(-1)!)).toContain("15 s · 3 steps · 1 retry")
  })
})
