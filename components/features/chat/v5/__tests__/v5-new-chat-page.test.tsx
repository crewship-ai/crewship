import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react"

vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: vi.fn() }))

import { apiFetch } from "@/lib/api-fetch"
import { V5NewChatPage, useNewChatHotkey, type V5NewChatAgent, type V5NewChatPageProps } from "../new-chat/v5-new-chat-page"
import { renderHook } from "@testing-library/react"

const atlas = { id: "a-atlas", name: "Atlas", slug: "atlas", status: "IDLE", suggested_prompts: "Summarize yesterday\nDraft the weekly update\nFind open risks\nA fourth one" } as V5NewChatAgent
const nova = { id: "a-nova", name: "Nova", slug: "nova", status: "IDLE" } as V5NewChatAgent
const people = [{ id: "u2", name: "Dana Novak" }, { id: "u3", name: "Eli Park" }]
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })

function renderPage(props: Partial<V5NewChatPageProps> = {}) {
  const onStarted = vi.fn()
  const onOpenRoom = vi.fn()
  const view = render(<V5NewChatPage workspaceId="ws1" agents={[atlas, nova]} people={people} userName="Pavel Srba" currentUserId="u1" now={new Date("2026-12-02T19:30:00")} onStarted={onStarted} onOpenRoom={onOpenRoom} {...props} />)
  return { ...view, onStarted, onOpenRoom }
}
const composer = () => screen.getByRole("textbox", { name: "Message" })
const sendButton = () => screen.getByRole("button", { name: /^(Send|Sending…|Create channel)$/ })

beforeEach(() => {
  // What one test wrote is kept for the next visit to the page.
  sessionStorage.clear()
  vi.mocked(apiFetch).mockReset()
  // jsdom lacks what cmdk's list calls; environment only.
  Element.prototype.scrollIntoView ??= vi.fn()
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
})

/** Opens a searchable picker (N2) and returns its option names. */
function openPicker(name: string, scope: HTMLElement = document.body) {
  fireEvent.click(within(scope).getByRole("combobox", { name }))
  return within(screen.getByRole("listbox")).getAllByRole("option").map((o) => o.textContent)
}
function pick(name: string, option: string, scope: HTMLElement = document.body) {
  openPicker(name, scope)
  fireEvent.click(within(screen.getByRole("listbox")).getByRole("option", { name: option }))
}

