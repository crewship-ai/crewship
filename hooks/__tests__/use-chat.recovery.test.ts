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
import { isStoppedTurn } from "@/components/features/chat/v5/thread/v5-turn-model"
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

  it("shows a stop that came from outside the chat as a reload would", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    event("text", "Half an ans")
    event("message_saved", "", { message_id: "a1", interrupted: true, revision: 2 })
    event("done")
    runState({ status: "stopped", revision: 2, last_message_id: "a1", partial_saved: true, stop_state: "command_may_finish" })
    expect(f.result.current.runState).toMatchObject({ status: "stopped", stopState: "command_may_finish" })
    expect(assistants(f)).toHaveLength(1)
    expect(f.result.current.turns.flatMap(turn => turn.parts).some(part => part.type === "error")).toBe(false)
  })

  it.each([
    ["with nothing on the page yet", () => {}],
    ["while the page says that the container starts", () => event("status", "Starting the container")],
  ])("keeps the mark of a reply stopped before its first word after the next message, %s", (_name, before) => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    before()
    event("message_saved", "", { message_id: "a1", run_id: "r1", interrupted: true, revision: 2 })
    event("message_saved", "", { message_id: "a1", run_id: "r1", interrupted: true, revision: 2 })
    event("done")
    event("user_message", "Next", { author_user_id: "mate", message_id: "u2" })
    event("text", "Answer to the next")
    event("done", "", { message_id: "a2" })
    expect(f.result.current.turns.map(turn => turn.role)).toEqual(["user", "assistant", "user", "assistant"])
    expect(assistants(f).map(isStoppedTurn)).toEqual([true, false])
    expect(assistants(f)[0]).toMatchObject({ id: "a1", runId: "r1", parts: [] })
  })

  it("adds no mark for a saved reply that was not stopped", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    event("message_saved", "", { message_id: "a1" })
    expect(assistants(f)).toHaveLength(0)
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

  it.each([
    [false, "stop_refused", "running", "refused"],
    [false, "stop_unsupported", "running", "unsupported"],
    [false, "stop_unconfirmed", "running", "unconfirmed"],
    [false, "stop_not_allowed", "running", "not_allowed"],
    [false, "stop_not_taken", "running", undefined],
    [true, "command_may_finish", "stopped", "command_may_finish"],
    [true, undefined, "stopped", undefined],
  ] as const)("keeps what became of the stop: cancelled=%s %s", (cancelled, reason, status, stopState) => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1, runState: { status: "running", revision: 1, partialSaved: false } }))
    socket.send.mockClear()
    act(() => f.result.current.stopGeneration())
    const cancel = socket.send.mock.calls.map(([frame]) => frame as { type: string; payload: string }).find(frame => frame.type === "cancel_message")!
    act(() => socket.message({ type: "cancel_result", payload: { ...JSON.parse(cancel.payload), cancelled, reason } }))
    expect(f.result.current.stopping).toBe(false)
    expect(f.result.current.runState).toMatchObject({ status })
    expect(f.result.current.runState?.stopState).toBe(stopState)
    // Asking again is possible as long as the run may still be there.
    socket.send.mockClear()
    act(() => f.result.current.stopGeneration())
    expect(socket.send.mock.calls.some(([frame]) => (frame as { type: string }).type === "cancel_message")).toBe(!cancelled)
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

it.each([true, false])("keeps the answer that beat Stop (cancelled=%s)", cancelled => {
  const f = setup()
  act(() => f.result.current.loadHistory([question], { revision: 1, runState: { status: "running", runId: "r", held: true, revision: 1, partialSaved: false } }))
  act(() => f.result.current.stopGeneration())
  const cancel = socket.send.mock.calls.map(([frame]) => frame as { type: string; payload: string }).find(frame => frame.type === "cancel_message")!
  act(() => f.result.current.loadHistory([question, answer], { revision: 2, runState: { status: "completed", runId: "r", revision: 2, partialSaved: false } }))
  act(() => socket.message({ type: "cancel_result", payload: { ...JSON.parse(cancel.payload), cancelled, reason: "stop_unconfirmed" } }))
  runState({ status: "running", held_reason: "needs_reconciliation", run_id: "r", revision: 1 })
  expect(f.result.current.runState).toMatchObject({ status: "completed", revision: 2 })
  expect(f.result.current.stopping).toBe(false)
  expect(assistants(f).map(turn => turn.id)).toEqual(["a1"])
})

