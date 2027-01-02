import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { installMemoryStorage } from "../../artifact-context/sheet/__tests__/memory-storage"

installMemoryStorage()

const TEXT = "Other workspace members can’t open this private chat unless they’re an owner, admin or manager. Crewship logs access through these roles.The agent shares files with other runs of its crew. Even runs started by someone else may read those files and use them in replies. Don’t share anything the crew must keep separate."
/** A new visit: what was read is known only from the browser's storage. */
async function visit() { vi.resetModules(); return import("../private-chat-note") }
const note = () => screen.queryByRole("region", { name: "Who can see this chat" })
beforeEach(() => { localStorage.clear() })
afterEach(() => { cleanup(); vi.restoreAllMocks() })

describe("PrivateChatNote", () => {
  it("says the agreed text, with a way to read more", async () => {
    const { PrivateChatNote } = await visit()
    render(<PrivateChatNote userId="u1" />)
    expect(note()).toHaveTextContent(TEXT)
    expect(screen.getByRole("link", { name: "Learn more about private chats (opens in a new tab)" })).toHaveAttribute("href", "https://docs.crewship.ai/guides/chat-sessions#what-a-private-chat-keeps-apart")
  })
  it("is gone everywhere after Got it, stays gone on the next visit, and is said to another person", async () => {
    const first = await visit()
    render(<><first.PrivateChatNote userId="u1" /><first.PrivateChatNote userId="u1" /></>)
    fireEvent.click(screen.getAllByRole("button", { name: "Got it" })[0])
    expect(note()).toBeNull()
    cleanup()
    const { PrivateChatNote } = await visit()
    const view = render(<PrivateChatNote userId="u1" />)
    expect(note()).toBeNull()
    view.rerender(<PrivateChatNote userId="u2" />)
    expect(note()).not.toBeNull()
  })
  it("goes also when it was read in another tab", async () => {
    const { PrivateChatNote } = await visit()
    render(<PrivateChatNote userId="u1" />)
    act(() => { localStorage.setItem("crewship.privateChatExplained.v1.u1", "1"); window.dispatchEvent(new StorageEvent("storage")) })
    expect(note()).toBeNull()
  })
  it("goes for this visit where the browser keeps nothing", async () => {
    const { PrivateChatNote } = await visit()
    vi.spyOn(localStorage, "setItem").mockImplementation(() => { throw new Error("full") })
    vi.spyOn(localStorage, "getItem").mockImplementation(() => { throw new Error("off") })
    render(<PrivateChatNote userId="u1" />)
    fireEvent.click(screen.getByRole("button", { name: "Got it" }))
    expect(note()).toBeNull()
  })
  it("says nothing until it is known who reads", async () => {
    const { PrivateChatNote } = await visit()
    render(<PrivateChatNote userId={null} />)
    expect(note()).toBeNull()
  })
  it.each([["the keyboard", 0, true], ["a tap", 1, false]])("after %s the message box has the keyboard: %s", async (_, detail, focused) => {
    const { PrivateChatNote } = await visit()
    render(<><PrivateChatNote userId="u1" /><textarea data-chat-composer-input aria-label="Message" defaultValue="half written" /></>)
    fireEvent.click(screen.getByRole("button", { name: "Got it" }), { detail })
    const box = screen.getByRole("textbox")
    expect(document.activeElement === box).toBe(focused); expect(box).toHaveValue("half written")
  })
})

it("the note before the first message does not say whose chat it is: only its author reads it", async () => {
  const { PrivateChatNote } = await visit()
  render(<PrivateChatNote userId="u1" />)
  expect(screen.getByTestId("private-chat-note")).toHaveTextContent(TEXT); expect(screen.queryByText(/belongs to/)).toBeNull()
})

it("the mark of a private chat says the same again at any time", async () => {
  const { PrivateChatInfo } = await visit()
  render(<PrivateChatInfo label="Private session">Private</PrivateChatInfo>)
  expect(screen.queryByRole("dialog")).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Private session" }))
  expect(screen.getByRole("dialog", { name: "Who can see this chat" })).toHaveTextContent(`This chat belongs to the person who started it.${TEXT}`)
  // Where the note is hidden for lack of room this is the only place that says it; its end must stay within reach.
  expect(screen.getByRole("dialog").className).toContain("max-h-(--radix-popover-content-available-height)")
  expect(screen.getByRole("dialog").className).toContain("overflow-y-auto")
})
