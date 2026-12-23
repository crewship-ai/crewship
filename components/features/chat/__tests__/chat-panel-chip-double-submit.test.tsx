import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, waitFor, fireEvent, act } from "@testing-library/react"

// =============================================================================
// #2121 — two chip clicks during one session-create window both send.
//
// `handleSuggestionClick` (chat-panel.tsx) reads `isStreaming` — a prop from
// `useChat` that cannot change until a send produces a render — BEFORE
// `await ensureSessionForSend()`. On a draft session that await is a real
// POST, so two clicks land inside the same open window and both pass the
// guard, both await, and both send. These chips do not go through
// `useMessageSubmit`, so the `submittingRef` latch from #2075 (pinned for the
// composer by chat-panel-session-create.test.tsx) does not cover them.
//
// The fix (issue's decision, option 3): a `creatingSession` state flips true
// synchronously — before the await — and disables the chip rail until the
// create settles, extending the existing `isStreaming` disable backwards.
// Mirrors the harness in chat-panel-session-create.test.tsx (same mocks, same
// `holdCreate` device to keep the create POST open for as long as a test
// needs).
// =============================================================================

const resubscribeSession = vi.fn()
const sendMessage = vi.fn()
let ownMessageSaved: ((content: string, metadata?: Record<string, unknown>) => void) | undefined
const chatStub = {
  turns: [] as unknown[],
  sendMessage,
  stopGeneration: vi.fn(),
  regenerateLastTurn: vi.fn(),
  editAndResend: vi.fn(),
  loadHistory: vi.fn(),
  markHistoryUnavailable: vi.fn(), markHistoryDenied: vi.fn(),
  resubscribeSession,
  isStreaming: false,
  connectionStatus: "connected",
}

vi.mock("@/hooks/use-chat", () => ({
  useChat: (options: { onOwnMessageSaved?: (content: string, metadata?: Record<string, unknown>) => void }) => {
    ownMessageSaved = options.onOwnMessageSaved
    return chatStub
  },
}))
vi.mock("@/hooks/use-auth", () => ({
  useSessionSafe: () => ({ data: { user: { id: "user-1" } } }), useSession: () => ({ data: { user: { id: "user-1" } } }),
}))
vi.mock("@/hooks/use-workspace", () => ({
  useWorkspace: () => ({ workspaceId: "ws-test", loading: false }),
}))

// Same stand-in set as chat-panel-session-create.test.tsx — none of these
// surfaces is what this file is about.
vi.mock("../right-panel", () => ({ RightPanel: () => null }))
vi.mock("../right-rail", () => ({ RightRail: () => null }))
vi.mock("../right-drawer", () => ({ RightDrawer: () => null }))
vi.mock("../artifact/artifact-pane", () => ({ ArtifactPane: () => null }))
vi.mock("../composer/slash-palette", () => ({ SlashPalette: () => null }))
vi.mock("../search/conversation-search", () => ({ ConversationSearch: () => null }))
vi.mock("../export/export-dialog", () => ({ ExportDialog: () => null }))
vi.mock("../composer/mention-autocomplete", () => ({ MentionAutocomplete: () => null }))

const { toastError } = vi.hoisted(() => ({ toastError: vi.fn() }))
vi.mock("sonner", () => ({
  toast: { error: toastError, success: vi.fn(), info: vi.fn(), warning: vi.fn(), message: vi.fn() },
}))

import { AskSubmissionError } from "@/lib/ask-submission-error"
import { ChatPanel } from "../chat-panel"
import { checkChatMessageSize } from "../hooks/use-message-submit"
import { WS_MAX_OUTBOUND_FRAME_BYTES } from "@/hooks/use-websocket"

const panelProps = {
  agentId: "agent-1",
  sessionId: "draft-1",
  agentName: "Riley",
  agentSlug: "riley",
  agentRole: "Data Analyst",
  askForms: null,
}

let creates: { url: string; body: Record<string, unknown> }[] = []
/** Set to keep the create POST in flight for as long as a test needs. */
let holdCreate: Promise<void> | null = null

