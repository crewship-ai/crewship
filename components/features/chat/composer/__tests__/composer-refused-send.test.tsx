import { useState } from "react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"

// The real message box and the real useChat: a refused message comes back
// exactly once, whichever box is on screen when the refusal comes.
const transport = vi.hoisted(() => ({ send: vi.fn((_frame: unknown) => true), onMessage: undefined as undefined | ((message: unknown) => void) }))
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
vi.mock("@/lib/toast", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { useChat } from "@/hooks/use-chat"
import { CHAT_V5_SEND_OPT_INS } from "@/lib/chat-v5-api"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"
import { ChatComposer } from "../chat-composer"

const TEXT = "Pay invoice 42"
const draftKey = composerDraftKey("user-a", "sess-1")
const attachmentKey = "user-a::ws-test::sess-1"
const file = { id: "f1", name: "notes.txt", type: "text/plain", size: 5, status: "ready", path: "attachments/sess-1/f1/notes.txt" }

function Chat({ canSend, metadata }: { canSend: boolean; metadata?: Record<string, unknown> }) {
  const [refusal, setRefusal] = useState<{ id: number; code: string; message?: string; returned?: boolean } | null>(null)
  const chat = useChat({
    wsUrl: "ws://test/ws", getToken: async () => "t", sessionId: "sess-1", currentUserId: "user-a", canSend, sendOptIns: CHAT_V5_SEND_OPT_INS,
    onSendRefused: (code, message, returned) => setRefusal((last) => ({ id: (last?.id ?? 0) + 1, code, message, returned })),
  })
  return <>
    <button onClick={() => { chat.sendMessage("A suggestion") }}>Suggestion</button>
    {canSend && <ChatComposer agentId="agent-1" sessionId="sess-1" agentName="Riley" variant="desktop" isStreaming={chat.isStreaming} queueWhileStreaming
      connectionStatus="connected" stopGeneration={vi.fn()} ensureSession={async () => true} sendRefusal={refusal}
      sendMessage={(text) => chat.sendMessage(text, metadata)} />}
  </>
}

const box = () => screen.getByPlaceholderText("Message Riley...")
const write = (value: string) => fireEvent.change(box(), { target: { value } })
const sent = () => transport.send.mock.calls.map(([frame]) => frame as { type: string; payload: string }).filter((frame) => frame.type === "send_message").map((frame) => JSON.parse(frame.payload) as { content: string; client_message_id?: string })
const refuse = () => act(() => transport.onMessage?.({ type: "error", channel: "session:sess-1", payload: { message: "not allowed", client_message_id: sent()[0].client_message_id } }))
const draft = () => useComposerStore.getState().drafts[draftKey]
async function send() {
  write(TEXT)
  fireEvent.submit(box().closest("form")!)
  await waitFor(() => expect(sent()).toHaveLength(1))
  await waitFor(() => expect(box()).toHaveValue(""))
}

beforeEach(() => {
  vi.mocked(transport.send as (frame: unknown) => boolean).mockReset().mockReturnValue(true)
  useComposerStore.setState({ attachments: {}, drafts: {}, pageContexts: {} })
})

describe("a refused message and the box that sent it", () => {
  const away = (view: ReturnType<typeof render>, metadata?: Record<string, unknown>) => view.rerender(<Chat canSend={false} metadata={metadata} />)
  const back = (view: ReturnType<typeof render>, metadata?: Record<string, unknown>) => view.rerender(<Chat canSend metadata={metadata} />)

  // A Sheet message carries no id, so its refusal names none.
  it.each([["tracked", undefined], ["about a Sheet", { artifact_refs: [] }]] as const)("comes back once, in every order (%s)", async (_what, metadata) => {
    for (const order of ["the same box", "refused while it is gone", "refused in the box that came after"]) {
      transport.send.mockClear()
      useComposerStore.setState({ drafts: {} })
      const view = render(<Chat canSend metadata={metadata} />)
      await send()
      if (order !== "the same box") away(view, metadata)
      if (order === "refused in the box that came after") back(view, metadata)
      refuse()
      if (order === "refused while it is gone") { expect(draft(), order).toBe(TEXT); back(view, metadata) }
      await waitFor(() => expect(box(), order).toHaveValue(TEXT))
      expect(draft(), order).toBe(TEXT)
      // Said twice, it changes nothing, also once the person emptied the box.
      refuse()
      expect(box(), order).toHaveValue(TEXT)
      write("")
      refuse()
      expect(box(), order).toHaveValue("")
      expect(sent(), order).toHaveLength(1)
      view.unmount()
    }
  })

  describe("when the box leaves the screen before it can put the words back", () => {
    const disk = new Map<string, string>()
    const waiting = () => [...disk.entries()].filter(([key, value]) => key.includes("unconfirmed") && !value.includes('"returned":true'))
    beforeEach(() => {
      disk.clear()
      vi.mocked(localStorage.getItem).mockImplementation((k) => disk.get(k) ?? null)
      vi.mocked(localStorage.setItem).mockImplementation((k, v) => { disk.set(k, String(v)) })
      vi.mocked(localStorage.removeItem).mockImplementation((k) => { disk.delete(k) })
      Object.defineProperty(localStorage, "length", { configurable: true, get: () => disk.size })
      Object.defineProperty(localStorage, "key", { configurable: true, value: (i: number) => [...disk.keys()][i] ?? null })
    })
    afterEach(() => {
      vi.mocked(localStorage.getItem).mockReset()
      vi.mocked(localStorage.setItem).mockReset()
      vi.mocked(localStorage.removeItem).mockReset()
      Reflect.deleteProperty(localStorage, "length"); Reflect.deleteProperty(localStorage, "key")
    })
    const refusal = () => transport.onMessage?.({ type: "error", channel: "session:sess-1", payload: { message: "not allowed", client_message_id: sent()[0].client_message_id } })
    const settled = () => act(async () => { await new Promise((r) => setTimeout(r, 1100)) })

    it.each([["tracked", undefined], ["about a Sheet", { artifact_refs: [] }]] as const)("they are there once after coming back, the page or only the box gone (%s)", async (_what, metadata) => {
      for (const gone of ["page", "box"]) {
        transport.send.mockClear(); disk.clear()
        useComposerStore.setState({ drafts: {} })
        let view = render(<Chat canSend metadata={metadata} />)
        await send()
        act(() => { refusal(); if (gone === "page") view.unmount(); else away(view, metadata) })
        if (gone === "page") view = render(<Chat canSend metadata={metadata} />)
        else back(view, metadata)
        await settled()
        expect(box(), gone).toHaveValue(TEXT)
        expect(draft(), gone).toBe(TEXT)
        expect(sent(), gone).toHaveLength(1)
        expect(waiting(), gone).toEqual([])
        view.unmount()
      }
    })

    it("a box that did put them back leaves nothing behind when it closes later", async () => {
      const view = render(<Chat canSend />)
      await send()
      act(() => { refusal() })
      await waitFor(() => expect(box()).toHaveValue(TEXT))
      write("")
      view.unmount()
      render(<Chat canSend />)
      await settled()
      expect(box()).toHaveValue("")
      expect(waiting()).toEqual([])
    })
  })

  it.each([false, true])("goes below something written since (in a new box: %s)", async (renewed) => {
    const view = render(<Chat canSend />)
    await send()
    if (renewed) { away(view); back(view) }
    write("Something new")
    refuse()
    await waitFor(() => expect(box()).toHaveValue(`Something new\n\n${TEXT}`))
    expect(draft()).toBe(`Something new\n\n${TEXT}`)
  })

  it.each([false, true])("keeps its file (in a new box: %s)", async (renewed) => {
    const view = render(<Chat canSend />)
    act(() => { useComposerStore.setState({ attachments: { [attachmentKey]: [file as never] } }) })
    await send()
    if (renewed) { away(view); back(view) }
    refuse()
    if (renewed) await waitFor(() => expect((box() as HTMLTextAreaElement).value).toContain(file.path))
    else {
      await waitFor(() => expect(box()).toHaveValue(TEXT))
      expect(useComposerStore.getState().attachments[attachmentKey]).toEqual([file])
    }
    // Sent again, it says the same as the first time: the file goes along.
    transport.send.mockClear()
    fireEvent.submit(box().closest("form")!)
    await waitFor(() => expect(sent()).toHaveLength(1))
    expect(sent()[0].content).toContain(TEXT)
    expect(sent()[0].content.split(file.path)).toHaveLength(2)
  })

  it("a refused suggestion does not bring back what was typed before it", async () => {
    render(<Chat canSend />)
    await send()
    act(() => transport.onMessage?.({ type: "chat_event", channel: "session:sess-1", payload: { type: "user_message", content: TEXT, metadata: { author_user_id: "user-a", message_id: "m-1" } } }))
    act(() => transport.onMessage?.({ type: "chat_event", channel: "session:sess-1", payload: { type: "done", content: "" } }))
    transport.send.mockClear()
    fireEvent.click(screen.getByText("Suggestion"))
    refuse()
    await waitFor(() => expect(box()).toHaveValue("A suggestion"))
  })
})
