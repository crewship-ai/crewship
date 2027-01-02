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

beforeEach(() => {
  vi.stubGlobal("requestAnimationFrame", vi.fn(() => 1))
  vi.stubGlobal("cancelAnimationFrame", vi.fn())
  socket.send.mockReset()
})
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals() })

const frame = (value: Record<string, unknown>) => act(() => socket.message({ channel: "session:s", ...value }))
const event = (seq: number, type: string, content = "", metadata: Record<string, unknown> = {}) =>
  frame({ type: "chat_event", seq, payload: { type, content, metadata } })
const begin = (seq: number) => frame({ type: "run_begin", seq, payload: { from_seq: seq - 1 } })
const stops = () => socket.send.mock.calls.map(([msg]) => msg as { type: string; payload: string }).filter(msg => msg.type === "cancel_message").map(msg => JSON.parse(msg.payload) as { session_id: string; request_id: string })
const answer = (cancelled: boolean, reason?: string) => frame({ type: "cancel_result", payload: { session_id: "s", request_id: stops().at(-1)!.request_id, cancelled, reason } })

/** What the server sends for a message to a crew whose environment is not built yet. */
function waiting({ author = "me", status = "queued" } = {}) {
  const f = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me" }))
  act(() => f.result.current.loadHistory([], { revision: 0 }))
  if (author === "me") act(() => { f.result.current.sendMessage("Hello") })
  begin(1)
  event(2, "user_message", "Hello", { author_user_id: author, message_id: "m1" })
  event(3, "crew_provisioning", "The environment is being built. Your message will run automatically.", { crew_id: "c", status })
  event(4, "done")
  return f
}

describe("Stop for a message that waits for the crew's environment", () => {
  it("is offered, reaches the server, and shows the message as stopped", () => {
    const f = waiting()
    expect(f.result.current.isStreaming).toBe(false)
    expect(f.result.current.waitingForBuild).toBe(true)
    act(() => f.result.current.stopGeneration())
    expect(stops()).toEqual([{ session_id: "s", request_id: expect.any(String) }])
    expect(f.result.current.stopping).toBe(true)
    answer(true)
    expect(f.result.current.stopping).toBe(false)
    expect(f.result.current.waitingForBuild).toBe(false)
    // The promise to run it later is gone.
    expect(f.result.current.turns.map(turn => [turn.role, turn.turnState])).toEqual([["user", undefined], ["assistant", "cancelled"]])
    // The server's own record of the stop adds nothing.
    begin(5)
    event(6, "message_saved", "", { message_id: "a1", interrupted: true })
    event(7, "done")
    expect(f.result.current.turns).toHaveLength(2)
    expect(f.result.current.isStreaming).toBe(false)
  })

  it("shows the same when the server's record comes before its answer", () => {
    const f = waiting()
    act(() => f.result.current.stopGeneration())
    begin(5)
    event(6, "message_saved", "", { message_id: "a1", interrupted: true })
    event(7, "done")
    answer(true)
    expect(f.result.current.stopping).toBe(false)
    expect(f.result.current.waitingForBuild).toBe(false)
    expect(f.result.current.turns.map(turn => [turn.role, turn.turnState])).toEqual([["user", undefined], ["assistant", "cancelled"]])
  })

  it("ends when the message runs after the build", () => {
    const f = waiting()
    begin(5)
    event(6, "text", "Hi")
    expect(f.result.current.waitingForBuild).toBe(false)
    event(7, "done", "", { message_id: "a1" })
    expect(f.result.current.waitingForBuild).toBe(false)
  })

  it("stays when the server could not take the Stop, and can be sent again", () => {
    const f = waiting()
    act(() => f.result.current.stopGeneration())
    answer(false, "stop_not_taken")
    expect(f.result.current.stopping).toBe(false)
    expect(f.result.current.waitingForBuild).toBe(true)
    act(() => f.result.current.stopGeneration())
    expect(stops()).toHaveLength(2)
  })

  it("is not offered when the message could not be kept for later", () => {
    const f = waiting()
    event(5, "error", "Your message was saved but could not be queued.", { reason: "queue_unavailable" })
    expect(f.result.current.waitingForBuild).toBe(false)
  })

  it.each([
    ["a build that did not start", { status: "failed" }],
    ["a teammate's message", { author: "someone-else" }],
  ])("is not offered for %s", (_name, options) => {
    const f = waiting(options)
    expect(f.result.current.waitingForBuild).toBe(false)
    act(() => f.result.current.stopGeneration())
    expect(stops()).toHaveLength(0)
  })

  // Stop can reach the server before the message is kept for after the build: nothing was stopped, and it still waits.
  it("stays when the Stop found the send just ended, and can be sent again", () => {
    const f = waiting()
    act(() => f.result.current.stopGeneration())
    answer(false, "run_ended_without_cancellation")
    expect(f.result.current.stopping).toBe(false)
    expect(f.result.current.isStreaming).toBe(false)
    expect(f.result.current.waitingForBuild).toBe(true)
    act(() => f.result.current.stopGeneration())
    answer(true)
    expect(f.result.current.waitingForBuild).toBe(false)
    expect(f.result.current.turns.map(turn => [turn.role, turn.turnState])).toEqual([["user", undefined], ["assistant", "cancelled"]])
  })

  it("ends when the server knows of nothing that waits", () => {
    const f = waiting()
    act(() => f.result.current.stopGeneration())
    answer(false, "no_active_run")
    expect(f.result.current.waitingForBuild).toBe(false)
  })

  it("does not come back after a run that began while the Stop was not taken", () => {
    const f = waiting()
    act(() => f.result.current.stopGeneration())
    begin(5)
    event(6, "text", "Hi")
    answer(false, "stop_not_taken")
    expect(f.result.current.waitingForBuild).toBe(false)
    event(7, "done", "", { message_id: "a1" })
    expect(f.result.current.waitingForBuild).toBe(false)
    expect(f.result.current.isStreaming).toBe(false)
  })

  it("stays when a teammate writes meanwhile, and leaves their notice alone", () => {
    const f = waiting()
    begin(5)
    event(6, "user_message", "Me too", { author_user_id: "someone-else", message_id: "m2" })
    event(7, "crew_provisioning", "Their message will run automatically.", { crew_id: "c", status: "running" })
    event(8, "done")
    expect(f.result.current.waitingForBuild).toBe(true)
    act(() => f.result.current.stopGeneration())
    answer(true)
    expect(f.result.current.waitingForBuild).toBe(false)
    expect(f.result.current.turns.map(turn => [turn.role, turn.turnState, turn.parts[0]?.content])).toEqual([
      ["user", undefined, "Hello"], ["assistant", "cancelled", undefined],
      ["user", undefined, "Me too"], ["system", undefined, "Their message will run automatically."],
    ])
  })
})

