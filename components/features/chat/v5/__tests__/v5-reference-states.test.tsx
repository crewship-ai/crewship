import { render, screen } from "@testing-library/react"
import { describe, expect, it } from "vitest"
import { interruptedCauseText, V5InterruptedBlock } from "../states/v5-run-states"
import { summaryDividerNote, V5SummaryDivider } from "../thread/v5-summary-divider"
import { routineOriginOf, routineStartLabel, V5RoutineOriginLine } from "../thread/v5-routine-origin"
import { V5ThreadHeader } from "../thread/v5-thread-header"
import { V5ResultCard } from "../cards/result-card"
import { runStateView } from "@/hooks/use-run-state"
import { parseChatRunState } from "@/lib/chat-run-state"

const now = new Date(2026, 11, 3, 15, 0)
const today1014 = new Date(2026, 11, 3, 10, 14).toISOString()

describe("V11 interrupted block (reference 04)", () => {
  it("parses the server's optional cause and time and carries them to the view", () => {
    const state = parseChatRunState({ status: "interrupted", partial_saved: true, interrupt_cause: "server_restart", interrupted_at: today1014 })
    expect(state).toMatchObject({ interruptCause: "server_restart", interruptedAt: today1014 })
    expect(runStateView({ runState: state, agentName: "Scout" })).toMatchObject({ kind: "interrupted", cause: "server_restart", at: today1014 })
    const bare = parseChatRunState({ status: "interrupted", interrupted_at: "not a time" })
    expect(bare?.interruptedAt).toBeUndefined()
    expect(bare?.interruptCause).toBeUndefined()
  })

  it("says what happened and when", () => {
    expect(interruptedCauseText({ cause: "server_restart", at: today1014, agentName: "Scout", now })).toBe("Crewship restarted at 10:14 before Scout finished.")
    expect(interruptedCauseText({ cause: "timeout", now })).toBe("The run reached its time limit.")
    expect(interruptedCauseText({ cause: "something_new", at: today1014, agentName: "Scout", now })).toBe("The run stopped at 10:14 before Scout finished.")
    expect(interruptedCauseText({ agentName: "Scout", now })).toBeNull()
    expect(interruptedCauseText({ cause: "server_restart", at: new Date(2026, 11, 1, 9, 5).toISOString(), agentName: "Scout", now })).toBe("Crewship restarted at 1 Dec, 09:05 before Scout finished.")
  })

  it("renders the cause with the saved note, and falls back to the generic sentence without one", () => {
    const { rerender } = render(<V5InterruptedBlock agentName="Scout" partialSaved cause="server_restart" at={new Date().toISOString()} />)
    const block = screen.getByTestId("v5-interrupted")
    expect(block).toHaveTextContent("This reply was interrupted.")
    expect(block).toHaveTextContent(/Crewship restarted at \d\d:\d\d before Scout finished\. Everything above is saved\./)
    rerender(<V5InterruptedBlock agentName="Scout" />)
    expect(screen.getByTestId("v5-interrupted")).toHaveTextContent("This reply was interrupted before Scout finished.")
  })
})

describe("V13 summary divider second sentence (reference 04)", () => {
  it("explains that nothing is lost", () => {
    expect(summaryDividerNote("Scout")).toBe("The full messages stay in the history. Scout works from this summary to keep each reply fast and cheap.")
    render(<V5SummaryDivider target={{ agentId: "a", chatId: "c", workspaceId: "w" }} report={{ summarized: true, summary_available: false, summarized_messages: 4, dropped_messages: 0 } as never} agentName="Scout" />)
    expect(screen.getByTestId("v5-summary-note")).toHaveTextContent("Scout works from this summary")
  })
})

describe("Routine sessions (reference 05)", () => {
  it("reads the routine from the persisted source or the server's routine fields, never the title", () => {
    const row = { id: "c", title: "Weekly scan #20", status: "active", message_count: 3, started_at: "2026-11-30T08:00:00Z" }
    expect(routineOriginOf(row)).toBeNull()
    expect(routineOriginOf({ ...row, source: { kind: "issue", id: "i", name: "Bug" } })).toBeNull()
    expect(routineOriginOf({ ...row, source: { kind: "routine", id: "r", name: "Weekly scan" } })).toEqual({ name: "Weekly scan", startedAt: "2026-11-30T08:00:00Z" })
    expect(routineOriginOf({ ...row, routine_name: "Weekly scan", routine_started_at: "2026-11-30T08:01:00Z" })).toEqual({ name: "Weekly scan", startedAt: "2026-11-30T08:01:00Z" })
  })

  it("says Started by the routine, with the weekday this week", () => {
    expect(routineStartLabel(new Date(2026, 10, 30, 8, 0).toISOString(), now)).toBe("Mon 8:00")
    expect(routineStartLabel(new Date(2026, 11, 3, 8, 0).toISOString(), now)).toBe("8:00")
    render(<V5RoutineOriginLine origin={{ name: "Weekly scan", startedAt: new Date(2026, 10, 30, 8, 0).toISOString() }} now={now} />)
    expect(screen.getByTestId("v5-routine-origin")).toHaveTextContent("Started by the routine Weekly scan · Mon 8:00")
  })
})

describe("Missing credential header (reference 07)", () => {
  const agent = { id: "a", name: "Order review clerk", slug: "clerk", crew: { name: "Order approvals", slug: "orders" } }
  it("says Can't run in red while a run is held, Working wins while it answers", () => {
    const { rerender } = render(<V5ThreadHeader agent={agent as never} sessionTitle="Confirm" cannotRun />)
    const status = screen.getByTestId("v5-header-status")
    expect(status).toHaveTextContent("Can’t run")
    expect(status).toHaveClass("text-destructive")
    expect(screen.getByTestId("v5-header-blocked-dot")).toBeInTheDocument()
    rerender(<V5ThreadHeader agent={agent as never} sessionTitle="Confirm" />)
    expect(screen.getByTestId("v5-header-status")).toHaveTextContent("Order approvals")
    expect(screen.queryByTestId("v5-header-blocked-dot")).toBeNull()
  })
})

describe("K6 result card thumbnail (reference 09)", () => {
  it("draws a decorative page beside the title, saved and drafting", () => {
    const { rerender } = render(<V5ResultCard title="Overdue loans report" version={1} />)
    expect(screen.getByTestId("v5-result-thumb")).toHaveAttribute("aria-hidden", "true")
    expect(screen.getByTestId("v5-result-card")).toHaveTextContent("Overdue loans report")
    rerender(<V5ResultCard title="Draft" drafting />)
    expect(screen.getByTestId("v5-result-thumb")).toBeInTheDocument()
  })
})
