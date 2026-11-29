// A message that lets the agent change a Word document carries its submission id. The server refuses it when
// the document changed after the person allowed it (word_consent_stale): the message goes back to the composer
// with no error turn. Send again on a saved, not-run message keeps the submission id the message was sent with.
import { beforeEach, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"

const transport = vi.hoisted(() => ({ status: "connected", send: vi.fn(), ensure: vi.fn(), onMessage: undefined as undefined | ((message: unknown) => void) }))
vi.mock("@/hooks/use-websocket", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/hooks/use-websocket")>(),
  useWebSocket: (options: { onMessage?: (message: unknown) => void }) => {
    transport.onMessage = options.onMessage
    return { status: transport.status, send: transport.send, retry: vi.fn(), ensureCredentialWindow: transport.ensure }
  },
}))

import { useChat } from "@/hooks/use-chat"

const metadata = { artifact_refs: [{ page_id: "word-1", word_write_version: "2" }], word_write_submission_id: "wsub_0123456789abcdef" }
const event = (type: string, content: string, meta: Record<string, unknown>) =>
  transport.onMessage?.({ type: "chat_event", channel: "session:chat-1", payload: { type, content, metadata: meta } })
const sends = () => transport.send.mock.calls.map(([frame]) => frame).filter(frame => frame.type === "send_message").map(frame => JSON.parse(frame.payload))

function start() {
  const refused = vi.fn()
  const hook = renderHook(() => useChat({ wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "chat-1", currentUserId: "user-1", onSendRefused: refused, validateSheetConsent: () => true }))
  act(() => { hook.result.current.sendMessage("Add a closing paragraph", metadata) })
  return { ...hook, refused }
}

beforeEach(() => {
  transport.status = "connected"
  transport.send.mockReset()
  transport.ensure.mockReset().mockReturnValue(true)
})

it("sends the Word consent and its submission id as the person chose them", () => {
  start()
  expect(sends()[0].metadata).toEqual(metadata)
})

it("gives a stale Word send back to the composer without an error turn", () => {
  const { result, refused } = start()
  act(() => { event("error", "The Word document changed after you allowed the agent to change it. Allow it again.", { reason: "word_consent_stale" }) })
  expect(refused).toHaveBeenCalledExactlyOnceWith("word_consent_stale")
  expect(result.current.turns).toEqual([])
  expect(result.current.isStreaming).toBe(false)
})

it("keeps the submission id when the saved message is sent again", () => {
  const { result } = start()
  act(() => { event("agent_busy", "Saved, the agent is busy.", { chat_id: "chat-1", message_id: "m1", status: "not_run" }) })
  transport.send.mockClear()
  act(() => { expect(result.current.resendNotRun("m1")).toBe(true) })
  expect(sends()).toEqual([{ session_id: "chat-1", content: "Add a closing paragraph", metadata: { resend_of: "m1", ...metadata } }])
})