// A new chat opens only once its first message is saved, after the notice went out. So does a page that is reloaded.
describe("a chat opened while its message already waits for the environment", () => {
  const words = "The environment is being built. Your message will run automatically."
  const told = () => frame({ type: "run_state", payload: { session_id: "s", status: "idle", revision: 1, environment_wait: { crew_id: "c", crew_slug: "crew", status: "running", content: words } } })
  const saved = [{ id: "m1", role: "user", content: "Hello", authorUserId: "me", timestamp: "2027-01-02T11:00:00Z" }] as never
  const open = () => renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me" }))
  const shown = (f: ReturnType<typeof open>) => f.result.current.turns.map(turn => [turn.role, turn.turnState, turn.parts[0]?.content])

  it.each(["history", "run_state"])("shows the notice and offers Stop when %s comes first", first => {
    const f = open()
    const load = () => act(() => f.result.current.loadHistory(saved, { revision: 1 }))
    if (first === "history") { load(); told() } else { told(); load() }
    expect(f.result.current.waitingForBuild).toBe(true)
    expect(f.result.current.isStreaming).toBe(false)
    expect(shown(f)).toEqual([["user", undefined, "Hello"], ["system", undefined, words]])
    told() // after a reconnect
    expect(f.result.current.turns).toHaveLength(2)
    act(() => f.result.current.stopGeneration())
    answer(true)
    expect(f.result.current.waitingForBuild).toBe(false)
    expect(shown(f)).toEqual([["user", undefined, "Hello"], ["assistant", "cancelled", undefined]])
  })

  it("ends when the message runs", () => {
    const f = open()
    act(() => f.result.current.loadHistory(saved, { revision: 1 }))
    told()
    begin(1)
    event(2, "text", "Hi")
    expect(f.result.current.waitingForBuild).toBe(false)
    event(3, "done", "", { message_id: "a1" })
    expect(f.result.current.turns.map(turn => turn.role)).toEqual(["user", "assistant"])
  })

  // The connection was lost during the build, or the server restarted: no run_begin is replayed.
  it.each([
    ["an answer", { id: "a1", role: "assistant", content: "Hi" }],
    ["a note that it did not run", { id: "n1", role: "system", content: "Your message did not run." }],
  ])("ends when history brings %s", (_name, reply) => {
    const f = open()
    act(() => f.result.current.loadHistory(saved, { revision: 1 }))
    told()
    frame({ type: "run_state", payload: { session_id: "s", status: "completed", revision: 2 } })
    expect(f.result.current.waitingForBuild).toBe(true) // the frame alone says nothing about the wait
    act(() => f.result.current.loadHistory([...saved as never[], { ...reply, timestamp: "2027-01-02T11:05:00Z" }] as never, { revision: 2 }))
    expect(f.result.current.waitingForBuild).toBe(false)
    expect(shown(f)).toEqual([["user", undefined, "Hello"], [reply.role, undefined, reply.content]])
  })

  it("stays when only a teammate's later message was answered", () => {
    const f = open()
    act(() => f.result.current.loadHistory(saved, { revision: 1 }))
    told()
    act(() => f.result.current.loadHistory([...saved as never[],
      { id: "m2", role: "user", content: "Me too", authorUserId: "someone-else", timestamp: "2027-01-02T11:01:00Z" },
      { id: "a2", role: "assistant", content: "Hi", timestamp: "2027-01-02T11:02:00Z" }] as never, { revision: 3 }))
    expect(f.result.current.waitingForBuild).toBe(true)
  })

  it("adds nothing to the notice this page received itself", () => {
    const f = waiting()
    told()
    expect(f.result.current.turns.map(turn => turn.role)).toEqual(["user", "system"])
  })
})
