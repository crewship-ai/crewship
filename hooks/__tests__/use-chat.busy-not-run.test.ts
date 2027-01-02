// A message sent while the agent was busy elsewhere vanished on reload. The server now saves it as not run
// (agent_busy with its message_id); the chat shows the same note the history holds (notrun-<id>) with Send again, which
// runs that saved message once more (send_message with resend_of) and never adds a second one. A busy reply without
// a message_id is the old bounce: nothing was saved.
import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"

const transport = vi.hoisted(() => ({ status: "connected", send: vi.fn(), ensure: vi.fn(), onMessage: undefined as undefined | ((message: unknown) => void) }))
vi.mock("@/hooks/use-websocket", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/hooks/use-websocket")>(),
  useWebSocket: (options: { onMessage?: (message: unknown) => void }) => {
    transport.onMessage = options.onMessage
    return { status: transport.status, send: transport.send, retry: vi.fn(), ensureCredentialWindow: transport.ensure }
  },
}))

import { resendableNotRun, useChat, type ChatTurn } from "@/hooks/use-chat"

const SAVED = "Your message is saved. The agent is busy with another run, so it did not run yet. Send it again once the agent is free."
const refs = [{ page_id: "page-1", version: "1" }]
const event = (type: string, content: string, metadata: Record<string, unknown>) =>
  transport.onMessage?.({ type: "chat_event", channel: "session:chat-1", payload: { type, content, metadata } })
const sends = () => transport.send.mock.calls.map(([frame]) => frame).filter(frame => frame.type === "send_message").map(frame => JSON.parse(frame.payload))