function installFetch() {
  const rows = new Set<string>()
  creates = []
  global.fetch = vi.fn(async (url: string, init?: RequestInit) => {
    const u = String(url)
    const method = (init?.method ?? "GET").toUpperCase()

    if (u.includes("/execution-profile")) {
      const exists = rows.has(u.split("/chats/")[1].split("/")[0])
      return { ok: exists, status: exists ? 200 : 404, json: async () => exists ? { mode: "trusted" } : { error: "Chat not found" } } as unknown as Response
    }
    if (u.includes("/messages")) {
      return { ok: true, status: 200, json: async () => ({ messages: [] }) } as unknown as Response
    }
    if (u.includes("/participants")) {
      return { ok: true, status: 200, json: async () => ({ participants: [] }) } as unknown as Response
    }
    if (u.includes("/pages/fleet")) {
      return { ok: true, status: 200, json: async () => ({ slug: "fleet", name: "Fleet" }) } as unknown as Response
    }
    if (u.includes("/chats") && method === "POST") {
      const body = JSON.parse(String(init?.body ?? "{}"))
      creates.push({ url: u, body })
      if (holdCreate) await holdCreate
      rows.add(body.session_id)
      return { ok: true, status: 201, json: async () => ({ id: body.session_id }) } as unknown as Response
    }
    return { ok: true, status: 200, json: async () => [] } as unknown as Response
  }) as unknown as typeof fetch
}

async function firstChip() {
  return screen.findByTestId("ask-chip-question-0")
}

