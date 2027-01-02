import { describe, expect, it, vi } from "vitest"

vi.mock("@/lib/toast", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { act, renderHook } from "@testing-library/react"
import { useChatQueue } from "@/hooks/use-chat"
import { toast } from "@/lib/toast"

function setup(sessionId = "c1") {
  const sent: Array<{ type: string; channel?: string; payload?: unknown }> = []
  const sendRef = { current: (msg: { type: string; channel?: string; payload?: unknown }) => { sent.push(msg) } }
  const hook = renderHook(({ id }) => useChatQueue(id, sendRef), { initialProps: { id: sessionId } })
  return { hook, sent }
}

const queueUpdated = (chatId: string, items: unknown[], paused = false) => ({
  type: "queue_updated",
  channel: `session:${chatId}`,
  payload: { chat_id: chatId, items, paused, credential_waits: [] },
})

const item = (id: string, state = "queued", user = "u1") => ({ id, chat_id: "c1", user_id: user, content: id, attachments: [], position: 1, state, created_at: "2026-12-02T10:00:00Z" })

describe("useChatQueue", () => {
  it("sends queue verbs for the current session", () => {
    const { hook, sent } = setup()
    act(() => {
      expect(hook.result.current.surface.enqueue("next question")).toBe(true)
      hook.result.current.surface.remove("cq_1")
      hook.result.current.surface.sendNow("cq_2")
      hook.result.current.surface.refresh()
    })
    expect(sent.map(f => f.type)).toEqual(["send_message", "queue_remove", "queue_send_now", "queue_list"])
    expect(JSON.parse(sent[0].payload as string)).toMatchObject({ session_id: "c1", content: "next question", queue_if_busy: true })
    expect(hook.result.current.surface.enqueue("   ")).toBe(false)
  })

  it("reports every verb as not sent while the socket is not open", () => {
    const sendRef = { current: (_msg: unknown) => false }
    const hook = renderHook(() => useChatQueue("c1", sendRef))
    expect(hook.result.current.surface.enqueue("next question")).toBe(false)
    expect(hook.result.current.surface.remove("cq_1")).toBe(false)
    expect(hook.result.current.surface.sendNow("cq_1")).toBe(false)
    expect(hook.result.current.surface.refresh()).toBe(false)
    sendRef.current = () => true
    expect(hook.result.current.surface.enqueue("next question")).toBe(true)
  })

  it("reuses one client_message_id for a queued message until its ack arrives", () => {
    let open = false
    const sent: Array<{ payload?: unknown }> = []
    const sendRef = { current: (msg: { type: string; payload?: unknown }) => { sent.push(msg); return open } }
    const hook = renderHook(() => useChatQueue("c1", sendRef))
    const idOf = (i: number) => (JSON.parse(sent[i].payload as string) as { client_message_id?: string; receipt_id?: string })
    expect(hook.result.current.surface.enqueue("next question")).toBe(false)
    open = true
    expect(hook.result.current.surface.enqueue("next question")).toBe(true)
    // A reconnect before the ack: the same message goes again under the same id.
    expect(hook.result.current.surface.enqueue("next question")).toBe(true)
    const id = idOf(0).client_message_id
    expect(id).toMatch(/^[0-9a-f-]{36}$/)
    expect(idOf(1).client_message_id).toBe(id)
    expect(idOf(2).client_message_id).toBe(id)
    expect(idOf(2).receipt_id).toBe(id)
    // Another text is another message.
    hook.result.current.surface.enqueue("other")
    expect(idOf(3).client_message_id).not.toBe(id)
    // Once confirmed, the same text again is a new message.
    const otherId = idOf(3).client_message_id
    act(() => { hook.result.current.handleFrame({ type: "message_queued", payload: { session_id: "c1", item_id: "cq_1", position: 1, receipt_id: otherId } }, "c1") })
    hook.result.current.surface.enqueue("other")
    expect(idOf(sent.length - 1).client_message_id).not.toBe(otherId)
  })

  it("keeps the queue the server announces for this session only", () => {
    const { hook } = setup()
    act(() => {
      expect(hook.result.current.handleFrame(queueUpdated("c1", [item("cq_1", "paused", "u2")], true), "c1")).toBe(true)
    })
    expect(hook.result.current.surface.state.paused).toBe(true)
    expect(hook.result.current.surface.state.items[0]).toMatchObject({ id: "cq_1", userId: "u2", state: "paused" })
    act(() => { hook.result.current.handleFrame(queueUpdated("c2", [item("other")]), "c2") })
    expect(hook.result.current.surface.state.items).toHaveLength(1)
  })

  it("resets on session change", () => {
    const { hook } = setup()
    act(() => { hook.result.current.handleFrame(queueUpdated("c1", [item("cq_1")]), "c1") })
    hook.rerender({ id: "c2" })
    expect(hook.result.current.surface.state).toMatchObject({ chatId: "c2", items: [] })
  })

  it("asks for the queue when the ack arrives before the broadcast", () => {
    const { hook, sent } = setup()
    act(() => { hook.result.current.handleFrame({ type: "message_queued", payload: { session_id: "c1", item_id: "cq_9", position: 1 } }, "c1") })
    expect(sent.map(f => f.type)).toEqual(["queue_list"])
    act(() => { hook.result.current.handleFrame(queueUpdated("c1", [item("cq_9")]), "c1") })
    act(() => { hook.result.current.handleFrame({ type: "message_queued", payload: { session_id: "c1", item_id: "cq_9", position: 1 } }, "c1") })
    expect(sent).toHaveLength(1)
  })

  it("waits for the matching successful remove acknowledgement before editing", () => {
    const { hook, sent } = setup()
    const edit = vi.fn()
    const second = vi.fn()
    act(() => {
      expect(hook.result.current.surface.removeForEdit("cq_1", "text", edit)).toBe("sent")
      expect(hook.result.current.surface.removeForEdit("cq_2", "text", second)).toBe("pending")
    })
    expect(sent).toHaveLength(1)
    const ack = { ...JSON.parse(sent[0].payload as string), action: "queue_remove", ok: true }
    act(() => {
      hook.result.current.handleFrame(queueUpdated("c1", []), "c1")
      hook.result.current.handleFrame({ type: "queue_action_result", payload: { ...ack, request_id: "other" } }, "c1")
      hook.result.current.handleFrame({ type: "queue_action_result", payload: { ...ack, item_id: "cq_2" } }, "c1")
      hook.result.current.handleFrame({ type: "queue_action_result", payload: { ...ack, action: "queue_send_now" } }, "c1")
      hook.result.current.handleFrame({ type: "queue_action_result", payload: ack }, "c2")
    })
    expect(edit).not.toHaveBeenCalled()
    act(() => {
      hook.result.current.handleFrame({ type: "queue_action_result", payload: ack }, "c1")
      hook.result.current.handleFrame({ type: "queue_action_result", payload: ack }, "c1")
    })
    expect(edit).toHaveBeenCalledTimes(1)
    expect(second).not.toHaveBeenCalled()
    expect(hook.result.current.surface.editingItemId).toBeNull()
  })

  it("drops rejected and disconnected edits even when an old successful reply arrives later", () => {
    const { hook, sent } = setup()
    const edit = vi.fn()
    act(() => { hook.result.current.surface.removeForEdit("cq_1", "text", edit) })
    const rejected = { ...JSON.parse(sent[0].payload as string), action: "queue_remove", ok: false, error: "not_found" }
    act(() => {
      hook.result.current.handleFrame({ type: "queue_action_result", payload: rejected }, "c1")
      hook.result.current.handleFrame({ type: "queue_action_result", payload: { ...rejected, ok: true } }, "c1")
      expect(hook.result.current.surface.removeForEdit("cq_2", "text", edit)).toBe("sent")
    })
    const disconnected = { ...JSON.parse(sent[2].payload as string), action: "queue_remove", ok: true }
    act(() => {
      hook.result.current.cancelPendingEdit()
      hook.result.current.handleFrame({ type: "queue_action_result", payload: disconnected }, "c1")
      expect(hook.result.current.surface.removeForEdit("cq_2", "text", edit)).toBe("sent")
      hook.result.current.handleFrame({ type: "queue_action_result", payload: disconnected }, "c1")
    })
    expect(edit).not.toHaveBeenCalled()
    const retried = { ...JSON.parse(sent[3].payload as string), action: "queue_remove", ok: true }
    act(() => { hook.result.current.handleFrame({ type: "queue_action_result", payload: retried }, "c1") })
    expect(edit).toHaveBeenCalledTimes(1)
  })

  it("does not say a message is gone when the queue could not be read", () => {
    const { hook, sent } = setup()
    act(() => { hook.result.current.surface.removeForEdit("cq_1", "text", vi.fn()) })
    const ack = { ...JSON.parse(sent[0].payload as string), action: "queue_remove", ok: false }
    act(() => { hook.result.current.handleFrame({ type: "queue_action_result", payload: { ...ack, error: "unavailable" } }, "c1") })
    expect(toast.warning).toHaveBeenLastCalledWith("The queue could not be read, so nothing was changed. Your message may still be waiting.")
    expect(sent.at(-1)?.type).toBe("queue_list")
    act(() => { hook.result.current.handleFrame({ type: "queue_action_result", payload: { ...ack, error: "not_found" } }, "c1") })
    expect(toast.warning).toHaveBeenLastCalledWith("That queued message is no longer in the queue.")
  })

  it("warns and refreshes on a failed action, and ignores unrelated frames", () => {
    const { hook, sent } = setup()
    act(() => { hook.result.current.handleFrame({ type: "queue_action_result", payload: { session_id: "c1", item_id: "cq_1", action: "queue_remove", ok: false, error: "not_author" } }, "c1") })
    expect(toast.warning).toHaveBeenCalledWith("Only the author can change a queued message.")
    expect(sent.map(f => f.type)).toEqual(["queue_list"])
    expect(hook.result.current.handleFrame({ type: "chat_event" }, "c1")).toBe(false)
  })
})
