import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"
import { useEffect, useState } from "react"

// A message leaves the box when it is handed to the socket. If the connection,
// the server, the page or the sign-in goes before the server confirms it, the
// message must still arrive, once.
const transport = vi.hoisted(() => ({
  send: vi.fn(),
  status: "connected" as string,
  onMessage: undefined as undefined | ((message: unknown) => void),
  onConnect: undefined as undefined | (() => void),
  /** What the server answers a ping: whether it recognises a repeat, null for no answer yet. */
  repeats: true as boolean | null,
  onRepeatSupport: undefined as undefined | ((supported: boolean | null) => void),
}))
vi.mock("@/hooks/use-websocket", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/hooks/use-websocket")>(),
  useWebSocket: (options: { enabled?: boolean; onMessage?: (message: unknown) => void; onConnect?: () => void; onRepeatSupport?: (supported: boolean | null) => void }) => {
    transport.onMessage = options.onMessage
    transport.onConnect = options.onConnect
    transport.onRepeatSupport = options.onRepeatSupport
    // Like the real one: turned off, it closes the socket.
    const status = options.enabled === false ? "disconnected" : transport.status
    const { onRepeatSupport } = options
    // Like the real one, the answer comes after the page has settled.
    const [asked, ask] = useState("")
    useEffect(() => { onRepeatSupport?.(null); ask(status) }, [status, onRepeatSupport])
    useEffect(() => { onRepeatSupport?.(asked === "connected" && status === "connected" ? transport.repeats : null) }, [asked, status, onRepeatSupport])
    return { status, send: transport.send, retry: vi.fn() }
  },
}))
vi.mock("@/lib/toast", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { useChat } from "@/hooks/use-chat"
import { noteComposerSends, noteOpenComposer } from "@/lib/open-composers"
import { toast } from "@/lib/toast"
import { reportOpenDocument } from "@/components/features/chat/artifact-context/open-document"
import { CHAT_V5_SEND_OPT_INS } from "@/lib/chat-v5-api"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"

const disk = new Map<string, string>()
/** Tabs of one browser: what one says, the others hear at once. */
class Tabs {
  static open = new Set<Tabs>()
  onmessage: ((event: { data: unknown }) => void) | null = null
  constructor() { Tabs.open.add(this) }
  postMessage(data: unknown) { for (const tab of [...Tabs.open]) if (tab !== this) tab.onmessage?.({ data }) }
  close() { Tabs.open.delete(this) }
}
/** Longer than an open tab has to say that it still waits. */
const askTabs = () => act(() => { vi.advanceTimersByTime(1100) })
const HOUR = 60 * 60 * 1000

function open(sessionId = "chat-1", currentUserId = "user-1") {
  return renderHook(({ id }) => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: id, currentUserId, sendOptIns: CHAT_V5_SEND_OPT_INS }), { initialProps: { id: sessionId } })
}
type Page = ReturnType<typeof open>
const sends = () => transport.send.mock.calls.map(([frame]) => frame).filter((frame) => frame?.type === "send_message").map((frame) => JSON.parse(frame.payload) as Record<string, unknown>)
const frame = (type: string, payload: Record<string, unknown>, chat = "chat-1") => act(() => transport.onMessage?.({ type, channel: `session:${chat}`, payload: { session_id: chat, ...payload } }))
/** The server queued this send. */
const accept = (sent: Record<string, unknown>) => frame("message_queued", { item_id: `cq_${sent.content}`, position: 1, receipt_id: sent.receipt_id, client_message_id: sent.client_message_id })
/** The server refused a send, or failed at something else and names none. */
const refuse = (id?: unknown, message = "access denied") => act(() => transport.onMessage?.({ type: "error", channel: "session:chat-1", payload: { message, error: message, ...(id ? { client_message_id: id } : {}) } }))
/** The server saved it; one that knows the ids names the send. */
const echo = (content: string) => {
  const id = transport.repeats ? sends().findLast((send) => content.startsWith(String(send.content)))?.client_message_id : undefined
  act(() => transport.onMessage?.({ type: "chat_event", channel: "session:chat-1", payload: { type: "user_message", content, metadata: { author_user_id: "user-1", message_id: "m-1", ...(id ? { client_message_id: id } : {}) } } }))
}
function drop(page: Page, id = "chat-1") { transport.status = "disconnected"; page.rerender({ id }) }
function restore(page: Page, id = "chat-1") { transport.status = "connected"; page.rerender({ id }) }
/** The page is reloaded, or left for the login page and come back to. */
function reload(page: Page) { page.unmount(); return open() }
const texts = (page: Pick<Page, "result">) => page.result.current.turns.filter((t) => t.role === "user").map((t) => t.parts[0].content)
const draft = () => useComposerStore.getState().drafts[composerDraftKey("user-1", "chat-1")]

beforeEach(() => {
  Tabs.open.clear()
  vi.stubGlobal("BroadcastChannel", Tabs)
  disk.clear()
  vi.mocked(localStorage.getItem).mockImplementation((k) => disk.get(k) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((k, v) => { disk.set(k, String(v)) })
  vi.mocked(localStorage.removeItem).mockImplementation((k) => { disk.delete(k) })
  Object.defineProperty(localStorage, "length", { configurable: true, get: () => disk.size })
  Object.defineProperty(localStorage, "key", { configurable: true, value: (i: number) => [...disk.keys()][i] ?? null })
  useComposerStore.setState({ drafts: {}, attachments: {}, pageContexts: {} })
  vi.useRealTimers()
  transport.send.mockReset()
  transport.status = "connected"
  transport.repeats = true
})

describe("several messages that come back at once", () => {
  it("say why once, not once each", () => {
    vi.useFakeTimers({ toFake: ["Date"] })
    vi.mocked(toast.warning).mockClear()
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42"); page.result.current.queue.enqueue("Written behind it") })
    page.unmount()
    vi.setSystemTime(Date.now() + 3 * HOUR)
    open()
    expect(draft()).toBe("Pay invoice 42\n\nWritten behind it")
    expect(vi.mocked(toast.warning).mock.calls.map(([text]) => text)).toEqual(["An earlier message was not confirmed as sent. It is back in the message box."])
  })
})

describe("a message the server never confirmed", () => {
  it("goes out again under the same id after the page is reloaded", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    drop(page)
    const back = reload(page)
    expect(sends()).toHaveLength(1)
    restore(back)
    expect(sends()).toHaveLength(2)
    expect(sends()[1]).toMatchObject({ content: "Pay invoice 42", client_message_id: sends()[0].client_message_id })
    expect(texts(back)).toEqual(["Pay invoice 42"])
    // The history read of the new page does not hold it yet; it stays in view.
    act(() => { back.result.current.loadHistory([]) })
    expect(texts(back)).toEqual(["Pay invoice 42"])
  })

  it("goes out again when the person comes back from another chat", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    drop(page)
    restore(page, "chat-2")
    expect(sends()).toHaveLength(1)
    page.rerender({ id: "chat-1" })
    expect(sends()).toHaveLength(2)
    expect(sends()[1].client_message_id).toBe(sends()[0].client_message_id)
  })

  it("is not sent again once confirmed: echo, queue, or a repeat's answer", () => {
    for (const confirm of [
      () => echo("Pay invoice 42"),
      () => frame("message_queued", { item_id: "cq_1", position: 1, receipt_id: sends().at(-1)!.receipt_id }),
      () => frame("message_accepted", { duplicate: true, status: "saved", message_id: "m-1", client_message_id: sends().at(-1)!.client_message_id }),
    ]) {
      transport.send.mockReset()
      const page = open()
      act(() => { page.result.current.sendMessage("Pay invoice 42") })
      confirm()
      const back = reload(page)
      expect(sends()).toHaveLength(1)
      back.unmount()
    }
    expect([...disk.keys()].filter((k) => k.includes("unconfirmed"))).toEqual([])
  })

  it("is not taken for confirmed by a different message sent from another tab", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    echo("Something from the other tab")
    drop(page)
    restore(page)
    expect(sends().map((s) => s.content)).toEqual(["Pay invoice 42", "Pay invoice 42"])
  })

  it("carries what the message was about", () => {
    const page = open()
    const metadata = { page_context: { slug: "plan", mode: "ask" } }
    act(() => { page.result.current.sendMessage("What is this?", metadata) })
    drop(page)
    restore(page)
    expect(sends()).toHaveLength(2)
    expect(sends()[1]).toMatchObject({ content: "What is this?", metadata, client_message_id: sends()[0].client_message_id })
    expect(sends()[0].client_message_id).toEqual(expect.any(String))
  })

  it("is still waiting after a reload when another message is confirmed", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    const back = reload(page)
    frame("message_queued", { item_id: "cq_9", position: 1, receipt_id: "someone-else" })
    refuse(sends()[0].client_message_id)
    expect(draft()).toBe("Pay invoice 42")
    back.unmount()
  })

  it("belongs to the person who wrote it", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    page.unmount()
    open("chat-1", "user-2")
    expect(sends()).toHaveLength(1)
  })

  it("comes back to the box, not out by itself, when it is hours old", () => {
    vi.useFakeTimers({ toFake: ["Date"] })
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    const id = sends()[0].client_message_id
    page.unmount()
    vi.setSystemTime(Date.now() + 3 * HOUR)
    useComposerStore.getState().setDraft(composerDraftKey("user-1", "chat-1"), "Started since")
    const back = open()
    expect(sends()).toHaveLength(1)
    expect(draft()).toBe("Started since\n\nPay invoice 42")
    // Had it arrived after all, sending the same words again must not double it.
    act(() => { back.result.current.sendMessage("Pay invoice 42") })
    expect(sends()[1].client_message_id).toBe(id)
  })

  it("comes back to the box when the server refuses the repeat", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    const back = reload(page)
    refuse(sends()[0].client_message_id)
    expect(draft()).toBe("Pay invoice 42")
    back.unmount()
    open()
    expect(sends()).toHaveLength(2)
  })
})

