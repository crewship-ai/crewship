import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, cleanup, fireEvent, within } from "@testing-library/react"

import { useState } from "react"

import { CrewsPanel, usePanelUrlState } from "@/components/features/crews/crews-panel"

const NOW = Date.parse("2026-10-17T10:00:00Z")

const crews = [
  { id: "c-ops", name: "Ops", slug: "ops", icon: "server", color: "emerald" },
  { id: "c-res", name: "Research", slug: "research", icon: "search", color: "cyan" },
]
const agents = [
  { id: "a1", name: "Opsy", slug: "opsy", status: "IDLE", agent_role: "LEAD", crew_id: "c-ops" },
  { id: "a2", name: "Pager", slug: "pager", status: "IDLE", agent_role: "AGENT", crew_id: "c-ops", ephemeral: true, expires_at: "2026-10-17T10:38:00Z" },
  { id: "a3", name: "Night watch", slug: "nightwatch", status: "IDLE", agent_role: "AGENT", crew_id: "c-ops", ephemeral: true, expired_at: "2026-10-16T22:00:00Z" },
  { id: "a4", name: "Scout", slug: "scout", status: "RUNNING", agent_role: "LEAD", crew_id: "c-res" },
  { id: "a5", name: "Concierge", slug: "concierge", status: "IDLE", agent_role: "AGENT", crew_id: null },
]

type Extra = Partial<React.ComponentProps<typeof CrewsPanel>>

/** The layout owns the list state; this stands in for it. */
function Harness(props: Extra & Pick<React.ComponentProps<typeof CrewsPanel>, "onCrewSelect" | "onAgentSelect">) {
  const [state, setState] = usePanelUrlState()
  const [search, setSearch] = useState("")
  return (
    <CrewsPanel
      crews={crews}
      agents={agents}
      openCrewId={null}
      selectedCrewId={null}
      selectedAgentId={null}
      onNewCrew={vi.fn()}
      state={state}
      onStateChange={setState}
      search={search}
      onSearchChange={setSearch}
      {...props}
    />
  )
}

function renderPanel(openCrewId: string | null, extra: Extra = {}) {
  const onCrewSelect = vi.fn()
  const onAgentSelect = vi.fn()
  const onTabChange = vi.fn()
  const onBack = vi.fn()
  render(
    <Harness
      openCrewId={openCrewId}
      selectedCrewId={openCrewId}
      onCrewSelect={onCrewSelect}
      onAgentSelect={onAgentSelect}
      onTabChange={onTabChange}
      onBack={onBack}
      {...extra}
    />,
  )
  return { onCrewSelect, onAgentSelect, onTabChange, onBack }
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] })
  vi.setSystemTime(NOW)
  window.history.replaceState(null, "", "/crews")
})
afterEach(() => {
  cleanup()
  vi.useRealTimers()
})

describe("CrewsPanel · root level (Harbor 4)", () => {
  it("filters the list on the right and never repeats it: Views with counts, no crew rows", () => {
    renderPanel(null)
    expect(document.querySelector("[data-crews-level=root]")).not.toBeNull()
    expect(screen.getByTestId("crews-view-all")).toHaveTextContent("All crews")
    expect(screen.getByTestId("crews-view-all")).toHaveTextContent("2")
    expect(screen.getByTestId("crews-view-temp")).toHaveTextContent("1")
    expect(document.querySelector("[data-crew-row]")).toBeNull()
    expect(screen.queryByRole("button", { name: "Opsy" })).toBeNull()
  })

  it("the Crews | Agents switch counts agents and is written to ?list=agents", () => {
    renderPanel(null)
    fireEvent.click(screen.getByRole("radio", { name: "Agents" }))
    expect(window.location.search).toContain("list=agents")
    expect(screen.getByTestId("crews-view-all")).toHaveTextContent("All agents")
    expect(screen.getByTestId("crews-view-all")).toHaveTextContent("5")
    expect(screen.getByTestId("crews-view-working")).toHaveTextContent("1")
  })

  it("a view is written to ?status=; A–Z to ?group=name; keys 1–5 pick a view", () => {
    renderPanel(null)
    fireEvent.click(screen.getByTestId("crews-view-working"))
    expect(window.location.search).toContain("status=working")
    fireEvent.click(screen.getByRole("radio", { name: "A–Z" }))
    expect(window.location.search).toContain("group=name")
    fireEvent.keyDown(document.body, { key: "5" })
    expect(window.location.search).toContain("status=temp")
  })

  it("neutral icons: the view icons are text colour", () => {
    renderPanel(null)
    // The card's tile (as Artifacts) carries the neutral colour; the svg inherits it.
    const tile = screen.getByTestId("crews-view-needs").querySelector("[data-slot=row-tile]") as HTMLElement
    expect(tile.getAttribute("class")).toMatch(/text-muted-foreground/)
  })
})

describe("CrewsPanel · crew and agent levels", () => {
  it("an open crew is a level: ‹ Crews + its name, its sections, its agents lead first", () => {
    const { onBack, onTabChange, onAgentSelect } = renderPanel("c-ops", { tab: "team" })
    expect(screen.getByRole("heading", { name: "Ops" })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Back to Crews" }))
    expect(onBack).toHaveBeenCalled()
    expect(screen.getByTestId("crews-level-team")).toHaveAttribute("aria-pressed", "true")
    expect(screen.getByTestId("crews-level-team")).toHaveTextContent("2")
    fireEvent.click(screen.getByTestId("crews-level-env"))
    expect(onTabChange).toHaveBeenCalledWith("env")
    const names = Array.from(document.querySelectorAll("[data-crews-level=crew] [aria-label]")).map((e) => e.getAttribute("aria-label"))
    expect(names.indexOf("Opsy")).toBeLessThan(names.indexOf("Pager"))
    const opsy = screen.getByRole("button", { name: "Opsy" })
    expect(within(opsy).getByLabelText("Lead")).toBeInTheDocument()
    expect(within(screen.getByRole("button", { name: "Pager" })).getByText("38 min")).toBeInTheDocument()
    expect(within(screen.getByRole("button", { name: "Night watch" })).getByText("expired")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Scout" })).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Pager" }))
    expect(onAgentSelect).toHaveBeenCalledWith({ slug: "pager", crewSlug: "ops" })
  })

  it("an open agent is a level under its crew: ‹ Ops + its name, sections and Files", () => {
    const { onBack, onTabChange } = renderPanel("c-ops", { selectedCrewId: "c-ops", selectedAgentId: "a1" })
    expect(document.querySelector("[data-crews-level=agent]")).not.toBeNull()
    expect(screen.getByRole("heading", { name: "Opsy" })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Back to Ops" }))
    expect(onBack).toHaveBeenCalled()
    // Files is a section of the agent (Harbor 4), right after Overview, not a jump to the dock.
    fireEvent.click(screen.getByTestId("crews-level-files"))
    expect(onTabChange).toHaveBeenCalledWith("files")
    fireEvent.click(screen.getByTestId("crews-level-persona"))
    expect(onTabChange).toHaveBeenCalledWith("persona")
  })
})
