import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

vi.mock("@/lib/toast", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { act, renderHook } from "@testing-library/react"
import { useChatQueue } from "@/hooks/use-chat"
import { queuedEdits } from "@/lib/queued-edits"
import { toast } from "@/lib/toast"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"

const TEXT = "Also check the second quarter"
const draft = (chat = "c1") => useComposerStore.getState().drafts[composerDraftKey("u1", chat)] ?? ""
const item = (id: string) => ({ id, chat_id: "c1", user_id: "u1", content: TEXT, attachments: [], position: 1, state: "queued", created_at: "2026-12-02T10:00:00Z" })
const queue = (items: unknown[], chat = "c1") => ({ type: "queue_updated", channel: `session:${chat}`, payload: { chat_id: chat, items, paused: false, credential_waits: [] } })

function open(chat = "c1", hasRun: (id: string) => boolean | null = () => false) {
  const sent: Array<{ type: string; payload?: unknown }> = []
  const sendRef = { current: (msg: { type: string; payload?: unknown }) => { sent.push(msg) } }
  const hook = renderHook(({ id }) => useChatQueue(id, sendRef, id, { userId: "u1", hasRun }), { initialProps: { id: chat } })
  const answer = (over: Record<string, unknown> = {}) => {
    const frame = sent.find((f) => f.type === "queue_remove")!
    return { type: "queue_action_result", payload: { ...JSON.parse(frame.payload as string), action: "queue_remove", ok: true, ...over } }
  }
  const edit = () => act(() => { expect(hook.result.current.surface.removeForEdit("cq_1", TEXT)).toBe("sent") })
  const receive = (msg: { type: string; payload: unknown }, chan = "c1") => act(() => { hook.result.current.handleFrame(msg, chan) })
  return { hook, answer, edit, receive }
}

describe("editing a queued message never loses its text", () => {
  beforeEach(() => { vi.useFakeTimers(); localStorage.clear(); useComposerStore.setState({ drafts: {} }); vi.clearAllMocks() })
  afterEach(() => {
    for (const e of queuedEdits("u1", "c1")) localStorage.removeItem(e.itemId)
    vi.useRealTimers()
  })

  it("puts the text in the box only once the message has left the queue", () => {
    const { answer, edit, receive } = open()
    edit()
    expect(draft()).toBe("")
    receive(answer())
    expect(draft()).toBe(TEXT)
    expect(queuedEdits("u1", "c1")).toEqual([])
  })

  it("returns it to its own chat when the answer arrives after switching chats", () => {
    const { hook, answer, edit, receive } = open()
    edit()
    hook.rerender({ id: "c2" })
    receive(answer())
    expect(draft()).toBe(TEXT)
    expect(draft("c2")).toBe("")
  })

  it("returns it when the answer takes longer than ten seconds", () => {
    const { answer, edit, receive } = open()
    edit()
    act(() => { vi.advanceTimersByTime(12_000) })
    receive(answer())
    expect(draft()).toBe(TEXT)
  })

  it("returns it after a reload when the message is neither queued nor in the conversation", () => {
    const first = open()
    first.edit()
    first.hook.unmount()
    const again = open()
    again.receive(queue([]))
    act(() => { vi.advanceTimersByTime(2_000) })
    expect(draft()).toBe(TEXT)
    expect(toast.warning).toHaveBeenLastCalledWith("Your queued message is back in the message box. Check the conversation before sending it again.")
  })

  it("keeps one copy when the message is still in the queue", () => {
    const first = open()
    first.edit()
    first.hook.unmount()
    const again = open()
    again.receive(queue([item("cq_1")]))
    act(() => { vi.advanceTimersByTime(2_000) })
    expect(draft()).toBe("")
    expect(queuedEdits("u1", "c1")).toEqual([])
  })

  it("keeps one copy when the message has already run", () => {
    const first = open()
    first.edit()
    first.hook.unmount()
    const again = open("c1", () => true)
    again.receive(queue([]))
    act(() => { vi.advanceTimersByTime(2_000) })
    expect(draft()).toBe("")
    expect(queuedEdits("u1", "c1")).toEqual([])
  })

  it("waits for the conversation to load before deciding", () => {
    const first = open()
    first.edit()
    first.hook.unmount()
    let ran: boolean | null = null
    const again = open("c1", () => ran)
    again.receive(queue([]))
    act(() => { vi.advanceTimersByTime(5_000) })
    expect(draft()).toBe("")
    expect(queuedEdits("u1", "c1")).toHaveLength(1)
    ran = false
    act(() => { vi.advanceTimersByTime(2_000) })
    expect(draft()).toBe(TEXT)
  })

  it("does not overwrite other text in the box", () => {
    useComposerStore.getState().setDraft(composerDraftKey("u1", "c1"), "Something else")
    const { answer, edit, receive } = open()
    edit()
    receive(answer())
    expect(draft()).toBe(`Something else\n\n${TEXT}`)
  })

  it("returns it when a second Edit finds the message already removed by the first", () => {
    const { hook, answer, edit, receive } = open()
    edit()
    act(() => { vi.advanceTimersByTime(12_000) })
    edit()
    const second = queuedEdits("u1", "c1")[0].requestId
    receive(answer({ request_id: second, ok: false, error: "not_found" }))
    expect(hook.result.current.surface.editingItemId).toBeNull()
    receive(queue([]))
    act(() => { vi.advanceTimersByTime(2_000) })
    expect(draft()).toBe(TEXT)
  })

  it("does not claim the message left the queue when the server could not tell", () => {
    const { answer, edit, receive } = open()
    edit()
    receive(answer({ ok: false, error: "unavailable" }))
    expect(toast.warning).toHaveBeenLastCalledWith("The queue could not be read, so nothing was changed. Your message may still be waiting.")
    expect(queuedEdits("u1", "c1")).toHaveLength(1)
    receive(queue([item("cq_1")]))
    act(() => { vi.advanceTimersByTime(2_000) })
    expect(draft()).toBe("")
    expect(queuedEdits("u1", "c1")).toEqual([])
  })
})
