import { act, renderHook, waitFor } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"

const { send, apiFetch, toastError, socket } = vi.hoisted(() => ({ send: vi.fn(), apiFetch: vi.fn(), toastError: vi.fn(), socket: { message: (_value: unknown) => {} } }))
vi.mock("@/hooks/use-websocket", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/hooks/use-websocket")>()
  return { ...actual, useWebSocket: (options: { onMessage: (value: unknown) => void }) => { socket.message = options.onMessage; return { status: "connected", send, disconnect: vi.fn(), reconnect: vi.fn() } } }
})
vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch }))
const rerun = vi.hoisted(() => ({ reject: null as Error | null }))
vi.mock("@/lib/chat-v5-api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/chat-v5-api")>()
  return { ...actual, answerAgain: (...args: Parameters<typeof actual.answerAgain>) => {
    const error = rerun.reject
    rerun.reject = null
    return error ? Promise.reject(error) : actual.answerAgain(...args)
  } }
})
vi.mock("sonner", () => ({ toast: { error: (...args: unknown[]) => toastError(...args), warning: vi.fn(), success: vi.fn() } }))

import { useChat } from "@/hooks/use-chat"
import { CHAT_V5_SEND_OPT_INS } from "@/lib/chat-v5-api"

const history = [
  { id: "msg-q", role: "user" as const, content: "what colour is the zeppelin", timestamp: new Date("2026-12-01T10:00:00Z") },
  { id: "msg-a", role: "assistant" as const, content: "red", timestamp: new Date("2026-12-01T10:00:05Z") },
]

function json(status: number, body: unknown) {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })
}

function deferred() {
  let resolve!: (r: Response) => void
  const promise = new Promise<Response>(r => { resolve = r })
  return { promise, resolve }
}

function setup(onStreamReset = vi.fn(), sendOptIns?: typeof CHAT_V5_SEND_OPT_INS) {
  const hook = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "t", sessionId: "chat-1", agentId: "agent-1", workspaceId: "ws-1", onStreamReset, sendOptIns }))
  act(() => hook.result.current.loadHistory(history))
  send.mockClear()
  return hook
}

beforeEach(() => {
  vi.clearAllMocks()
  vi.stubGlobal("requestAnimationFrame", () => 1)
  vi.stubGlobal("cancelAnimationFrame", () => {})
})

