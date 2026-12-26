import { beforeEach, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"

// The real message box and the real send, in a browser that has no room for the record of the send.
const transport = vi.hoisted(() => ({ send: vi.fn(), onMessage: undefined as undefined | ((message: unknown) => void) }))
vi.mock("@/hooks/use-websocket", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/hooks/use-websocket")>(),
  useWebSocket: (options: { onMessage?: (message: unknown) => void }) => {
    transport.onMessage = options.onMessage
    return { status: "connected", send: transport.send, retry: vi.fn() }
  },
}))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-a" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: false }) }))
vi.mock("../mention-autocomplete", () => ({ MentionAutocomplete: () => null }))
vi.mock("sonner", () => ({ toast: Object.assign(vi.fn(), { error: vi.fn(), success: vi.fn(), info: vi.fn(), warning: vi.fn() }) }))

import { ChatComposer } from "../chat-composer"
import { useChat } from "@/hooks/use-chat"
import { CHAT_V5_SEND_OPT_INS } from "@/lib/chat-v5-api"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"

const draftKey = composerDraftKey("user-a", "sess-1")
const disk = new Map<string, string>()
const stored = () => JSON.parse(disk.get("crewship-composer")!).state.drafts[draftKey] as string | undefined
const frames = () => transport.send.mock.calls.map(([frame]) => frame).filter((frame) => frame?.type === "send_message").map((frame) => JSON.parse(frame.payload))

function Chat() {
  const { sendMessage } = useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "sess-1", currentUserId: "user-a", sendOptIns: CHAT_V5_SEND_OPT_INS })
  return <ChatComposer agentId="agent-1" sessionId="sess-1" agentName="Riley" variant="desktop" isStreaming={false} connectionStatus="connected" stopGeneration={vi.fn()} ensureSession={async () => true} sendMessage={sendMessage} />
}

beforeEach(() => {
  vi.mocked(localStorage.getItem).mockImplementation((k) => disk.get(k) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((k, v) => {
    if (k.includes("unconfirmed-send")) throw new DOMException("full", "QuotaExceededError")
    disk.set(k, String(v))
  })
  useComposerStore.setState({ attachments: {}, drafts: {}, pageContexts: {} })
})

it("keeps the stored text of a sent message until the server confirms it", async () => {
  render(<Chat />)
  const box = screen.getByPlaceholderText("Message Riley...")
  fireEvent.change(box, { target: { value: "Pay invoice 42" } })
  fireEvent.keyDown(box, { key: "Enter" })
  await waitFor(() => expect(frames()).toHaveLength(1))
  await waitFor(() => expect(box).toHaveValue(""))
  expect(stored()).toBe("Pay invoice 42")
  act(() => transport.onMessage?.({ type: "message_queued", channel: "session:sess-1", payload: { session_id: "sess-1", item_id: "cq", position: 1, receipt_id: frames()[0].receipt_id, client_message_id: frames()[0].client_message_id } }))
  expect(stored()).toBeUndefined()
  expect(box).toHaveValue("")
  expect(frames()).toHaveLength(1)
})