describe("a message written while the agent answers", () => {
  it("goes out again after the connection returns, and after a reload", () => {
    const page = open()
    act(() => { expect(page.result.current.queue.enqueue("And the second one")).toBe(true) })
    drop(page)
    restore(page)
    expect(sends()).toHaveLength(2)
    const back = reload(page)
    expect(sends()).toHaveLength(3)
    expect(new Set(sends().map((s) => s.client_message_id)).size).toBe(1)
    frame("message_queued", { item_id: "cq_1", position: 1, receipt_id: sends()[0].receipt_id })
    reload(back)
    expect(sends()).toHaveLength(3)
  })

  it("keeps every one of several, in order", () => {
    const page = open()
    act(() => { page.result.current.queue.enqueue("one"); page.result.current.queue.enqueue("two") })
    // One at a time: the second waits for the answer to the first.
    expect(sends().map((s) => s.content)).toEqual(["one"])
    drop(page)
    restore(page)
    expect(sends().map((s) => s.content)).toEqual(["one", "one"])
    accept(sends()[1])
    expect(sends().map((s) => s.content)).toEqual(["one", "one", "two"])
    accept(sends()[2])
    drop(page)
    restore(page)
    expect(sends()).toHaveLength(3)
  })
})

describe("Stop before the message is confirmed", () => {
  const cancels = () => transport.send.mock.calls.filter(([f]) => f?.type === "cancel_message")
  /** The real socket answers false when it is not open. */
  const offline = (page: Page) => { drop(page); transport.send.mockImplementation(() => false) }
  const online = (page: Page) => { transport.send.mockReset(); restore(page) }

  it("pressed offline: the message returns to the box and does not go out later", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    offline(page)
    act(() => { page.result.current.stopGeneration() })
    expect(draft()).toBe("Pay invoice 42")
    expect(texts(page)).toEqual([])
    expect(page.result.current.isStreaming).toBe(false)
    online(page)
    expect(sends()).toEqual([])
    reload(page)
    expect(sends()).toEqual([])
    expect(draft()).toBe("Pay invoice 42")
  })

  it("keeps the id of the returned words, sent at once or into the queue", () => {
    for (const again of [
      (page: Page) => page.result.current.sendMessage("Pay invoice 42"),
      (page: Page) => page.result.current.queue.enqueue("Pay invoice 42"),
    ]) {
      transport.send.mockReset()
      const page = open()
      act(() => { page.result.current.sendMessage("Pay invoice 42") })
      const id = sends()[0].client_message_id
      offline(page)
      act(() => { page.result.current.stopGeneration() })
      online(page)
      act(() => { again(page) })
      expect(sends().map((s) => s.client_message_id)).toEqual([id])
      page.unmount()
      disk.clear()
    }
  })

  it("pressed just before the connection is lost, or the page reloaded", () => {
    for (const leave of [(page: Page) => { drop(page); restore(page) }, (page: Page) => { reload(page) }]) {
      transport.send.mockReset()
      disk.clear()
      useComposerStore.setState({ drafts: {} })
      const page = open()
      act(() => { page.result.current.sendMessage("Pay invoice 42") })
      act(() => { page.result.current.stopGeneration() })
      expect(cancels()).toHaveLength(1)
      vi.useFakeTimers()
      leave(page)
      askTabs()
      vi.useRealTimers()
      expect(sends()).toHaveLength(1)
      expect(draft()).toBe("Pay invoice 42")
    }
  })

  it("leaves a message the server confirmed after Stop alone", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    act(() => { page.result.current.stopGeneration() })
    echo("Pay invoice 42")
    drop(page)
    restore(page)
    expect(sends()).toHaveLength(1)
    expect(draft()).toBeUndefined()
    expect(texts(page)).toEqual(["Pay invoice 42"])
  })

  it("covers one written while the agent answers", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    echo("Pay invoice 42")
    act(() => { page.result.current.queue.enqueue("And the second one") })
    offline(page)
    act(() => { page.result.current.stopGeneration() })
    online(page)
    expect(sends()).toEqual([])
    expect(draft()).toBe("And the second one")
    expect(texts(page)).toEqual(["Pay invoice 42"])
  })
})

describe("words that come back while the browser cannot save the box", () => {
  const records = () => [...disk.entries()].filter(([key]) => key.includes("unconfirmed")).map(([, value]) => JSON.parse(value) as { content: string; stopped?: boolean; returned?: boolean })
  const boxFails = (fails: boolean) => vi.mocked(localStorage.setItem).mockImplementation((k, v) => {
    if (fails && k === "crewship-composer") throw new DOMException("full", "QuotaExceededError")
    disk.set(k, String(v))
  })
  const ways = {
    "Stop offline": (page: Page) => { drop(page); transport.send.mockImplementation((f) => f?.type !== "cancel_message"); act(() => { page.result.current.stopGeneration() }) },
    "a refusal": (_page: Page) => refuse(sends()[0].client_message_id),
  }

  it.each(Object.entries(ways))("after %s they are not lost when the page is closed", (_how, giveBack) => {
    vi.useFakeTimers()
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    boxFails(true)
    giveBack(page)
    expect(draft()).toBe("Pay invoice 42")
    expect(records()).toEqual([expect.objectContaining({ content: "Pay invoice 42", stopped: true })])
    // Meanwhile neither this page nor another tab sends or returns it again.
    restore(page)
    const other = open()
    askTabs()
    expect(sends()).toHaveLength(1)
    expect(draft()).toBe("Pay invoice 42")
    // Closed: the box was only in memory, the words come back from the record.
    page.unmount(); other.unmount()
    boxFails(false)
    act(() => useComposerStore.setState({ drafts: {} }))
    open()
    askTabs()
    expect(draft()).toBe("Pay invoice 42")
    expect(sends()).toHaveLength(1)
    expect(records().filter((r) => !r.returned)).toEqual([])
  })

  it("nor when the box that sent them puts them back itself", async () => {
    const key = composerDraftKey("user-1", "chat-1")
    const page = open()
    const box = {}
    const close = noteOpenComposer(box, key)
    const handed = noteComposerSends(key, box)
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    handed()
    boxFails(true)
    refuse(sends()[0].client_message_id)
    expect(draft()).toBeUndefined()
    act(() => useComposerStore.getState().setDraft(key, "Pay invoice 42"))
    await act(async () => {})
    expect(records()).toEqual([expect.objectContaining({ content: "Pay invoice 42", stopped: true })])
    boxFails(false)
    act(() => useComposerStore.getState().setDraft(key, "Pay invoice 42!"))
    await act(async () => {})
    expect(records().filter((r) => !r.returned)).toEqual([])
    close()
  })

  it("the record goes once the box is saved, so it does not come back later", async () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    boxFails(true)
    ways["Stop offline"](page)
    boxFails(false)
    act(() => useComposerStore.getState().setDraft(composerDraftKey("user-1", "chat-1"), "Pay invoice 43"))
    await act(async () => {})
    expect(records().filter((r) => !r.returned)).toEqual([])
    expect(draft()).toBe("Pay invoice 43")
  })

  it("the same words sent again keep a record of their own", async () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    boxFails(true)
    ways["Stop offline"](page)
    boxFails(false)
    transport.send.mockImplementation(() => true)
    restore(page)
    act(() => { page.result.current.sendMessage("Pay invoice 42"); useComposerStore.getState().clearDraft(composerDraftKey("user-1", "chat-1")) })
    await act(async () => {})
    expect(sends()).toHaveLength(2)
    const [kept] = records()
    expect(kept.content).toBe("Pay invoice 42")
    expect(kept.returned || kept.stopped).toBeFalsy()
  })
})