describe("chat v5 answer again and edit", () => {
  it.each(["answer again", "edit last"] as const)("sends only applicable capabilities when the surface opts in: %s", async (action) => {
    const { result } = setup(vi.fn(), CHAT_V5_SEND_OPT_INS)
    apiFetch.mockResolvedValueOnce(json(409, { reason: "conversation_changed" }))
    await act(async () => {
      if (action === "answer again") result.current.regenerateLastTurn()
      else result.current.editAndResend("msg-q", "edited question")
    })
    expect(JSON.parse(apiFetch.mock.calls[0][1].body)).toEqual({
      ...(action === "answer again" ? { turn_id: "msg-a" } : { message_id: "msg-q", content: "edited question" }),
      native_attachments: true,
      stream_reasoning: true,
    })
  })

  it("keeps the current answer until the server accepts, then drops the replaced one", async () => {
    const { result } = setup()
    const pending = deferred()
    apiFetch.mockReturnValueOnce(pending.promise)
    act(() => result.current.regenerateLastTurn())

    expect(send).not.toHaveBeenCalled()
    expect(result.current.turns.map(t => t.id)).toEqual(["msg-q", "msg-a"])
    expect(result.current.isStreaming).toBe(true)
    const [url, init] = apiFetch.mock.calls[0]
    expect(url).toBe("/api/v1/agents/agent-1/chats/chat-1/answer-again?workspace_id=ws-1")
    expect(JSON.parse(init.body)).toEqual({ turn_id: "msg-a" })
    expect(init.headers["Idempotency-Key"]).toBeTruthy()

    await act(async () => pending.resolve(json(202, { status: "accepted", kind: "answer_again", run_id: "run-2", trigger_message_id: "msg-q", superseded_message_ids: ["msg-a"], revision: 3 })))
    await waitFor(() => expect(result.current.turns.map(t => t.id)).toEqual(["msg-q"]))
    expect(result.current.isStreaming).toBe(true)
    expect(toastError).not.toHaveBeenCalled()
  })

  it("stops Working and explains when the request fails before it is sent", async () => {
    const hook = setup()
    rerun.reject = new Error("history read failed")
    act(() => hook.result.current.regenerateLastTurn())
    expect(hook.result.current.isStreaming).toBe(true)
    await waitFor(() => expect(hook.result.current.isStreaming).toBe(false))
    expect(toastError).toHaveBeenCalledWith("The new version could not start: history read failed", expect.anything())
    expect(hook.result.current.turns.map(t => t.id)).toEqual(["msg-q", "msg-a"])
  })

  it("a 202 without a readable body replaces nothing and reads the history again", async () => {
    const onStreamReset = vi.fn()
    const { result } = setup(onStreamReset)
    apiFetch.mockResolvedValueOnce(new Response("", { status: 202 }))
    act(() => result.current.regenerateLastTurn())
    await waitFor(() => expect(onStreamReset).toHaveBeenCalled())
    expect(result.current.turns.map(t => t.id)).toEqual(["msg-q", "msg-a"])
    expect(toastError).not.toHaveBeenCalled()
  })

  it("a 202 without superseded ids keeps every turn", async () => {
    const { result } = setup()
    apiFetch.mockResolvedValueOnce(json(202, { status: "accepted", kind: "answer_again", run_id: "run-2", trigger_message_id: "msg-q", revision: 3 }))
    act(() => result.current.regenerateLastTurn())
    await waitFor(() => expect(apiFetch).toHaveBeenCalled())
    await act(async () => { await Promise.resolve() })
    expect(result.current.turns.map(t => t.id)).toEqual(["msg-q", "msg-a"])
    expect(result.current.isStreaming).toBe(true)
  })

  it("restores the view and explains a 409", async () => {
    const onStreamReset = vi.fn()
    const { result } = setup(onStreamReset)
    apiFetch.mockResolvedValueOnce(json(409, { error: "changed", reason: "conversation_changed", revision: 4 }))
    act(() => result.current.regenerateLastTurn())
    await waitFor(() => expect(result.current.isStreaming).toBe(false))
    expect(result.current.turns.map(t => t.id)).toEqual(["msg-q", "msg-a"])
    expect(toastError).toHaveBeenCalledWith(expect.stringContaining("changed"), expect.anything())
    expect(onStreamReset).toHaveBeenCalled()
  })

  it("puts the edited message in place of the old one after 202", async () => {
    const { result } = setup()
    apiFetch.mockResolvedValueOnce(json(202, { status: "accepted", kind: "edit_last", run_id: "run-3", trigger_message_id: "msg-q2", superseded_message_ids: ["msg-q", "msg-a"], revision: 4 }))
    act(() => result.current.editAndResend("msg-q", "  what colour is the blimp  "))
    expect(JSON.parse(apiFetch.mock.calls[0][1].body)).toEqual({ message_id: "msg-q", content: "what colour is the blimp" })
    await waitFor(() => expect(result.current.turns.map(t => t.id)).toEqual(["msg-q2"]))
    const edited = result.current.turns[0]
    expect(edited.parts[0].content).toBe("what colour is the blimp")
    expect(edited.metadata?.edit_of).toBe("msg-q")
  })

  it("keeps the message's files on the edited message", async () => {
    const { result } = setup()
    const files = [{ id: "att_1", filename: "blue-square.png", content_type: "image/png", size_bytes: 179, path: "attachments/chat-1/att_1/blue-square.png", preview_url: "/api/v1/agents/agent-1/chats/chat-1/attachments/att_1" }]
    act(() => result.current.loadHistory([{ ...history[0], metadata: { attachments: files } }, history[1]], { revision: 3 }))
    apiFetch.mockResolvedValueOnce(json(202, { status: "accepted", kind: "edit_last", run_id: "run-3", trigger_message_id: "msg-q2", superseded_message_ids: ["msg-q", "msg-a"], revision: 4 }))
    act(() => result.current.editAndResend("msg-q", "what colour is the blimp"))
    await waitFor(() => expect(result.current.turns.map(t => t.id)).toEqual(["msg-q2"]))
    expect(result.current.turns[0].metadata).toEqual({ attachments: files, edit_of: "msg-q" })
  })

  it("acts on the history revision after a reload", async () => {
    const { result } = setup()
    act(() => result.current.loadHistory(history, { revision: 7 }))
    apiFetch.mockResolvedValueOnce(json(409, { error: "changed", reason: "conversation_changed", revision: 8 }))
    act(() => result.current.regenerateLastTurn())
    expect(JSON.parse(apiFetch.mock.calls[0][1].body)).toEqual({ turn_id: "msg-a", expected_revision: 7 })
    await waitFor(() => expect(result.current.isStreaming).toBe(false))
  })

  it("edit-last sends the revision and an Idempotency-Key; any 409 keeps the message, shows the server's reason and reloads", async () => {
    const onStreamReset = vi.fn()
    const { result } = setup(onStreamReset)
    act(() => result.current.loadHistory(history, { revision: 5 }))
    apiFetch.mockResolvedValueOnce(json(409, { error: "Someone else answered first.", reason: "revision_conflict", revision: 6 }))
    act(() => result.current.editAndResend("msg-q", "what colour is the blimp"))
    const [url, init] = apiFetch.mock.calls[0]
    expect(url).toBe("/api/v1/agents/agent-1/chats/chat-1/edit-last?workspace_id=ws-1")
    expect(JSON.parse(init.body)).toEqual({ message_id: "msg-q", content: "what colour is the blimp", expected_revision: 5 })
    expect(init.headers["Idempotency-Key"]).toBeTruthy()
    await waitFor(() => expect(result.current.isStreaming).toBe(false))
    expect(result.current.turns.map(t => t.parts[0]?.content)).toEqual(["what colour is the zeppelin", "red"])
    expect(toastError).toHaveBeenCalledWith("Someone else answered first.", expect.anything())
    expect(onStreamReset).toHaveBeenCalled()
  })

  it("answers again after a live error on the first click: the saved error's id, read from history", async () => {
    const { result } = setup()
    act(() => result.current.loadHistory([history[0]], { revision: 4 }))
    act(() => socket.message({ type: "chat_event", channel: "session:chat-1", payload: { type: "error", content: "The model is unavailable." } }))
    const errorTurn = result.current.turns.at(-1)!
    expect(errorTurn.role).toBe("assistant")
    expect(errorTurn.localId).toBe(true)
    apiFetch.mockResolvedValueOnce(json(200, { messages: [{ id: "msg-q", role: "user", content: "what colour is the zeppelin", ts: "2026-12-01T10:00:00Z" }, { id: "msg-err", role: "system", content: "The model is unavailable.", ts: "2026-12-01T10:00:03Z", run_id: "run-1" }], revision: 5 }))
    apiFetch.mockResolvedValueOnce(json(202, { status: "accepted", kind: "answer_again", run_id: "run-2", trigger_message_id: "msg-q", superseded_message_ids: ["msg-err"], revision: 6 }))
    act(() => result.current.regenerateLastTurn())
    await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(2))
    expect(apiFetch.mock.calls[0][0]).toBe("/api/v1/chats/chat-1/messages?workspace_id=ws-1")
    const [url, init] = apiFetch.mock.calls[1]
    expect(url).toBe("/api/v1/agents/agent-1/chats/chat-1/answer-again?workspace_id=ws-1")
    expect(JSON.parse(init.body)).toEqual({ turn_id: "msg-err", expected_revision: 5 })
    expect(toastError).not.toHaveBeenCalled()
    expect(result.current.isStreaming).toBe(true)
  })

  it("a failed run (error, then a done without a message id) ends the run: one error turn, the chat idle", () => {
    const { result } = setup()
    act(() => result.current.loadHistory([history[0]], { revision: 4 }))
    act(() => { result.current.sendMessage("Summarise the plan") })
    expect(result.current.isStreaming).toBe(true)
    act(() => socket.message({ type: "chat_event", channel: "session:chat-1", payload: { type: "error", content: "The model is unavailable right now.", metadata: { run_id: "run-9" } } }))
    act(() => socket.message({ type: "chat_event", channel: "session:chat-1", payload: { type: "done", content: "", metadata: {} } }))
    expect(result.current.isStreaming).toBe(false)
    expect(result.current.runState?.status).not.toBe("running")
    const assistants = result.current.turns.filter(t => t.role === "assistant")
    expect(assistants).toHaveLength(1)
    expect(assistants[0].parts.map(p => p.content)).toEqual(["The model is unavailable right now."])
    expect(assistants[0].localId).toBe(true)
  })

  it("names an error turn by the id the server reported, with no history read", async () => {
    const { result } = setup()
    act(() => result.current.loadHistory([history[0]], { revision: 4 }))
    act(() => socket.message({ type: "chat_event", channel: "session:chat-1", payload: { type: "error", content: "Failed.", metadata: { message_id: "msg-err" } } }))
    expect(result.current.turns.at(-1)).toMatchObject({ id: "msg-err", localId: undefined })
    apiFetch.mockResolvedValueOnce(json(202, { status: "accepted", kind: "answer_again", run_id: "run-2", trigger_message_id: "msg-q", superseded_message_ids: ["msg-err"], revision: 6 }))
    act(() => result.current.regenerateLastTurn())
    expect(apiFetch).toHaveBeenCalledTimes(1)
    expect(JSON.parse(apiFetch.mock.calls[0][1].body)).toEqual({ turn_id: "msg-err", expected_revision: 4 })
  })

  it("falls back to the run id when the history can't be read", async () => {
    const { result } = setup()
    act(() => result.current.loadHistory([history[0]], { revision: 4 }))
    act(() => socket.message({ type: "chat_event", channel: "session:chat-1", payload: { type: "error", content: "Failed." } }))
    apiFetch.mockResolvedValueOnce(json(500, { error: "down" }))
    apiFetch.mockResolvedValueOnce(json(202, { status: "accepted", kind: "answer_again", run_id: "run-2", trigger_message_id: "msg-q", superseded_message_ids: [], revision: 6 }))
    act(() => result.current.regenerateLastTurn())
    await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(2))
    expect(JSON.parse(apiFetch.mock.calls[1][1].body)).toEqual({ turn_id: "msg-q", expected_revision: 4 })
  })

  it("edits only the last message", () => {
    const { result } = setup()
    act(() => result.current.loadHistory([...history, { id: "msg-q3", role: "user", content: "and now?", timestamp: new Date("2026-12-01T10:01:00Z") }]))
    act(() => result.current.editAndResend("msg-q", "changed"))
    expect(apiFetch).not.toHaveBeenCalled()
    expect(toastError).toHaveBeenCalledWith(expect.stringContaining("Only your last message"), expect.anything())
  })
})

