import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", async (orig) => ({ ...(await orig<typeof import("@/lib/api-fetch")>()), apiFetch: api.fetch }))
const mobile = vi.hoisted(() => ({ phone: false }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => mobile.phone }))
vi.mock("@/lib/toast", () => ({ toast: Object.assign(vi.fn(), { error: vi.fn(), success: vi.fn(), info: vi.fn(), warning: vi.fn(), dismiss: vi.fn() }) }))
vi.mock("../../right-panel-tabs/preferences-tab", () => ({ PreferencesTab: () => null }))
vi.mock("../panel/tabs/memory-list", () => ({ V5MemoryList: (props: { refreshKey?: string }) => <div data-testid="agent-memory" data-refresh={props.refreshKey} /> }))

import type { TurnPart } from "@/hooks/use-chat"
import { chatMemorySaveMessage, memoryReviewOf } from "@/lib/chat-v5-api"
import { looksLikeSecret, maskSecret } from "@/lib/memory-credential"
import { renderV5Card } from "../cards"
import { V5MemoryProposalCardContainer } from "../cards/memory-proposal-card"
import { latestMemoryProposalPartId, memoryProposalFromPart, savedBreakdown } from "../cards/memory-proposal-model"
import { useRememberStore } from "../cards/memory-remember-store"
import { V5PlusMenu } from "../composer/v5-plus-menu"
import { V5MemoryTab } from "../panel/tabs/memory-tab"
import { cardCtx } from "./card-fixtures"

const respond = (body: unknown, status: number) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }))

const proposed = {
  status: "proposed", proposal_id: "mp_abc", end_turn: true,
  items: [
    { text: "The weekly report goes out on Mondays at 8:00.", destination: "agent", secret: false },
    { text: "Pavel prefers tables over prose.", destination: "you", secret: false },
    { text: "VPN password is Kr8-lending-2026", destination: "agent", secret: true },
  ],
}

function call(id = "call-1", output?: unknown, state: "running" | "succeeded" | "failed" = output === undefined ? "running" : "succeeded"): TurnPart {
  return {
    id, type: "activity", content: "",
    activity: { name: "mcp__crewship-notify__propose_memory", state, parameters: { items: JSON.stringify(proposed.items) }, ...(output === undefined ? {} : { output: JSON.stringify(output) }) },
  } as unknown as TurnPart
}

const memoryCtx = (over: Partial<NonNullable<ReturnType<typeof cardCtx>["memoryReview"]>> = {}) => cardCtx({
  crewName: "Lending",
  memoryReview: { agentId: "agent-1", scope: "all", latestPartId: "call-1", request: vi.fn(() => true), onOpenMemory: vi.fn(), ...over },
})

// The setup's localStorage is a bare mock; this file needs one that keeps what it is given.
const stored = new Map<string, string>()