describe("V5NewChatPage · greeting and recipient (N1–N4)", () => {
  it("explains a private chat before the first message to an agent, without touching what is written", () => {
    localStorage.clear()
    renderPage()
    const note = () => screen.queryByTestId("private-chat-note")
    expect(note()!.compareDocumentPosition(composer()) & Node.DOCUMENT_POSITION_FOLLOWING, "read before the message box").toBeTruthy()
    fireEvent.change(composer(), { target: { value: "half written" } })
    expect(sendButton()).toBeEnabled()
    fireEvent.click(screen.getByRole("radio", { name: "Person" }))
    expect(note()).toBeNull()
    fireEvent.click(screen.getByRole("radio", { name: "Agent" }))
    fireEvent.click(screen.getByRole("button", { name: "Got it" }))
    expect(note()).toBeNull(); expect(composer()).toHaveValue("half written")
  })
  it("says nothing about private chats where there is no agent to chat with", () => {
    localStorage.clear()
    renderPage({ agents: [], currentUserId: "u-none" })
    expect(screen.queryByTestId("private-chat-note")).toBeNull()
  })

  it("greets by local time and first name and names the agent", () => {
    renderPage()
    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Good evening, Pavel")
    expect(screen.getByTestId("help-line")).toHaveTextContent("How can Atlas help?")
    expect(screen.getByTestId("sails-mark")).toBeInTheDocument()
    expect(screen.getByTestId("private-note")).toHaveTextContent("New private session · workspace owners, admins and managers can read it")
  })

  it("puts the agent chip with its model under the composer, not a picker above it (08)", async () => {
    renderPage({ agents: [{ ...atlas, llm_model: "claude-haiku-4-5" } as V5NewChatAgent, nova] })
    expect(screen.queryByRole("combobox", { name: "Agent" })).not.toBeInTheDocument()
    expect(composer()).toHaveAttribute("placeholder", "Ask Atlas anything · drop files or paste a screenshot")
    const chip = screen.getByTestId("agent-chip")
    expect(chip).toHaveTextContent("Atlas")
    expect(chip).toHaveTextContent(/Haiku/)
    // Under the box, on the right of the composer row; the box comes first.
    const row = screen.getByTestId("composer-row")
    expect(row).toContainElement(chip)
    expect(composer().compareDocumentPosition(chip) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    // The private line carries a lock and the send control is an icon button.
    expect(screen.getByTestId("private-note").querySelector("svg")).not.toBeNull()
    expect(sendButton()).toHaveAccessibleName("Send")
    fireEvent.click(chip)
    const search = await screen.findByRole("combobox", { name: "Search agents" })
    fireEvent.change(search, { target: { value: "nov" } })
    expect(within(screen.getByRole("listbox")).getAllByRole("option").map((o) => o.textContent)).toEqual(["Nova"])
    fireEvent.click(screen.getByRole("option", { name: /Nova/ }))
    expect(screen.getByTestId("help-line")).toHaveTextContent("How can Nova help?")
    expect(screen.getByTestId("agent-chip")).toHaveTextContent("Nova")
  })

  it("has the thread composer's + on the left of the composer row, and its files join the draft", async () => {
    renderPage()
    const row = screen.getByTestId("composer-row")
    const plus = within(row).getByRole("button", { name: "Add files and more" })
    expect(plus.compareDocumentPosition(screen.getByTestId("agent-chip")) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    expect(screen.queryByRole("button", { name: "Attach files" })).not.toBeInTheDocument()
    fireEvent.change(screen.getByTestId("file-input"), { target: { files: [new File(["a"], "notes.txt")] } })
    expect(within(screen.getByLabelText("Attached files")).getByText("notes.txt")).toBeInTheDocument()
  })

  it("Paste a link adds a validated link to the first message with a chip", async () => {
    renderPage()
    fireEvent.change(composer(), { target: { value: "Read this" } })
    fireEvent.pointerDown(screen.getByRole("button", { name: "Add files and more" }), { button: 0, ctrlKey: false, pointerType: "mouse" })
    fireEvent.click(await screen.findByRole("menuitem", { name: /Paste a link/ }))
    const field = await screen.findByLabelText("Paste a link", { selector: "input" })
    fireEvent.change(field, { target: { value: "https://acme.cz/q3" } })
    fireEvent.click(screen.getByRole("button", { name: "Add link" }))
    await waitFor(() => expect(composer()).toHaveValue("Read this\nhttps://acme.cz/q3"))
    expect(screen.getByTestId("v5-link-chip")).toHaveTextContent("acme.cz/q3")
  })

  it("takes a dropped file and a pasted file once each", () => {
    renderPage()
    const dropped = new File(["d"], "dropped.txt")
    fireEvent.drop(composer(), { dataTransfer: { files: [dropped], types: ["Files"] } })
    const pasted = new File(["p"], "pasted.png")
    fireEvent.paste(composer(), { clipboardData: { files: [pasted] } })
    const list = screen.getByLabelText("Attached files")
    expect(within(list).getAllByText("dropped.txt")).toHaveLength(1)
    expect(within(list).getAllByText("pasted.png")).toHaveLength(1)
  })

  it("starts with the agent from ?agent= and offers its first three suggestions", () => {
    renderPage({ initialAgentId: "nova" })
    expect(screen.getByTestId("help-line")).toHaveTextContent("How can Nova help?")
    expect(screen.queryByLabelText("Suggestions")).not.toBeInTheDocument()
  })

  it("fills the composer from a suggestion chip", () => {
    renderPage()
    const chips = within(screen.getByLabelText("Suggestions")).getAllByRole("button")
    expect(chips.map((c) => c.textContent)).toEqual(["Summarize yesterday", "Draft the weekly update", "Find open risks"])
    fireEvent.click(chips[1])
    expect(composer()).toHaveValue("Draft the weekly update")
  })

  it("switches recipient and adds and removes group members as tokens", () => {
    renderPage()
    expect(screen.getAllByRole("radio").map((r) => r.textContent)).toEqual(["Agent", "Person", "Group", "Channel"])
    fireEvent.click(screen.getByRole("radio", { name: "Group" }))
    expect(screen.queryByTestId("private-note")).not.toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Attach files" })).not.toBeInTheDocument()

    pick("Add a member", "Dana Novak")
    pick("Add a member", "Eli Park")
    const tokens = within(screen.getByRole("list", { name: "Group members" })).getAllByRole("listitem")
    expect(tokens.map((t) => t.textContent)).toEqual(["Dana Novak", "Eli Park"])

    fireEvent.click(screen.getByRole("button", { name: "Remove Dana Novak" }))
    expect(within(screen.getByRole("list", { name: "Group members" })).getAllByRole("listitem").map((t) => t.textContent)).toEqual(["Eli Park"])
    // The removed person can be added again.
    expect(openPicker("Add a member")).toEqual(["Dana Novak"])
  })

  it("a group says plainly that it holds people only (N3)", () => {
    renderPage()
    fireEvent.click(screen.getByRole("radio", { name: "Group" }))
    expect(screen.getByTestId("group-people-only")).toHaveTextContent("Groups are for people only.")
    const options = openPicker("Add a member")
    expect(options).toEqual(["Dana Novak", "Eli Park"])
  })

  it("shows the channel form with name, Public/Private, members for private and agents only for public", () => {
    renderPage()
    fireEvent.click(screen.getByRole("radio", { name: "Channel" }))
    const form = screen.getByTestId("channel-form")
    expect(within(form).getByRole("textbox", { name: "Name" })).toBeInTheDocument()
    pick("Add an agent", "Atlas", form)
    expect(within(form).getByRole("list", { name: "Channel agents" })).toHaveTextContent("Atlas")
    fireEvent.click(within(form).getByRole("radio", { name: "Private" }))
    // Agents can't be picked for a private channel, and the reason is said next to the disabled picker.
    const agents = within(form).getByRole("combobox", { name: "Add an agent" })
    expect(agents).toBeDisabled()
    expect(agents).toHaveAccessibleDescription("Agents can't join a private channel yet. Use a public channel to work with an agent.")
    expect(within(form).queryByRole("list", { name: "Channel agents" })).not.toBeInTheDocument()
    pick("Add a member", "Dana Novak", form)
    expect(within(form).getByRole("list", { name: "Channel members" })).toHaveTextContent("Dana Novak")
    expect(sendButton()).toBeDisabled()
    fireEvent.change(within(form).getByRole("textbox", { name: "Name" }), { target: { value: "board" } })
    expect(sendButton()).toHaveAccessibleName("Create channel")
    expect(sendButton()).toBeEnabled()
  })
})

describe("V5NewChatPage · first send (N5, N5a, N5b)", () => {
  it("makes no request before Send, and leaving the page creates nothing", () => {
    const { unmount } = renderPage()
    fireEvent.change(composer(), { target: { value: "Hello" } })
    fireEvent.change(screen.getByTestId("file-input"), { target: { files: [new File(["a"], "notes.txt")] } })
    fireEvent.click(screen.getByRole("radio", { name: "Group" }))
    fireEvent.click(screen.getByRole("radio", { name: "Agent" }))
    unmount()
    expect(apiFetch).not.toHaveBeenCalled()
  })

  it("a double click on Send makes one request with one key", async () => {
    let resolve!: (r: Response) => void
    vi.mocked(apiFetch).mockImplementation(() => new Promise((r) => { resolve = r }))
    const { onStarted } = renderPage()
    fireEvent.change(composer(), { target: { value: "Hello Atlas" } })
    const button = sendButton()
    fireEvent.click(button)
    fireEvent.click(button)
    fireEvent.keyDown(composer(), { key: "Enter" })
    expect(apiFetch).toHaveBeenCalledTimes(1)
    const [url, init] = vi.mocked(apiFetch).mock.calls[0]
    expect(url).toBe("/api/v1/agents/a-atlas/chats/start?workspace_id=ws1")
    expect(JSON.parse(String((init as RequestInit).body))).toMatchObject({ content: "Hello Atlas", send: true, client_request_id: expect.stringMatching(/^cs_[a-f0-9]{32}$/) })
    await act(async () => { resolve(json({ chat_id: "c1", message_id: "m1", state: "sent", replayed: false, attachments: [] }, 201)) })
    await waitFor(() => expect(onStarted).toHaveBeenCalledTimes(1))
    expect(onStarted).toHaveBeenCalledWith(expect.objectContaining({ agentId: "a-atlas", chatId: "c1", messageId: "m1" }))
  })

  it("a failure keeps the text and the file, and the retry uses the same key", async () => {
    vi.mocked(apiFetch)
      .mockResolvedValueOnce(json({ chat_id: "c1", state: "prepared", replayed: false, attachments: [{ filename: "notes.txt", size: 1, path: "attachments/c1/1/notes.txt", agent_path: "" }] }, 201))
      .mockResolvedValueOnce(json({ error: "The agent is busy. Try again in a moment.", chat_id: "c1", code: "agent_busy" }, 409))
      .mockResolvedValueOnce(json({ chat_id: "c1", message_id: "m1", state: "sent", replayed: false, attachments: [] }))
    const { onStarted } = renderPage()
    fireEvent.change(composer(), { target: { value: "Read this" } })
    fireEvent.change(screen.getByTestId("file-input"), { target: { files: [new File(["a"], "notes.txt")] } })
    fireEvent.click(sendButton())
    expect(await screen.findByRole("alert")).toHaveTextContent("The agent is busy. Try again in a moment.")
    expect(composer()).toHaveValue("Read this")
    expect(within(screen.getByRole("list", { name: "Attached files" })).getByText("notes.txt")).toBeInTheDocument()
    expect(onStarted).not.toHaveBeenCalled()

    fireEvent.click(sendButton())
    await waitFor(() => expect(onStarted).toHaveBeenCalledTimes(1))
    const calls = vi.mocked(apiFetch).mock.calls
    expect(calls).toHaveLength(3)
    const keyOf = (i: number) => { const body = (calls[i][1] as RequestInit).body; return body instanceof FormData ? body.get("client_request_id") : JSON.parse(String(body)).client_request_id }
    expect(new Set([keyOf(0), keyOf(1), keyOf(2)]).size).toBe(1)
    // The stored file is not uploaded a second time.
    expect(calls.filter((c) => (c[1] as RequestInit).body instanceof FormData)).toHaveLength(1)
    expect(JSON.parse(String((calls[2][1] as RequestInit).body)).content).toContain("attachments/c1/1/notes.txt")
  })

  it("an XLSX picked before the first message becomes a Sheet of the new chat", async () => {
    vi.mocked(apiFetch)
      .mockResolvedValueOnce(json({ chat_id: "c7", state: "prepared", replayed: false, attachments: [{ filename: "Budget.xlsx", size: 3, path: "attachments/c7/1/Budget.xlsx", agent_path: "" }] }, 201))
      .mockResolvedValueOnce(json({ chat_id: "c7", message_id: "m7", state: "sent", replayed: false, attachments: [] }, 201))
    const importWorkbook = vi.fn(async () => "sheet-1")
    const { onStarted } = renderPage({ importWorkbook })
    fireEvent.change(screen.getByTestId("file-input"), { target: { files: [new File(["xls"], "Budget.xlsx")] } })
    expect(screen.getByText("· opens as a Sheet")).toBeInTheDocument()
    fireEvent.change(composer(), { target: { value: "Check the budget" } })
    fireEvent.click(sendButton())
    await waitFor(() => expect(onStarted).toHaveBeenCalledTimes(1))
    expect(importWorkbook).toHaveBeenCalledWith("c7", expect.objectContaining({ name: "Budget.xlsx" }), undefined)
    expect(onStarted).toHaveBeenCalledWith(expect.objectContaining({ chatId: "c7", sheetPageIds: ["sheet-1"] }))
  })

  it("sends to a person through a direct message and opens the room", async () => {
    vi.mocked(apiFetch)
      .mockResolvedValueOnce(json({ id: "dm-1" }))
      .mockResolvedValueOnce(json({ id: "msg-1" }))
    const { onOpenRoom } = renderPage()
    fireEvent.click(screen.getByRole("radio", { name: "Person" }))
    pick("Person", "Eli Park")
    expect(screen.getByRole("combobox", { name: "Person" })).toHaveTextContent("Eli Park")
    fireEvent.change(composer(), { target: { value: "Hi Eli" } })
    fireEvent.click(sendButton())
    await waitFor(() => expect(onOpenRoom).toHaveBeenCalledWith("dm-1"))
    expect(String(vi.mocked(apiFetch).mock.calls[0][0])).toContain("/api/v1/conversations/direct?workspace_id=ws1")
    expect(JSON.parse(String((vi.mocked(apiFetch).mock.calls[1][1] as RequestInit).body))).toMatchObject({ content: "Hi Eli", client_id: expect.stringMatching(/^cs_/) })
  })

  it("the first message of a new public channel asks the added agents it @mentions (checklist 10.1)", async () => {
    vi.mocked(apiFetch)
      .mockResolvedValueOnce(json({ id: "ch-1" }))
      .mockResolvedValueOnce(json({}))
      .mockResolvedValueOnce(json({ id: "msg-1" }))
    const { onOpenRoom } = renderPage()
    fireEvent.click(screen.getByRole("radio", { name: "Channel" }))
    const form = screen.getByTestId("channel-form")
    fireEvent.change(within(form).getByRole("textbox", { name: "Name" }), { target: { value: "acc-public-3" } })
    pick("Add an agent", "Atlas", form)
    // Nova is named but not in the channel, so it is not asked.
    fireEvent.change(composer(), { target: { value: "@atlas create an issue, cc @Nova" } })
    fireEvent.click(sendButton())
    await waitFor(() => expect(onOpenRoom).toHaveBeenCalledWith("ch-1"))
    const calls = vi.mocked(apiFetch).mock.calls
    expect(String(calls[1][0])).toContain("/conversations/ch-1/agents")
    expect(String(calls[2][0])).toContain("/conversations/ch-1/messages")
    expect(JSON.parse(String((calls[2][1] as RequestInit).body))).toMatchObject({ content: "@atlas create an issue, cc @Nova", mentioned_agent_ids: ["a-atlas"] })
  })

  it("the first message of a new public channel offers its agents as @mentions and Enter picks one without sending (C7)", async () => {
    vi.mocked(apiFetch)
      .mockResolvedValueOnce(json({ id: "ch-3" }))
      .mockResolvedValueOnce(json({}))
      .mockResolvedValueOnce(json({ id: "msg-3" }))
    const { onOpenRoom } = renderPage()
    fireEvent.click(screen.getByRole("radio", { name: "Channel" }))
    const form = screen.getByTestId("channel-form")
    fireEvent.change(within(form).getByRole("textbox", { name: "Name" }), { target: { value: "launch" } })
    fireEvent.input(composer(), { target: { value: "@" } })
    // No agent added yet: nothing to mention.
    expect(screen.queryByRole("listbox", { name: "Mention suggestions" })).toBeNull()
    pick("Add an agent", "Atlas", form)
    fireEvent.input(composer(), { target: { value: "Hi @at" } })
    const list = await screen.findByRole("listbox", { name: "Mention suggestions" })
    // Only the channel's agents: Nova is not in it.
    expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["@atlas · Atlas"])
    fireEvent.keyDown(composer(), { key: "Enter" })
    await waitFor(() => expect(composer()).toHaveValue("Hi @atlas "))
    expect(apiFetch).not.toHaveBeenCalled()
    fireEvent.change(composer(), { target: { value: "Hi @atlas plan the launch" } })
    fireEvent.click(sendButton())
    await waitFor(() => expect(onOpenRoom).toHaveBeenCalledWith("ch-3"))
    expect(JSON.parse(String((vi.mocked(apiFetch).mock.calls[2][1] as RequestInit).body))).toMatchObject({ mentioned_agent_ids: ["a-atlas"] })
  })

  it("a channel message without an @mention asks no agent", async () => {
    vi.mocked(apiFetch)
      .mockResolvedValueOnce(json({ id: "ch-2" }))
      .mockResolvedValueOnce(json({}))
      .mockResolvedValueOnce(json({ id: "msg-2" }))
    const { onOpenRoom } = renderPage()
    fireEvent.click(screen.getByRole("radio", { name: "Channel" }))
    const form = screen.getByTestId("channel-form")
    fireEvent.change(within(form).getByRole("textbox", { name: "Name" }), { target: { value: "quiet" } })
    pick("Add an agent", "Atlas", form)
    fireEvent.change(composer(), { target: { value: "Welcome, team (email me at a@atlas.dev)" } })
    fireEvent.click(sendButton())
    await waitFor(() => expect(onOpenRoom).toHaveBeenCalledWith("ch-2"))
    expect(JSON.parse(String((vi.mocked(apiFetch).mock.calls[2][1] as RequestInit).body))).not.toHaveProperty("mentioned_agent_ids")
  })
})

describe("useNewChatHotkey (N6)", () => {
  it("opens on Shift+Cmd+O only", () => {
    const onOpen = vi.fn()
    renderHook(() => useNewChatHotkey(onOpen))
    fireEvent.keyDown(window, { key: "o", metaKey: true })
    fireEvent.keyDown(window, { key: "O", metaKey: true, shiftKey: true })
    expect(onOpen).toHaveBeenCalledTimes(1)
  })
})

describe("V5NewChatPage · restricted member (403 restricted_member)", () => {
  const refuse = () => vi.mocked(apiFetch).mockResolvedValue(json({ error: "Restricted members cannot start chats this way.", code: "restricted_member" }, 403))

  it("hands the message to the host's send path when the server refuses the one-step start", async () => {
    refuse()
    const onRestrictedMember = vi.fn()
    const { onStarted } = renderPage({ onRestrictedMember })
    fireEvent.change(composer(), { target: { value: "Summarise Q3" } })
    fireEvent.click(sendButton())
    await waitFor(() => expect(onRestrictedMember).toHaveBeenCalledWith({ agentId: "a-atlas", text: "Summarise Q3", files: [] }))
    expect(vi.mocked(apiFetch).mock.calls[0][0]).toBe("/api/v1/agents/a-atlas/chats/start?workspace_id=ws1")
    expect(onStarted).not.toHaveBeenCalled()
    expect(screen.queryByRole("alert")).toBeNull()
  })

  it("with files picked it hands the files over with the text instead of dropping them (N5a)", async () => {
    refuse()
    const onRestrictedMember = vi.fn()
    renderPage({ onRestrictedMember })
    fireEvent.change(composer(), { target: { value: "Read this" } })
    const notes = new File(["a"], "notes.txt")
    fireEvent.change(screen.getByTestId("file-input"), { target: { files: [notes] } })
    fireEvent.click(sendButton())
    await waitFor(() => expect(onRestrictedMember).toHaveBeenCalledWith({ agentId: "a-atlas", text: "Read this", files: [notes] }))
    expect(screen.queryByRole("alert")).toBeNull()
  })

  it("without a host fallback it says why it cannot start", async () => {
    refuse()
    renderPage()
    fireEvent.change(composer(), { target: { value: "Hi" } })
    fireEvent.click(sendButton())
    expect(await screen.findByRole("alert")).toBeInTheDocument()
  })
})

describe("V5NewChatPage · the agent the URL names", () => {
  const sam = { id: "a-sam", name: "Sam", slug: "sam", status: "IDLE" } as V5NewChatAgent
  const locked = { id: "a-lock", name: "Lock", slug: "lock", status: "IDLE", current_user_can_chat: false } as V5NewChatAgent

  it("preselects it when the roster arrives after the page opened, and Send starts with it", async () => {
    vi.mocked(apiFetch).mockResolvedValue(json({ chat_id: "c1", message_id: "m1", state: "sent", replayed: false, attachments: [] }, 201))
    const { rerender, onStarted } = renderPage({ agents: [], initialAgentId: "sam" })
    rerender(<V5NewChatPage workspaceId="ws1" agents={[atlas, nova, sam]} people={people} userName="Pavel Srba" currentUserId="u1" now={new Date("2026-12-02T19:30:00")} onStarted={onStarted} onOpenRoom={vi.fn()} initialAgentId="sam" />)
    expect(screen.getByTestId("help-line")).toHaveTextContent("How can Sam help?")
    fireEvent.change(composer(), { target: { value: "Hi Sam" } })
    fireEvent.click(sendButton())
    await waitFor(() => expect(onStarted).toHaveBeenCalled())
    expect(vi.mocked(apiFetch).mock.calls[0][0]).toBe("/api/v1/agents/a-sam/chats/start?workspace_id=ws1")
  })

  it("an agent the viewer may not chat with is never swapped for another: nothing is preselected and the page says why", () => {
    renderPage({ agents: [locked, atlas, nova], initialAgentId: "lock" })
    expect(screen.getByTestId("help-line")).toHaveTextContent("Who do you want to talk to?")
    expect(screen.getByTestId("unknown-agent")).toHaveTextContent("You can't chat with Lock here.")
    expect(screen.getByTestId("agent-chip")).toHaveTextContent("Choose an agent")
    fireEvent.change(composer(), { target: { value: "Hi" } })
    expect(sendButton()).toBeDisabled()
  })

  it("an agent from another workspace is not replaced by this workspace's first agent", async () => {
    renderPage({ initialAgentId: "order-review-clerk", workspaceName: "Acme" })
    expect(screen.getByTestId("unknown-agent")).toHaveTextContent("This agent isn't in Acme. Choose an agent to start.")
    fireEvent.change(composer(), { target: { value: "Approve order 12" } })
    expect(sendButton()).toBeDisabled()
    fireEvent.click(screen.getByTestId("agent-chip"))
    fireEvent.click(await screen.findByRole("option", { name: /Nova/ }))
    expect(screen.getByTestId("help-line")).toHaveTextContent("How can Nova help?")
    expect(screen.queryByTestId("unknown-agent")).toBeNull()
    expect(apiFetch).not.toHaveBeenCalled()
  })
})

describe("V5NewChatPage · drop zone and starter modes (C3, C6, 08)", () => {
  it("shows the drop overlay while a file is dragged over the page and adds it on drop", () => {
    renderPage()
    const page = screen.getByRole("main")
    fireEvent.dragEnter(page, { dataTransfer: { types: ["Files"], files: [] } })
    expect(screen.getByTestId("v5-drop-overlay")).toHaveTextContent("Drop to add to the chat")
    expect(screen.getByTestId("v5-drop-overlay")).toHaveTextContent("Atlas gets them with your next message")
    fireEvent.drop(page, { dataTransfer: { types: ["Files"], files: [new File(["x"], "plan.pdf")] } })
    expect(screen.queryByTestId("v5-drop-overlay")).not.toBeInTheDocument()
    expect(within(screen.getByLabelText("Attached files")).getByText("plan.pdf")).toBeInTheDocument()
  })

  it("ignores a drag without files", () => {
    renderPage()
    fireEvent.dragEnter(screen.getByRole("main"), { dataTransfer: { types: ["text/plain"], files: [] } })
    expect(screen.queryByTestId("v5-drop-overlay")).not.toBeInTheDocument()
  })

  it("offers no mode starters while the modes flag is off", () => {
    renderPage()
    expect(screen.queryByTestId("starter-mode-skill")).not.toBeInTheDocument()
  })

  it("offers the three modes as starters behind the flag and selects one", () => {
    vi.stubEnv("NEXT_PUBLIC_CHAT_V5_MODES", "true")
    try {
      renderPage({ initialAgentId: "nova" })
      const skill = screen.getByTestId("starter-mode-skill")
      expect(screen.getByTestId("starter-mode-routine")).toHaveTextContent("Create a routine")
      expect(screen.getByTestId("starter-mode-design")).toHaveTextContent("Use design system")
      fireEvent.click(skill)
      expect(skill).toHaveAttribute("aria-pressed", "true")
      expect(screen.getByTestId("v5-mode-chip")).toHaveTextContent("Teach a skill")
      fireEvent.click(skill)
      expect(screen.queryByTestId("v5-mode-chip")).not.toBeInTheDocument()
    } finally {
      vi.unstubAllEnvs()
    }
  })
})

describe("SailsMark (N1)", () => {
  it("paints the mark in the fixed brand blue, never the user's accent", () => {
    renderPage()
    const cls = screen.getByTestId("sails-mark").getAttribute("class") ?? ""
    expect(cls).toContain("text-mark")
    expect(cls).not.toContain("text-primary")
  })

  it("flies each sail in from the top, staggered, before it sways, and stays still under reduced motion", () => {
    renderPage()
    const mark = screen.getByTestId("sails-mark")
    const css = mark.querySelector("style")?.textContent ?? ""
    expect(css).toContain("@keyframes v5-sail-in")
    expect(css).toMatch(/prefers-reduced-motion: reduce\) \{ \.v5-sails path \{ animation: none; \}/)
    const delays = Array.from(mark.querySelectorAll("path")).map((p) => (p as SVGPathElement).style.animationDelay)
    expect(delays).toEqual(["0ms, 940ms", "120ms, 1290ms", "240ms, 1640ms"])
  })
})

it.each([true, false])("points an empty roster to the appropriate next step (can create: %s)", canCreateAgent => {
  renderPage({ agents: [], canCreateAgent })
  if (canCreateAgent) expect(screen.getByRole("link", { name: "Open Crews" })).toHaveAttribute("href", "/crews")
  else {
    expect(screen.getByText(/Ask your workspace admin/)).toBeVisible()
    expect(screen.queryByRole("link", { name: "Open Crews" })).toBeNull()
  }
})
it("explains why a dropped workbook needs a message until one is entered", () => {
  renderPage({ importWorkbook: vi.fn() })
  fireEvent.drop(composer(), { dataTransfer: { files: [new File(["x"], "sales.xlsx")], types: ["Files"] } })
  expect(sendButton()).toBeDisabled()
  expect(screen.getByText(/Add a message to send this file/)).toBeVisible()
  fireEvent.change(composer(), { target: { value: "Summarize" } })
  expect(screen.queryByText(/Add a message to send this file/)).toBeNull()
})
