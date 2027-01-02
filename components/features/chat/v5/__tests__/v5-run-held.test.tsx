import { render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

import { V5Queue } from "../composer/v5-queue"
import { V5RunHeldContext } from "../composer/run-held"
import { agentStatus, threadSubtitle, AGENT_STATUS_TEXT } from "../list/thread-status"
import type { ChatTreeThread } from "@/components/features/chat/chat-tree-data"
import type { ChatQueueState } from "@/lib/chat-v5-api"

const state = { paused: false, items: [{ id: "q1", userId: "u1", content: "Then the totals", state: "queued" }] } as unknown as ChatQueueState
const thread = { id: "t1", title: "Overdue loans", started_at: "2026-12-03T08:00:00", last_activity_at: "2026-12-03T08:00:00" } as ChatTreeThread

describe("a run the preflight holds (owner, 3 Dec)", () => {
  it("the queue promises a run once the agent can run, not after it finishes", () => {
    const { rerender } = render(<V5Queue state={state} userId="u1" agentName="Sam" onRemove={vi.fn()} onSendNow={vi.fn()} />)
    expect(screen.getByTestId("v5-queue")).toHaveTextContent("Runs after Sam finishes, in this order.")
    rerender(<V5RunHeldContext.Provider value="missing_credential"><V5Queue state={state} userId="u1" agentName="Sam" onRemove={vi.fn()} onSendNow={vi.fn()} /></V5RunHeldContext.Provider>)
    expect(screen.getByTestId("v5-queue")).toHaveTextContent("Runs once Sam can run, in this order.")
  })

  it("the list row says why instead of Working…, without the pulse, even while the server reports running", () => {
    const held = threadSubtitle({ ...thread, running: true } as ChatTreeThread, { live: true, state: { kind: "held", reason: "missing_credential" }, now: Date.parse("2026-12-03T09:00:00") })
    expect(held).toMatchObject({ text: "Can't run · no model credential", tone: "attention", pulse: false })
    expect(threadSubtitle(thread, { live: false, state: { kind: "held", reason: "budget_reached" }, now: Date.now() }).text).toBe("Can't run · budget reached")
  })

  it("the agent is held, not running, while one of its sessions is held", () => {
    expect(agentStatus("RUNNING", [thread], { t1: { kind: "held", reason: "missing_credential" } })).toBe("held")
    expect(agentStatus("RUNNING", [thread], {})).toBe("running")
    expect(AGENT_STATUS_TEXT.held).toBe("Can't run")
  })
})
