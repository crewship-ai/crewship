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

const question: ChatMessage = { id: "u1", role: "user", content: "Ask me which report format I want", timestamp: new Date("2026-12-03T10:19:18Z") }
const frame = (value: Record<string, unknown>) => act(() => socket.message({ channel: "session:s", ...value }))
const event = (seq: number, type: string, content = "", metadata: Record<string, unknown> = {}) =>
  frame({ type: "chat_event", seq, payload: { type, content, metadata } })
// Resumes after the one the hook sends when it subscribes.
const resumes = () => socket.send.mock.calls.map(([msg]) => msg as { type: string; payload: string }).filter(msg => msg.type === "resume").slice(1)

describe("a run that ended on an ask_person question while the live stream stalled", () => {
  it("asks the server after a quiet spell and reloads once the run has ended", () => {
    const reset = vi.fn()
    const f = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me", onStreamReset: reset }))
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    // The dev3 sequence: the run begins, one frame never reaches the page, and
    // the ask_person call, the reply and the run's end wait behind the gap.
    frame({ type: "run_begin", seq: 1, payload: { from_seq: 0 } })
    event(3, "tool_call", "", { tool_name: "mcp__crewship-notify__ask_person", tool_use_id: "t1" })
    event(4, "tool_result", "The question is now shown to the person in this chat.", { tool_use_id: "t1" })
    event(5, "text", "I asked which report format you want.")
    event(6, "done", "", { message_id: "a1" })
    // The decision's hint lands on the session channel (no seq).
    frame({ type: "chat.entity_refs_changed", payload: { contract_version: 1 } })
    expect(f.result.current.runState?.status).toBe("running")
    expect(f.result.current.turns.filter(turn => turn.role === "assistant")).toHaveLength(0)

    // Not yet: a quiet tool call is normal.
    act(() => { vi.advanceTimersByTime(4000) })
    expect(resumes()).toHaveLength(0)
    act(() => { vi.advanceTimersByTime(6000) })
    expect(resumes()).toHaveLength(1)
    expect(JSON.parse(resumes()[0].payload)).toEqual({ session_id: "s", last_seq: 1 })

    // The server's answer: the run completed and the transcript moved on.
    frame({ type: "run_state", payload: { session_id: "s", status: "completed", revision: 2, last_message_id: "a1" } })
    expect(f.result.current.runState?.status).toBe("completed")
    expect(reset).toHaveBeenCalledTimes(1)
    // The panel's reload ends the working state with the saved reply.
    act(() => f.result.current.loadHistory([question, { id: "a1", role: "assistant", content: "I asked which report format you want.", timestamp: new Date() }], { revision: 2, runState: { status: "completed", revision: 2, partialSaved: false } }))
    expect(f.result.current.isStreaming).toBe(false)
    expect(f.result.current.turns.map(turn => turn.id)).toEqual(["u1", "a1"])
    act(() => { vi.advanceTimersByTime(20000) })
    expect(resumes()).toHaveLength(1)
  })

  it("a resume while the run is active replays the missed frame and the stream drains", () => {
    const f = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me" }))
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    frame({ type: "run_begin", seq: 1, payload: { from_seq: 0 } })
    event(3, "text", "Which format?")
    act(() => { vi.advanceTimersByTime(10000) })
    expect(resumes()).toHaveLength(1)
    event(2, "status", "Thinking")
    event(4, "done", "", { message_id: "a1" })
    expect(f.result.current.isStreaming).toBe(false)
    expect(f.result.current.runState?.status).toBe("completed")
  })

  it("does not poll an idle chat", () => {
    renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me" }))
    act(() => { vi.advanceTimersByTime(30000) })
    expect(resumes()).toHaveLength(0)
  })
})

describe("the reload after a finished reply that the server answers before it has closed the run", () => {
  const answered = [question, { id: "a1", role: "assistant", content: "Done.", timestamp: new Date() } as ChatMessage]
  function finishedRun() {
    const f = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me" }))
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    frame({ type: "run_begin", seq: 1, payload: { from_seq: 0 } })
    event(2, "text", "Done.")
    event(3, "done", "", { message_id: "a1", run_id: "r1", revision: 2 })
    expect(f.result.current.runState?.status).toBe("completed")
    return f
  }

  it("does not show the finished run as working again", () => {
    const f = finishedRun()
    act(() => f.result.current.loadHistory(answered, { revision: 2, runState: { status: "running", runId: "r1", revision: 2, partialSaved: false } }))
    expect(f.result.current.runState?.status).toBe("completed")
    expect(f.result.current.turns.map(turn => turn.id)).toEqual(["u1", "a1"])
  })

  it.each([
    ["another run", { runId: "r2" }],
    ["a run without a name", {}],
    ["a run the server holds", { runId: "r1", held: true }],
    ["a run that could not be stopped", { runId: "r1", stopState: "unconfirmed" as const }],
  ])("still shows %s as running", (_name, more) => {
    const f = finishedRun()
    act(() => f.result.current.loadHistory(answered, { revision: 2, runState: { status: "running", revision: 2, partialSaved: false, ...more } }))
    expect(f.result.current.runState?.status).toBe("running")
  })
})
