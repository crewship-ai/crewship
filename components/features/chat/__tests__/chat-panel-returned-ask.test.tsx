import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { beforeEach, expect, it, vi } from "vitest"

// The real panel, message box and useChat: a question about an artifact that
// was stopped before it was confirmed stays a question about it.
const net = vi.hoisted(() => ({ send: vi.fn(), up: true, fetch: vi.fn(), message: undefined as undefined | ((message: unknown) => void), repeats: undefined as undefined | ((supported: boolean) => void) }))
vi.mock("@/hooks/use-websocket", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/hooks/use-websocket")>(),
  useWebSocket: ({ enabled, onMessage, onRepeatSupport }: { enabled?: boolean; onMessage?: (message: unknown) => void; onRepeatSupport?: (supported: boolean) => void }) => {
    net.message = onMessage
    net.repeats = onRepeatSupport
    return { status: enabled === false ? "disconnected" : "connected", send: net.send, retry: vi.fn(), ensureCredentialWindow: () => true }
  },
}))
vi.mock("@/hooks/use-auth", () => ({ useSession: () => ({ data: { user: { id: "h1" } } }), useSessionSafe: () => ({ data: { user: { id: "h1" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "w1", workspaces: [{ id: "w1", currentUserAccessMode: "trusted" }], role: "OWNER", capabilities: [], loading: false, error: null }) }))
vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...await importOriginal<typeof import("@/lib/api-fetch")>(), apiFetch: net.fetch }))
vi.mock("../composer/slash-palette", () => ({ SlashPalette: () => null }))
vi.mock("../v5/v5-chat-panel-region", () => ({ V5ChatPanelRegion: () => null }))

import { ChatPanel } from "../chat-panel"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"

const agent = { id: "agent", slug: "riley", name: "Riley", current_user_can_chat: true }
/** What chat-client does with the artifact a draft is about. */
function Page({ chat }: { chat: string }) {
  const asked = useComposerStore((s) => s.pageContexts[composerDraftKey("h1", chat)])
  return <ChatPanel design="v5" agentId="agent" sessionId={chat} agentName="Riley" agentSlug="riley" agentMeta={agent as never}
    pageContextSlug={asked?.slug} pageContextVersion={asked?.version} onPageContextSettled={(id) => useComposerStore.getState().clearPageContext(composerDraftKey("h1", id))} />
}
const sent = () => net.send.mock.calls.map(([frame]) => frame).filter((frame) => frame?.type === "send_message").map((frame) => JSON.parse(frame.payload) as { content: string; metadata?: { page_context?: unknown } })
const box = () => screen.getByPlaceholderText(/^Reply/)
const ASK = { slug: "plan", mode: "ask", version: 3 }

beforeEach(() => {
  net.up = true
  net.send.mockReset().mockImplementation((frame) => net.up || frame?.type === "send_message")
  net.fetch.mockReset().mockImplementation(async (url: string) => {
    const body = url.includes("execution-profile") ? { mode: "trusted", audience: "private" } : url.includes("/pages/plan") ? { slug: "plan", name: "Plan" } : url.includes("/messages") ? { messages: [] } : {}
    return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } })
  })
  useComposerStore.setState({ drafts: {}, attachments: {}, pageContexts: { [composerDraftKey("h1", "chat1")]: { slug: "plan", version: 3 } } })
})

it("ask, Stop, leave, return, send: it is still only a question", async () => {
  const view = render(<Page chat="chat1" />)
  await screen.findByText(/Plan/)
  const send = async (n: number) => {
    await waitFor(() => expect(screen.getByRole("button", { name: "Submit" })).toBeEnabled())
    fireEvent.submit(box().closest("form")!)
    await waitFor(() => expect(sent()).toHaveLength(n))
  }
  fireEvent.change(box(), { target: { value: "What is this?" } })
  await send(1)
  expect(sent()[0].metadata?.page_context).toEqual(ASK)

  net.up = false
  fireEvent.click(await screen.findByRole("button", { name: /^stop/i }))
  await waitFor(() => expect(box()).toHaveValue("What is this?"))
  net.up = true

  act(() => view.rerender(<Page chat="chat2" />))
  await waitFor(() => expect(box()).toHaveValue(""))
  act(() => view.rerender(<Page chat="chat1" />))
  await waitFor(() => expect(box()).toHaveValue("What is this?"))
  await screen.findByText(/Plan/)
  await send(2)
  expect(sent()[1].content).toBe("What is this?")
  expect(sent()[1].metadata?.page_context).toEqual(ASK)
})

it("the refusal of another message leaves a question that is on its way alone", async () => {
  // An older one, queued before the page was opened again, still has no answer.
  const payload = JSON.stringify({ chat_id: "chat1", content: "Older", client_message_id: "older" })
  const older = { userId: "h1", sessionId: "chat1", clientMessageId: "older", content: "Older", frame: { type: "send_message", payload }, queued: true, at: Date.now(), dedupeAtSend: true }
  const key = "crewship:unconfirmed-send:v1:" + JSON.stringify(["h1", "chat1", "older"])
  const kept = new Map([[key, JSON.stringify(older)]])
  vi.mocked(localStorage.getItem).mockImplementation((k) => kept.get(k) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((k, v) => { kept.set(k, String(v)) })
  vi.mocked(localStorage.removeItem).mockImplementation((k) => { kept.delete(k) })
  Object.defineProperty(localStorage, "length", { configurable: true, get: () => kept.size })
  Object.defineProperty(localStorage, "key", { configurable: true, value: (i: number) => [...kept.keys()][i] ?? null })
  const asked = () => useComposerStore.getState().pageContexts[composerDraftKey("h1", "chat1")]

  const view = render(<Page chat="chat1" />)
  await screen.findByText(/Plan/)
  act(() => net.repeats?.(true))
  await waitFor(() => expect(sent().map((m) => m.content)).toEqual(["Older"]))
  await waitFor(() => expect(screen.getByRole("button", { name: "Submit" })).toBeDefined())
  fireEvent.change(box(), { target: { value: "What is this?" } })
  await waitFor(() => expect(screen.getByRole("button", { name: "Submit" })).toBeEnabled())
  fireEvent.submit(box().closest("form")!)
  await waitFor(() => expect(box()).toHaveValue(""))

  act(() => net.message?.({ type: "error", channel: "session:chat1", payload: { message: "no", client_message_id: "older" } }))
  await waitFor(() => expect(box()).toHaveValue("Older"))
  await waitFor(() => expect(sent().map((m) => m.content)).toEqual(["Older", "What is this?"]))
  expect(sent()[1].metadata?.page_context).toEqual(ASK)

  // The question went out with its artifact, so that one waits for no other message.
  expect(asked()).toBeDefined()
  act(() => view.rerender(<Page chat="chat2" />))
  expect(asked()).toBeUndefined()
})
