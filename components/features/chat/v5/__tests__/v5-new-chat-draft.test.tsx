import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"

vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: vi.fn() }))

import { apiFetch } from "@/lib/api-fetch"
import { newChatStartKey } from "@/lib/chat-v5-api"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"
import { roomDraftKey } from "@/components/features/conversations/room-draft"
import { V5NewChatPage, type V5NewChatAgent, type V5NewChatPageProps } from "../new-chat/v5-new-chat-page"

const atlas = { id: "a-atlas", name: "Atlas", slug: "atlas", status: "IDLE" } as V5NewChatAgent
const nova = { id: "a-nova", name: "Nova", slug: "nova", status: "IDLE" } as V5NewChatAgent
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
const sent = () => json({ chat_id: "c1", message_id: "m1", state: "sent", replayed: true, attachments: [] })
const history = (content: string) => json({ messages: [{ id: "m1", role: "user", content, ts: "2026-12-26T00:00:00Z" }] })
const lost = () => Promise.reject(new TypeError("Failed to fetch"))

function open(props: Partial<V5NewChatPageProps> = {}) {
  const onStarted = vi.fn()
  const view = render(<V5NewChatPage workspaceId="ws1" agents={[atlas, nova]} people={[]} userName="Fixture" currentUserId="u1" onStarted={onStarted} onOpenRoom={vi.fn()} {...props} />)
  return { ...view, onStarted }
}
const box = () => screen.getByRole("textbox", { name: "Message" })
const type = (value: string) => fireEvent.change(box(), { target: { value } })
const send = () => fireEvent.click(screen.getByRole("button", { name: "Send" }))
const bodies = () => vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).includes("chats/start")).map(([, init]) => JSON.parse(String((init as RequestInit).body)))
const boxOfChat = () => useComposerStore.getState().drafts[composerDraftKey("u1", "c1")]

beforeEach(() => {
  sessionStorage.clear()
  useComposerStore.setState({ drafts: {} })
  vi.mocked(apiFetch).mockReset()
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
})

describe("what is written on the New chat page", () => {
  it("is still there after a reload or a new sign-in, for the same person and address only", () => {
    const page = open()
    type("Plan the offsite")
    page.unmount()
    const other = open({ currentUserId: "u2" })
    expect(box()).toHaveValue("")
    other.unmount()
    const named = open({ initialAgentId: "nova" })
    expect(box()).toHaveValue("")
    named.unmount()
    open()
    expect(box()).toHaveValue("Plan the offsite")
  })

  it("comes back for the kind of recipient it was written for, and asks for its files again", () => {
    const page = open()
    type("See the numbers")
    fireEvent.change(screen.getByTestId("file-input"), { target: { files: [new File(["a"], "q3.csv")] } })
    page.unmount()
    const again = open()
    expect(screen.getByRole("alert")).toHaveTextContent("Attach again: q3.csv.")
    fireEvent.click(screen.getByRole("radio", { name: "Person" }))
    again.unmount()
    open()
    expect(screen.getByRole("radio", { name: "Person" })).toBeChecked()
    expect(box()).toHaveValue("See the numbers")
  })

  it("continues a send whose answer was lost, and is gone once it is sent", async () => {
    vi.mocked(apiFetch).mockImplementationOnce(lost)
    const page = open()
    type("Plan the offsite")
    send()
    await screen.findByRole("alert")
    page.unmount()
    vi.mocked(apiFetch).mockResolvedValueOnce(sent())
    const back = open()
    send()
    await waitFor(() => expect(back.onStarted).toHaveBeenCalled())
    expect(bodies()[1].client_request_id).toBe(bodies()[0].client_request_id)
    expect(boxOfChat()).toBeUndefined()
    back.unmount()
    open()
    expect(box()).toHaveValue("")
  })

  it("keeps words changed after a lost answer when the first version is what arrived", async () => {
    vi.mocked(apiFetch).mockImplementationOnce(lost).mockResolvedValueOnce(sent()).mockResolvedValueOnce(history("Plan the offsite"))
    const { onStarted } = open()
    type("Plan the offsite")
    send()
    await screen.findByRole("alert")
    type("Plan the offsite in May")
    send()
    await waitFor(() => expect(onStarted).toHaveBeenCalledWith(expect.objectContaining({ chatId: "c1" })))
    expect(boxOfChat()).toBe("Plan the offsite in May")
  })

  it("does not leave them in the box when they are what was saved", async () => {
    vi.mocked(apiFetch).mockImplementationOnce(lost).mockResolvedValueOnce(sent()).mockResolvedValueOnce(history("Plan the offsite in May"))
    const { onStarted } = open()
    type("Plan the offsite")
    send()
    await screen.findByRole("alert")
    type("Plan the offsite in May")
    send()
    await waitFor(() => expect(onStarted).toHaveBeenCalled())
    expect(boxOfChat()).toBeUndefined()
  })
})

