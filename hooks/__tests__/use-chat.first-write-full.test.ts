import { beforeEach, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"

// The storage is already full when a message is sent: its record finds no
// room, so its stored text in the box is the only copy that outlives the tab.
const transport = vi.hoisted(() => ({ send: vi.fn(), onMessage: undefined as undefined | ((message: unknown) => void) }))
vi.mock("@/hooks/use-websocket", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/hooks/use-websocket")>(),
  useWebSocket: (options: { onMessage?: (message: unknown) => void }) => {
    transport.onMessage = options.onMessage
    return { status: "connected", send: transport.send, retry: vi.fn() }
  },
}))
vi.mock("@/lib/toast", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { useChat } from "@/hooks/use-chat"
import { CHAT_V5_SEND_OPT_INS } from "@/lib/chat-v5-api"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"

const BOX = "crewship-composer", TEXT = "Pay invoice 42"
const key = composerDraftKey("user-1", "chat-1")
const disk = new Map<string, string>()
let room = Infinity
const size = () => [...disk].reduce((sum, [k, v]) => sum + k.length + v.length, 0)
const box = () => useComposerStore.getState().drafts[key]
const stored = () => JSON.parse(disk.get(BOX)!).state.drafts[key] as string | undefined
const records = () => [...disk.keys()].filter((k) => k.includes("unconfirmed-send"))
const sent = () => transport.send.mock.calls.map(([frame]) => frame).filter((frame) => frame?.type === "send_message").map((frame) => JSON.parse(frame.payload))
const server = (type: string, payload: Record<string, unknown>) => act(() => transport.onMessage?.({ type, channel: "session:chat-1", payload: { session_id: "chat-1", ...payload } }))
const confirm = (send = sent()[0]) => server("message_queued", { item_id: "cq", position: 1, receipt_id: send.receipt_id, client_message_id: send.client_message_id })
const open = () => renderHook(() => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", sendOptIns: CHAT_V5_SEND_OPT_INS }))
const type = (text: string) => act(() => useComposerStore.getState().setDraft(key, text))
/** As the message box does: hands the message over, then empties itself. */
function send(page: ReturnType<typeof open>, text = TEXT) {
  type(text)
  room = size()
  act(() => { page.result.current.sendMessage(text); useComposerStore.getState().clearDraft(key) })
}
const tell = () => act(() => { window.dispatchEvent(new StorageEvent("storage", { key: BOX })) })

beforeEach(() => {
  room = Infinity
  vi.mocked(localStorage.getItem).mockImplementation((k) => disk.get(k) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((k, v) => {
    const grows = k.length * (disk.has(k) ? 0 : 1) + String(v).length - (disk.get(k)?.length ?? 0)
    if (grows > 0 && size() + grows > room) throw new DOMException("full", "QuotaExceededError")
    disk.set(k, String(v))
  })
  vi.mocked(localStorage.removeItem).mockImplementation((k) => { disk.delete(k) })
  Object.defineProperty(localStorage, "length", { configurable: true, get: () => disk.size })
  Object.defineProperty(localStorage, "key", { configurable: true, value: (i: number) => [...disk.keys()][i] ?? null })
  useComposerStore.setState({ drafts: {}, attachments: {}, pageContexts: {} })
  disk.clear()
  transport.send.mockReset()
})

it("keeps the stored text until the server confirms the message, and the box stays empty", () => {
  const page = open()
  send(page)
  expect(records()).toEqual([])
  expect(box()).toBeUndefined()
  expect(stored()).toBe(TEXT)
  confirm()
  expect(stored()).toBeUndefined()
  expect(box()).toBeUndefined()
  expect(sent()).toHaveLength(1)
  page.unmount()
})

it("a change in another tab does not bring it back to this box, and the other's text stays", () => {
  const page = open()
  send(page)
  room = Infinity
  const record = JSON.parse(disk.get(BOX)!)
  record.state.drafts.other = "elsewhere"
  disk.set(BOX, JSON.stringify(record))
  tell()
  expect(box()).toBeUndefined()
  expect(stored()).toBe(TEXT)
  confirm()
  expect(JSON.parse(disk.get(BOX)!).state.drafts).toEqual({ other: "elsewhere" })
  page.unmount()
})

it("what is typed meanwhile is stored below it, and alone after the confirmation", () => {
  const page = open()
  send(page)
  room = Infinity
  type("And invoice 43")
  expect(stored()).toBe(`${TEXT}\n\nAnd invoice 43`)
  tell()
  expect(box()).toBe("And invoice 43")
  confirm()
  expect(stored()).toBe("And invoice 43")
  expect(box()).toBe("And invoice 43")
  page.unmount()
})

it("two waiting messages are both kept, and each goes with its own confirmation", () => {
  const page = open()
  send(page)
  room = Infinity
  vi.mocked(localStorage.setItem).mockImplementation((k, v) => { if (k !== BOX) throw new DOMException("full", "QuotaExceededError"); disk.set(k, String(v)) })
  type("Second")
  act(() => { page.result.current.queue.enqueue("Second"); useComposerStore.getState().clearDraft(key) })
  expect(stored()).toBe(`${TEXT}\n\nSecond`)
  confirm()
  expect(stored()).toBe("Second")
  confirm(sent()[1])
  expect(stored()).toBeUndefined()
  page.unmount()
})

const LONG = "A much longer message, written while the first one waits. ".repeat(3).trim()
/** What the box holds after the page is loaded again. */
async function afterReload() {
  vi.resetModules()
  return (await import("@/stores/composer-store")).useComposerStore.getState().drafts
}

it("a confirmed message does not come back when the longer text written meanwhile finds no room", async () => {
  const other = composerDraftKey("user-1", "chat-2")
  act(() => useComposerStore.getState().setDraft(other, "elsewhere"))
  const page = open()
  send(page)
  type(LONG)
  expect(stored()).toBe(TEXT)
  confirm()
  expect(box()).toBe(LONG)
  expect(stored()).toBeUndefined()
  // Stored as soon as there is room.
  room = Infinity
  type(`${LONG}!`)
  expect(stored()).toBe(`${LONG}!`)
  page.unmount()
  expect(await afterReload()).toEqual({ [other]: "elsewhere", [key]: `${LONG}!` })
})

it("of two waiting messages only the confirmed one goes, also when the text written meanwhile finds no room", async () => {
  const page = open()
  send(page)
  room += 2 * "Second".length
  type("Second")
  act(() => { page.result.current.queue.enqueue("Second"); useComposerStore.getState().clearDraft(key) })
  expect(stored()).toBe(`${TEXT}\n\nSecond`)
  room = size()
  type(LONG)
  confirm()
  expect(stored()).toBe("Second")
  expect(box()).toBe(LONG)
  confirm(sent()[1])
  expect(stored()).toBeUndefined()
  page.unmount()
  expect(await afterReload()).toEqual({})
})

it("a second waiting message that never fitted does not keep the confirmed first one stored", () => {
  const page = open()
  send(page)
  type(LONG)
  act(() => { page.result.current.queue.enqueue(LONG); useComposerStore.getState().clearDraft(key) })
  expect(stored()).toBe(TEXT)
  confirm()
  expect(stored()).toBeUndefined()
  confirm(sent()[1])
  expect(stored()).toBeUndefined()
  page.unmount()
})

it("a message sent with a file goes too, though only its typed text was stored", () => {
  const page = open()
  type(TEXT)
  room = size()
  act(() => { page.result.current.sendMessage(`${TEXT}\n\n[Attached: /files/invoice.pdf]`); useComposerStore.getState().clearDraft(key) })
  expect(stored()).toBe(TEXT)
  type(LONG)
  confirm()
  expect(stored()).toBeUndefined()
  expect(box()).toBe(LONG)
  page.unmount()
})

it("a refused message is in the box and stored once", () => {
  const page = open()
  send(page)
  server("error", { message: "access denied", error: "access denied", client_message_id: sent()[0].client_message_id })
  expect(box()).toBe(TEXT)
  expect(stored()).toBe(TEXT)
  page.unmount()
})

it("with room for the record, the stored text goes at once", () => {
  const page = open()
  type(TEXT)
  act(() => { page.result.current.sendMessage(TEXT); useComposerStore.getState().clearDraft(key) })
  expect(records()).toHaveLength(1)
  expect(stored()).toBeUndefined()
  page.unmount()
})

it("goes out again under the same id when its chat is left and opened again, and is then stored nowhere", () => {
  send(open())
  open().unmount()
  const left = sent().length
  const page = open()
  expect(new Set(sent().map((message) => message.client_message_id)).size).toBe(1)
  expect(sent().length).toBeGreaterThanOrEqual(left)
  confirm()
  expect(stored()).toBeUndefined()
  expect(box()).toBeUndefined()
  page.unmount()
})

it("after a reload it is in the box, and nothing goes out by itself", async () => {
  const page = open()
  send(page)
  page.unmount()
  vi.resetModules()
  const { useComposerStore: afterReload } = await import("@/stores/composer-store")
  expect(afterReload.getState().drafts[key]).toBe(TEXT)
  expect(records()).toEqual([])
  expect(sent()).toHaveLength(1)
})
