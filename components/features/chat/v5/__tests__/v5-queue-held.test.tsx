import { render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

import { V5Queue, queueStatusText } from "../composer/v5-queue"
import { V5RunHeldContext } from "../composer/run-held"
import { parseQueueState, type ChatQueueState } from "@/lib/chat-v5-api"

const item = { id: "q1", chatId: "c1", userId: "u1", content: "Then the totals", attachments: [], position: 1, state: "queued", createdAt: new Date(0) }
const queue = (over: Partial<ChatQueueState> = {}): ChatQueueState =>
  ({ chatId: "c1", items: [item], paused: false, credentialWaits: [], ...over }) as ChatQueueState

function renderQueue(state: ChatQueueState) {
  return render(<V5Queue state={state} userId="u1" agentName="Sam" onRemove={vi.fn()} onSendNow={vi.fn()} />)
}

describe("the queue says why queued messages wait (held_reason)", () => {
  it("reads held_reason from queue_updated and drops an empty one", () => {
    expect(parseQueueState({ chat_id: "c1", items: [], held_reason: "model_credential_missing" })?.heldReason).toBe("model_credential_missing")
    expect(parseQueueState({ chat_id: "c1", items: [] })).not.toHaveProperty("heldReason")
  })

  it("a missing model credential: waits for the credential, starts on its own, no Send now", () => {
    renderQueue(queue({ heldReason: "model_credential_missing" }))
    const status = screen.getByRole("status")
    expect(status).toHaveTextContent("Waiting for a model credential: these start on their own once one is added, in this order.")
    const region = screen.getByRole("region", { name: "Queued messages" })
    expect(region).toHaveAccessibleDescription(status.textContent ?? "")
    expect(region).toHaveAttribute("data-held-reason", "model_credential_missing")
    expect(screen.queryByRole("button", { name: /send now/i })).toBeNull()
  })

  it.each([
    ["crew_capacity", "Waiting for a free place in the crew"],
    ["server_capacity", "Waiting for a free place on the server"],
  ])("%s does not blame the agent", (heldReason, text) => {
    renderQueue(queue({ heldReason }))
    expect(screen.getByRole("status")).toHaveTextContent(text)
    expect(screen.getByRole("status")).not.toHaveTextContent("Sam")
  })

  it("an unknown reason reads as waiting for the agent and wins over the run preflight", () => {
    render(<V5RunHeldContext.Provider value="budget_reached"><V5Queue state={queue({ heldReason: "something_new" })} userId="u1" agentName="Sam" onRemove={vi.fn()} onSendNow={vi.fn()} /></V5RunHeldContext.Provider>)
    expect(screen.getByRole("status")).toHaveTextContent("Waiting for Sam: these start on their own once Sam can run, in this order.")
  })

  it("a paused queue asks for Send now and ignores held_reason", () => {
    renderQueue(queue({ paused: true, heldReason: "model_credential_missing", items: [{ ...item, state: "paused" }] as ChatQueueState["items"] }))
    expect(screen.getByRole("status")).toHaveTextContent("Paused: these wait until you send one now.")
    expect(screen.getByRole("region", { name: "Queued messages" })).not.toHaveAttribute("data-held-reason")
    expect(screen.getByRole("button", { name: /send now/i })).toBeInTheDocument()
  })

  const wait = { chatId: "c1", messageId: "m1", userId: "u1", agentId: "a1", provider: "", state: "waiting", createdAt: new Date(0) } as const

  it("reads the messages that wait for a run place, apart from those without a model credential", () => {
    const state = parseQueueState({ chat_id: "c1", items: [], place_waits: [{ chat_id: "c1", message_id: "m1", user_id: "u1", agent_id: "a1", state: "waiting" }] })
    expect(state?.placeWaits).toMatchObject([{ messageId: "m1", userId: "u1", state: "waiting" }])
    expect(state?.credentialWaits).toEqual([])
    expect(parseQueueState({ chat_id: "c1", items: [] })).not.toHaveProperty("placeWaits")
  })

  it("a waiting message comes before the queue, with Remove for its author only", () => {
    const onRemove = vi.fn()
    const view = (userId: string) => <V5Queue state={queue({ placeWaits: [wait] })} userId={userId} agentName="Sam"
      messageText={(id) => (id === "m1" ? "First question" : undefined)} onRemove={onRemove} onSendNow={vi.fn()} onEdit={vi.fn()} />
    const { rerender } = render(view("u1"))
    expect(screen.getAllByTestId("v5-queue-item").map((row) => row.textContent)).toEqual([expect.stringContaining("First question"), expect.stringContaining("Then the totals")])
    expect(screen.queryByRole("button", { name: "Edit queued message: First question" })).toBeNull()
    expect(screen.getByRole("status")).toHaveTextContent("These start on their own once they can run, in this order.")
    screen.getByRole("button", { name: "Remove queued message: First question" }).click()
    expect(onRemove).toHaveBeenCalledWith("m1")
    rerender(view("u2"))
    expect(screen.queryByRole("button", { name: /Remove/ })).toBeNull()
  })

  it("a waiting message that starts is a run, not a queue entry", () => {
    renderQueue(queue({ items: [], placeWaits: [{ ...wait, state: "starting" }] }))
    expect(screen.queryByTestId("v5-queue")).toBeNull()
  })

  it("an ordinary queue starts on its own and promises nothing about restarts", () => {
    // A restart pauses a queue that waited for the chat's own reply; the
    // server then sends paused, so this text must not claim it survives one.
    expect(queueStatusText({ paused: false }, null, "Sam")).toBe("Runs after Sam finishes, in this order. They start on their own.")
    expect(queueStatusText({ paused: false }, null, "Sam")).not.toMatch(/restart/)
    expect(queueStatusText({ paused: false }, null, " ")).toContain("Runs after the agent finishes")
  })
})