describe("a first message in a tab whose storage is full", () => {
  const items = new Map<string, string>()
  let capacity = Infinity
  const size = (except?: string) => [...items].reduce((sum, [key, value]) => key === except ? sum : sum + key.length + value.length, 0)
  /** What the tab holds now, and this much more. */
  const leave = (room: number) => { capacity = size() + room }
  /** The draft as it was stored before there was room for a key in it. */
  const withoutRoom = () => { for (const [key, value] of items) items.set(key, value.trimEnd()) }
  beforeEach(() => {
    items.clear()
    capacity = Infinity
    vi.stubGlobal("sessionStorage", {
      getItem: (key: string) => items.get(key) ?? null,
      removeItem: (key: string) => { items.delete(key) },
      setItem: (key: string, value: string) => {
        if (size(key) + key.length + value.length > capacity) throw new DOMException("full", "QuotaExceededError")
        items.set(key, value)
      },
    })
  })
  afterEach(() => { vi.unstubAllGlobals() })

  const words = (length: number) => "Plan the offsite in May. ".repeat(40).slice(0, length - 1) + "."
  /** Sends, loses the answer, and opens the page again. */
  const loseAnswer = async (page: { unmount: () => void }) => {
    vi.mocked(apiFetch).mockImplementationOnce(lost)
    send()
    await screen.findByRole("alert")
    page.unmount()
    return open()
  }

  it("keeps the text when there is room for it and nothing more", () => {
    const page = open()
    type("Plan")
    page.unmount()
    withoutRoom()
    leave(50)
    items.clear()
    const again = open()
    type("Plan the offsite")
    again.unmount()
    open()
    expect(box()).toHaveValue("Plan the offsite")
  })

  it("continues the same send when the text grew into the room for its key", async () => {
    const page = open()
    type(words(300))
    leave(0)
    type(words(480))
    const { onStarted } = await loseAnswer(page)
    const kept = (box() as HTMLTextAreaElement).value
    expect(kept.length).toBeGreaterThan(300)
    expect(words(480).startsWith(kept)).toBe(true)
    expect(screen.getByRole("alert")).toHaveTextContent("This tab had no room for your whole message.")

    vi.mocked(apiFetch).mockResolvedValueOnce(sent()).mockResolvedValueOnce(history(words(480)))
    send()
    await waitFor(() => expect(onStarted).toHaveBeenCalledWith(expect.objectContaining({ chatId: "c1" })))
    expect(bodies()[1].client_request_id).toBe(bodies()[0].client_request_id)
    // The chat has the whole message: its beginning is not left in the box.
    expect(boxOfChat()).toBeUndefined()
  })

  it("continues the same send of a draft stored without room for its key", async () => {
    const first = open()
    type(words(300))
    first.unmount()
    withoutRoom()
    leave(0)
    const { onStarted } = await loseAnswer(open())
    vi.mocked(apiFetch).mockResolvedValueOnce(sent()).mockResolvedValueOnce(history("Something else"))
    type("Plan the offsite in June")
    send()
    await waitFor(() => expect(onStarted).toHaveBeenCalled())
    expect(bodies()[1].client_request_id).toBe(bodies()[0].client_request_id)
    expect(boxOfChat()).toBe("Plan the offsite in June")
  })

  it("keeps the key when none of the text fits beside it", async () => {
    const page = open()
    type("Plan the offsite")
    withoutRoom()
    // Exactly the key with its agent and the mark, in place of the text.
    leave(JSON.stringify({ key: newChatStartKey(), agentId: atlas.id, text: null }).length - "null".length + ',"cut":true'.length - "Plan the offsite".length)
    const again = await loseAnswer(page)
    expect(box()).toHaveValue("")
    expect(screen.getByRole("alert")).toHaveTextContent("This tab had no room for your whole message.")
    again.unmount()
    const { onStarted } = open()
    vi.mocked(apiFetch).mockResolvedValueOnce(sent()).mockResolvedValueOnce(history("Plan the offsite"))
    type("Plan the offsite")
    send()
    await waitFor(() => expect(onStarted).toHaveBeenCalled())
    expect(bodies()[1].client_request_id).toBe(bodies()[0].client_request_id)
  })

  it("has the key stored when the request leaves", async () => {
    let atRequest = ""
    vi.mocked(apiFetch).mockImplementationOnce(() => { atRequest = [...items.values()].join(); return lost() })
    open()
    type("Plan the offsite")
    send()
    await screen.findByRole("alert")
    expect(atRequest).toContain(bodies()[0].client_request_id)
  })

  it("still sends when not even the key fits", async () => {
    capacity = 0
    const { onStarted } = open()
    type("Plan the offsite")
    vi.mocked(apiFetch).mockResolvedValueOnce(sent())
    send()
    await waitFor(() => expect(onStarted).toHaveBeenCalledWith(expect.objectContaining({ chatId: "c1" })))
  })
})

