import { act, render, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { beforeEach, expect, it, vi } from "vitest"

// "Ask in chat" is an ordinary link: the chat loads as a new page, in this tab or another. The person is known
// before the workspace, and the real provider then mounts the chat a second time.

const state = vi.hoisted(() => ({ workspaceId: null as string | null, userId: "me", warning: vi.fn() }))
let params = new URLSearchParams()
vi.mock("next/navigation", () => ({ useSearchParams: () => params }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: state.workspaceId, loading: !state.workspaceId, role: "MEMBER" }) }))
vi.mock("sonner", () => ({ toast: { warning: state.warning, error: vi.fn(), success: vi.fn(), info: vi.fn(), message: vi.fn() } }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: state.userId } }, status: "authenticated" }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))
vi.mock("@/lib/telemetry", () => ({ emitChatEvent: vi.fn() }))
vi.mock("@/components/features/chat/v5/list/v5-conversation-list", () => ({ V5ConversationList: () => <div /> }))
vi.mock("@/components/features/chat/chat-panel", () => ({
  ChatPanel: ({ sessionId, initialInput, autoSendInitial, pageContextSlug }: { sessionId: string; initialInput?: string; autoSendInitial?: boolean; pageContextSlug?: string }) =>
    <div data-testid="panel" data-session={sessionId} data-initial={initialInput ?? ""} data-auto={String(!!autoSendInitial)} data-page={pageContextSlug ?? ""} />,
}))
const riley = { id: "a-riley", name: "Riley", slug: "riley", status: "IDLE", crew_id: "c1" }
vi.mock("@/lib/api-fetch", () => ({ apiFetch: async (url: string) => Response.json(/\/api\/v1\/agents\?/.test(url) ? [riley] : url.includes("/conversations") ? { conversations: [], next_offset: null } : []) }))

import { ChatClient } from "../chat-client"
import { UnifiedChatProvider } from "@/components/features/conversations/unified-chat"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"
import { keepAskDraft } from "@/components/features/chat/ask-draft"

const QUESTION = "What is this?"
const page = () => <QueryClientProvider client={client}><UnifiedChatProvider><ChatClient /></UnifiedChatProvider></QueryClientProvider>
let client: QueryClient
const settle = () => act(async () => { await new Promise(resolve => setTimeout(resolve, 60)) })
const NEW_TAB = () => sessionStorage.clear()

/** The page loads: the person first, the workspace after it. */
async function arrive() {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  state.workspaceId = null
  window.history.replaceState(null, "", "/chat/riley?new=1&workspace_id=ws&page=brief&version=3&ask=k-1")
  params = new URLSearchParams(window.location.search)
  const view = render(page())
  await settle()
  state.workspaceId = "ws"
  view.rerender(page())
  await screen.findByTestId("panel")
  await settle()
  return view
}

beforeEach(() => {
  const storage = new Map<string, string>()
  vi.mocked(localStorage.getItem).mockImplementation(key => storage.get(key) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((key, value) => { storage.set(key, value) })
  vi.mocked(localStorage.removeItem).mockImplementation(key => { storage.delete(key) })
  sessionStorage.clear()
  state.warning.mockReset()
  state.userId = "me"
  useComposerStore.setState({ drafts: {}, pageContexts: {} })
})

it.each([["the same tab", () => {}], ["a new tab", NEW_TAB]])("brings the question to %s although the chat mounts twice, and sends nothing", async (_name, tab) => {
  keepAskDraft("k-1", QUESTION, "me")
  tab()
  await arrive()
  const panel = screen.getByTestId("panel")
  expect(state.warning).not.toHaveBeenCalled()
  expect(panel.dataset).toMatchObject({ initial: QUESTION, page: "brief", auto: "false" })
  expect(useComposerStore.getState().drafts[composerDraftKey("me", panel.dataset.session!)]).toBe(QUESTION)
  expect(window.location.href).not.toContain("What")
})

it("gives the question once: the same address opened again says it is gone", async () => {
  keepAskDraft("k-1", QUESTION, "me")
  const first = await arrive()
  first.unmount()
  await arrive()
  expect(screen.getByTestId("panel").dataset.initial).toBe("")
  expect(state.warning).toHaveBeenCalledTimes(1)
  expect(state.warning).toHaveBeenCalledWith(expect.stringContaining("did not come across"))
})

it("never shows a question to another person, in a new tab either", async () => {
  keepAskDraft("k-1", QUESTION, "someone-else")
  NEW_TAB()
  await arrive()
  expect(screen.getByTestId("panel").dataset.initial).toBe("")
  expect(state.warning).toHaveBeenCalledTimes(1)
})