beforeEach(() => {
  api.fetch.mockReset()
  mobile.phone = false
  stored.clear()
  vi.mocked(localStorage.getItem).mockImplementation((key: string) => stored.get(key) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((key: string, value: string) => { stored.set(key, value) })
  vi.mocked(localStorage.removeItem).mockImplementation((key: string) => { stored.delete(key) })
  useRememberStore.setState({ request: null, justSaved: null, revision: 0 })
})
afterEach(() => { vi.clearAllMocks() })

describe("Remember from this chat · model", () => {
  it("reads the proposal from the tool's result, and nothing while it runs or after an error", () => {
    const proposal = memoryProposalFromPart(call("c", proposed), undefined, true)
    expect(proposal?.state).toBe("proposal")
    expect(proposal?.proposalId).toBe("mp_abc")
    expect(proposal?.items.map((i) => [i.destination, i.secret])).toEqual([["agent", false], ["you", false], ["agent", true]])
    expect(memoryProposalFromPart(call("c"), undefined, true)).toBeNull()
    expect(memoryProposalFromPart(call("c", "boom", "failed"), undefined, false)).toBeNull()
    expect(memoryProposalFromPart(call("c", { status: "nothing", proposal_id: "mp_0", items: [] }), undefined, false)?.state).toBe("empty")
  })

  it("marks key formats and stated credentials as secrets even when the agent did not", () => {
    const proposal = memoryProposalFromPart(call("c", { ...proposed, items: [{ text: "Deploy key ghp_" + "a".repeat(30), destination: "crew", secret: false }] }), undefined, false)
    expect(proposal?.items[0].secret).toBe(true)
    expect(looksLikeSecret("VPN password is Kr8-lending-2026")).toBe(true)
    expect(looksLikeSecret("Password rotation is monthly")).toBe(false)
    expect(maskSecret("VPN password is Kr8-lending-2026")).toBe("VPN password is ••••••••")
  })

  it("marks a credential hidden with invisible or full-width characters as a secret and masks it", () => {
    for (const text of ["my pass\u200bword is hunter2", "my pass\u00adword is hunter2", "Password\uff1a hunter2", "The key is AKIA\u00adIOSFODNN7EXAMPLE"]) {
      expect(looksLikeSecret(text), JSON.stringify(text)).toBe(true)
    }
    const proposal = memoryProposalFromPart(call("c", { ...proposed, items: [{ text: "my pass\u200bword is hunter2", destination: "you", secret: false }] }), undefined, false)
    expect(proposal?.items[0].secret).toBe(true)
    expect(maskSecret("my pass\u200bword is hunter2")).toBe("my password is ••••••••")
    expect(looksLikeSecret("Calls the project \uff21\uff22\uff23")).toBe(false)
  })

  it("finds the newest proposal, words the saved line and reads the send intent", () => {
    expect(latestMemoryProposalPartId([{ parts: [call("a", proposed)] }, { parts: [call("b", proposed)] }])).toBe("b")
    expect(savedBreakdown({ agent: 1, you: 1, crew: 1 }, "Scout")).toBe("1 about Scout, 1 about you, 1 for the crew")
    expect(memoryReviewOf({ memory_review: { scope: "since", since: "2026-12-02T16:40:00Z" } })).toEqual({ scope: "since", since: "2026-12-02T16:40:00Z" })
    expect(memoryReviewOf({ page_context: {} })).toBeUndefined()
    const refresh = "The memory edit was not saved. Refresh the crew sidecar and try again. Existing notes were preserved."
    expect(chatMemorySaveMessage(503, { code: "memory_sidecar_upgrade_required", error: refresh })).toBe(refresh)
    expect(chatMemorySaveMessage(503, { error: "internal transport failure" })).toBe("Memory couldn't be saved. Try again.")
    expect(chatMemorySaveMessage(409, { code: "personal_memory_off" })).toMatch(/personal memory is off/)
  })

  it("renders the card from the call only where Remember is available", () => {
    expect(renderV5Card(call("call-1", proposed), cardCtx())).toBeUndefined()
    api.fetch.mockImplementation(() => respond({ saves: [] }, 200))
    render(<>{renderV5Card(call("call-1", proposed), memoryCtx())}</>)
    expect(screen.getByText("Scout suggests remembering 3 things")).toBeInTheDocument()
  })
})

describe("Remember from this chat · card", () => {
  function mountCard(ctx = memoryCtx(), part = call("call-1", proposed)) {
    const proposal = memoryProposalFromPart(part, undefined, false)!
    return render(<V5MemoryProposalCardContainer proposal={proposal} partId={part.id} ctx={ctx} />)
  }

  it("shows each line with a checkbox, a destination and a locked, masked secret", async () => {
    api.fetch.mockImplementation(() => respond({ saves: [] }, 200))
    mountCard()
    expect(screen.getByText("From this chat · nothing is saved until you choose")).toBeInTheDocument()
    const rows = screen.getAllByTestId("v5-memory-row")
    expect(rows).toHaveLength(3)
    const secret = rows[2]
    expect(secret).toHaveTextContent("VPN password is ••••••••")
    expect(secret).not.toHaveTextContent("Kr8")
    expect(within(secret).getByRole("checkbox")).toBeDisabled()
    expect(within(secret).getByText(/Not saved: looks like a password or key\. Keep secrets in the Vault\./)).toBeInTheDocument()
    expect(within(secret).getByRole("link", { name: "Open Vault" })).toHaveAttribute("href", "/credentials")
    expect(within(rows[1]).getByRole("button", { name: "Save to: About you" })).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Save 2 to memory" })).toBeEnabled()

    fireEvent.click(within(rows[0]).getByRole("checkbox"))
    fireEvent.click(within(rows[1]).getByRole("checkbox"))
    expect(screen.getByRole("button", { name: "Nothing selected" })).toBeDisabled()
  })

  it("edits a line inline: Enter keeps it, Esc cancels, and an edited secret is locked", async () => {
    api.fetch.mockImplementation(() => respond({ saves: [] }, 200))
    mountCard()
    fireEvent.click(screen.getByRole("button", { name: "Pavel prefers tables over prose." }))
    let input = screen.getByRole("textbox", { name: "Edit what Scout should remember" })
    fireEvent.change(input, { target: { value: "Pavel prefers short tables." } })
    fireEvent.keyDown(input, { key: "Enter" })
    expect(screen.getByRole("button", { name: "Pavel prefers short tables." })).toBeInTheDocument()

    fireEvent.click(screen.getByRole("button", { name: "Pavel prefers short tables." }))
    input = screen.getByRole("textbox", { name: "Edit what Scout should remember" })
    fireEvent.change(input, { target: { value: "something else" } })
    fireEvent.keyDown(input, { key: "Escape" })
    expect(screen.getByRole("button", { name: "Pavel prefers short tables." })).toBeInTheDocument()

    fireEvent.click(screen.getByRole("button", { name: "Add your own" }))
    input = screen.getByRole("textbox", { name: "Edit what Scout should remember" })
    fireEvent.change(input, { target: { value: "api_key=abc123xyz" } })
    fireEvent.keyDown(input, { key: "Enter" })
    const rows = screen.getAllByTestId("v5-memory-row")
    expect(rows).toHaveLength(4)
    expect(rows[3]).toHaveAttribute("data-secret", "true")
    expect(screen.getByRole("button", { name: "Save 2 to memory" })).toBeInTheDocument()
  })

  // A mouse click on Save keeps the focus in the field, so no Enter and no blur comes first.
  const sentItems = () => JSON.parse(String(api.fetch.mock.calls.find(([, init]) => init?.method === "POST")?.[1]?.body ?? "{}")).items
  const clickWithMouse = (name: string) => {
    const button = screen.getByRole("button", { name })
    fireEvent.mouseDown(button); fireEvent.mouseUp(button); fireEvent.click(button)
  }
  const edit = (line: string, value: string) => {
    fireEvent.click(screen.getByRole("button", { name: line }))
    fireEvent.change(screen.getByRole("textbox", { name: "Edit what Scout should remember" }), { target: { value } })
  }

  it.each([
    ["the edited text", "Pavel prefers short tables.", "Save 2 to memory", ["The weekly report goes out on Mondays at 8:00.", "Pavel prefers short tables."]],
    ["not an emptied line", "  ", "Save 1 to memory", ["The weekly report goes out on Mondays at 8:00."]],
    ["not a line that became a secret", "api_key=" + "abc123xyz", "Save 1 to memory", ["The weekly report goes out on Mondays at 8:00."]],
  ])("Save with the mouse during an edit sends %s", async (_name, value, button, want) => {
    api.fetch.mockImplementation((_url: string, init?: RequestInit) => init?.method ? respond({ error: "stop here" }, 500) : respond({ saves: [] }, 200))
    mountCard()
    edit("Pavel prefers tables over prose.", value)
    clickWithMouse(button)
    await waitFor(() => expect(sentItems()).toBeDefined())
    expect(sentItems().map((item: { text: string }) => item.text)).toEqual(want)
  })

  it("Save with the mouse does not send a removed line, and sends one just added", async () => {
    api.fetch.mockImplementation((_url: string, init?: RequestInit) => init?.method ? respond({ error: "stop here" }, 500) : respond({ saves: [] }, 200))
    mountCard()
    edit("Pavel prefers tables over prose.", "changed")
    fireEvent.click(within(screen.getAllByTestId("v5-memory-row")[1]).getByRole("button", { name: "Remove this line" }))
    fireEvent.click(screen.getByRole("button", { name: "Add your own" }))
    fireEvent.change(screen.getByRole("textbox", { name: "Edit what Scout should remember" }), { target: { value: "Invoices use net-30." } })
    clickWithMouse("Save 2 to memory")
    await waitFor(() => expect(sentItems()).toBeDefined())
    expect(sentItems().map((item: { text: string }) => item.text)).toEqual(["The weekly report goes out on Mondays at 8:00.", "Invoices use net-30."])
  })

  it("saves the chosen lines in one request, then offers Undo and Open memory", async () => {
    const ctx = memoryCtx()
    api.fetch.mockImplementation((url: string, init?: RequestInit) => {
      if (!init?.method) return respond({ saves: [] }, 200)
      if (init.method === "POST") return respond({ id: "cms_1", operation_id: "mp_abc", state: "saved", counts: { agent: 1, you: 1, crew: 0 }, saved_at: "2026-12-03T10:00:00Z",
        items: [{ destination: "agent", entry: "The weekly report goes out on Mondays at 8:00.", added: true }, { destination: "you", entry: "Pavel prefers tables over prose.", added: true }] }, 201)
      return respond({ id: "cms_1", operation_id: "mp_abc", state: "undone", counts: {}, items: [] }, 200)
    })
    mountCard(ctx)
    fireEvent.click(screen.getByRole("button", { name: "Save 2 to memory" }))
    const saved = await screen.findByTestId("v5-memory-saved")
    expect(saved).toHaveTextContent("Saved 2 things · 1 about Scout, 1 about you")

    const post = api.fetch.mock.calls.find(([, init]) => init?.method === "POST")!
    expect(post[0]).toBe("/api/v1/agents/agent-1/chats/chat-1/memory-saves?workspace_id=ws")
    expect(JSON.parse(post[1].body)).toEqual({ operation_id: "mp_abc", items: [
      { text: "The weekly report goes out on Mondays at 8:00.", destination: "agent" },
      { text: "Pavel prefers tables over prose.", destination: "you" },
    ] })
    expect(useRememberStore.getState().justSaved?.saveId).toBe("cms_1")

    fireEvent.click(within(saved).getByRole("button", { name: "Open memory" }))
    expect(ctx.memoryReview!.onOpenMemory).toHaveBeenCalled()

    fireEvent.click(within(saved).getByRole("button", { name: "Undo" }))
    expect(await screen.findByRole("button", { name: "Save 2 to memory" })).toBeInTheDocument()
    expect(api.fetch.mock.calls.some(([url, init]) => init?.method === "DELETE" && url === "/api/v1/agents/agent-1/chats/chat-1/memory-saves/cms_1?workspace_id=ws")).toBe(true)
    expect(useRememberStore.getState().justSaved).toBeNull()
    // Save and Undo each tell the Memory tab (and About you) to read memory again.
    expect(useRememberStore.getState().revision).toBe(2)

    // Saving again after Undo is a new save: a new operation id, so the server writes again.
    fireEvent.click(screen.getByRole("button", { name: "Save 2 to memory" }))
    await screen.findByTestId("v5-memory-saved")
    const posts = api.fetch.mock.calls.filter(([, init]) => init?.method === "POST")
    expect(posts.map(([, init]) => JSON.parse(init.body).operation_id)).toEqual(["mp_abc", "mp_abc~1"])
    expect(useRememberStore.getState().revision).toBe(3)
  })

  it("does not show a save as done unless the server saved it", async () => {
    api.fetch.mockImplementation((_url: string, init?: RequestInit) => init?.method === "POST"
      ? respond({ id: "cms_1", operation_id: "mp_abc", state: "undone", idempotent: true, counts: {}, items: [] }, 200)
      : respond({ saves: [] }, 200))
    mountCard()
    fireEvent.click(screen.getByRole("button", { name: "Save 2 to memory" }))
    expect(await screen.findByRole("alert")).toBeInTheDocument()
    expect(screen.queryByTestId("v5-memory-saved")).toBeNull()
    expect(useRememberStore.getState().revision).toBe(0)
  })

  it("after a reload, a save after Undo shows as saved and the next save takes the next id", async () => {
    api.fetch.mockImplementation(() => respond({ last_saved_at: "2026-12-03T10:05:00Z", saves: [
      { id: "cms_2", operation_id: "mp_abc~1", state: "saved", counts: { agent: 1, you: 0, crew: 0 }, items: [{ destination: "agent", entry: "x", added: true }] },
      { id: "cms_1", operation_id: "mp_abc", state: "undone", counts: {}, items: [] },
    ] }, 200))
    mountCard()
    expect(await screen.findByTestId("v5-memory-saved")).toHaveTextContent("Saved 1 thing")
  })

  it("names the refused line and keeps the card", async () => {
    api.fetch.mockImplementation((_url: string, init?: RequestInit) => init?.method === "POST"
      ? respond({ error: "personal memory is off", code: "personal_memory_off", index: 1 }, 409)
      : respond({ saves: [] }, 200))
    mountCard()
    fireEvent.click(screen.getByRole("button", { name: "Save 2 to memory" }))
    expect((await screen.findByRole("alert")).textContent).toMatch(/personal memory is off/)
    expect(screen.getAllByTestId("v5-memory-row")[1].className).toMatch(/ring-destructive/)
  })

  it("shows a proposal saved before a reload as saved", async () => {
    api.fetch.mockImplementation(() => respond({ last_saved_at: "2026-12-03T10:00:00Z", saves: [
      { id: "cms_1", operation_id: "mp_abc", state: "saved", counts: { agent: 0, you: 0, crew: 1 }, items: [{ destination: "crew", entry: "x", added: true }] },
    ] }, 200))
    mountCard()
    expect(await screen.findByTestId("v5-memory-saved")).toHaveTextContent("Saved 1 thing · 1 for the crew")
  })

  it("Not now hides the card for good, and the scope picker asks again", async () => {
    api.fetch.mockImplementation(() => respond({ saves: [], last_saved_at: "2026-12-02T16:40:00Z" }, 200))
    const ctx = memoryCtx()
    const { unmount } = mountCard(ctx)
    fireEvent.pointerDown(screen.getByTestId("v5-memory-scope"), { button: 0, ctrlKey: false, pointerId: 1 })
    await waitFor(() => expect(screen.getByRole("menuitemradio", { name: /Since last memory update/ })).not.toHaveAttribute("data-disabled"))
    fireEvent.click(screen.getByRole("menuitemradio", { name: /Since last memory update/ }))
    expect(ctx.memoryReview!.request).toHaveBeenCalledWith({ scope: "since", since: "2026-12-02T16:40:00Z" })

    fireEvent.click(screen.getByRole("button", { name: "Not now" }))
    expect(screen.getByTestId("v5-memory-dismissed")).toBeInTheDocument()
    unmount()
    mountCard(ctx)
    expect(screen.getByTestId("v5-memory-dismissed")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Review again" }))
    expect(screen.getByRole("button", { name: "Save 2 to memory" })).toBeInTheDocument()
  })

  it("says when there is nothing new, and Close removes it", () => {
    const empty = call("call-1", { status: "nothing", proposal_id: "mp_0", items: [] })
    mountCard(memoryCtx(), empty)
    expect(screen.getByText("Nothing new to remember from this chat.")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Close" }))
    expect(screen.queryByText("Nothing new to remember from this chat.")).toBeNull()
  })

  it("an older proposal shows as replaced", () => {
    api.fetch.mockImplementation(() => respond({ saves: [] }, 200))
    mountCard(memoryCtx({ latestPartId: "call-2" }))
    expect(screen.getByTestId("v5-memory-replaced")).toBeInTheDocument()
  })

  it("on a phone: a peek row, a bottom sheet with 44 px targets, and a destination chip that cycles", async () => {
    mobile.phone = true
    api.fetch.mockImplementation(() => respond({ saves: [] }, 200))
    mountCard()
    expect(screen.getByTestId("v5-memory-peek")).toHaveTextContent("Scout suggests remembering 3 thingsNothing is saved until you choose")
    const sheet = await screen.findByRole("dialog")
    const chip = within(sheet).getAllByTestId("v5-memory-dest")[0]
    expect(chip.className).toMatch(/min-h-\[44px\]/)
    expect(chip).toHaveAccessibleName("Save to: About Scout. Tap to change")
    fireEvent.click(chip)
    expect(within(sheet).getAllByTestId("v5-memory-dest")[0]).toHaveAccessibleName("Save to: About you. Tap to change")
    expect(within(sheet).getByRole("button", { name: "Save 2 to memory" }).className).toMatch(/min-h-\[44px\]/)
  })
})

describe("Remember from this chat · entry points", () => {
  it("the + menu offers it only where it can be sent", () => {
    const onRemember = vi.fn()
    const entries = { photo: false, screenshot: false, newArtifact: false, panel: false }
    const noop = () => {}
    const { rerender } = render(<V5PlusMenu entries={entries} onFiles={noop} onPhoto={noop} onScreenshot={noop} onNewArtifact={noop} onArtifacts={noop} onCrewFiles={noop} />)
    fireEvent.pointerDown(screen.getByRole("button", { name: "Add files and more" }), { button: 0, ctrlKey: false, pointerId: 1 })
    expect(screen.queryByRole("menuitem", { name: /Remember from this chat/ })).toBeNull()
    fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" })
    rerender(<V5PlusMenu entries={entries} onFiles={noop} onPhoto={noop} onScreenshot={noop} onNewArtifact={noop} onArtifacts={noop} onCrewFiles={noop} onRemember={onRemember} />)
    if (!screen.queryByTestId("v5-plus-menu")) fireEvent.pointerDown(screen.getByRole("button", { name: "Add files and more" }), { button: 0, ctrlKey: false, pointerId: 1 })
    fireEvent.click(screen.getByRole("menuitem", { name: /Remember from this chat/ }))
    expect(onRemember).toHaveBeenCalled()
  })

  it("the Memory tab's Suggest from this chat sends through the open chat and lists what was saved", async () => {
    api.fetch.mockImplementation(() => respond({}, 200))
    const run = vi.fn(() => true)
    render(<V5MemoryTab agentId="agent-1" workspaceId="ws" />)
    expect(screen.queryByRole("button", { name: "Suggest from this chat" })).toBeNull()
    act(() => { useRememberStore.getState().setRequest({ agentId: "agent-1", chatId: "chat-1", run }) })
    fireEvent.click(screen.getByRole("button", { name: "Suggest from this chat" }))
    expect(run).toHaveBeenCalled()

    act(() => { useRememberStore.getState().bump(); useRememberStore.getState().setJustSaved({ agentId: "agent-1", chatId: "chat-1", saveId: "cms_1", agentName: "Scout", items: [
      { destination: "you", entry: "Pavel prefers tables.", added: true },
      { destination: "crew", entry: "Tomáš calls the SME loans.", added: true },
    ] }) })
    const list = await screen.findByRole("list", { name: "Added just now" })
    expect(list).toHaveTextContent("Pavel prefers tables.From this chat · About you · only you see it")
    expect(list).toHaveTextContent("Tomáš calls the SME loans.From this chat · Crew")
    expect(screen.getByTestId("agent-memory")).toHaveAttribute("data-refresh", "1")
  })

  it("another agent's chat does not offer it in this agent's Memory tab", () => {
    useRememberStore.getState().setRequest({ agentId: "agent-2", chatId: "chat-9", run: () => true })
    render(<V5MemoryTab agentId="agent-1" workspaceId="ws" />)
    expect(screen.queryByRole("button", { name: "Suggest from this chat" })).toBeNull()
  })
})