describe("a first message to people whose answer was lost", () => {
  const people = [{ id: "u2", name: "Dana" }, { id: "u3", name: "Eli" }] as V5NewChatPageProps["people"]
  const posts = (path: string) => vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).includes(path)).map(([, init]) => JSON.parse(String((init as RequestInit).body)))
  const channel = (name: string) => {
    fireEvent.click(screen.getByRole("radio", { name: "Channel" }))
    fireEvent.change(screen.getByPlaceholderText("e.g. launch-planning"), { target: { value: name } })
  }

  it("opens the room already made when it is sent again after a reload", async () => {
    vi.mocked(apiFetch).mockImplementationOnce(lost)
    const page = open({ people })
    channel("launch")
    type("Welcome everyone")
    send()
    await screen.findByRole("alert")
    page.unmount()

    vi.mocked(apiFetch).mockResolvedValueOnce(json({ id: "room-1" })).mockResolvedValueOnce(json({ id: "m1" }, 201))
    const onOpenRoom = vi.fn()
    open({ people, onOpenRoom })
    expect(screen.getByPlaceholderText("e.g. launch-planning")).toHaveValue("launch")
    expect(box()).toHaveValue("Welcome everyone")
    send()
    await waitFor(() => expect(onOpenRoom).toHaveBeenCalledWith("room-1"))
    const made = posts("/conversations?")
    expect(made[0].client_id).toEqual(expect.any(String))
    expect(made[1]).toEqual(made[0])
  })

  it("keeps words changed after the first version had arrived", async () => {
    vi.mocked(apiFetch).mockResolvedValueOnce(json({ id: "room-1" })).mockImplementationOnce(lost).mockResolvedValueOnce(json({ error: "client_id already used" }, 409))
    const onOpenRoom = vi.fn()
    open({ people, onOpenRoom })
    channel("launch")
    type("Welcome")
    send()
    await screen.findByRole("alert")
    type("Welcome everyone")
    send()
    await waitFor(() => expect(onOpenRoom).toHaveBeenCalledWith("room-1"))
    expect(JSON.parse(sessionStorage.getItem(roomDraftKey("ws1", "u1", "room-1"))!)).toEqual({ text: "Welcome everyone", pending: null })
    expect(posts("/conversations?")).toHaveLength(1)
  })

  const messagePosts = () => vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).includes("/messages")).map(([url, init]) => ({ url: String(url), body: JSON.parse(String((init as RequestInit).body)) }))

  it.each([
    ["visibility", () => fireEvent.click(screen.getByRole("radio", { name: "Private" }))],
    ["name", () => fireEvent.change(screen.getByPlaceholderText("e.g. launch-planning"), { target: { value: "board" } })],
  ])("creates the channel that was chosen last: another %s", async (_what, change) => {
    // The first message gets no answer.
    vi.mocked(apiFetch).mockResolvedValueOnce(json({ id: "first-room" })).mockImplementationOnce(lost)
      .mockResolvedValueOnce(json({ id: "second-room" })).mockResolvedValueOnce(json({ id: "m1" }, 201))
    const onOpenRoom = vi.fn()
    open({ people, onOpenRoom })
    channel("launch")
    type("Plan for next week")
    send()
    await screen.findByRole("alert")
    change()
    send()
    await waitFor(() => expect(onOpenRoom).toHaveBeenCalledWith("second-room"))
    const [first, second] = posts("/conversations?")
    expect(second.client_id).not.toBe(first.client_id)
    const sent = messagePosts()
    expect(sent).toHaveLength(2)
    expect(sent[1].url).toContain("second-room")
    expect(sent[1].body.client_id).not.toBe(sent[0].body.client_id)
  })
})