describe("records of chats nobody opens again", () => {
  const DAY = 24 * HOUR
  const records = () => [...disk.keys()].filter((k) => k.includes("unconfirmed"))
  function leaveBehind(chat: string, user = "user-1") {
    const page = open(chat, user)
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    page.unmount()
  }

  it("are removed after the 30 days the server remembers them, for this person only", () => {
    vi.useFakeTimers({ toFake: ["Date"] })
    leaveBehind("deleted-chat")
    leaveBehind("colleague-chat", "user-2")
    vi.setSystemTime(Date.now() + 2 * DAY)
    leaveBehind("recent-chat")
    vi.setSystemTime(Date.now() + 29 * DAY)
    open("chat-1")
    expect(records().map((k) => k.match(/[a-z]+-chat/)![0]).sort()).toEqual(["colleague-chat", "recent-chat"])
  })

  it("stay when this page wrote them", () => {
    vi.useFakeTimers({ toFake: ["Date"] })
    leaveBehind("chat-1")
    const page = open("other-chat")
    act(() => { page.result.current.sendMessage("Written here") })
    vi.setSystemTime(Date.now() + 31 * DAY)
    page.rerender({ id: "third-chat" })
    expect(records().some((k) => k.includes("other-chat"))).toBe(true)
    page.unmount()
  })

  it("return to the box when their own chat is opened after all", () => {
    vi.useFakeTimers({ toFake: ["Date"] })
    leaveBehind("chat-1")
    vi.setSystemTime(Date.now() + 31 * DAY)
    transport.send.mockReset()
    open("chat-1")
    expect(sends()).toEqual([])
    expect(draft()).toBe("Pay invoice 42")
    expect(records()).toEqual([])
  })
})

describe("the same chat in a second tab that connects while the first still waits", () => {
  const saved = [{ id: "m-1", role: "user" as const, content: "Pay invoice 42", timestamp: new Date().toISOString(), author_user_id: "user-1" }]
  function twoTabs() {
    const a = open()
    act(() => { a.result.current.sendMessage("Pay invoice 42") })
    const toA = transport.onMessage!
    const b = open()
    const toB = transport.onMessage!
    expect(sends()).toHaveLength(2)
    expect(sends()[1].client_message_id).toBe(sends()[0].client_message_id)
    const both = (message: unknown) => act(() => { toA(message); toB(message) })
    const echoed = () => both({ type: "chat_event", channel: "session:chat-1", payload: { type: "user_message", content: "Pay invoice 42", metadata: { author_user_id: "user-1", message_id: "m-1" } } })
    const answered = () => act(() => toB({ type: "message_accepted", channel: "session:chat-1", payload: { session_id: "chat-1", duplicate: true, status: "saved", message_id: "m-1", client_message_id: sends()[1].client_message_id, receipt_id: sends()[1].receipt_id } }))
    return { a, b, toB, both, echoed, answered }
  }

  it("shows it once in both and ends the wait, whatever order the answers come in", () => {
    for (const order of [["echo", "answer", "history"], ["answer", "echo", "history"], ["history", "echo", "answer"], ["history", "answer", "echo"], ["answer", "history"], ["history", "answer"]]) {
      disk.clear()
      transport.send.mockReset()
      const { a, b, both, echoed, answered } = twoTabs()
      for (const step of order) {
        if (step === "echo") echoed()
        else if (step === "answer") answered()
        else act(() => { b.result.current.loadHistory(saved as never) })
      }
      if (!order.includes("echo")) echoed()
      expect(texts(b), order.join()).toEqual(["Pay invoice 42"])
      both({ type: "chat_event", channel: "session:chat-1", payload: { type: "text", content: "Paid." } })
      both({ type: "chat_event", channel: "session:chat-1", payload: { type: "done", content: "" } })
      expect(texts(a), order.join()).toEqual(["Pay invoice 42"])
      expect(b.result.current.isStreaming, order.join()).toBe(false)
      expect(a.result.current.isStreaming, order.join()).toBe(false)
      // At most a trace of the id for the other tab, never the words.
      expect([...disk.entries()].filter(([k]) => k.includes("unconfirmed")).map(([, v]) => JSON.parse(v)).filter((send) => !send.returned || send.content)).toEqual([])
      a.unmount(); b.unmount()
    }
  })

  it("does not keep the second tab answering when the run is already over", () => {
    const { b, answered } = twoTabs()
    act(() => { b.result.current.loadHistory(saved as never) })
    answered()
    expect(b.result.current.isStreaming).toBe(false)
    expect(texts(b)).toEqual(["Pay invoice 42"])
  })

  it("keeps the id when the first copy is still being saved", () => {
    const { b, toB } = twoTabs()
    const id = sends()[0].client_message_id
    act(() => toB({ type: "error", channel: "session:chat-1", payload: { message: "This message is still being sent. Send it again in a moment.", client_message_id: id } }))
    expect(b.result.current.isStreaming).toBe(false)
    expect(draft()).toBe("Pay invoice 42")
    act(() => { b.result.current.sendMessage("Pay invoice 42") })
    expect(sends().at(-1)!.client_message_id).toBe(id)
  })
})

describe("rights that flicker while the message waits", () => {
  function withRights() {
    return renderHook(({ canSend, human }: { canSend: boolean; human?: string }) => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: human, canSend, sendOptIns: CHAT_V5_SEND_OPT_INS }), { initialProps: { canSend: true, human: "user-1" as string | undefined } })
  }

  it("send nothing again on the same connection, direct or queued", () => {
    const page = withRights()
    act(() => { page.result.current.sendMessage("Pay invoice 42"); page.result.current.queue.enqueue("And the second one") })
    for (let i = 0; i < 5; i++) {
      page.rerender({ canSend: false, human: "user-1" })
      page.rerender({ canSend: true, human: "user-1" })
    }
    expect(sends()).toHaveLength(1)
    echo("Pay invoice 42")
    accept(sends()[1])
    expect(sends()).toHaveLength(2)
    act(() => { page.result.current.queue.enqueue("And the third one") })
    expect(sends()).toHaveLength(3)
    // A new connection is a new chance, once.
    transport.status = "disconnected"
    page.rerender({ canSend: true, human: "user-1" })
    transport.status = "connected"
    page.rerender({ canSend: false, human: "user-1" })
    expect(sends()).toHaveLength(3)
    page.rerender({ canSend: true, human: "user-1" })
    page.rerender({ canSend: false, human: "user-1" })
    page.rerender({ canSend: true, human: "user-1" })
    expect(sends()).toHaveLength(4)
  })

  it("send it once per new connection when the person is briefly unknown, and show it once", () => {
    const page = withRights()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    for (let i = 0; i < 5; i++) {
      page.rerender({ canSend: true, human: undefined })
      page.rerender({ canSend: true, human: "user-1" })
    }
    // Each time the socket was closed, so an answer may have been lost with it.
    expect(sends()).toHaveLength(6)
    expect(new Set(sends().map((s) => s.client_message_id)).size).toBe(1)
    expect(page.result.current.turns.filter((t) => t.role === "user")).toHaveLength(1)
    echo("Pay invoice 42")
    page.rerender({ canSend: true, human: undefined })
    page.rerender({ canSend: true, human: "user-1" })
    expect(sends()).toHaveLength(6)
  })
})

it("still retries within the page when the browser cannot store anything", () => {
  vi.mocked(localStorage.setItem).mockImplementation(() => { throw new DOMException("full", "QuotaExceededError") })
  const page = open()
  act(() => { page.result.current.sendMessage("Pay invoice 42") })
  drop(page)
  restore(page)
  expect(sends()).toHaveLength(2)
  // Until then this page keeps it, also for a chat opened after this one.
  accept(sends()[0])
})

