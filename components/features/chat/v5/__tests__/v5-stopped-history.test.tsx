import { act, render, screen, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const socket = vi.hoisted(() => ({ message: (_value: unknown) => {} }))
vi.mock("@/hooks/use-websocket", () => ({
  useWebSocket: (options: { onMessage: (value: unknown) => void }) => {
    socket.message = options.onMessage
    return { status: "connected", send: vi.fn(), disconnect: vi.fn(), reconnect: vi.fn() }
  },
  encodedByteLength: (s: string) => new TextEncoder().encode(s).length,
  WS_MAX_OUTBOUND_FRAME_BYTES: 65536,
}))
vi.mock("@/components/ai-elements/message", () => ({ MessageResponse: ({ children }: { children: string }) => <div>{children}</div> }))
vi.mock("@/hooks/use-smooth-text", () => ({ useSmoothText: (text: string) => text }))
vi.mock("../../artifact-context/sheet/sheet-run-audit", () => ({ useSheetRunAudit: () => [] }))
vi.mock("../../artifact/inline-run-images", () => ({ InlineRunImages: () => null }))
vi.mock("../thread/v5-run-files", () => ({ V5RunFiles: () => null }))
vi.mock("../../messages/message-sheets", () => ({ MessageSheets: () => null }))
vi.mock("../thread/v5-turn-actions", () => ({ V5TurnActions: () => null }))

import { messagesToTurns, useChat, type ChatMessage } from "@/hooks/use-chat"
import { useRunState } from "@/hooks/use-run-state"
import { V5Turn } from "../thread/v5-turn"
import { isStoppedTurn } from "../thread/v5-turn-model"

const at = (second: number) => new Date(Date.UTC(2026, 11, 28, 10, 0, second))
const asked: ChatMessage = { id: "u1", role: "user", content: "Question", timestamp: at(1) }
// As the server stores it: no words, no parts.
const stopped: ChatMessage = { id: "a1", role: "assistant", content: "", runId: "r1", metadata: { interrupted: true }, timestamp: at(2) }
const next: ChatMessage = { id: "u2", role: "user", content: "Next", timestamp: at(3) }
const answered: ChatMessage = { id: "a2", role: "assistant", content: "Answer to the next", runId: "r2", parts: [{ type: "text", content: "Answer to the next" }], timestamp: at(4) }

let chat: ReturnType<typeof useChat>
function Thread() {
  chat = useChat({ wsUrl: "ws://test", getToken: async () => "token", sessionId: "s", currentUserId: "me" })
  const runView = useRunState({ runState: chat.runState, isStreaming: chat.isStreaming, agentName: "Ledger" })
  return <>{chat.turns.map((turn, i) => (
    <section key={turn.id} aria-label={turn.role}>
      <V5Turn turn={turn} isLast={i === chat.turns.length - 1} runView={runView} agentId="a1" agentName="Ledger" chatId="s" executionProfile="trusted" onCopy={async () => true} />
    </section>
  ))}</>
}
const event = (type: string, content = "", metadata: Record<string, unknown> = {}) =>
  act(() => socket.message({ type: "chat_event", channel: "session:s", payload: { type, content, metadata } }))
/** For each reply on the page: whether it says Stopped. */
const marks = () => screen.queryAllByRole("region", { name: "assistant" }).map(reply => within(reply).queryByText("Stopped") !== null)

beforeEach(() => {
  vi.stubGlobal("requestAnimationFrame", vi.fn(() => 1))
  vi.stubGlobal("cancelAnimationFrame", vi.fn())
})
afterEach(() => { vi.unstubAllGlobals() })

describe("a reply stopped before its first word", () => {
  it("says Stopped live, after the next message, when the history is read again and after a reload", () => {
    const page = render(<Thread />)
    act(() => chat.loadHistory([asked], { revision: 1 }))
    event("status", "Starting the container")
    event("message_saved", "", { message_id: "a1", run_id: "r1", interrupted: true, revision: 2 })
    event("done")
    expect(marks()).toEqual([true])

    event("user_message", "Next", { author_user_id: "mate", message_id: "u2" })
    event("text", "Answer to the next")
    event("done", "", { message_id: "a2" })
    expect(marks()).toEqual([true, false])
    // What the page reads after a reply that it had to catch up with.
    act(() => chat.loadHistory([asked, stopped, next, answered], { revision: 4, runState: { status: "completed", revision: 4, partialSaved: false } }))
    expect(marks()).toEqual([true, false])

    page.unmount()
    render(<Thread />)
    expect(marks()).toEqual([])
    act(() => chat.loadHistory([asked, stopped, next, answered], { revision: 4, runState: { status: "completed", revision: 4, partialSaved: false } }))
    expect(marks()).toEqual([true, false])
    expect(screen.getByText("Answer to the next")).toBeInTheDocument()
  })
})

describe("the stopped mark of stored replies", () => {
  const legacy = (id: string, extra: Partial<ChatMessage> = {}): ChatMessage => ({ id, role: "assistant", content: id, timestamp: at(5), ...extra })
  const interrupted = { interrupted: true }
  it.each<[string, ChatMessage[], boolean[]]>([
    ["an empty reply nobody stopped", [asked, { ...stopped, metadata: undefined }, next], [false]],
    ["a stop before the run had a number, then a reply", [asked, { ...stopped, runId: undefined }, legacy("later")], [true, false]],
    ["a reply, then a stop before the run had a number", [asked, legacy("earlier"), { ...stopped, runId: undefined }], [false, true]],
    ["a stopped reply next to one of another run", [asked, legacy("earlier", { runId: "r0" }), stopped, answered], [false, true, false]],
    ["the stopped end of a reply saved in pieces", [asked, legacy("piece", { runId: "r1" }), { ...stopped, metadata: interrupted }], [true]],
  ])("%s", (_name, messages, want) => {
    expect(messagesToTurns(messages).filter(turn => turn.role === "assistant").map(isStoppedTurn)).toEqual(want)
  })
})
