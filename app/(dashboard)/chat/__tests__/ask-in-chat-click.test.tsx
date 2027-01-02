import { act, cleanup, createEvent, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { beforeEach, describe, expect, it, vi } from "vitest"

// From the click in the artifact's Agent panel to the message box of the real chat, and to one send.

const state = vi.hoisted(() => ({ workspaceId: null as string | null, warning: vi.fn(), send: vi.fn(), push: vi.fn(), rows: new Set<string>() }))
let params = new URLSearchParams()
vi.mock("next/navigation", () => ({ useSearchParams: () => params, usePathname: () => window.location.pathname, useRouter: () => ({ push: state.push, replace: vi.fn(), back: vi.fn(), prefetch: vi.fn() }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: state.workspaceId, loading: !state.workspaceId, role: "OWNER", workspaces: [] }), useCurrentWorkspaceId: () => state.workspaceId }))
vi.mock("sonner", () => ({ toast: { warning: state.warning, error: vi.fn(), success: vi.fn(), info: vi.fn(), message: vi.fn(), dismiss: vi.fn() } }))
vi.mock("@/hooks/use-auth", () => { const session = { data: { user: { id: "me" } }, status: "authenticated" }; return { useSessionSafe: () => session, useSession: () => session } })
vi.mock("@/hooks/use-realtime", async original => ({ ...await original<typeof import("@/hooks/use-realtime")>(), useRealtimeEventSafe: () => {} }))
vi.mock("@/lib/telemetry", () => ({ emitChatEvent: vi.fn() }))
vi.mock("@/hooks/use-chat", () => ({ useChat: () => ({
  turns: [], heldSends: [], sendMessage: state.send, stopGeneration: vi.fn(), regenerateLastTurn: vi.fn(), editAndResend: vi.fn(), loadHistory: vi.fn(), markHistoryUnavailable: vi.fn(),
  markHistoryDenied: vi.fn(), resubscribeSession: vi.fn(), isStreaming: false, queue: { enqueue: vi.fn(), state: { items: [] } }, connectionStatus: "connected",
}) }))
vi.mock("@/components/features/chat/v5/list/v5-conversation-list", () => ({ V5ConversationList: () => <div /> }))
vi.mock("@/components/features/chat/right-panel", () => ({ RightPanel: () => null }))
vi.mock("@/components/features/chat/right-rail", () => ({ RightRail: () => null }))
vi.mock("@/components/features/chat/right-drawer", () => ({ RightDrawer: () => null }))
vi.mock("@/components/features/chat/artifact/artifact-pane", () => ({ ArtifactPane: () => null }))

import { ChatClient } from "../chat-client"
import { UnifiedChatProvider } from "@/components/features/conversations/unified-chat"
import { chatAskHref } from "@/components/features/artifacts-library/artifact-detail"
import { AgentDrawer } from "@/components/features/artifacts-library/frame/agent-drawer"
import { keepAskDraft, readAskDraft } from "@/components/features/chat/ask-draft"
import { useNavigationGuard } from "@/hooks/use-navigation-guard"
import { useComposerStore } from "@/stores/composer-store"

const QUESTION = "co je to?  Druhý řádek & 100 %"
const agents = [{ id: "a-riley", name: "Riley", slug: "riley", status: "IDLE", crew_id: "c1" }, { id: "a-taylor", name: "Taylor", slug: "taylor", status: "IDLE", crew_id: "c1" }]
const settle = () => act(async () => { await new Promise(resolve => setTimeout(resolve, 80)) })

/** A document with unsaved work: it stops the link, saves and then leaves by itself. */
function UnsavedDocument({ on }: { on: boolean }) {
  useNavigationGuard(ask, on)
  return null
}
let leave = () => {}
const ask = (retry: () => void) => { leave = retry; return false }