describe("two messages wait and one is refused", () => {
  /** Two queued messages, given back to a reloaded page that sends them again. */
  function twoWaiting() {
    const first = open()
    act(() => { first.result.current.queue.enqueue("first"); first.result.current.queue.enqueue("second") })
    const page = reload(first)
    expect(sends().map((s) => s.content)).toEqual(["first", "first"])
    return page
  }

  it("the first: its words return, the second still goes out", () => {
    const page = twoWaiting()
    refuse(sends()[1].client_message_id)
    expect(draft()).toBe("first")
    expect(sends().map((s) => s.content)).toEqual(["first", "first", "second"])
    accept(sends()[2])
    drop(page)
    restore(page)
    expect(sends()).toHaveLength(3)
    expect(draft()).toBe("first")
  })

  it("the second: its words return, the first is not touched", () => {
    const page = twoWaiting()
    accept(sends()[1])
    refuse(sends()[2].client_message_id)
    expect(draft()).toBe("second")
    drop(page)
    restore(page)
    expect(sends()).toHaveLength(3)
  })

  it("written in this page: the composer is not left to give back the last one", () => {
    const refused = vi.fn()
    const box = {}
    const close = noteOpenComposer(box, composerDraftKey("user-1", "chat-1"))
    noteComposerSends(composerDraftKey("user-1", "chat-1"), box)
    const page = renderHook(() => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", sendOptIns: CHAT_V5_SEND_OPT_INS, onSendRefused: refused }))
    act(() => { page.result.current.queue.enqueue("first"); page.result.current.queue.enqueue("second") })
    refuse(sends()[0].client_message_id)
    expect(draft()).toBe("first")
    expect(refused).toHaveBeenLastCalledWith("refused", "access denied", true)
    // The second is the last thing the composer sent: that one it gives back itself, with its files.
    expect(sends().at(-1)!.content).toBe("second")
    useComposerStore.setState({ drafts: {} })
    refuse(sends().at(-1)!.client_message_id)
    expect(refused).toHaveBeenLastCalledWith("refused", "access denied")
    expect(draft()).toBeUndefined()
    noteComposerSends(composerDraftKey("user-1", "chat-1"), box)()
    close()
  })

  it("an error that names none refuses none of them", () => {
    const page = twoWaiting()
    refuse()
    expect(draft()).toBeUndefined()
    // Both are still kept and go out on the next connection, in order.
    drop(page)
    restore(page)
    accept(sends().at(-1)!)
    accept(sends().at(-1)!)
    expect(sends().map((s) => s.content)).toEqual(["first", "first", "first", "second"])
    refuse()
    expect(draft()).toBeUndefined()
  })

  /** Every shape of an error that names no message. */
  const unnamed = {
    "a refusal": () => refuse(),
    "an error of a run": () => frame("chat_event", { type: "error", content: "the model failed", metadata: {} }),
    "a run that was not started": () => frame("chat_event", { type: "error", content: "no", metadata: { message_id: "m-other", status: "not_run" } }),
    "a busy agent": () => frame("chat_event", { type: "agent_busy", content: "busy", metadata: {} }),
    "a busy agent that saved another": () => frame("chat_event", { type: "agent_busy", content: "busy", metadata: { message_id: "m-other", status: "not_run" } }),
  }
  it.each(Object.entries(unnamed))("%s that names none refuses and confirms nothing, also when only one waits", (_what, fail) => {
    for (const how of ["direct", "queued", "after a reload"] as const) {
      disk.clear()
      transport.send.mockReset()
      const refused = vi.fn()
      const show = () => renderHook(({ id }) => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: id, currentUserId: "user-1", sendOptIns: CHAT_V5_SEND_OPT_INS, onSendRefused: (...args) => { if (args[0] !== "busy_saved") refused(...args) } }), { initialProps: { id: "chat-1" } })
      let page = show()
      act(() => { if (how === "queued") page.result.current.queue.enqueue("only"); else page.result.current.sendMessage("only") })
      if (how === "after a reload") { page.unmount(); page = show() }
      fail()
      expect(refused).not.toHaveBeenCalled()
      expect(draft()).toBeUndefined()
      if (how !== "queued") expect(texts(page)).toEqual(["only"])
      // It may be saved, so it is asked about again under its own id.
      const before = sends().length
      drop(page)
      restore(page)
      expect(sends()).toHaveLength(before + 1)
      expect(new Set(sends().map((s) => s.client_message_id)).size).toBe(1)
      page.unmount()
    }
  })

  it("an error that names none does not give back a message already confirmed", () => {
    const refused = vi.fn()
    const page = renderHook(() => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", sendOptIns: CHAT_V5_SEND_OPT_INS, onSendRefused: refused }))
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    echo("Pay invoice 42")
    refuse()
    expect(refused).not.toHaveBeenCalled()
    expect(draft()).toBeUndefined()
  })

  it("a saved message that names itself is confirmed, and only that one", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("direct"); page.result.current.queue.enqueue("queued") })
    frame("chat_event", { type: "error", content: "not run", metadata: { message_id: "m-1", status: "not_run", client_message_id: sends()[0].client_message_id } })
    expect(sends().map((s) => s.content)).toEqual(["direct", "queued"])
    drop(page)
    restore(page)
    expect(sends().map((s) => s.content)).toEqual(["direct", "queued", "queued"])
  })

  it("a refusal of the message on screen leaves the queued one alone, and the other way round", () => {
    for (const which of ["direct", "queued"] as const) {
      disk.clear()
      transport.send.mockReset()
      useComposerStore.setState({ drafts: {} })
      const page = open()
      act(() => { page.result.current.sendMessage("direct"); page.result.current.queue.enqueue("queued") })
      if (which === "queued") echo("direct")
      expect(sends()).toHaveLength(which === "queued" ? 2 : 1)
      act(() => transport.onMessage?.({ type: "chat_event", channel: "session:chat-1", payload: { type: "error", content: "failed to save message", metadata: { client_message_id: sends().at(-1)!.client_message_id } } }))
      expect(sends().map((s) => s.content)).toEqual(["direct", "queued"])
      if (which === "direct") accept(sends()[1])
      else {
        // The reply on screen goes on.
        expect(page.result.current.isStreaming).toBe(true)
        expect(texts(page)).toEqual(["direct"])
      }
      expect([...disk.keys()].filter((k) => k.includes("unconfirmed"))).toEqual([])
      page.unmount()
    }
  })

  it("a refused id nobody waits for changes nothing", () => {
    const page = twoWaiting()
    refuse("some-other-tab")
    expect(draft()).toBeUndefined()
    accept(sends()[1])
    expect(sends().at(-1)!.content).toBe("second")
    page.unmount()
  })

  it("no answer at all holds the next one back only for a while", () => {
    vi.useFakeTimers()
    twoWaiting()
    act(() => { vi.advanceTimersByTime(30_000) })
    expect(sends()).toHaveLength(2)
    act(() => { vi.advanceTimersByTime(16_000) })
    expect(sends().map((s) => s.content)).toEqual(["first", "first", "second"])
  })

  it("moving the computer's clock does not leave the next one standing", () => {
    for (const move of [-3 * HOUR, HOUR / 2]) {
      disk.clear()
      transport.send.mockReset()
      vi.useFakeTimers()
      const page = twoWaiting()
      vi.setSystemTime(Date.now() + move)
      act(() => { vi.advanceTimersByTime(30_000) })
      frame("run_state", { state: "none" })
      expect(sends()).toHaveLength(2)
      act(() => { vi.advanceTimersByTime(16_000) })
      expect(sends().map((s) => s.content)).toEqual(["first", "first", "second"])
      page.unmount()
      vi.useRealTimers()
    }
  })

  it("a wait that ends too early is waited out", () => {
    vi.useFakeTimers()
    // The timer and the clock need not agree: the clock is behind by a second.
    const clock = performance.now.bind(performance)
    let behind = 0
    const now = vi.spyOn(performance, "now").mockImplementation(() => clock() - behind)
    twoWaiting()
    behind = 1000
    act(() => { vi.advanceTimersByTime(45_000) })
    expect(sends()).toHaveLength(2)
    act(() => { vi.advanceTimersByTime(1_000) })
    expect(sends().map((s) => s.content)).toEqual(["first", "first", "second"])
    now.mockRestore()
  })

  it("one that ran at once instead of being queued is confirmed and shown", () => {
    const page = twoWaiting()
    echo("first")
    expect(texts(page)).toEqual(["first"])
    expect(sends().at(-1)!.content).toBe("second")
  })
})