it("reads the current state after a held saved echo without replaying it", () => {
  const f = setup()
  act(() => f.result.current.loadHistory([question], { revision: 1 }))
  socket.send.mockClear()
  event("agent_busy", "Held", { status: "not_run", message_id: "u1", code: "held_for_reconciliation", work_id: "demo" })
  expect(f.result.current.turns.at(-1)?.metadata?.code).toBe("held_for_reconciliation")
  expect(f.reset).toHaveBeenCalledTimes(1)
  runState({ status: "running", held_reason: "needs_reconciliation", run_id: "r", revision: 2 })
  expect(f.result.current.resendNotRun("u1")).toBe(false)
  runState({ status: "completed", run_id: "r", revision: 3 })
  expect(socket.send.mock.calls.some(([frame]) => frame.type === "send_message")).toBe(false)
})

it("does not apply the old Stop to a different run at the same transcript revision", () => {
  const f = setup()
  act(() => f.result.current.loadHistory([question], { revision: 1, runState: { status: "running", runId: "first", held: true, revision: 1, partialSaved: false } }))
  act(() => f.result.current.stopGeneration())
  const cancel = socket.send.mock.calls.map(([frame]) => frame).find(frame => frame.type === "cancel_message")
  runState({ status: "running", run_id: "second", revision: 1 })
  act(() => socket.message({ type: "cancel_result", payload: { ...JSON.parse(cancel.payload), cancelled: true } }))
  expect(f.result.current.runState).toMatchObject({ status: "running", runId: "second" })
  expect(f.result.current.stopping).toBe(false)
})

it.each([
  { cancelled: true, done: false },
  { cancelled: false, done: false },
  { cancelled: false, done: true },
])("settles Stop after a revision advance on the same streaming run ($cancelled, done=$done)", ({ cancelled, done }) => {
  const f = setup()
  act(() => f.result.current.loadHistory([], { revision: 1 }))
  act(() => { f.result.current.sendMessage("Hello") })
  runState({ status: "running", run_id: "r", revision: 1 })
  event("text", "Partial answer")
  event("status", "Working")
  socket.send.mockClear()
  act(() => f.result.current.stopGeneration())
  const cancel = socket.send.mock.calls.map(([frame]) => frame).find(frame => frame.type === "cancel_message")
  expect(assistants(f).at(-1)?.cancelRequested).toBe(true)
  runState({ status: "running", run_id: "r", revision: 2 })
  if (done) event("done", "", { message_id: "a1" })
  act(() => socket.message({ type: "cancel_result", payload: {
    ...JSON.parse(cancel.payload), cancelled, reason: cancelled ? undefined : "stop_unconfirmed",
  } }))
  expect(f.result.current.stopping).toBe(false)
  expect(assistants(f).at(-1)?.cancelRequested).toBeFalsy()
  expect(f.result.current.runState).toMatchObject({ runId: "r", revision: 2, status: cancelled ? "stopped" : "running" })
  expect(f.result.current.isStreaming).toBe(!cancelled && !done)
  if (cancelled) expect(assistants(f).at(-1)?.turnState).toBe("cancelled")
  else {
    expect(f.result.current.runState?.stopState).toBe("unconfirmed")
    expect(socket.send.mock.calls.some(([frame]) => frame.type === "resume")).toBe(true)
    if (done) expect(assistants(f).at(-1)?.id).toBe("a1")
  }
})

