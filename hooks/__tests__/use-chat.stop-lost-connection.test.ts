import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"
const socket = vi.hoisted(() => ({ status: "connected", message: (_value: unknown) => {}, connect: () => {}, send: vi.fn() }))
const warning = vi.hoisted(() => vi.fn())
vi.mock("sonner", () => ({ toast: Object.assign(vi.fn(), { warning, error: vi.fn(), success: vi.fn(), info: vi.fn() }) }))
vi.mock("@/hooks/use-websocket", () => ({
  useWebSocket: (options: { onMessage: (value: unknown) => void; onConnect: () => void }) => {
    socket.message = options.onMessage; socket.connect = options.onConnect
    return { status: socket.status, send: socket.send, disconnect: vi.fn(), reconnect: vi.fn() }
  },
  encodedByteLength: (s: string) => new TextEncoder().encode(s).length,
  WS_MAX_OUTBOUND_FRAME_BYTES: 65536,
}))
import { useChat, type ChatMessage } from "../use-chat"

beforeEach(() => {
  socket.status = "connected"
  socket.send.mockReset()
  warning.mockReset()
  vi.stubGlobal("requestAnimationFrame", vi.fn(() => 1))
  vi.stubGlobal("cancelAnimationFrame", vi.fn())
})
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals() })

const question: ChatMessage = { id: "u1", role: "user", content: "Question", timestamp: new Date("2026-12-02T10:00:00Z") }
const frames = (type: string) => socket.send.mock.calls.map(([frame]) => frame as { type: string }).filter(frame => frame.type === type)

// A server that goes down can close the socket before it reads the Stop. No
// answer comes then, neither now nor after the page is connected again.
it.each([
  ["a reloaded page", "running"],
  ["a reloaded page", "stopped"],
  ["the page's own reply", "running"],
  ["the page's own reply", "stopped"],
] as const)("a Stop the server never answered, %s, run %s after reconnecting", (page, after) => {
  const reset = vi.fn()
  const own = page === "the page's own reply"
  const f = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me", onStreamReset: reset }))
  act(() => f.result.current.loadHistory([question], { revision: 1, runState: own ? undefined : { status: "running", revision: 1, partialSaved: false } }))
  if (own) {
    act(() => { f.result.current.sendMessage("Hello") })
    act(() => socket.message({ type: "chat_event", channel: "session:s", payload: { type: "text", content: "Working", metadata: {} } }))
  }
  act(() => f.result.current.stopGeneration())
  expect(frames("cancel_message")).toHaveLength(1)
  expect(f.result.current.stopping).toBe(true)

  // The connection is lost: not stopping any more, and nobody says it stopped.
  socket.status = "reconnecting"
  f.rerender()
  expect(f.result.current.stopping).toBe(false)
  expect(f.result.current.runState?.status).not.toBe("stopped")
  expect(f.result.current.turns.at(-1)?.turnState).not.toBe("cancelled")
  expect(warning).toHaveBeenCalledWith("The server could not confirm that the agent stopped. The run may still be active.")

  // Connected again, the page asks where the run stands and shows that.
  socket.send.mockClear()
  socket.status = "connected"
  f.rerender()
  act(() => socket.connect())
  expect(frames("resume").length).toBeGreaterThan(0)
  act(() => socket.message({ type: "run_state", channel: "session:s", payload: { session_id: "s", status: after, revision: after === "running" ? 1 : 2, partial_saved: false } }))
  expect(f.result.current.stopping).toBe(false)
  expect(f.result.current.runState?.status).toBe(after)
  if (after === "stopped") {
    expect(reset).toHaveBeenCalled()
    return
  }
  socket.send.mockClear()
  act(() => f.result.current.stopGeneration())
  expect(frames("cancel_message")).toHaveLength(1)
  expect(f.result.current.stopping).toBe(true)
})

// Somebody else's run, or none at all: the server gives one answer for both,
// and the words must be true for both.
it("a Stop of somebody else's run says who can stop it", () => {
  const f = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me" }))
  act(() => f.result.current.loadHistory([question], { revision: 1, runState: { status: "running", revision: 1, partialSaved: false } }))
  act(() => f.result.current.stopGeneration())
  const sent = frames("cancel_message")[0] as unknown as { payload: string }
  const { request_id } = JSON.parse(sent.payload) as { request_id: string }
  act(() => socket.message({ type: "cancel_result", payload: { session_id: "s", request_id, cancelled: false, reason: "no_active_run" } }))
  expect(f.result.current.stopping).toBe(false)
  expect(warning).toHaveBeenCalledExactlyOnceWith("There was no run of yours to stop in this chat. Only the person who started a run can stop it while the agent works.")
})
