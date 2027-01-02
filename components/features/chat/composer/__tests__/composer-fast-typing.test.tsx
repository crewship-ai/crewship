import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, render, screen } from "@testing-library/react"

// A key held down, dictation, a phone's text completion or a slow computer
// delivers characters with no gap in between. Every one has to stay.
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-a" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: false }) }))
vi.mock("@/lib/toast", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { useComposerStore } from "@/stores/composer-store"
import { ChatComposer } from "../chat-composer"
import { typeFast } from "../../__tests__/type-fast"

const members = [{ id: "m1", name: "Riley", slug: "riley" }]
const Chat = ({ streaming = false, status = "connected" }) => <ChatComposer agentId="agent-1" sessionId="sess-1" agentName="Riley" variant="desktop"
  isStreaming={streaming} connectionStatus={status} stopGeneration={vi.fn()} ensureSession={async () => true} sendMessage={vi.fn(() => true)} mentionMembers={members as never} />
const box = () => screen.getByPlaceholderText<HTMLTextAreaElement>("Message Riley...")

const long = "Please check the invoices of the last quarter, one by one. ".repeat(4).slice(0, 200)

beforeEach(() => {
  useComposerStore.setState({ attachments: {}, drafts: {}, pageContexts: {} })
})
afterEach(cleanup)

describe("typing without a gap", () => {
  it.each([["idle", false, "connected"], ["while the agent answers", true, "connected"], ["while connecting", false, "connecting"]])("keeps all 200 characters (%s)", async (_name, streaming, status) => {
    render(<Chat streaming={streaming} status={status} />)
    expect(await typeFast(box, long)).toEqual([])
    expect(box()).toHaveValue(long)
    expect(Object.values(useComposerStore.getState().drafts)).toEqual([long])
  })

  it("keeps all of a 1000 character text", async () => {
    render(<Chat streaming />)
    const text = long.repeat(5)
    expect(await typeFast(box, text)).toEqual([])
    expect(box()).toHaveValue(text)
  })

  it("keeps a long word after @", async () => {
    render(<Chat />)
    const word = `@${"riley".repeat(40)}`
    expect(await typeFast(box, word)).toEqual([])
    expect(box()).toHaveValue(word)
  })

  it("still takes the notice about an unsent message away with the first character", async () => {
    render(<Chat status="connecting" />)
    await typeFast(box, "Pay invoice 42")
    await act(async () => { box().form!.requestSubmit() })
    expect(screen.getByTestId("composer-unsent")).toBeInTheDocument()
    await typeFast(box, "!")
    expect(screen.queryByTestId("composer-unsent")).toBeNull()
    expect(box()).toHaveValue("Pay invoice 42!")
  })
})