function begin(seq: number) {
  act(() => socket.message({ type: "run_begin", channel: "session:s", seq }))
}
function pressStop(f: ReturnType<typeof setup>) {
  socket.send.mockClear()
  act(() => f.result.current.stopGeneration())
  const cancel = socket.send.mock.calls.map(([frame]) => frame as { type: string; payload: string }).find(frame => frame.type === "cancel_message")!
  return (cancelled: boolean) => act(() => socket.message({ type: "cancel_result", payload: { ...JSON.parse(cancel.payload), cancelled } }))
}
/** A chat whose previous run "old" completed, with a second message just sent. */
function secondTurn() {
  const f = setup()
  act(() => f.result.current.loadHistory([question, answer], { revision: 2, runState: { status: "completed", runId: "old", revision: 2, partialSaved: false } }))
  act(() => { f.result.current.sendMessage("Second") })
  return f
}

describe("which run a confirmed Stop belongs to", () => {
  it.each([
    { begun: true, done: false },
    { begun: true, done: true },
    { begun: false, done: false },
  ])("stops the run whose ID arrives only after Stop (begun=$begun, done=$done)", ({ begun, done }) => {
    const f = secondTurn()
    if (begun) { begin(50); event("text", "Partial") }
    const settle = pressStop(f)
    if (!begun) begin(50)
    runState({ status: "running", run_id: "new", revision: 3 })
    if (done) event("done")
    settle(true)
    expect(f.result.current.runState).toMatchObject({ status: "stopped", runId: "new" })
    expect(f.result.current.isStreaming).toBe(false)
    expect(f.result.current.stopping).toBe(false)
    expect(assistants(f).at(-1)?.turnState).toBe("cancelled")
    expect(assistants(f).at(-1)?.cancelRequested).toBeFalsy()
  })

  it("stops a run reported by history when its run_begin is replayed after Stop", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1, runState: { status: "running", runId: "r", revision: 1, partialSaved: false } }))
    const settle = pressStop(f)
    begin(50)
    settle(true)
    expect(f.result.current.runState).toMatchObject({ status: "stopped", runId: "r" })
  })

  it.each([
    { named: false, reported: true },
    { named: false, reported: false },
    { named: true, reported: true },
    { named: true, reported: false },
  ])("leaves a run that began after Stop running (first named=$named, next reported=$reported)", ({ named, reported }) => {
    const f = secondTurn()
    begin(50)
    if (named) runState({ status: "running", run_id: "first", revision: 3 })
    event("text", "Partial")
    const settle = pressStop(f)
    begin(60)
    if (reported) runState({ status: "running", run_id: "next", revision: 4 })
    settle(true)
    expect(f.result.current.runState?.status).toBe("running")
    expect(f.result.current.stopping).toBe(false)
    expect(f.result.current.isStreaming).toBe(true)
    expect(assistants(f).some(turn => turn.turnState === "cancelled")).toBe(false)
  })

  it("leaves the next run going when the stopped run, known only from run_state, was already done", () => {
    const f = setup()
    act(() => f.result.current.loadHistory([question], { revision: 1 }))
    runState({ status: "running", run_id: "first", revision: 1 })
    const settle = pressStop(f)
    event("done")
    begin(60)
    settle(true)
    event("text", "Next answer")
    event("done", "", { message_id: "a2" })
    expect(f.result.current.runState?.status).toBe("completed")
    expect(f.result.current.stopping).toBe(false)
    expect(assistants(f).at(-1)?.id).toBe("a2")
    expect(assistants(f).at(-1)?.parts.map(part => part.content)).toEqual(["Next answer"])
  })
})

it("does not give a run that just began the id of the run before it", () => {
  const f = setup()
  act(() => f.result.current.loadHistory([question, answer], { revision: 1, runState: { status: "completed", runId: "before", revision: 1, partialSaved: false } }))
  act(() => socket.message({ type: "run_begin", channel: "session:s", seq: 1, payload: { from_seq: 0, seq: 1 } }))
  expect(f.result.current.runState?.status).toBe("running")
  expect(f.result.current.runState?.runId).toBeUndefined()
  runState({ status: "running", run_id: "next", revision: 1 })
  expect(f.result.current.runState?.runId).toBe("next")
})