describe("ChatPanel — chip double-click during session create (#2121)", () => {
  beforeEach(() => {
    vi.clearAllMocks()
    creates = []
    holdCreate = null
    ownMessageSaved = undefined
    installFetch()
  })

  it("keeps the Page reference until the server confirms the message was saved", async () => {
    render(<ChatPanel {...panelProps} pageContextSlug="fleet" />)
    expect(await screen.findByText(/Page: Fleet/)).toBeInTheDocument()
    fireEvent.click(await firstChip())
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage.mock.calls[0][1]).toEqual({ page_context: { slug: "fleet", mode: "ask" } })
    expect(screen.getByTestId("page-context-chip")).toBeInTheDocument()
    fireEvent.click(await firstChip()) // first send was refused; retry the same Page request
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(2))
    expect(sendMessage.mock.calls[1][1]).toEqual({ page_context: { slug: "fleet", mode: "ask" } })
    act(() => ownMessageSaved?.(`${sendMessage.mock.calls[1][0]}\n\n[Page context]`, { page_context: { slug: "fleet" } }))
    expect(screen.queryByTestId("page-context-chip")).not.toBeInTheDocument()
  })

  it("consumes Page context in the same event that confirms a pending Ask", async () => {
    let confirm!: (accepted: boolean) => void
    sendMessage.mockReturnValueOnce(new Promise<boolean>((resolve) => { confirm = resolve }))
    const forms = JSON.stringify([{ id: "receipt", label: "Receipt", template: "{{answer}}", fields: [{ name: "answer", label: "Answer", type: "text", pattern: "CZ[0-9]{8}" }] }])
    render(<ChatPanel {...panelProps} askForms={forms} pageContextSlug="fleet" />)
    expect(await screen.findByText(/Page: Fleet/)).toBeInTheDocument()
    fireEvent.click(await screen.findByTestId("ask-chip-form-receipt"))
    fireEvent.change(screen.getByLabelText("Answer"), { target: { value: "CZ25788001" } })
    fireEvent.click(screen.getByTestId("ask-submit"))
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(screen.getByTestId("page-context-chip")).toBeInTheDocument()
    const [content, metadata] = sendMessage.mock.calls[0]
    expect(metadata.ask_submission.submission_id).toEqual(expect.any(String))
    await act(async () => {
      // useChat resolves the promise before invoking onOwnMessageSaved in the
      // same receipt callback. Promise continuations have not run yet.
      confirm(true)
      ownMessageSaved?.(`${content}\n\n[Page context]`, { ...metadata, author_user_id: "user-1" })
    })
    expect(screen.queryByTestId("page-context-chip")).not.toBeInTheDocument()
    expect(screen.queryByTestId("ask-sheet")).not.toBeInTheDocument()
    fireEvent.click(await firstChip())
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(2))
    expect(sendMessage.mock.calls[1][1]?.page_context).toBeUndefined()
  })

  it("keeps Page context on a rejected Ask and clears its stale pending marker", async () => {
    let reject!: (error: Error) => void
    sendMessage.mockReturnValueOnce(new Promise<boolean>((_resolve, rejectPromise) => { reject = rejectPromise }))
    const forms = JSON.stringify([{ id: "receipt", label: "Receipt", template: "{{answer}}", fields: [{ name: "answer", label: "Answer", type: "text", pattern: "CZ[0-9]{8}" }] }])
    render(<ChatPanel {...panelProps} askForms={forms} pageContextSlug="fleet" />)
    expect(await screen.findByText(/Page: Fleet/)).toBeInTheDocument()
    fireEvent.click(await screen.findByTestId("ask-chip-form-receipt"))
    fireEvent.change(screen.getByLabelText("Answer"), { target: { value: "wrong" } })
    fireEvent.click(screen.getByTestId("ask-submit"))
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    const [content, metadata] = sendMessage.mock.calls[0]
    await act(async () => { reject(new AskSubmissionError("Answer is not in the expected format.", [{ field: "answer", code: "pattern", message: "Answer is not in the expected format." }])) })
    expect(screen.getByTestId("page-context-chip")).toBeInTheDocument()
    expect(screen.getByLabelText("Answer")).toHaveValue("wrong")
    // A later echo with the same text must not spend the rejected request's Page.
    act(() => ownMessageSaved?.(`${content}\n\n[Page context]`, { ...metadata, author_user_id: "user-1" }))
    expect(screen.getByTestId("page-context-chip")).toBeInTheDocument()
    expect(toastError).toHaveBeenCalledTimes(1)
    expect(toastError.mock.calls[0][0]).toBe("Answer is not in the expected format.")
  })

  it("does not send Page metadata after the context is removed", async () => {
    render(<ChatPanel {...panelProps} pageContextSlug="fleet" />)
    expect(await screen.findByText(/Page: Fleet/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Remove Page context" }))
    fireEvent.click(await firstChip())
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage.mock.calls[0]).toHaveLength(1)
  })

  it.each([
    ["the network fails", () => Promise.reject(new TypeError("Failed to fetch"))],
    ["the server fails", async () => ({ ok: false, status: 503, json: async () => ({}) }) as unknown as Response],
  ])("sends nothing while the Page preview is missing because %s, until Retry", async (_name, answer) => {
    const normal = global.fetch
    let down = true
    global.fetch = vi.fn((url: string, init?: RequestInit) => down && String(url).includes("/pages/fleet") ? answer() : normal(url, init)) as unknown as typeof fetch
    render(<ChatPanel {...panelProps} pageContextSlug="fleet" />)
    expect(await screen.findByRole("alert")).toHaveTextContent("The Page did not load.")
    fireEvent.click(await firstChip())
    await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringContaining("The Page did not load.")))
    expect(sendMessage).not.toHaveBeenCalled()
    down = false
    fireEvent.click(screen.getByRole("button", { name: "Retry loading the Page" }))
    expect(await screen.findByText(/Page: Fleet/)).toBeInTheDocument()
    fireEvent.click(await firstChip())
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage.mock.calls[0][1]).toEqual({ page_context: { slug: "fleet", mode: "ask" } })
  })

  it.each([403, 404])("a Page the person can't open any more (%s) offers no Retry and sends only after it is removed", async (status) => {
    const normal = global.fetch
    global.fetch = vi.fn((url: string, init?: RequestInit) => String(url).includes("/pages/fleet")
      ? Promise.resolve({ ok: false, status, json: async () => ({}) } as unknown as Response) : normal(url, init)) as unknown as typeof fetch
    render(<ChatPanel {...panelProps} pageContextSlug="fleet" />)
    expect(await screen.findByRole("alert")).toHaveTextContent("You can no longer open this Page.")
    expect(screen.queryByRole("button", { name: "Retry loading the Page" })).not.toBeInTheDocument()
    fireEvent.click(await firstChip())
    await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringContaining("You can no longer open this Page.")))
    expect(sendMessage).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: "Remove Page context" }))
    fireEvent.click(await firstChip())
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage.mock.calls[0]).toHaveLength(1)
  })

  it("sends one schema-4 proposal request with the next message, then none", async () => {
    sendMessage.mockReturnValue(true)
    render(<ChatPanel {...panelProps} proposalRequest={{ pageId: "page-docs", rev: 3, generation: 1, schema: 5 }} />)
    expect(await screen.findByTestId("proposal-request-chip")).toBeInTheDocument()
    fireEvent.click(await firstChip())
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    const intent = sendMessage.mock.calls[0][1]?.document_iteration_intent
    expect(intent).toEqual({ submission_id: expect.any(String), page_id: "page-docs", schema: 5, rev: 3, generation: 1 })
    expect(sendMessage.mock.calls[0][1]?.page_context).toBeUndefined()
    await waitFor(() => expect(screen.queryByTestId("proposal-request-chip")).toBeNull())
    fireEvent.click(await firstChip())
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(2))
    expect(sendMessage.mock.calls[1][1]?.document_iteration_intent).toBeUndefined()
    sendMessage.mockReset()
  })

  it("does not send a proposal request after it is removed", async () => {
    render(<ChatPanel {...panelProps} proposalRequest={{ pageId: "page-docs", rev: 3, generation: 1, schema: 4 }} />)
    fireEvent.click(await screen.findByRole("button", { name: "Remove proposal request" }))
    fireEvent.click(await firstChip())
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage.mock.calls[0][1]?.document_iteration_intent).toBeUndefined()
  })

  it("retains the Page chip when the transport refuses a send", async () => {
    sendMessage.mockReturnValueOnce(false)
    render(<ChatPanel {...panelProps} pageContextSlug="fleet" />)
    expect(await screen.findByText(/Page: Fleet/)).toBeInTheDocument()
    fireEvent.click(await firstChip())
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(screen.getByTestId("page-context-chip")).toBeInTheDocument()
    expect(toastError).toHaveBeenCalledWith(expect.stringMatching(/not connected/i))
  })

  it("keeps an auto-send prompt when Page metadata would exceed the socket limit", async () => {
    const text = "x".repeat(WS_MAX_OUTBOUND_FRAME_BYTES - checkChatMessageSize("draft-1", "").sizeBytes - 8)
    expect(checkChatMessageSize("draft-1", text).ok).toBe(true)
    expect(checkChatMessageSize("draft-1", text, { page_context: { slug: "fleet" } }).ok).toBe(false)
    render(<ChatPanel {...panelProps} pageContextSlug="fleet" autoSendInitial initialInput={text} />)
    await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringMatching(/too large/i)))
    expect(sendMessage).not.toHaveBeenCalled()
    expect(screen.getByTestId("page-context-chip")).toBeInTheDocument()
    expect(screen.getByRole("textbox")).toHaveValue(text)
  })

  it("sends exactly once when a chip is clicked twice while the create is still in flight", async () => {
    let release!: () => void
    holdCreate = new Promise<void>((resolve) => { release = resolve })

    render(<ChatPanel {...panelProps} />)
    await waitFor(() => expect(chatStub.loadHistory).toHaveBeenCalled())

    const chip = await firstChip()
    fireEvent.click(chip)
    await waitFor(() => expect(creates).toHaveLength(1))

    // Second press, inside the window the create POST is holding open. A
    // disabled native button does not dispatch a click at all — this is the
    // same assertion as the composer's "pressed twice" test, expressed
    // through the rail instead of the submit button.
    fireEvent.click(chip)
    release()

    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(creates).toHaveLength(1)
    expect(toastError).not.toHaveBeenCalled()
  })

  it("disables the chip rail while the session create is in flight", async () => {
    let release!: () => void
    holdCreate = new Promise<void>((resolve) => { release = resolve })

    render(<ChatPanel {...panelProps} />)
    await waitFor(() => expect(chatStub.loadHistory).toHaveBeenCalled())

    const chip = await firstChip()
    expect(chip).not.toBeDisabled()

    fireEvent.click(chip)
    await waitFor(() => expect(creates).toHaveLength(1))
    // Still mounted (turns stays empty in the stub) and now visibly inert.
    await waitFor(() => expect(screen.getByTestId("ask-chip-question-0")).toBeDisabled())

    release()
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    // The window closes once the create settles — a real user's next chip
    // click (a different question) must still go through.
    await waitFor(() => expect(screen.getByTestId("ask-chip-question-0")).not.toBeDisabled())
  })

  it("does not gate a second click once the session already exists", async () => {
    // No hold this time — the create resolves on its own microtask queue,
    // so the window a real double-click could land in is at its narrowest.
    // The guard must not leave the rail stuck disabled afterwards.
    render(<ChatPanel {...panelProps} />)
    await waitFor(() => expect(chatStub.loadHistory).toHaveBeenCalled())

    fireEvent.click(await firstChip())
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    await waitFor(() => expect(screen.getByTestId("ask-chip-question-0")).not.toBeDisabled())

    fireEvent.click(screen.getByTestId("ask-chip-question-0"))
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(2))
    // Second send reused the existing row — no second create POST.
    expect(creates).toHaveLength(1)
  })
})
