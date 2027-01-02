import { describe, it, expect, vi, afterEach } from "vitest"
import { render, screen, cleanup, fireEvent, within } from "@testing-library/react"

import { CrewsRootList } from "@/components/features/crews/crews-root-list"
import { buildPanel, type PanelState } from "@/components/features/crews/crews-panel-model"

const crews = [
  { id: "c-ops", name: "Ops", slug: "ops", icon: "server", color: "#2E8B4E", description: "Certificates and deploys" },
  { id: "c-res", name: "Research", slug: "research", icon: "search", color: "#0F8C8C", description: "Web research" },
]
const agents = [
  { id: "a1", name: "Opsy", slug: "opsy", status: "ERROR", agent_role: "LEAD", crew_id: "c-ops", llm_model: "claude-sonnet-4-5" },
  { id: "a4", name: "Scout", slug: "scout", status: "RUNNING", agent_role: "LEAD", crew_id: "c-res" },
  { id: "a5", name: "Concierge", slug: "concierge", status: "IDLE", agent_role: "AGENT", crew_id: null },
]

function renderList(state: Partial<PanelState> = {}, search = "") {
  const full: PanelState = { view: "all", group: "status", list: "crews", ...state }
  const onOpenCrew = vi.fn()
  const onOpenAgent = vi.fn()
  const onClear = vi.fn()
  render(
    <CrewsRootList
      model={buildPanel({ crews, agents, state: full, search })}
      list={full.list}
      crews={crews}
      onOpenCrew={onOpenCrew}
      onOpenAgent={onOpenAgent}
      onClear={onClear}
      filtered={search !== "" || full.view !== "all"}
    />,
  )
  return { onOpenCrew, onOpenAgent, onClear }
}

afterEach(cleanup)

describe("CrewsRootList (Harbor 4 first list)", () => {
  it("crews are quiet rows grouped by status: dot · name · reason · lead · size; no heading of its own", () => {
    renderList()
    expect(screen.queryByRole("heading")).toBeNull()
    const groups = Array.from(document.querySelectorAll("[data-group]")).map((g) => g.getAttribute("data-group"))
    expect(groups).toEqual(["needs", "working", "unassigned"])
    const ops = screen.getByRole("button", { name: /Ops/ })
    expect(ops).toHaveTextContent("1 thing needs you")
    expect(ops).toHaveTextContent("Lead · Opsy")
    expect(ops).toHaveTextContent("1 agent")
    expect(screen.getByRole("button", { name: /Research/ })).toHaveTextContent("Scout working")
  })

  it("the detail opens under the row, one at a time, with Open as the main action", () => {
    const { onOpenCrew, onOpenAgent } = renderList()
    fireEvent.click(screen.getByRole("button", { name: /Ops/ }))
    const detail = document.querySelector("[data-slot=quiet-row-detail]") as HTMLElement
    expect(within(detail).getByText("Certificates and deploys")).toBeInTheDocument()
    expect(within(detail).getByRole("link", { name: /Chat with Opsy/ })).toHaveAttribute("href", "/chat/opsy")
    fireEvent.click(within(detail).getByRole("button", { name: /Opsy/ }))
    expect(onOpenAgent).toHaveBeenCalledWith({ slug: "opsy", crewSlug: "ops" })
    fireEvent.click(within(detail).getByRole("button", { name: "Open Ops" }))
    expect(onOpenCrew).toHaveBeenCalledWith("ops")
    fireEvent.click(screen.getByRole("button", { name: /Research/ }))
    expect(document.querySelectorAll("[data-slot=quiet-row-detail]")).toHaveLength(1)
    expect(screen.queryByRole("button", { name: "Open Ops" })).toBeNull()
  })

  it("the Agents list shows every agent with its crew, and opens one from its detail", () => {
    const { onOpenAgent, onOpenCrew } = renderList({ list: "agents" })
    expect(document.querySelector("[data-list=agents]")).not.toBeNull()
    expect(screen.getByRole("button", { name: /Concierge/ })).toHaveTextContent("Without a crew")
    fireEvent.click(screen.getByRole("button", { name: /Opsy/ }))
    expect(screen.getByText("Needs you · error")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Ops" }))
    expect(onOpenCrew).toHaveBeenCalledWith("ops")
    fireEvent.click(screen.getByRole("button", { name: "Open Opsy" }))
    expect(onOpenAgent).toHaveBeenCalledWith({ slug: "opsy", crewSlug: "ops" })
  })

  it("an empty filtered list says so and offers Clear", () => {
    const { onClear } = renderList({}, "zzz")
    expect(screen.getByText("No crews match")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Clear" }))
    expect(onClear).toHaveBeenCalled()
  })
})
