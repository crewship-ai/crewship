import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen } from "@testing-library/react"

// Enter before the chat is connected used to do nothing at all.
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-a" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: false }) }))
vi.mock("../mention-autocomplete", () => ({ MentionAutocomplete: () => null }))
vi.mock("@/lib/toast", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { useComposerStore } from "@/stores/composer-store"
import { ChatComposer } from "../chat-composer"

const sendMessage = vi.fn()
const Chat = ({ status, streaming = false }: { status: string; streaming?: boolean }) => <ChatComposer agentId="agent-1" sessionId="sess-1" agentName="Riley" variant="desktop"
  isStreaming={streaming} connectionStatus={status} stopGeneration={vi.fn()} ensureSession={async () => true} sendMessage={sendMessage} />
const box = () => screen.getByPlaceholderText("Message Riley...")
const write = (value: string) => fireEvent.change(box(), { target: { value } })
const enter = () => act(async () => { fireEvent.keyDown(box(), { key: "Enter" }) })
const note = () => screen.queryByTestId("composer-unsent")?.textContent ?? ""
const wait = (ms = 0) => act(() => vi.advanceTimersByTimeAsync(ms))

beforeEach(() => {
  vi.useFakeTimers()
  sendMessage.mockReset().mockReturnValue(true)
  useComposerStore.setState({ attachments: {}, drafts: {}, pageContexts: {} })
})
afterEach(() => { vi.useRealTimers() })

async function pressed(status = "connecting") {
  const view = render(<Chat status={status} />)
  write("Pay invoice 42")
  await enter()
  const to = async (next: string, streaming = false) => { view.rerender(<Chat status={next} streaming={streaming} />); await wait(50) }
  return { to }
}

describe("Enter before the chat is connected", () => {
  it("says at once that the chat is connecting, then sends the message once", async () => {
    const { to } = await pressed()
    expect(note()).toContain("Connecting…")
    expect(screen.getByRole("status")).toHaveTextContent("Connecting…")
    expect(box()).toHaveValue("Pay invoice 42")
    await enter() // Impatient: still one message.
    expect(sendMessage).not.toHaveBeenCalled()
    await to("connected")
    expect(sendMessage).toHaveBeenCalledTimes(1)
    expect(sendMessage.mock.calls[0][0]).toBe("Pay invoice 42")
    expect(box()).toHaveValue("")
    expect(note()).toBe("")
    await to("connecting"); await to("connected")
    expect(sendMessage).toHaveBeenCalledTimes(1)
  })

  it("answers the Send button too", async () => {
    render(<Chat status="connecting" />)
    write("Pay invoice 42")
    await act(async () => { fireEvent.click(document.querySelector('button[type="submit"]')!) })
    expect(note()).toContain("Connecting…")
  })

  it("does not send a text changed in the meantime, not even changed back", async () => {
    const { to } = await pressed()
    write("Pay invoice 43")
    expect(note()).toBe("")
    write("Pay invoice 42")
    await to("connected")
    expect(sendMessage).not.toHaveBeenCalled()
    expect(box()).toHaveValue("Pay invoice 42")
  })

  it("sends the files it was sent with, also when an upload finishes meanwhile", async () => {
    const key = "user-a::ws-test::sess-1"
    const file = { id: "f1", name: "notes.txt", type: "text/plain", size: 5, status: "ready" as const, path: "attachments/sess-1/f1/notes.txt" }
    const attach = (...files: object[]) => act(async () => { useComposerStore.setState({ attachments: { [key]: files as never } }) })
    await attach({ ...file, status: "uploading", path: undefined })
    const { to } = await pressed()
    await attach(file) // The upload finished: still the same message.
    expect(note()).toContain("Connecting…")
    await to("connected")
    expect(sendMessage).toHaveBeenCalledTimes(1)
    expect(sendMessage.mock.calls[0][0]).toContain("notes.txt")
  })

  describe("with a file still uploading", () => {
    const file = { id: "f1", name: "notes.txt", type: "text/plain", size: 5, status: "ready" as const, path: "attachments/sess-1/f1/notes.txt" }
    const set = (over: object) => act(async () => { useComposerStore.setState({ attachments: { "user-a::ws-test::sess-1": [{ ...file, ...over }] as never } }) })
    const starting = async () => { await set({ status: "uploading", path: undefined }); return pressed() }

    it("waits for the upload as well as the connection, says so, and sends both once", async () => {
      const { to } = await starting()
      expect(note()).toContain("once the chat is connected and the upload is finished")
      await to("connected")
      expect(sendMessage).not.toHaveBeenCalled()
      expect(note()).toContain("Uploading… Your message will be sent once the upload is finished")
      await set({}); await wait(50)
      expect(sendMessage).toHaveBeenCalledTimes(1)
      expect(sendMessage.mock.calls[0][0]).toContain("notes.txt")
    })

    it("asks for Enter when the upload takes longer than the wait", async () => {
      const { to } = await starting()
      await to("connected"); await wait(30_000)
      expect(note()).toContain("Press Enter once the upload is finished")
      await set({}); await wait(50)
      expect(sendMessage).not.toHaveBeenCalled()
      expect(note()).toContain("Press Enter to send it")
    })

    it("sends nothing without a file that failed, and says why", async () => {
      const { to } = await starting()
      await to("connected")
      await set({ status: "error", path: undefined }); await wait(100)
      expect(sendMessage).not.toHaveBeenCalled()
      expect(screen.getByRole("note")).toHaveTextContent("notes.txt is not attached")
      expect(box()).toHaveValue("Pay invoice 42")
    })
  })

  it("does not take the Enter that ends a composition for sending", async () => {
    const view = render(<Chat status="connecting" />)
    fireEvent.compositionStart(box())
    write("にほん")
    await act(async () => { fireEvent.keyDown(box(), { key: "Enter", isComposing: true }) })
    expect(note()).toBe("")
    fireEvent.compositionEnd(box())
    view.rerender(<Chat status="connected" />); await wait(50)
    expect(sendMessage).not.toHaveBeenCalled()
    expect(box()).toHaveValue("にほん")
  })

  it("does not send when a file was added or removed", async () => {
    const { to } = await pressed()
    await act(async () => { useComposerStore.setState({ attachments: { "user-a::ws-test::sess-1": [{ id: "f2", name: "b.txt", type: "text/plain", size: 5, status: "ready", path: "attachments/sess-1/f2/b.txt" }] as never } }) })
    expect(note()).toBe("")
    await to("connected")
    expect(sendMessage).not.toHaveBeenCalled()
  })

  it("does not send from a window the person left: the draft may be sent from the other one", async () => {
    const { to } = await pressed()
    fireEvent.blur(window)
    expect(note()).toContain("Not connected. Your message was not sent")
    await to("connected")
    expect(sendMessage).not.toHaveBeenCalled()
    expect(note()).toContain("Press Enter to send it")
    await enter(); await wait(50)
    expect(sendMessage).toHaveBeenCalledTimes(1)
  })

  it("does not send after a long wait", async () => {
    const { to } = await pressed()
    await wait(30_000)
    expect(note()).toContain("Press Enter again")
    await to("connected")
    expect(sendMessage).not.toHaveBeenCalled()
  })

  it("does not send by itself after a dropped connection", async () => {
    const view = render(<Chat status="connected" />)
    view.rerender(<Chat status="connecting" />)
    write("Pay invoice 42")
    await enter()
    expect(note()).toContain("Not connected. Your message was not sent")
    view.rerender(<Chat status="connected" />); await wait(50)
    expect(sendMessage).not.toHaveBeenCalled()
    expect(box()).toHaveValue("Pay invoice 42")
  })

  it.each(["offline", "unavailable", "error"])("keeps the message and says so when there is no connection (%s)", async (status) => {
    await pressed(status)
    expect(note()).toContain("Not connected. Your message was not sent")
    expect(box()).toHaveValue("Pay invoice 42")
  })

  it("leaves it to the person when an answer is already being written", async () => {
    const { to } = await pressed()
    await to("connected", true)
    expect(sendMessage).not.toHaveBeenCalled()
    expect(box()).toHaveValue("Pay invoice 42")
  })
})