describe("the chat's access changes before the message is confirmed", () => {
  type Profile = "trusted" | "restricted" | "pending"
  const withProfile = (profile: Profile) => renderHook(({ profile }: { profile: Profile }) => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", sendOptIns: CHAT_V5_SEND_OPT_INS, executionProfile: profile, getExecutionProfile: () => profile }), { initialProps: { profile } })

  it("restricted since: nothing goes out and every text returns, in order", () => {
    const page = withProfile("trusted")
    act(() => { page.result.current.sendMessage("Pay invoice 42"); page.result.current.queue.enqueue("And the second one") })
    page.unmount()
    transport.send.mockReset()
    const back = withProfile("pending")
    expect(sends()).toEqual([])
    expect(draft()).toBeUndefined()
    back.rerender({ profile: "restricted" })
    expect(sends()).toEqual([])
    expect(draft()).toBe("Pay invoice 42\n\nAnd the second one")
    back.rerender({ profile: "trusted" })
    expect(sends()).toEqual([])
  })

  it("restricted while the page is open: the message leaves the screen too", () => {
    const page = withProfile("trusted")
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    page.rerender({ profile: "restricted" })
    expect(draft()).toBe("Pay invoice 42")
    expect(texts(page)).toEqual([])
    expect(page.result.current.isStreaming).toBe(false)
  })

  it("still being read: it waits, then goes out once", () => {
    const page = withProfile("trusted")
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    page.unmount()
    const back = withProfile("pending")
    expect(sends()).toHaveLength(1)
    back.rerender({ profile: "trusted" })
    expect(sends()).toHaveLength(2)
  })
})

describe("a page left open", () => {
  const DAY = 24 * HOUR
  it("sends again within a day, and gives the text back after that", () => {
    for (const queued of [false, true]) for (const [age, resent] of [[5 * HOUR, true], [DAY + HOUR, false], [31 * DAY, false]] as const) {
      disk.clear()
      transport.send.mockReset()
      useComposerStore.setState({ drafts: {} })
      vi.useFakeTimers({ toFake: ["Date"] })
      const page = open()
      act(() => { if (queued) page.result.current.queue.enqueue("Pay invoice 42"); else page.result.current.sendMessage("Pay invoice 42") })
      const id = sends()[0].client_message_id
      drop(page)
      vi.setSystemTime(Date.now() + age)
      restore(page)
      expect(sends()).toHaveLength(resent ? 2 : 1)
      expect(draft()).toBe(resent ? undefined : "Pay invoice 42")
      if (!resent) {
        // The same words keep the id only while the server surely remembers it.
        act(() => { page.result.current.sendMessage("Pay invoice 42") })
        expect(sends()[1].client_message_id === id).toBe(age < 28 * DAY)
      }
      page.unmount()
      vi.useRealTimers()
    }
  })
})

describe("the person may not write here while messages wait", () => {
  const withRight = (canSend: boolean) => renderHook(({ canSend, id }: { canSend: boolean; id: string }) => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: id, currentUserId: "user-1", sendOptIns: CHAT_V5_SEND_OPT_INS, canSend }), { initialProps: { canSend, id: "chat-1" } })
  const held = (page: ReturnType<typeof withRight>) => page.result.current.heldSends.map((s) => [s.content, s.onScreen])

  it("shows them, and sends them once the right is back", () => {
    const page = withRight(true)
    act(() => { page.result.current.sendMessage("Pay invoice 42"); page.result.current.queue.enqueue("And the second one") })
    expect(held(page)).toEqual([])
    page.rerender({ canSend: false, id: "chat-1" })
    expect(held(page)).toEqual([["Pay invoice 42", true], ["And the second one", false]])
    page.rerender({ canSend: false, id: "chat-2" })
    expect(held(page)).toEqual([])
    page.unmount()

    const back = withRight(false)
    expect(held(back)).toEqual([["Pay invoice 42", false], ["And the second one", false]])
    expect(sends()).toHaveLength(1)
    back.rerender({ canSend: true, id: "chat-1" })
    expect(held(back)).toEqual([])
    expect(sends()).toHaveLength(2)
  })

  it.each([
    ["a refusal", (id: unknown) => refuse(id)],
    ["an error before it was saved", (id: unknown) => frame("chat_event", { type: "error", content: "no space", metadata: { client_message_id: id } })],
    ["a busy agent", (id: unknown) => frame("chat_event", { type: "agent_busy", content: "busy", metadata: { client_message_id: id } })],
  ])("%s that comes when the message box is gone leaves the text in the kept draft", (_what, fail) => {
    for (const how of ["direct", "queued"] as const) {
      disk.clear()
      transport.send.mockReset()
      useComposerStore.setState({ drafts: {} })
      const box = {}
      const close = noteOpenComposer(box, composerDraftKey("user-1", "chat-1"))
      const sent = noteComposerSends(composerDraftKey("user-1", "chat-1"), box)
      const page = withRight(true)
      act(() => { if (how === "direct") page.result.current.sendMessage("Pay invoice 42"); else page.result.current.queue.enqueue("Pay invoice 42") })
      // The right goes, and the message box with it. Then the answer comes.
      act(() => { sent(); close() })
      page.rerender({ canSend: false, id: "chat-1" })
      fail(sends()[0].client_message_id)
      expect(draft()).toBe("Pay invoice 42")
      expect([...disk.entries()].some(([key, value]) => key === "crewship-composer" && value.includes("Pay invoice 42"))).toBe(true)
      page.unmount()
      const back = withRight(false)
      expect(held(back)).toEqual([])
      back.rerender({ canSend: true, id: "chat-1" })
      expect(draft()).toBe("Pay invoice 42")
      expect(sends()).toHaveLength(1)
      back.unmount()
    }
  })

  it("stops showing one the server confirms meanwhile", () => {
    const page = withRight(true)
    act(() => { page.result.current.queue.enqueue("only") })
    page.rerender({ canSend: false, id: "chat-1" })
    expect(held(page)).toHaveLength(1)
    accept(sends()[0])
    expect(held(page)).toEqual([])
  })
})

it("a connection replaced without a change of status sends what waits, once", () => {
  const page = open()
  act(() => transport.onConnect?.())
  act(() => { page.result.current.sendMessage("Pay invoice 42"); page.result.current.queue.enqueue("And the second one") })
  expect(sends()).toHaveLength(1)
  act(() => { transport.onRepeatSupport?.(null); transport.onConnect?.() })
  expect(sends()).toHaveLength(1)
  act(() => transport.onRepeatSupport?.(true))
  expect(sends().map((s) => s.content)).toEqual(["Pay invoice 42", "Pay invoice 42"])
  expect(sends()[1].client_message_id).toBe(sends()[0].client_message_id)
  page.rerender({ id: "chat-1" })
  expect(sends()).toHaveLength(2)
})

describe("Stop with the same chat in two tabs", () => {
  /** Both show the message: A wrote it, B took it over when it connected. */
  function both() {
    const a = open()
    act(() => { a.result.current.sendMessage("Pay invoice 42") })
    const toA = transport.onMessage!
    const b = open()
    expect(sends()).toHaveLength(2)
    return { a, b, toA }
  }
  const again = (page: Page) => { drop(page); restore(page) }

  it("pressed where the message was only taken over: it goes out from neither", () => {
    const { a, b } = both()
    act(() => { b.result.current.stopGeneration() })
    again(b)
    expect(draft()).toBe("Pay invoice 42")
    again(a)
    again(b)
    expect(sends()).toHaveLength(2)
    expect(draft()).toBe("Pay invoice 42")
    // Sent again on purpose, it goes out under its own id.
    act(() => { b.result.current.sendMessage("Pay invoice 42") })
    expect(sends()).toHaveLength(3)
    expect(new Set(sends().map((s) => s.client_message_id)).size).toBe(1)
  })

  it("the other tab neither sends it nor gives it back, so a late confirmation still counts", () => {
    const { a, b, toA } = both()
    act(() => { a.result.current.stopGeneration() })
    again(b)
    expect(sends()).toHaveLength(2)
    expect(draft()).toBeUndefined()
    act(() => toA({ type: "chat_event", channel: "session:chat-1", payload: { type: "user_message", content: "Pay invoice 42", metadata: { author_user_id: "user-1", message_id: "m-1", client_message_id: sends()[0].client_message_id } } }))
    again(a)
    again(b)
    expect(sends()).toHaveLength(2)
    expect(draft()).toBeUndefined()
  })

  it("a tab opened while the first still waits for the answer leaves it alone", () => {
    vi.useFakeTimers()
    const a = open()
    act(() => { a.result.current.sendMessage("Pay invoice 42") })
    const toA = transport.onMessage!
    act(() => { a.result.current.stopGeneration() })
    const b = open()
    askTabs()
    expect(draft()).toBeUndefined()
    act(() => toA({ type: "chat_event", channel: "session:chat-1", payload: { type: "user_message", content: "Pay invoice 42", metadata: { author_user_id: "user-1", message_id: "m-1" } } }))
    again(b)
    askTabs()
    expect(draft()).toBeUndefined()
    expect(sends()).toHaveLength(1)
  })

  it("when no open tab waits any more, one of the others gives it back, once", () => {
    vi.useFakeTimers()
    const { a, b } = both()
    act(() => { a.result.current.stopGeneration() })
    a.unmount()
    // B still waits for the answer to its own copy.
    const c = open()
    askTabs()
    expect(draft()).toBeUndefined()
    again(b)
    again(c)
    askTabs()
    expect(draft()).toBe("Pay invoice 42")
    useComposerStore.setState({ drafts: {} })
    again(c)
    askTabs()
    open()
    askTabs()
    expect(draft()).toBeUndefined()
    expect(sends()).toHaveLength(2)
  })
})