function panel(unsaved = false) {
  return render(<><UnsavedDocument on={unsaved} />
    <AgentDrawer open canEdit kindNoun="document" registered={{ propose: false, edit: false }} modeTarget={() => () => {}} support={{ ask: {
      chatHref: (agentSlug, draftKey) => chatAskHref("ws", "brief", { version: 3, agentSlug, draftKey }),
      keepDraft: (key, text) => keepAskDraft(key, text, "me"),
      advice: async () => ({ agents: agents.map(({ slug, name }) => ({ slug, name })).reverse(), refusal: null }),
    } }} /></>)
}
async function typed(text = QUESTION) {
  const link = await screen.findByRole("link", { name: "Ask in chat" })
  fireEvent.change(screen.getByRole("textbox", { name: "What should the agent do?" }), { target: { value: text } })
  return link as HTMLAnchorElement
}
/** The chat's own page load: the person is known before the workspace. */
async function load(href: string) {
  state.workspaceId = null
  window.history.replaceState(null, "", href)
  params = new URLSearchParams(window.location.search)
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const page = () => <QueryClientProvider client={client}><UnifiedChatProvider><ChatClient /></UnifiedChatProvider></QueryClientProvider>
  const view = render(page())
  await settle()
  state.workspaceId = "ws"
  view.rerender(page())
  const box = await waitFor(() => { const found = document.querySelector<HTMLTextAreaElement>("textarea[data-chat-composer-input]"); expect(found).not.toBeNull(); return found! })
  await settle()
  return box
}

beforeEach(() => {
  const storage = new Map<string, string>()
  vi.mocked(localStorage.getItem).mockImplementation(key => storage.get(key) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((key, value) => { storage.set(key, value) })
  vi.mocked(localStorage.removeItem).mockImplementation(key => { storage.delete(key) })
  sessionStorage.clear()
  for (const mock of [state.warning, state.send, state.push]) mock.mockReset()
  state.send.mockReturnValue(true)
  state.rows.clear()
  window.history.replaceState(null, "", "/artifacts/brief")
  useComposerStore.setState({ drafts: {}, pageContexts: {} })
  Element.prototype.scrollIntoView = vi.fn()
  global.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input)
    if (url.includes("/execution-profile")) return Response.json({ mode: "trusted" }, { status: state.rows.size ? 200 : 404 })
    if (/\/api\/v1\/agents\?/.test(url)) return Response.json(agents)
    if (/\/api\/v1\/pages\/brief\?/.test(url)) return Response.json({ slug: "brief", name: "Brief" })
    if (url.includes("/chats") && init?.method === "POST") { const { session_id } = JSON.parse(String(init.body)); state.rows.add(session_id); return Response.json({ id: session_id }, { status: 201 }) }
    if (url.includes("/conversations")) return Response.json({ conversations: [], next_offset: null })
    if (url.includes("/messages")) return Response.json({ error: "Chat not found" }, { status: 404 })
    return Response.json([])
  }) as typeof fetch
})

describe.each([
  ["a plain click", "click", {}, false],
  ["Cmd+click into a new tab", "click", { metaKey: true }, true],
  ["the middle button", "auxclick", { button: 1 }, true],
  ["Open in new tab from the menu", "contextmenu", { button: 2 }, true],
] as const)("%s", (_name, type, init, newTab) => {
  it("brings the exact question, agent, artifact and version to the message box, and sends once when asked to", async () => {
    const shown = panel()
    const link = await typed()
    expect(screen.getByText("Review your question in a new chat, then send it to Taylor.")).toBeTruthy()
    const event = new MouseEvent(type, { bubbles: true, cancelable: true, ...init })
    // jsdom cannot open the address: the test loads it below.
    document.addEventListener(type, e => e.preventDefault(), { once: true })
    fireEvent(link, event)
    expect(decodeURIComponent(link.href)).not.toContain("co je")
    shown.unmount()
    if (newTab) sessionStorage.clear()

    const box = await load(link.href)
    expect(box).toHaveValue(QUESTION)
    expect(state.warning).not.toHaveBeenCalled()
    expect(window.location.pathname).toBe("/chat/taylor")
    expect(state.send).not.toHaveBeenCalled()

    const submit = screen.getByRole("button", { name: /submit/i })
    await waitFor(() => expect(submit).not.toBeDisabled())
    fireEvent.click(submit)
    await waitFor(() => expect(state.send).toHaveBeenCalled())
    await settle()
    expect(state.send).toHaveBeenCalledTimes(1)
    expect(state.send.mock.calls[0][0]).toBe(QUESTION)
    expect(state.send.mock.calls[0][1]).toMatchObject({ page_context: { slug: "brief", mode: "ask", version: 3 } })
  })
})

