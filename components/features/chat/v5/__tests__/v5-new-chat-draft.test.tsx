import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"

vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: vi.fn() }))

import { apiFetch } from "@/lib/api-fetch"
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