describe("what a returned message was about", () => {
  const warned = () => vi.mocked(toast.warning).mock.calls.map(([text]) => String(text)).filter((text) => text.startsWith("Not kept"))
  const context = () => useComposerStore.getState().pageContexts[composerDraftKey("user-1", "chat-1")]
  const ways = {
    "refused after a reload": (page: Page) => { reload(page); refuse(sends()[0].client_message_id) },
    "stopped offline": (page: Page) => { drop(page); transport.send.mockImplementation((f) => f?.type !== "cancel_message"); act(() => { page.result.current.stopGeneration() }) },
  }
  beforeEach(() => vi.mocked(toast.warning).mockClear())

  it.each(Object.entries(ways))("%s: the artifact comes back with the question", (_how, giveBack) => {
    const page = open()
    act(() => { page.result.current.sendMessage("What is this?", { page_context: { slug: "plan", mode: "ask", version: 3 } }) })
    giveBack(page)
    expect(draft()).toBe("What is this?")
    expect(context()).toEqual({ slug: "plan", version: 3 })
    expect(warned()).toEqual([])
  })

  it.each(Object.entries(ways))("%s: a file stays named in the text, and what is not kept is said", (_how, giveBack) => {
    const text = "Read it\n\nI've attached a file to this message. The path is relative to your working directory:\n\n- attachments/chat-1/a1/invoice.pdf"
    const page = open()
    act(() => { page.result.current.sendMessage(text, { open_document: { attachment_id: "a1", view: "viewing" }, document_iteration_intent: { id: "x" } }) })
    giveBack(page)
    expect(draft()).toBe(text)
    expect(warned()).toEqual(["Not kept with your message: the document that was open and the request to change the document. Add it again before you send."])
  })

  it("another version of the artifact, or another file, is not taken for the same", () => {
    const close = reportOpenDocument("chat-1", { attachment_id: "a2", view: "viewing" })
    useComposerStore.getState().setPageContext(composerDraftKey("user-1", "chat-1"), { slug: "plan", version: 4 })
    const page = open()
    act(() => { page.result.current.sendMessage("What is this?", { open_document: { attachment_id: "a1", view: "viewing" }, page_context: { slug: "plan", mode: "ask", version: 3 } }) })
    ways["refused after a reload"](page)
    expect(context()).toEqual({ slug: "plan", version: 4 })
    expect(warned()).toEqual(["Not kept with your message: the document that was open and the artifact it asked about. Add it again before you send."])
    close()
  })

  it("a document still open, or another artifact already asked about", () => {
    const close = reportOpenDocument("chat-1", { attachment_id: "a1", view: "viewing" })
    useComposerStore.getState().setPageContext(composerDraftKey("user-1", "chat-1"), { slug: "other" })
    const page = open()
    act(() => { page.result.current.sendMessage("What is this?", { open_document: { attachment_id: "a1", view: "viewing" }, page_context: { slug: "plan", mode: "ask" } }) })
    ways["refused after a reload"](page)
    expect(context()).toEqual({ slug: "other" })
    expect(warned()).toEqual(["Not kept with your message: the artifact it asked about. Add it again before you send."])
    close()
  })
})

describe("a message another tab took over and settled", () => {
  /** A wrote two; the second waits. B takes both over, and A does not hear the answers. */
  function taken() {
    vi.useFakeTimers()
    const a = open()
    act(() => { a.result.current.sendMessage("Pay invoice 42"); a.result.current.queue.enqueue("Written behind it") })
    expect(sends()).toHaveLength(1)
    const b = open()
    return { a, b }
  }
  const traces = () => [...disk.entries()].filter(([key]) => key.includes("unconfirmed"))

  it.each([false, true])("does not go out again from the first tab, server that recognises repeats: %s", (repeats) => {
    const { a, b } = taken()
    accept(sends().at(-1)!)
    accept(sends().at(-1)!)
    expect(sends().map((s) => s.content)).toEqual(["Pay invoice 42", "Pay invoice 42", "Written behind it"])
    b.unmount()
    drop(a)
    transport.repeats = repeats
    restore(a)
    askTabs()
    act(() => { vi.advanceTimersByTime(50_000) })
    expect(sends()).toHaveLength(3)
    expect(draft()).toBeUndefined()
  })

  it("leaves only its id behind, and not for good", () => {
    const { b } = taken()
    accept(sends().at(-1)!)
    accept(sends().at(-1)!)
    expect(traces()).toHaveLength(2)
    expect(JSON.stringify(traces().map(([, value]) => value))).not.toMatch(/invoice|behind/)
    b.unmount()
    vi.setSystemTime(Date.now() + 31 * 24 * 60 * 60 * 1000)
    open()
    expect(traces()).toHaveLength(0)
  })

  it("one refused in the second tab comes back once", () => {
    const { a } = taken()
    refuse(sends().at(-1)!.client_message_id)
    expect(draft()).toBe("Pay invoice 42")
    drop(a)
    transport.repeats = false
    restore(a)
    askTabs()
    expect(sends().filter((s) => s.content === "Pay invoice 42")).toHaveLength(2)
    expect(draft()).not.toMatch(/Pay invoice 42[^]*Pay invoice 42/)
  })

  it("the same words sent again on purpose do go out", () => {
    const { b } = taken()
    refuse(sends().at(-1)!.client_message_id)
    accept(sends().at(-1)!)
    act(() => { b.result.current.sendMessage("Pay invoice 42") })
    expect(sends().at(-1)!.content).toBe("Pay invoice 42")
    expect(sends()).toHaveLength(4)
  })
})

describe("a server that does not recognise a repeat, after a rollback", () => {
  const checked = () => vi.mocked(toast.warning).mock.calls.filter(([text]) => String(text).includes("Check the chat before you send it again"))
  beforeEach(() => vi.mocked(toast.warning).mockClear())
  /** The connection is lost and another server answers. */
  function moveTo(page: Page, repeats: boolean | null) { drop(page); transport.repeats = repeats; restore(page) }

  it("gets no repeat: every text comes back to the box, in order", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42"); page.result.current.queue.enqueue("Written behind it") })
    moveTo(page, false)
    // The second had gone nowhere yet, so it is no repeat.
    expect(sends().map((s) => s.content)).toEqual(["Pay invoice 42", "Written behind it"])
    expect(draft()).toBe("Pay invoice 42")
    expect(texts(page)).toEqual([])
    expect(page.result.current.isStreaming).toBe(false)
    expect(checked()).toHaveLength(1)
    moveTo(page, false)
    expect(sends()).toHaveLength(2)
    expect(draft()).toBe("Pay invoice 42\n\nWritten behind it")
  })

  it("nothing is repeated before it answers, nor after a new page opens", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    moveTo(page, null)
    expect(sends()).toHaveLength(1)
    expect(draft()).toBeUndefined()
    transport.repeats = false
    vi.useFakeTimers()
    const back = reload(page)
    askTabs()
    expect(sends()).toHaveLength(1)
    expect(draft()).toBe("Pay invoice 42")
    back.unmount()
  })

  const unnamed = {
    "a refusal": () => refuse(),
    "an error": () => frame("chat_event", { type: "error", content: "failed to save message", metadata: {} }),
    "a busy agent": () => frame("chat_event", { type: "agent_busy", content: "busy", metadata: {} }),
  }
  it.each(Object.entries(unnamed))("%s without an id gives back the only message, as such a server names none", (_what, fail) => {
    transport.repeats = false
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    fail()
    expect(draft()).toBe("Pay invoice 42")
    expect(page.result.current.isStreaming).toBe(false)
    moveTo(page, false)
    expect(sends()).toHaveLength(1)
    expect(draft()).toBe("Pay invoice 42")
  })

  it.each(Object.entries(unnamed))("%s without an id gives back none when it can be about something else", (_what, fail) => {
    for (const other of ["another waits", "a queued one during a reply", "no answer to the ping yet", "already saved"] as const) {
      disk.clear()
      transport.send.mockReset()
      useComposerStore.setState({ drafts: {} })
      transport.repeats = other === "no answer to the ping yet" ? null : false
      const page = open()
      act(() => { page.result.current.sendMessage("first") })
      if (other === "another waits") act(() => { page.result.current.queue.enqueue("second") })
      if (other === "already saved" || other === "a queued one during a reply") echo("first")
      if (other === "a queued one during a reply") act(() => { page.result.current.queue.enqueue("second") })
      fail()
      expect(draft(), other).toBeUndefined()
      page.unmount()
    }
  })

  it("a saved message without an id does not confirm the one that waits", () => {
    transport.repeats = false
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    frame("chat_event", { type: "error", content: "no", metadata: { message_id: "m-other", status: "not_run" } })
    expect(draft()).toBeUndefined()
    moveTo(page, false)
    expect(draft()).toBe("Pay invoice 42")
  })

  it("a second tab leaves alone what the first still handles", () => {
    vi.useFakeTimers()
    transport.repeats = false
    const a = open()
    act(() => { a.result.current.sendMessage("Pay invoice 42"); a.result.current.queue.enqueue("Written behind it") })
    const b = open()
    askTabs()
    expect(sends()).toHaveLength(1)
    expect(draft()).toBeUndefined()
    // The first is gone: the second gives both back, once.
    a.unmount()
    moveTo(b, false)
    askTabs()
    expect(sends()).toHaveLength(1)
    expect(draft()).toBe("Pay invoice 42\n\nWritten behind it")
    moveTo(b, false)
    askTabs()
    expect(draft()).toBe("Pay invoice 42\n\nWritten behind it")
  })

  it("a message that first went to such a server is not repeated to a newer one either", () => {
    transport.repeats = false
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    moveTo(page, true)
    expect(sends()).toHaveLength(1)
    expect(draft()).toBe("Pay invoice 42")
  })

  it("one sent before the answer counts by the answer of its own connection only", () => {
    for (const own of [true, false]) {
      disk.clear()
      transport.send.mockReset()
      useComposerStore.setState({ drafts: {} })
      transport.repeats = null
      const page = open()
      act(() => { page.result.current.sendMessage("Pay invoice 42") })
      if (own) act(() => transport.onRepeatSupport?.(true))
      moveTo(page, true)
      expect(sends()).toHaveLength(own ? 2 : 1)
      expect(draft()).toBe(own ? undefined : "Pay invoice 42")
      page.unmount()
    }
  })
})

