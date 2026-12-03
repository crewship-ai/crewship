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
  vi.stubGlobal("requestAnimationFrame", vi.fn(() => 1))
  vi.stubGlobal("cancelAnimationFrame", vi.fn())
})
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals() })

const at = new Date("2026-12-02T10:00:00Z")
const question: ChatMessage = { id: "u1", role: "user", content: "Question", timestamp: at }
const answer: ChatMessage = { id: "a1", role: "assistant", content: "Answer", timestamp: at }

function setup() {
  const reset = vi.fn()
  const view = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me", onStreamReset: reset }))
  return { ...view, reset }
}
function runState(payload: Record<string, unknown>, session = "s") {
  act(() => socket.message({ type: "run_state", channel: `session:${session}`, payload: { session_id: session, ...payload } }))
}
function event(type: string, content = "", metadata: Record<string, unknown> = {}) {
  act(() => socket.message({ type: "chat_event", channel: "session:s", payload: { type, content, metadata } }))
}
const assistants = (f: ReturnType<typeof setup>) => f.result.current.turns.filter(turn => turn.role === "assistant")

describe("chat recovery: revision and run_state", () => {
  it("refetches when a run finished between the history read and the subscribe, ending with exactly one reply", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1, runState: { status: "running", revision: 1, partialSaved: false } }))
    expect(f.reset).not.toHaveBeenCalled()
    // The resume answer: nothing to replay, the run already completed at N+1.
    runState({ status: "completed", revision: 2, last_message_id: "a1", partial_saved: false })
    expect(f.reset).toHaveBeenCalledTimes(1)
    expect(f.result.current.runState?.status).toBe("completed")
    // The refetch the panel performs.
    act(() => f.result.current.loadHistory([question, answer], { revision: 2, runState: { status: "completed", revision: 2, partialSaved: false } }))
    expect(assistants(f)).toHaveLength(1)
    expect(assistants(f)[0].id).toBe("a1")
    // A repeated frame at the same revision changes nothing.
    runState({ status: "completed", revision: 2 })
    expect(f.reset).toHaveBeenCalledTimes(1)
  })

  it("refetches when the resume answer arrived before the history response", () => {
    const f = setup()
    runState({ status: "completed", revision: 2 })
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    expect(f.reset).toHaveBeenCalledTimes(1)
  })

  it("defers the reload of a running run until it finishes", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    runState({ status: "running", run_id: "r1", revision: 2 })
    expect(f.reset).not.toHaveBeenCalled()
    expect(f.result.current.runState?.status).toBe("running")
    event("text", "Answer")
    event("done", "", { message_id: "a1" })
    expect(f.reset).toHaveBeenCalledTimes(1)
    expect(f.result.current.runState?.status).toBe("completed")
  })

  it("ignores run_state of another session and unknown statuses", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    runState({ status: "completed", revision: 9 }, "other")
    runState({ status: "exploded", revision: 9 })
    expect(f.reset).not.toHaveBeenCalled()
    expect(f.result.current.runState).toBeNull()
  })

  it("never lets a stale history response overwrite newer state", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question, answer], { revision: 2 }))
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    expect(f.result.current.turns.map(turn => turn.id)).toEqual(["u1", "a1"])
    // An explicit reset (new session, /clear) is never "stale".
    act(() => f.result.current.loadHistory([], { reset: true, revision: 0 }))
    expect(f.result.current.turns).toEqual([])
  })

  it("merges a live reply that history already holds by message id", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    event("text", "Answer")
    // A reload during the run already brought the persisted reply.
    act(() => f.result.current.loadHistory([question, answer], { revision: 2 }))
    event("done", "", { message_id: "a1" })
    expect(assistants(f)).toHaveLength(1)
    expect(assistants(f)[0].id).toBe("a1")
  })

  it("merges a re-delivered teammate message by message id", () => {
    const f = setup()
    const teammate: ChatMessage = { id: "u2", role: "user", content: "From a teammate", timestamp: at, authorUserId: "mate" }
    act(() => f.result.current.loadHistory([question, teammate], { revision: 2 }))
    event("user_message", "From a teammate", { author_user_id: "mate", message_id: "u2" })
    event("user_message", "From a teammate", { author_user_id: "mate", message_id: "u2" })
    expect(f.result.current.turns.filter(turn => turn.role === "user")).toHaveLength(2)
    event("user_message", "Another one", { author_user_id: "mate", message_id: "u3" })
    expect(f.result.current.turns.filter(turn => turn.role === "user")).toHaveLength(3)
  })

  it("keeps the own unconfirmed message across a reload", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([], { revision: 0 }))
    act(() => { f.result.current.sendMessage("Hello") })
    act(() => f.result.current.loadHistory([], { revision: 0 }))
    expect(f.result.current.turns.filter(turn => turn.role === "user")).toHaveLength(1)
    // Once history holds it, it is not doubled.
    act(() => f.result.current.loadHistory([{ id: "u9", role: "user", content: "Hello", timestamp: at }], { revision: 1 }))
    expect(f.result.current.turns.filter(turn => turn.role === "user")).toHaveLength(1)
  })
})