describe("chat v5 context report", () => {
  it("takes the history context and drops it when a later history has none", () => {
    const { result } = setup()
    const context = { history_messages: 18, summarized_messages: 40, dropped_messages: 0, summarized: true, summary_available: true, history_tokens: 4100, history_budget_tokens: 18000, prompt_tokens: 9200, window_tokens: 200000, model: "m", measured_tokens: 0, measured_scope: "" as const }
    act(() => result.current.loadHistory(history, { revision: 9, context }))
    expect(result.current.contextReport).toEqual(context)
    act(() => result.current.loadHistory(history, { revision: 10, context: null }))
    expect(result.current.contextReport).toBeNull()
  })
})

describe("classic chat (no agentId): the old regenerate and edit path", () => {
  function classic() {
    const hook = renderHook(() => useChat({ wsUrl: "ws://test", getToken: async () => "t", sessionId: "chat-1", workspaceId: "ws-1" }))
    act(() => hook.result.current.loadHistory([...history, { id: "msg-q2", role: "user", content: "and the hull?", timestamp: new Date("2026-12-01T10:01:00Z") }, { id: "msg-a2", role: "assistant", content: "grey", timestamp: new Date("2026-12-01T10:01:05Z") }]))
    send.mockClear()
    return hook
  }

  it("regenerates over the socket, never through the rerun route", () => {
    const { result } = classic()
    act(() => result.current.regenerateLastTurn())
    expect(apiFetch).not.toHaveBeenCalled()
    expect(send).toHaveBeenCalled()
  })

  it("edits an earlier message over the socket, as before v5", () => {
    const { result } = classic()
    act(() => result.current.editAndResend("msg-q", "what colour is the airship"))
    expect(apiFetch).not.toHaveBeenCalled()
    expect(toastError).not.toHaveBeenCalled()
    expect(send).toHaveBeenCalled()
    expect(JSON.stringify(send.mock.calls)).toContain("what colour is the airship")
  })
})
