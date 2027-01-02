import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"
import { useEffect } from "react"

// Safe retry (handoff §5.2): an unconfirmed send goes again on reconnect with
// the same client_message_id, and the server's duplicate answer settles it as
// sent.
const transport = vi.hoisted(() => ({
  send: vi.fn(),
  status: "connected" as string,
  onMessage: undefined as undefined | ((message: unknown) => void),
  repeats: false,
}))
vi.mock("@/hooks/use-websocket", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/hooks/use-websocket")>(),
  useWebSocket: (options: { onMessage?: (message: unknown) => void; onRepeatSupport?: (supported: boolean | null) => void }) => {
    transport.onMessage = options.onMessage
    const { onRepeatSupport } = options
    const { status } = transport
    useEffect(() => { onRepeatSupport?.(status === "connected" ? transport.repeats : null) }, [status, onRepeatSupport])
    return { status: transport.status, send: transport.send, retry: vi.fn() }
  },
}))

import { useChat } from "@/hooks/use-chat"
import { CHAT_V5_SEND_OPT_INS, parseMessageAccepted, parseMessageQueued } from "@/lib/chat-v5-api"

function start() {
  return renderHook(() => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", sendOptIns: CHAT_V5_SEND_OPT_INS }))
}
const sends = () => transport.send.mock.calls.map(([frame]) => frame).filter((frame) => frame?.type === "send_message")
const payloadOf = (frame: { payload: string }) => JSON.parse(frame.payload) as Record<string, unknown>
const accepted = (payload: Record<string, unknown>) =>
  transport.onMessage?.({ type: "message_accepted", channel: "session:chat-1", payload: { session_id: "chat-1", duplicate: true, ...payload } })

beforeEach(() => {
  transport.send.mockReset()
  transport.status = "connected"
  transport.repeats = true
})

it("goes only once when the server that comes back does not recognise a repeat", () => {
  const { result, rerender } = start()
  act(() => { result.current.sendMessage("hello") })
  transport.status = "disconnected"
  rerender()
  transport.status = "connected"
  transport.repeats = false
  rerender()
  expect(sends()).toHaveLength(1)
})

describe("a send whose answer was lost in a reconnect", () => {
  it("goes again with the same client_message_id once the socket is back", () => {
    const { result, rerender } = start()
    act(() => { result.current.sendMessage("hello") })
    const first = payloadOf(sends()[0])
    expect(typeof first.client_message_id).toBe("string")

    transport.status = "disconnected"
    rerender()
    transport.status = "connected"
    rerender()

    const all = sends().map(payloadOf)
    expect(all).toHaveLength(2)
    expect(all[1].client_message_id).toBe(first.client_message_id)
    expect(all[1].content).toBe("hello")
    // Still one message on screen.
    expect(result.current.turns.filter((t) => t.role === "user")).toHaveLength(1)
  })

  it("treats message_accepted (saved) as success: one turn, no spinner, a new id for the next send", () => {
    const { result } = start()
    act(() => { result.current.sendMessage("hello") })
    const first = payloadOf(sends()[0])
    act(() => { accepted({ client_message_id: first.client_message_id, receipt_id: first.receipt_id, status: "saved", message_id: "msg-1" }) })
    expect(result.current.isStreaming).toBe(false)
    const users = result.current.turns.filter((t) => t.role === "user")
    expect(users).toHaveLength(1)
    expect(users[0].originalMessageId).toBe("msg-1")

    act(() => { result.current.sendMessage("hello") })
    expect(payloadOf(sends()[1]).client_message_id).not.toBe(first.client_message_id)
  })

  it("does not resend after the send was confirmed", () => {
    const { result, rerender } = start()
    act(() => { result.current.sendMessage("hello") })
    const first = payloadOf(sends()[0])
    act(() => { accepted({ client_message_id: first.client_message_id, receipt_id: first.receipt_id, status: "saved", message_id: "msg-1" }) })
    transport.status = "disconnected"
    rerender()
    transport.status = "connected"
    rerender()
    expect(sends()).toHaveLength(1)
  })

  it("drops the turn when the original was removed from the queue", () => {
    const { result } = start()
    act(() => { result.current.sendMessage("hello") })
    const first = payloadOf(sends()[0])
    act(() => { accepted({ client_message_id: first.client_message_id, receipt_id: first.receipt_id, status: "removed", item_id: "cq_1" }) })
    expect(result.current.isStreaming).toBe(false)
    expect(result.current.turns.filter((t) => t.role === "user")).toHaveLength(0)
  })

  it("ignores another send's or another chat's duplicate answer", () => {
    const { result } = start()
    act(() => { result.current.sendMessage("hello") })
    act(() => {
      accepted({ client_message_id: "someone-else", receipt_id: "other", status: "saved", message_id: "msg-9" })
      transport.onMessage?.({ type: "message_accepted", channel: "session:chat-2", payload: { session_id: "chat-2", duplicate: true, status: "saved" } })
    })
    expect(result.current.isStreaming).toBe(true)
    expect(result.current.turns.filter((t) => t.role === "user")).toHaveLength(1)
  })
})

describe("duplicate answer parsing", () => {
  it("reads message_accepted and the duplicate flag of message_queued", () => {
    expect(parseMessageAccepted({ session_id: "c", duplicate: true, status: "saved", message_id: "m", client_message_id: "id", receipt_id: "r" }))
      .toEqual({ sessionId: "c", status: "saved", messageId: "m", clientMessageId: "id", receiptId: "r" })
    expect(parseMessageAccepted({ session_id: "c", duplicate: true, status: "removed", item_id: "cq" })).toEqual({ sessionId: "c", status: "removed", itemId: "cq" })
    expect(parseMessageAccepted({ session_id: "c", status: "saved" })).toBeUndefined()
    expect(parseMessageAccepted({ session_id: "c", duplicate: true, status: "queued" })).toBeUndefined()
    expect(parseMessageQueued({ session_id: "c", item_id: "cq", position: 1, duplicate: true })).toMatchObject({ itemId: "cq", duplicate: true })
  })
})
