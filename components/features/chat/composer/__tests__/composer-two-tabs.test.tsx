import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"

vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-a" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: false }) }))
vi.mock("../mention-autocomplete", () => ({ MentionAutocomplete: () => null }))
vi.mock("sonner", () => ({ toast: Object.assign(vi.fn(), { error: vi.fn(), success: vi.fn(), info: vi.fn(), warning: vi.fn() }) }))

import { ChatComposer } from "../chat-composer"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"

const KEY = "crewship-composer"
const draftKey = composerDraftKey("user-a", "sess-1")
const sendMessage = vi.fn(() => true)
const props = {
  agentId: "agent-1", sessionId: "sess-1", agentName: "Riley", variant: "desktop" as const, isStreaming: false,
  connectionStatus: "connected", stopGeneration: vi.fn(), ensureSession: async () => true, sendMessage,
}
const box = () => screen.getByPlaceholderText("Message Riley...")
const type = (value: string) => fireEvent.change(box(), { target: { value } })

const disk = new Map<string, string>()
/** Another tab writes the shared record; the browser tells this one. */
function otherTab(drafts: Record<string, string>) {
  disk.set(KEY, JSON.stringify({ state: { modelId: null, drafts, pageContexts: {} }, version: 0 }))
  act(() => { window.dispatchEvent(new StorageEvent("storage", { key: KEY, newValue: disk.get(KEY) })) })
}

beforeEach(() => {
  disk.clear()
  vi.mocked(localStorage.getItem).mockImplementation((k) => disk.get(k) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((k, v) => { disk.set(k, String(v)) })
  useComposerStore.setState({ attachments: {}, drafts: {}, pageContexts: {} })
  sendMessage.mockClear()
})

describe("the same chat open in two tabs", () => {
  it("empties the box when the message was sent from the other tab", () => {
    render(<ChatComposer {...props} />)
    type("Pay invoice 42")
    otherTab({})
    expect(box()).toHaveValue("")
  })

  it("shows what is typed in the other tab, and continues from it", () => {
    render(<ChatComposer {...props} />)
    otherTab({ [draftKey]: "Pay inv" })
    expect(box()).toHaveValue("Pay inv")
    type("Pay invoice 42")
    expect(JSON.parse(disk.get(KEY)!).state.drafts[draftKey]).toBe("Pay invoice 42")
  })

  it("leaves a suggestion the person has not touched alone when another chat changes", () => {
    render(<ChatComposer {...props} initialInput="Suggested text" />)
    otherTab({ [composerDraftKey("user-a", "sess-2")]: "elsewhere" })
    expect(box()).toHaveValue("Suggested text")
  })
})

describe("a browser with no room left", () => {
  it("sends once and empties the box, so the message is not sent again", async () => {
    render(<ChatComposer {...props} />)
    vi.mocked(localStorage.setItem).mockImplementation(() => { throw new DOMException("full", "QuotaExceededError") })
    type("Pay invoice 42")
    fireEvent.submit(box().closest("form")!)
    await waitFor(() => expect(box()).toHaveValue(""))
    expect(sendMessage).toHaveBeenCalledTimes(1)
  })
})