it("keeps the question when a document with unsaved work stops the click and leaves by itself", async () => {
  const shown = panel(true)
  const link = await typed()
  fireEvent.click(link)
  leave()
  expect(state.push).toHaveBeenCalledTimes(1)
  shown.unmount()
  expect(await load(state.push.mock.calls[0][0])).toHaveValue(QUESTION)
  expect(state.warning).not.toHaveBeenCalled()
})

it("does not leave when this browser cannot keep the question, and the question stays in the panel", async () => {
  panel()
  const link = await typed()
  vi.mocked(localStorage.setItem).mockImplementation(() => { throw new DOMException("full", "QuotaExceededError") })
  const click = createEvent.click(link)
  fireEvent(link, click)
  expect(click.defaultPrevented).toBe(true)
  expect(screen.getByRole("alert")).toHaveTextContent("could not keep your question")
  expect(screen.getByRole("textbox", { name: "What should the agent do?" })).toHaveValue(QUESTION)
})

it("sends a question typed by hand into the chat that lost it, with the artifact", async () => {
  const box = await load("/chat/taylor?new=1&workspace_id=ws&page=brief&version=3&ask=gone")
  expect(state.warning).toHaveBeenCalledTimes(1)
  fireEvent.change(box, { target: { value: "Typed again" } })
  const submit = screen.getByRole("button", { name: /submit/i })
  await waitFor(() => expect(submit).not.toBeDisabled())
  fireEvent.click(submit)
  await waitFor(() => expect(state.send).toHaveBeenCalledTimes(1))
  expect(state.send.mock.calls[0]).toMatchObject(["Typed again", { page_context: { slug: "brief", version: 3 } }])
})

it("keeps both questions when the second link opens before the first tab loads", async () => {
  const shown = panel()
  const open = async (text: string) => {
    const link = await typed(text)
    fireEvent.contextMenu(link)
    return new URL(link.href).searchParams.get("ask")!
  }
  const first = await open(QUESTION)
  const second = await open("Another question")
  shown.unmount()
  expect(readAskDraft(first, "me")).toEqual({ text: QUESTION.trim() })
  expect(readAskDraft(second, "me")).toEqual({ text: "Another question" })
  expect(state.send).not.toHaveBeenCalled()
})

it("opens the same question twice without either tab consuming the other link", async () => {
  const shown = panel()
  const link = await typed()
  const open = () => {
    fireEvent.contextMenu(link)
    return link.href
  }
  const first = open(), second = open()
  expect(first).not.toBe(second)
  shown.unmount()
  for (const href of [second, first]) {
    expect(decodeURIComponent(href)).not.toContain("co je")
    sessionStorage.clear()
    expect(await load(href)).toHaveValue(QUESTION)
    expect(state.warning).not.toHaveBeenCalled()
    expect(state.send).not.toHaveBeenCalled()
    cleanup()
  }
})

it("cleans up a dismissed context menu while the panel stays open", async () => {
  panel()
  const link = await typed()
  vi.useFakeTimers()
  try {
    fireEvent.contextMenu(link)
    const name = "crewship.askDrafts." + new URL(link.href).searchParams.get("ask")
    expect(localStorage.getItem(name)).not.toBeNull()
    act(() => vi.advanceTimersByTime(600_000))
    expect(localStorage.getItem(name)).toBeNull()
    expect(state.send).not.toHaveBeenCalled()
  } finally { vi.useRealTimers() }
})
