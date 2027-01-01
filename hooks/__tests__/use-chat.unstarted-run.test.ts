import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"
const socket = vi.hoisted(() => ({ message: (_value: unknown) => {}, send: vi.fn() }))
vi.mock("@/hooks/use-websocket", () => ({
  useWebSocket: (options: { onMessage: (value: unknown) => void }) => {
    socket.message = options.onMessage
    return { status: "connected", send: socket.send, disconnect: vi.fn(), reconnect: vi.fn() }
  },
  encodedByteLength: (s: string) => new TextEncoder().encode(s).length,
  WS_MAX_OUTBOUND_FRAME_BYTES: 65536,
}))
import { useChat } from "../use-chat"

beforeEach(() => { vi.stubGlobal("requestAnimationFrame", vi.fn(() => 1)); vi.stubGlobal("cancelAnimationFrame", vi.fn()) })
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals() })

const frame = (value: Record<string, unknown>) => act(() => socket.message({ channel: "session:s", ...value }))
const event = (seq: number, type: string, content = "") => frame({ type: "chat_event", seq, payload: { type, content, metadata: {} } })

// The server names a run once it is recorded (ws.AnnounceRun). Whatever then
// keeps the agent from starting, the page may not go on offering Stop.
describe("a run that was named and never started", () => {
  it.each([["named", true], ["never named", false]])("is over after its error (%s)", (_name, named) => {
    const reset = vi.fn()
    const f = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me", onStreamReset: reset }))
    act(() => f.result.current.loadHistory([{ id: "u1", role: "user", content: "Question", timestamp: new Date() }], { revision: 1 }))
    frame({ type: "run_begin", seq: 1, payload: { from_seq: 0 } })
    if (named) {
      frame({ type: "run_state", payload: { session_id: "s", status: "running", run_id: "r1" } })
      expect(f.result.current.runState).toMatchObject({ status: "running", runId: "r1" })
    }
    expect(f.result.current.runState?.status).toBe("running")
    event(2, "error", "The agent could not start")
    event(3, "done")
    expect(f.result.current.turns.at(-1)?.parts.map(part => part.type)).toEqual(["error"])
    expect(f.result.current.isStreaming).toBe(false)
    expect(f.result.current.runState?.status).not.toBe("running")
    expect(reset).not.toHaveBeenCalled()
  })
})
