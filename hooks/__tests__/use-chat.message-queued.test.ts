import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"

const transport = vi.hoisted(() => ({ send: vi.fn(), onMessage: undefined as undefined | ((message: unknown) => void) }))
vi.mock("@/hooks/use-websocket", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/hooks/use-websocket")>(),
  useWebSocket: (options: { onMessage?: (message: unknown) => void }) => {
    transport.onMessage = options.onMessage
    return { status: "connected", send: transport.send, retry: vi.fn() }
  },
}))

import { useChat } from "@/hooks/use-chat"
import { CHAT_V5_SEND_OPT_INS } from "@/lib/chat-v5-api"

function start(optIn = true) {
  return renderHook(() => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", sendOptIns: optIn ? CHAT_V5_SEND_OPT_INS : undefined }))
}
const sends = () => transport.send.mock.calls.map(([frame]) => frame).filter((frame) => frame?.type === "send_message")
const payloadOf = (frame: { payload: string }) => JSON.parse(frame.payload) as Record<string, unknown>
const queued = (receiptId: string | undefined, itemId = "cq_1", sessionId = "chat-1") =>
  transport.onMessage?.({ type: "message_queued", channel: `session:${sessionId}`, payload: { session_id: sessionId, item_id: itemId, position: 1, ...(receiptId ? { receipt_id: receiptId } : {}) } })

beforeEach(() => { transport.send.mockReset() })

describe("a send that the server queues (serial mailbox)", () => {
  it("opts in with queue_if_busy and a receipt", () => {
    const { result } = start()
    act(() => { result.current.sendMessage("hello") })
    const payload = payloadOf(sends()[0])
    expect(payload).toMatchObject({ session_id: "chat-1", content: "hello", queue_if_busy: true })
    expect(typeof payload.receipt_id).toBe("string")
  })

  it("drops the optimistic turn and the spinner on its own message_queued, and shows the item once", () => {
    const { result } = start()
    act(() => { result.current.sendMessage("hello") })
    expect(result.current.isStreaming).toBe(true)
    expect(result.current.turns.filter((t) => t.role === "user")).toHaveLength(1)
    const receipt = payloadOf(sends()[0]).receipt_id as string

    act(() => { queued(receipt) })
    expect(result.current.isStreaming).toBe(false)
    expect(result.current.turns).toEqual([])
    // The queue is asked for its item (no queue_updated arrived yet).
    expect(transport.send.mock.calls.filter(([frame]) => frame?.type === "queue_list")).toHaveLength(1)

    // A repeated ack, or the broadcast, adds no turn and no second send.
    act(() => {
      queued(receipt)
      transport.onMessage?.({ type: "queue_updated", channel: "session:chat-1", payload: { chat_id: "chat-1", paused: false, credential_waits: [], items: [{ id: "cq_1", chat_id: "chat-1", user_id: "user-1", content: "hello", attachments: [], position: 1, state: "queued", created_at: "2026-12-11T10:00:00Z" }] } })
    })
    expect(result.current.turns).toEqual([])
    expect(result.current.queue.state.items.map((i) => i.id)).toEqual(["cq_1"])
    expect(sends()).toHaveLength(1)
  })

  it("ignores another sender's ack or another chat's", () => {
    const { result } = start()
    act(() => { result.current.sendMessage("hello") })
    const receipt = payloadOf(sends()[0]).receipt_id as string
    act(() => {
      queued("someone-else")
      queued(undefined)
      queued(receipt, "cq_9", "chat-2")
    })
    expect(result.current.isStreaming).toBe(true)
    expect(result.current.turns.filter((t) => t.role === "user")).toHaveLength(1)
  })

  it("a client without the opt-in sends neither queue_if_busy nor a receipt", () => {
    const { result } = start(false)
    act(() => { result.current.sendMessage("hello") })
    const payload = payloadOf(sends()[0])
    expect(payload.queue_if_busy).toBeUndefined()
    expect(payload.receipt_id).toBeUndefined()
    expect(payload.client_message_id).toBeUndefined()
  })

  it("sends the same client_message_id when the same message is sent again after a failed send", () => {
    const { result } = start()
    transport.send.mockReturnValueOnce(false)
    act(() => { expect(result.current.sendMessage("hello")).toBe(false) })
    act(() => { result.current.sendMessage("hello") })
    const [first, retry] = sends().map(payloadOf)
    expect(typeof first.client_message_id).toBe("string")
    expect(retry.client_message_id).toBe(first.client_message_id)
    // Each attempt still has its own receipt.
    expect(retry.receipt_id).not.toBe(first.receipt_id)
  })

  it("starts a new client_message_id once the send is confirmed queued", () => {
    const { result } = start()
    act(() => { result.current.sendMessage("hello") })
    const first = payloadOf(sends()[0])
    act(() => { queued(first.receipt_id as string) })
    act(() => { result.current.sendMessage("hello") })
    expect(payloadOf(sends()[1]).client_message_id).not.toBe(first.client_message_id)
  })
})