describe("one person has the chat open in two tabs", () => {
  const saved = (content: string, clientId?: unknown, id = "m-1") => frame("chat_event", { type: "user_message", content, metadata: { author_user_id: "user-1", message_id: id, ...(clientId ? { client_message_id: clientId } : {}) } })

  it("a message sent from the other tab is shown once, as one's own, also when it is delivered again", () => {
    const page = open()
    saved("From the other tab", "other-tab-1")
    saved("From the other tab", "other-tab-1")
    expect(texts(page)).toEqual(["From the other tab"])
    expect(page.result.current.turns[0]).toMatchObject({ id: "m-1" })
    expect(page.result.current.turns[0].authorUserId).toBeUndefined()
  })

  it("a message sent from this tab is not shown again, also when it is delivered again after a reconnect", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    const id = sends()[0].client_message_id
    saved("Pay invoice 42", id)
    drop(page); restore(page)
    saved("Pay invoice 42", id)
    expect(texts(page)).toEqual(["Pay invoice 42"])
    expect(sends()).toHaveLength(1)
  })

  it("the same words from both tabs are two messages, and only its own confirms the one sent here", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Yes") })
    saved("Yes", "other-tab-1", "m-1")
    expect(texts(page)).toEqual(["Yes", "Yes"])
    drop(page); restore(page)
    expect(sends()).toHaveLength(2)
    saved("Yes", sends()[0].client_message_id, "m-2")
    drop(page); restore(page)
    expect(sends()).toHaveLength(2)
    expect(texts(page)).toEqual(["Yes", "Yes"])
  })

  it("stays when a history read before it arrives after it, and goes when the next one still lacks it", () => {
    const page = open()
    act(() => page.result.current.loadHistory([]))
    saved("From the other tab", "other-tab-1")
    act(() => page.result.current.loadHistory([]))
    expect(texts(page)).toEqual(["From the other tab"])
    act(() => page.result.current.loadHistory([]))
    expect(texts(page)).toEqual([])
  })

  it.each(["before", "after"])("is shown once when the history that has it is read %s it arrives", (order) => {
    const page = open()
    const read = () => act(() => page.result.current.loadHistory([{ id: "m-1", role: "user", content: "From the other tab", timestamp: new Date() }]))
    if (order === "before") read()
    saved("From the other tab", "other-tab-1")
    if (order === "after") read()
    saved("From the other tab", "other-tab-1")
    expect(texts(page)).toEqual(["From the other tab"])
  })

  it("leaves the words that wait to be sent here alone", () => {
    const page = open()
    act(() => useComposerStore.getState().setDraft(composerDraftKey("user-1", "chat-1"), "Not sent yet"))
    act(() => { page.result.current.sendMessage("Mine") })
    saved("From the other tab", "other-tab-1")
    expect(texts(page)).toEqual(["Mine", "From the other tab"])
    expect(draft()).toBe("Not sent yet")
    drop(page); restore(page)
    expect(sends().map((s) => s.content)).toEqual(["Mine", "Mine"])
    expect(sends()[1].client_message_id).toBe(sends()[0].client_message_id)
  })

  it("a message from the queue of the other tab is shown, and does not confirm the same words waiting here", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("Yes") })
    frame("chat_event", { type: "user_message", content: "Yes", metadata: { author_user_id: "user-1", message_id: "m-1", queue_item_id: "cq_1", client_message_id: "other-tab-1" } })
    expect(texts(page)).toEqual(["Yes", "Yes"])
    drop(page); restore(page)
    expect(sends()).toHaveLength(2)
    expect(sends()[1].client_message_id).toBe(sends()[0].client_message_id)
  })

  const item = (id: string, content: string) => ({ id, chat_id: "chat-1", user_id: "user-1", content, attachments: [], position: 1, state: "queued", created_at: "2026-12-26T10:00:00Z" })
  const queueHolds = (...items: ReturnType<typeof item>[]) => frame("queue_updated", { chat_id: "chat-1", paused: false, credential_waits: [], items })
  const ran = (content: string, clientId?: unknown, id = "m-1") => frame("chat_event", { type: "user_message", content, metadata: { author_user_id: "user-1", message_id: id, queue_item_id: `cq_${content}`, ...(clientId ? { client_message_id: clientId } : {}) } })

  it.each([["sent to a busy agent", "run by itself"], ["sent to a busy agent", "sent now"], ["put in the queue", "run by itself"], ["put in the queue", "sent now"]])("one's own message %s and %s is shown once, and leaves the queue", (how, start) => {
    const page = open()
    act(() => page.result.current.loadHistory([]))
    act(() => { if (how === "put in the queue") page.result.current.queue.enqueue("Yes"); else page.result.current.sendMessage("Yes") })
    const [sent] = sends()
    queueHolds(item("cq_Yes", "Yes"))
    accept(sent)
    expect(texts(page)).toEqual([])
    expect(page.result.current.queue.state.items).toHaveLength(1)
    if (start === "sent now") act(() => { page.result.current.queue.sendNow("cq_Yes") })
    // As the server sends them: the run begins, then its message, both numbered.
    const live = (seq: number, type: string, content: string, metadata: Record<string, unknown> = {}) => act(() => transport.onMessage?.({ type: "chat_event", channel: "session:chat-1", seq, payload: { type, content, metadata } }))
    const meta = { author_user_id: "user-1", message_id: "m-1", queue_item_id: "cq_Yes", client_message_id: sent.client_message_id }
    queueHolds()
    act(() => transport.onMessage?.({ type: "run_begin", channel: "session:chat-1", seq: 1, payload: { from_seq: 0 } }))
    live(2, "user_message", "Yes", meta)
    expect(texts(page)).toEqual(["Yes"])
    live(2, "user_message", "Yes", meta)
    live(3, "text", "Done.")
    live(4, "done", "")
    expect(page.result.current.turns.map((turn) => turn.role)).toEqual(["user", "assistant"])
    expect(page.result.current.queue.state.items).toEqual([])
    act(() => page.result.current.loadHistory([{ id: "m-1", role: "user", content: "Yes", timestamp: new Date() }]))
    expect(texts(page)).toEqual(["Yes"])
    drop(page); restore(page)
    expect(sends()).toHaveLength(1)
    expect(draft()).toBeUndefined()
  })

  it.each(["while the reply is written", "after the reply"])("one's own message stays on screen when its place in the queue is confirmed only %s", (when) => {
    const page = open()
    act(() => page.result.current.loadHistory([]))
    act(() => { page.result.current.sendMessage("Yes") })
    const [sent] = sends()
    const live = (seq: number, type: string, content: string, metadata: Record<string, unknown> = {}) => act(() => transport.onMessage?.({ type: "chat_event", channel: "session:chat-1", seq, payload: { type, content, metadata } }))
    act(() => transport.onMessage?.({ type: "run_begin", channel: "session:chat-1", seq: 1, payload: { from_seq: 0 } }))
    live(2, "user_message", "Yes", { author_user_id: "user-1", message_id: "m-1", queue_item_id: "cq_Yes", client_message_id: sent.client_message_id })
    live(3, "text", "Do")
    if (when === "after the reply") live(4, "done", "")
    accept(sent)
    expect(texts(page)).toEqual(["Yes"])
    expect(page.result.current.isStreaming).toBe(when !== "after the reply")
    if (when !== "after the reply") live(4, "done", "")
    expect(page.result.current.turns.map((turn) => turn.role)).toEqual(["user", "assistant"])
    expect(page.result.current.queue.state.items).toEqual([])
    act(() => page.result.current.loadHistory([{ id: "m-1", role: "user", content: "Yes", timestamp: new Date() }]))
    expect(texts(page)).toEqual(["Yes"])
    // The next one is queued as ever: it leaves the screen for its place in the queue.
    act(() => { page.result.current.sendMessage("Next") })
    accept(sends()[1])
    expect(texts(page)).toEqual(["Yes"])
    drop(page); restore(page)
    expect(sends()).toHaveLength(2)
  })

  it("the place in the queue goes with the message, also when the queue was not told again", () => {
    const page = open()
    act(() => { page.result.current.queue.enqueue("Yes") })
    queueHolds(item("cq_Yes", "Yes"), item("cq_Next", "Next"))
    accept(sends()[0])
    ran("Yes", sends()[0].client_message_id)
    expect(page.result.current.queue.state.items.map((i) => i.id)).toEqual(["cq_Next"])
  })

  it.each([["one's own from the queue", { queue_item_id: "cq_1" }], ["one sent from another tab", {}]])("after Stop the next message shows with its reply (%s), and nothing late of the stopped run does", (_, extra) => {
    const page = open()
    act(() => page.result.current.loadHistory([]))
    act(() => { page.result.current.sendMessage("Stop me") })
    const live = (seq: number, type: string, content: string, metadata: Record<string, unknown> = {}) => act(() => transport.onMessage?.({ type: "chat_event", channel: "session:chat-1", seq, payload: { type, content, metadata } }))
    const begin = (seq: number) => act(() => transport.onMessage?.({ type: "run_begin", channel: "session:chat-1", seq, payload: { from_seq: seq - 1 } }))
    begin(1)
    live(2, "user_message", "Stop me", { author_user_id: "user-1", message_id: "m-0", client_message_id: sends()[0].client_message_id })
    live(3, "text", "Half")
    act(() => { page.result.current.stopGeneration() })
    const [request] = transport.send.mock.calls.map(([sent]) => sent).filter((sent) => sent?.type === "cancel_message")
    frame("cancel_result", { request_id: JSON.parse(request.payload).request_id, cancelled: true })
    live(4, "text", "Late words")
    begin(1)
    live(5, "done", "")
    const replies = () => page.result.current.turns.filter((turn) => turn.role === "assistant").map((turn) => turn.parts.map((part) => part.content).join(""))
    expect(replies().join()).not.toContain("Late words")
    begin(6)
    live(7, "user_message", "Yes", { author_user_id: "user-1", message_id: "m-1", client_message_id: "other-1", ...extra })
    live(8, "text", "New answer")
    live(9, "done", "")
    expect(texts(page)).toEqual(["Stop me", "Yes"])
    expect(replies().at(-1)).toBe("New answer")
    expect(replies().join()).not.toContain("Late words")
  })

  // The server sends every frame of a run before the answer to its Stop, so a
  // late start of the stopped run comes while the Stop still waits.
  it("a run that starts only after Stop was pressed ends with it, and the next one shows at once", () => {
    const page = open()
    act(() => page.result.current.loadHistory([]))
    act(() => { page.result.current.sendMessage("Stop me") })
    act(() => { page.result.current.stopGeneration() })
    const [request] = transport.send.mock.calls.map(([sent]) => sent).filter((sent) => sent?.type === "cancel_message")
    const live = (seq: number, type: string, content: string, metadata: Record<string, unknown> = {}) => act(() => transport.onMessage?.({ type: "chat_event", channel: "session:chat-1", seq, payload: { type, content, metadata } }))
    const begin = (seq: number) => act(() => transport.onMessage?.({ type: "run_begin", channel: "session:chat-1", seq, payload: { from_seq: seq - 1 } }))
    const replies = () => page.result.current.turns.filter((turn) => turn.role === "assistant")
    const words = () => replies().map((turn) => turn.parts.map((part) => part.content).join("")).join("|")
    begin(1)
    live(2, "user_message", "Stop me", { author_user_id: "user-1", message_id: "m-0", client_message_id: sends()[0].client_message_id })
    live(3, "text", "Half")
    expect(page.result.current.isStreaming).toBe(true)
    frame("cancel_result", { request_id: JSON.parse(request.payload).request_id, cancelled: true })
    // What the network repeats of the stopped run opens nothing again.
    begin(1)
    live(4, "text", "Late words")
    live(5, "done", "")
    expect(page.result.current.isStreaming).toBe(false)
    expect(replies().some((turn) => turn.isStreaming)).toBe(false)
    expect(words()).not.toContain("Late words")
    expect(page.result.current.runState?.status).toBe("stopped")
    begin(6)
    expect(page.result.current.runState?.status).toBe("running")
    live(7, "user_message", "Yes", { author_user_id: "user-1", message_id: "m-1", client_message_id: "other-1" })
    live(8, "text", "New answer")
    live(9, "done", "")
    expect(texts(page)).toEqual(["Stop me", "Yes"])
    expect(words().endsWith("New answer")).toBe(true)
  })

  it("one that ran from the queue before this tab heard it was queued is confirmed, and shown once", () => {
    const page = open()
    act(() => { page.result.current.sendMessage("On screen"); page.result.current.queue.enqueue("Behind it") })
    const [first] = sends()
    ran("On screen", first.client_message_id)
    expect(texts(page)).toEqual(["On screen"])
    restore(page)
    const second = sends().find((send) => send.content === "Behind it")!
    ran("Behind it", second.client_message_id, "m-2")
    expect(texts(page)).toEqual(["On screen", "Behind it"])
    const before = sends().length
    drop(page); restore(page)
    expect(sends()).toHaveLength(before)
  })

  it.each([["knows the ids", true], ["is older", false], ["has not said", null]])("a message from the queue that names no send confirms nothing by its words (the server %s)", (_, repeats) => {
    transport.repeats = repeats as boolean
    const page = open()
    act(() => { page.result.current.sendMessage("Yes") })
    ran("Yes")
    ran("Yes")
    // The one from the queue is another message, and both are shown.
    expect(texts(page)).toEqual(["Yes", "Yes"])
    expect(page.result.current.isStreaming).toBe(true)
    drop(page)
    transport.repeats = true
    restore(page)
    // Still waiting: sent again under its id, or given back to the box.
    expect(sends().length === 2 ? sends()[1].client_message_id === sends()[0].client_message_id : draft() === "Yes").toBe(true)
  })

  it.each(["on screen", "in the queue", "after a reload"])("a message that names no send does not confirm the same words waiting here (%s)", (how) => {
    let page = open()
    act(() => { if (how === "in the queue") page.result.current.queue.enqueue("Yes"); else page.result.current.sendMessage("Yes") })
    if (how === "after a reload") { drop(page); page = reload(page); restore(page) }
    const before = sends().length
    saved("Yes")
    drop(page); restore(page)
    expect(sends()).toHaveLength(before + 1)
    expect(new Set(sends().map((send) => send.client_message_id)).size).toBe(1)
  })

  it("an older server that names no send confirms by the words and shows nothing twice", () => {
    transport.repeats = false
    const page = open()
    act(() => { page.result.current.sendMessage("Pay invoice 42") })
    saved("Pay invoice 42")
    expect(texts(page)).toEqual(["Pay invoice 42"])
    drop(page); restore(page)
    expect(sends()).toHaveLength(1)
    expect(draft()).toBeUndefined()
  })
})
