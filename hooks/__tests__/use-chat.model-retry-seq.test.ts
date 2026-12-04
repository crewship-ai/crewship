import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"
const socket = vi.hoisted(() => ({ message: (_value: unknown) => {}, connect: () => {}, send: vi.fn() }))
vi.mock("@/hooks/use-websocket", () => ({
  useWebSocket: (options: { onMessage: (value: unknown) => void; onConnect: () => void }) => {
    socket.message = options.onMessage; socket.connect = options.onConnect
    return { status: "connected", send: socket.send, disconnect: vi.fn(), reconnect: vi.fn() }
  },
  encodedByteLength: (s: string) => new TextEncoder().encode(s).length,
  WS_MAX_OUTBOUND_FRAME_BYTES: 65536,
}))
import { useChat, type ChatMessage } from "../use-chat"

beforeEach(() => {
  vi.useFakeTimers()
  vi.stubGlobal("requestAnimationFrame", vi.fn(() => 1))
  vi.stubGlobal("cancelAnimationFrame", vi.fn())
  socket.send.mockClear()
})
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

const question: ChatMessage = { id: "u1", role: "user", content: "Run ten slow steps", timestamp: new Date("2026-12-03T22:03:15Z") }
const frame = (value: Record<string, unknown>) => act(() => socket.message({ channel: "session:s", ...value }))
const event = (seq: number, type: string, content = "", metadata: Record<string, unknown> = {}) =>
  frame({ type: "chat_event", seq, payload: { type, content, metadata } })
const retry = (seq: number, attempt: number) =>
  event(seq, "model_retry", "", { runtime: "Claude Code", attempt, max_attempts: 10, retry_in_seconds: 16 })

describe("a run whose runtime retried the model API before it failed", () => {
  // dev2, 3. 12.: the crew's sidecar died mid-run, the agent CLI retried the
  // model ten times and exited 1. The page showed the retry line, then kept
  // "Working on it…" forever: the model_retry frames held seq slots the hook
  // never consumed, so the run's error and done waited behind the gap.
  it("still applies the frames that follow the retry notices", () => {
    const f = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me" }))
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    frame({ type: "run_begin", seq: 1, payload: { from_seq: 0 } })
    event(2, "text", "I'll run the Bash tool 10 times.")
    retry(3, 1)
    expect(f.result.current.modelRetry?.attempt).toBe(1)
    retry(4, 2)
    event(5, "error", "The agent stopped before it finished.")
    event(6, "done")

    expect(f.result.current.isStreaming).toBe(false)
    expect(f.result.current.modelRetry).toBeNull()
    const reply = f.result.current.turns.at(-1)
    expect(reply?.role).toBe("assistant")
    expect(reply?.isStreaming).toBe(false)
    expect(reply?.parts.some(part => part.type === "error" && part.content === "The agent stopped before it finished.")).toBe(true)
  })

  it("a replayed retry notice does not reopen the gap", () => {
    const f = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me" }))
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    frame({ type: "run_begin", seq: 1, payload: { from_seq: 0 } })
    retry(2, 1)
    // A resume replays the buffered frames, the notice among them.
    retry(2, 1)
    event(3, "text", "Done after all.")
    event(4, "done", "", { message_id: "a1" })
    expect(f.result.current.isStreaming).toBe(false)
    expect(f.result.current.turns.at(-1)?.parts.some(part => part.type === "text" && part.content.includes("Done after all."))).toBe(true)
  })
})

describe("an Ask refusal arrives during an existing run", () => {
  it("preserves the next sequenced text and completes the existing reply", () => {
    const { result } = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me" }))
    act(() => result.current.loadHistory([question], { revision: 1 }))
    frame({ type: "run_begin", seq: 1, payload: { from_seq: 0 } })
    event(2, "text", "The earlier run")
    event(3, "ask_submission_error", "Answer is required", {
      submission_id: "another-submission",
      ask_errors: [{ field: "answer", code: "required", message: "Answer is required" }],
    })
    event(4, "text", " finished.")
    event(5, "done", "", { message_id: "a1" })

    expect(result.current.isStreaming).toBe(false)
    expect(result.current.turns).toHaveLength(2)
    const reply = result.current.turns.at(-1)
    expect(reply?.role).toBe("assistant")
    expect(reply?.isStreaming).toBe(false)
    expect(reply?.parts.filter(part => part.type === "text").map(part => part.content).join("")).toBe("The earlier run finished.")
  })
})