describe("Stop after a reload into a running turn", () => {
  it("sends cancel_message for a run the server reports as running that this page did not start", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1, runState: { status: "running", revision: 1, partialSaved: false } }))
    expect(f.result.current.isStreaming).toBe(false)
    socket.send.mockClear()
    act(() => f.result.current.stopGeneration())
    const frames = socket.send.mock.calls.map(([frame]) => frame as { type: string; payload: string })
    expect(frames.some(frame => frame.type === "cancel_message" && JSON.parse(frame.payload).session_id === "s")).toBe(true)
  })

  it("Stop on a run this page is not streaming never locks the composer: cancelled=false restores it and re-reads the run state", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1, runState: { status: "running", revision: 1, partialSaved: false } }))
    socket.send.mockClear()
    act(() => f.result.current.stopGeneration())
    expect(f.result.current.isStreaming).toBe(false)
    expect(f.result.current.stopping).toBe(true)
    const cancel = socket.send.mock.calls.map(([frame]) => frame as { type: string; payload: string }).find(frame => frame.type === "cancel_message")!
    act(() => socket.message({ type: "cancel_result", payload: { ...JSON.parse(cancel.payload), cancelled: false } }))
    expect(f.result.current.isStreaming).toBe(false)
    expect(f.result.current.stopping).toBe(false)
    const resume = socket.send.mock.calls.map(([frame]) => frame as { type: string; payload: string }).find(frame => frame.type === "resume")
    expect(resume && JSON.parse(resume.payload).session_id).toBe("s")
  })

  it("Stop that times out with no done leaves the composer as it was and re-reads the run state", () => {
    vi.useFakeTimers()
    try {
      const f = setup()
      act(() => f.result.current.loadHistory([question], { revision: 1, runState: { status: "running", revision: 1, partialSaved: false } }))
      socket.send.mockClear()
      act(() => f.result.current.stopGeneration())
      act(() => { vi.advanceTimersByTime(95_000) })
      expect(f.result.current.isStreaming).toBe(false)
      expect(f.result.current.stopping).toBe(false)
      expect(socket.send.mock.calls.some(([frame]) => (frame as { type: string }).type === "resume")).toBe(true)
    } finally {
      vi.useRealTimers()
    }
  })

  it("Stop during the page's own stream keeps it streaming until the server answers", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    act(() => { f.result.current.sendMessage("Hello") })
    expect(f.result.current.isStreaming).toBe(true)
    socket.send.mockClear()
    act(() => f.result.current.stopGeneration())
    const cancel = socket.send.mock.calls.map(([frame]) => frame as { type: string; payload: string }).find(frame => frame.type === "cancel_message")!
    act(() => socket.message({ type: "cancel_result", payload: { ...JSON.parse(cancel.payload), cancelled: false } }))
    expect(f.result.current.isStreaming).toBe(true)
  })

  it("does nothing when no run is going", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question, answer], { revision: 1, runState: { status: "completed", revision: 1, partialSaved: false } }))
    socket.send.mockClear()
    act(() => f.result.current.stopGeneration())
    expect(socket.send.mock.calls.some(([frame]) => (frame as { type: string }).type === "cancel_message")).toBe(false)
  })
})