function start() {
  const refused = vi.fn()
  const hook = renderHook(() => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", onSendRefused: refused }))
  act(() => { hook.result.current.sendMessage("Doplň Loan ID", { artifact_refs: refs }) })
  return { ...hook, refused }
}

beforeEach(() => {
  transport.status = "connected"
  transport.send.mockReset()
  transport.ensure.mockReset().mockReturnValue(true)
})

it.each(["allow turned off", "sheet removed", "version changed"])("does not send after refresh when %s", async () => {
  let ready!: (ok: boolean) => void
  transport.ensure.mockReturnValue(new Promise<boolean>(resolve => { ready = resolve }))
  let allowed = true
  const { result } = renderHook(() => useChat({
    wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1",
    validateSheetConsent: () => allowed,
  }))
  let sent: boolean | Promise<boolean> = false
  act(() => { sent = result.current.sendMessage("Edit my Sheet", { artifact_refs: refs }) })
  expect(sends()).toHaveLength(0)
  allowed = false
  await act(async () => { ready(true); expect(await sent).toBe(false) })
  expect(sends()).toHaveLength(0)
})

it("keeps the draft unconfirmed after a refreshed send disconnects and does not send again", async () => {
  transport.ensure.mockResolvedValue(true)
  const view = renderHook(() => useChat({
    wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1",
    validateSheetConsent: () => true,
  }))
  let sent: boolean | Promise<boolean> = false
  await act(async () => { sent = view.result.current.sendMessage("Edit my Sheet", { artifact_refs: refs }) })
  expect(sends()).toHaveLength(1)
  expect(sends()[0].receipt_id).toEqual(expect.any(String))
  transport.status = "disconnected"
  await act(async () => { view.rerender() })
  expect(await sent).toBe(false)
  transport.status = "connected"
  await act(async () => { view.rerender() })
  expect(sends()).toHaveLength(1)
})

it("clears a refreshed send only on its matching saved receipt", async () => {
  transport.ensure.mockResolvedValue(true)
  const { result } = renderHook(() => useChat({
    wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1",
    validateSheetConsent: () => true,
  }))
  let sent: boolean | undefined
  let completion: Promise<unknown>
  await act(async () => {
    completion = Promise.resolve(result.current.sendMessage("Edit my Sheet", { artifact_refs: refs })).then(value => { sent = value })
  })
  const id = sends()[0].receipt_id
  act(() => { transport.onMessage?.({ type: "sheet_send_accepted", channel: "session:other", payload: { receipt_id: id } }) })
  act(() => { transport.onMessage?.({ type: "sheet_send_accepted", channel: "session:chat-1", payload: { receipt_id: "other" } }) })
  expect(sent).toBeUndefined()
  await act(async () => {
    transport.onMessage?.({ type: "sheet_send_accepted", channel: "session:chat-1", payload: { receipt_id: id } })
    await completion
  })
  expect(sent).toBe(true)
})

it("settles a refreshed Sheet refusal only for the matching receipt", async () => {
  transport.ensure.mockResolvedValue(true)
  const refused = vi.fn()
  const { result } = renderHook(() => useChat({
    wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", onSendRefused: refused,
  }))
  let sent: boolean | Promise<boolean> = false
  await act(async () => { sent = result.current.sendMessage("Edit my Sheet", { artifact_refs: refs }) })
  const id = sends()[0].receipt_id
  act(() => { event("error", "Stale", { reason: "consent_stale", receipt_id: "different" }) })
  expect(refused).not.toHaveBeenCalled()
  expect(result.current.isStreaming).toBe(true)
  act(() => { event("error", "Stale", { reason: "consent_stale", receipt_id: id }) })
  expect(await sent).toBe(false)
  expect(refused).toHaveBeenCalledExactlyOnceWith("consent_stale")
  expect(result.current.turns).toEqual([])
  expect(result.current.isStreaming).toBe(false)
})

it("reuses the acknowledged saved turn only after fresh consent for the same Sheet", () => {
  const { result, refused } = start()
  act(() => {
    event("user_message", "Doplň Loan ID", { author_user_id: "user-1", message_id: "saved-race" })
    event("error", "Saved, allow again", { reason: "consent_stale", status: "not_run", message_id: "saved-race", artifact_refs: refs })
  })
  expect(refused).not.toHaveBeenCalled()
  expect(result.current.resendNotRun("saved-race")).toBe(false)
  expect(result.current.resendNotRun("saved-race", [{ page_id: "another", version: "2" }])).toBe(false)
  act(() => {
    expect(result.current.resendNotRun("saved-race", [{ page_id: "page-1", version: "2" }])).toBe(true)
  })
  expect(sends().at(-1)?.metadata).toEqual({ resend_of: "saved-race", artifact_refs: [{ page_id: "page-1", version: "2" }] })
  expect(result.current.turns.filter(turn => turn.role === "user")).toHaveLength(1)
})

it("makes an ordinary unacknowledged Sheet send recoverable on disconnect", async () => {
  const view = start()
  transport.status = "disconnected"
  await act(async () => { view.rerender() })
  expect(view.refused).toHaveBeenCalledExactlyOnceWith("sheet_send_unconfirmed")
  expect(view.result.current.isStreaming).toBe(false)
  expect(view.result.current.turns).toEqual([])
})

describe("a message the busy agent did not run", () => {
  it("shows the saved message's note, not an agent error, and keeps the composer as it is", () => {
    const { result, refused } = start()
    act(() => { event("agent_busy", SAVED, { chat_id: "chat-1", message_id: "m1", status: "not_run" }) })
    const last = result.current.turns.at(-1)!
    expect(last).toMatchObject({ id: "notrun-m1", role: "system", isStreaming: false })
    expect(last.parts[0]).toMatchObject({ type: "error", content: SAVED })
    expect(result.current.turns.filter(turn => turn.role === "assistant")).toEqual([])
    expect(result.current.isStreaming).toBe(false)
    expect(refused).toHaveBeenCalledWith("busy_saved")
    expect(resendableNotRun(result.current.turns)).toBe("m1")
  })

  it("Send again runs the saved message with its Sheet, without a second message", () => {
    const { result } = start()
    act(() => { event("agent_busy", SAVED, { chat_id: "chat-1", message_id: "m1", status: "not_run" }) })
    transport.send.mockClear()
    let sent!: ReturnType<typeof result.current.resendNotRun>
    act(() => { sent = result.current.resendNotRun("m1") })
    expect(sent).toBe(true)
    expect(sends()).toEqual([{ session_id: "chat-1", content: "Doplň Loan ID", metadata: { resend_of: "m1", artifact_refs: refs } }])
    expect(result.current.turns.filter(turn => turn.role === "user")).toHaveLength(1)
    expect(result.current.turns.some(turn => turn.id === "notrun-m1")).toBe(false)
    expect(result.current.isStreaming).toBe(true)
    // Busy again: the same message keeps its one note.
    act(() => { event("agent_busy", SAVED, { chat_id: "chat-1", message_id: "m1", status: "not_run" }) })
    expect(result.current.turns.filter(turn => turn.id === "notrun-m1")).toHaveLength(1)
    expect(result.current.turns.filter(turn => turn.role === "user")).toHaveLength(1)
  })

  it("a busy reply without a saved message is the old refusal: the composer gets its message back", () => {
    const { result, refused } = start()
    act(() => { event("agent_busy", "The agent is busy with another run right now. Please wait for it to finish.", { chat_id: "chat-1" }) })
    expect(refused).toHaveBeenCalledWith("busy")
    expect(result.current.turns.some(turn => turn.id.startsWith("notrun-"))).toBe(false)
    expect(resendableNotRun(result.current.turns)).toBeUndefined()
  })

  it("offers no Send again for a message that runs by itself once a place is free", () => {
    const { result } = start()
    const text = "Your message is saved and runs on its own when a place is free: this crew already runs as many agents as it can at once."
    act(() => { event("error", text, { message_id: "m1", status: "not_run", not_run_reason: "waiting_for_place", waiting_for_place: true }) })
    expect(result.current.turns.at(-1)).toMatchObject({ id: "notrun-m1", role: "system", metadata: { waiting_for_place: true } })
    expect(resendableNotRun(result.current.turns)).toBeUndefined()
    // Its access ended before a place came free: now the person sends it again.
    expect(resendableNotRun([...result.current.turns, { id: "credwait-refused-m1", role: "system" }])).toBe("m1")
    // Taking back an older message says nothing about this one: it still starts on its own.
    expect(resendableNotRun([...result.current.turns, { id: "credwait-withdrawn-m0", role: "system" }])).toBeUndefined()
  })

  it("offers Send again from history only while no agent reply follows the note", () => {
    const at = new Date()
    const user: ChatTurn = { id: "m1", role: "user", parts: [{ id: "p", type: "text", content: "Doplň", timestamp: at }], isStreaming: false, timestamp: at, metadata: { artifact_refs: refs } }
    const note: ChatTurn = { id: "notrun-m1", role: "system", parts: [{ id: "n", type: "error", content: SAVED, timestamp: at }], isStreaming: false, timestamp: at }
    const reply: ChatTurn = { id: "a1", role: "assistant", parts: [{ id: "r", type: "text", content: "Hotovo", timestamp: at }], isStreaming: false, timestamp: at }
    expect(resendableNotRun([user, note])).toBe("m1")
    expect(resendableNotRun([user, note, reply])).toBeUndefined()
    expect(resendableNotRun([user])).toBeUndefined()
  })

  // Every run the server refused after saving the message (runtime, build, review) is not run too.
  it.each([
    ["error", { reason: "runtime_unavailable" }],
    ["crew_provisioning", { status: "failed" }],
  ])("a %s for a saved message gets the same note and Send again", (type, extra) => {
    const { result, refused } = start()
    act(() => { event("user_message", "Doplň Loan ID", { author_user_id: "user-1", message_id: "m2" }) })
    act(() => { event(type, "Your message was saved but did not run: no runtime is available.", { ...extra, message_id: "m2", status: "not_run", not_run_reason: "runtime_unavailable" }) })
    expect(result.current.turns.filter(turn => turn.id === "notrun-m2")).toHaveLength(1)
    // The reason travels with the live note: the thread offers the rebuild from it.
    expect(result.current.turns.find(turn => turn.id === "notrun-m2")?.metadata).toMatchObject({ message_id: "m2", not_run_reason: "runtime_unavailable" })
    expect(resendableNotRun(result.current.turns)).toBe("m2")
    expect(refused).not.toHaveBeenCalledWith("refused", expect.anything())
  })

  it("a stale Sheet send returns to the composer without an error turn", () => {
    const { refused, result } = start()
    act(() => { event("error", "The Sheet changed after you allowed it. Allow it again.", { reason: "consent_stale" }) })
    expect(refused).toHaveBeenCalledExactlyOnceWith("consent_stale")
    expect(result.current.turns).toEqual([])
    expect(result.current.isStreaming).toBe(false)
  })

  it("an error during a run of a saved message leaves the composer alone", () => {
    const { refused } = start()
    act(() => { event("user_message", "Doplň Loan ID", { author_user_id: "user-1", message_id: "m3" }) })
    act(() => { event("error", "The agent stopped.", {}) })
    expect(refused).not.toHaveBeenCalled()
  })
})

it.each(["accepted", "refused", "disconnect", "timeout"])("waits for the sending tab's explicit document receipt: %s", async outcome => {
  const { result, rerender } = renderHook(() => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", sendOptIns: { queue_if_busy: true, defer_on_missing_credential: true, native_attachments: true, stream_reasoning: true } }))
  if (outcome === "timeout") vi.useFakeTimers()
  let confirmation!: boolean | Promise<boolean>
  const doc = { open_document: { page_id: "budget", view: "viewing" } }
  act(() => { confirmation = result.current.sendMessage("Read", doc, true) })
  const frame = sends()[0]
  expect(frame.queue_if_busy).toBe(false)
  expect(frame.document_choice).toBe(true)
  expect(frame.receipt_id).toEqual(expect.any(String))
  expect(confirmation).toBeInstanceOf(Promise)
  const reply = (id: string, accepted: boolean) => transport.onMessage?.({ type: accepted ? "sheet_send_accepted" : "document_send_refused", channel: "session:chat-1", payload: { receipt_id: id } })
  act(() => reply("other-tab", true))
  if (outcome === "disconnect") { transport.status = "disconnected"; rerender() }
  else if (outcome === "timeout") {
    try { act(() => { vi.advanceTimersByTime(15001) }) } finally { vi.useRealTimers() }
  }
  else act(() => reply(frame.receipt_id, outcome === "accepted"))
  expect(await confirmation).toBe(outcome === "accepted")
  transport.status = "connected"; rerender()
  expect(sends()).toHaveLength(1)
})


it("keeps an automatic document hint queueable", () => {
  const { result } = renderHook(() => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", sendOptIns: { queue_if_busy: true, defer_on_missing_credential: true, native_attachments: true, stream_reasoning: true } }))
  act(() => { result.current.sendMessage("Read", { open_document: { page_id: "budget", view: "viewing" } }) })
  expect(sends()[0].queue_if_busy).toBe(true)
  expect(sends()[0].document_choice).toBeUndefined()
})

it.each(["late", "retry", "new text", "new document", "silent"])("tracks unconfirmed document sends by identity: %s", async mode => {
  vi.useFakeTimers()
  try {
    const { result } = renderHook(() => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1" }))
    const late = vi.fn()
    const submit = (text: string, page: string, callback: () => void) => {
      act(() => { result.current.sendMessage(text, { open_document: { page_id: page, view: "viewing" } }, callback) })
    }
    submit("Read", "budget", late)
    const first = sends()[0]
    expect(first.client_message_id).toEqual(expect.any(String))
    act(() => { vi.advanceTimersByTime(16000) })
    expect(late).not.toHaveBeenCalled()
    expect(sends()).toHaveLength(1)
    if (mode === "silent") {
      act(() => { vi.advanceTimersByTime(60000) })
      expect(sends()).toHaveLength(1)
      expect(late).not.toHaveBeenCalled()
      return
    }
    const next = vi.fn()
    if (mode !== "late") {
      submit(mode === "new text" ? "Summarize" : "Read", mode === "new document" ? "other" : "budget", next)
      const second = sends()[1]
      expect(second.receipt_id).not.toBe(first.receipt_id)
      if (mode === "retry") {
        expect(second.client_message_id).toBe(first.client_message_id)
        act(() => transport.onMessage?.({ type: "message_accepted", channel: "session:chat-1", payload: {
          session_id: "chat-1", duplicate: true, status: "saved", message_id: "m1", receipt_id: second.receipt_id, client_message_id: first.client_message_id,
        } }))
        expect(result.current.isStreaming).toBe(false)
        expect(result.current.turns).toHaveLength(0)
      } else expect(second.client_message_id).not.toBe(first.client_message_id)
    }
    act(() => transport.onMessage?.({ type: "sheet_send_accepted", channel: "session:chat-1", payload: { receipt_id: first.receipt_id } }))
    expect(late).toHaveBeenCalledTimes(mode === "retry" ? 0 : 1)
    expect(next).not.toHaveBeenCalled()
    if (mode.startsWith("new")) expect(result.current.isStreaming).toBe(true)
  } finally { vi.useRealTimers() }
})
