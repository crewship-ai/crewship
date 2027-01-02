import { describe, expect, it, vi } from "vitest"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { SkillsExplorer } from "@/components/features/skills/skills-explorer"
import { EMPTY_SKILL_FILTERS, type SkillFilters, type SkillRow, type SkillsAgent, type SkillsCrew } from "@/components/features/skills/skills-model"

vi.mock("@/components/ui/agent-avatar", () => ({ AgentAvatar: () => <span /> }))

const crews: SkillsCrew[] = [
  { id: "c-ops", slug: "ops", name: "Operations", color: "cyan", icon: "server" },
  { id: "c-sales", slug: "sales", name: "Sales", color: "blue", icon: "users" },
]
const agents: SkillsAgent[] = [
  { id: "a-riley", slug: "riley", name: "Riley", crew_id: "c-ops" },
  { id: "a-jamie", slug: "jamie", name: "Jamie", crew_id: "c-sales" },
]
const holder = (id: string, slug: string, crew: string) => ({
  agent_id: id, agent_slug: slug, agent_name: slug, avatar_seed: null, avatar_style: null, crew_id: crew, crew_slug: crew,
  crew_name: crew, crew_color: null, crew_icon: null, crew_avatar_style: null, missing_credentials: [],
})
const base = { name: "", display_name: null, description: null, version: null, author: null, source: "BUNDLED", icon: null, scan_status: "CLEAN", verification: "VERIFIED" }
const skills: SkillRow[] = [
  { ...base, id: "s1", slug: "s1", category: "CODING", installed_on: [holder("a-riley", "riley", "c-ops"), holder("a-jamie", "jamie", "c-sales")] },
  { ...base, id: "s2", slug: "s2", category: "DEVOPS", source: "CUSTOM", homepage: "https://github.com/acme/skills", installed_on: [holder("a-riley", "riley", "c-ops")] },
  { ...base, id: "s3", slug: "s3", category: "DESIGN", installed_on: [] },
]

function renderExplorer(over: Partial<SkillFilters> = {}, canReview = true) {
  const onChange = vi.fn()
  render(<SkillsExplorer skills={skills} agents={agents} crews={crews} proposedCount={1} canReview={canReview} filters={{ ...EMPTY_SKILL_FILTERS, ...over }} onChange={onChange} />)
  return onChange
}

/** The panel toolbar's Filter button opens the facets under it (v67 pk-f). */
function openFilter() {
  fireEvent.click(screen.getByRole("button", { name: /^Filter/ }))
}

describe("SkillsExplorer", () => {
  // PAR-073: v67's panel toolbar is search + Filter + collapse; the facets sit
  // behind Filter and the active choices show as chips while it is closed.
  it("PAR-073 keeps the facets behind a Filter button in the toolbar", () => {
    renderExplorer({ trust: "verified" })
    const filter = screen.getByRole("button", { name: /^Filter/ })
    expect(filter).toHaveAttribute("aria-expanded", "false")
    expect(filter.textContent).toContain("1")
    expect(screen.queryByText("Domain")).not.toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Remove filter Verified" })).toBeInTheDocument()
    fireEvent.click(filter)
    expect(filter).toHaveAttribute("aria-expanded", "true")
    expect(screen.getByText("Domain")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Remove filter Verified" })).not.toBeInTheDocument()
  })

  it("lists the v67 views with counts, Proposed only for reviewers", () => {
    renderExplorer()
    const views = screen.getByRole("tablist", { name: "Skills" })
    expect(views.textContent).toMatch(/Library3On agents2Not on any agent1Needs attention0Proposed by agents1Archived0/)
    cleanup()
    renderExplorer({}, false)
    expect(screen.queryByText("Proposed by agents")).not.toBeInTheDocument()
  })

  it("each view advertises its 1–6 key, numbered by what the viewer sees", () => {
    renderExplorer()
    const expected = ["Library", "On agents", "Not on any agent", "Needs attention", "Proposed by agents", "Archived"]
    expected.forEach((label, i) => {
      // The hint belongs to the row you press, not to the text inside it.
      const hint = screen.getByRole("tab", { name: new RegExp(`^${label}`) })
      expect(hint).toHaveAttribute("data-testid", expect.stringMatching(/^skills-view-/))
      expect(hint).toHaveAttribute("title", `${label} · ${i + 1}`)
      expect(hint).toHaveAttribute("aria-keyshortcuts", String(i + 1))
    })
    cleanup()
    // Without Proposed the keys close up, as the keyboard handler does.
    renderExplorer({}, false)
    const archived = screen.getByRole("tab", { name: /^Archived/ })
    expect(archived).toHaveAttribute("title", "Archived · 5")
    expect(archived).toHaveAttribute("aria-keyshortcuts", "5")
  })

  it("orders the panel: the views' card, then active filters, then the facets", () => {
    renderExplorer({ agentId: "a-riley" })
    // The section's card comes first (Harbor 4, as Artifacts).
    expect((document.body.textContent ?? "").indexOf("Archived")).toBeLessThan((document.body.textContent ?? "").indexOf("Agent: Riley"))
    openFilter()
    const text = document.body.textContent ?? ""
    expect(text.indexOf("Archived")).toBeLessThan(text.indexOf("Source"))
    for (const facet of ["Source", "Domain", "Trust", "Status", "Used by crew"]) expect(screen.getByText(facet)).toBeInTheDocument()
    expect(screen.queryByText("Crews & agents")).not.toBeInTheDocument()
    expect(screen.queryByText("Folders")).not.toBeInTheDocument()
  })

  it("the agent chip removes the agent filter", () => {
    const onChange = renderExplorer({ agentId: "a-riley" })
    fireEvent.click(screen.getByRole("button", { name: "Remove filter Agent: Riley" }))
    expect(onChange).toHaveBeenCalledWith({ agentId: null })
  })

  it("a facet picks one value and picking it again clears it", () => {
    const onChange = renderExplorer({ crewId: "c-ops" })
    openFilter()
    // A facet with a pick starts open.
    fireEvent.click(screen.getByTestId("skills-crew-ops"))
    expect(onChange).toHaveBeenLastCalledWith({ crewId: null })
    fireEvent.click(screen.getByTestId("skills-crew-sales"))
    expect(onChange).toHaveBeenLastCalledWith({ crewId: "c-sales" })
  })

  it("Source shows where skills come from", () => {
    renderExplorer({ source: "acme/skills" })
    openFilter()
    // The facet row; the active chip gives way to the open block (v67).
    expect(screen.getAllByText("acme/skills")).toHaveLength(1)
    expect(screen.getByText("Crewship built-in")).toBeInTheDocument()
  })
})

// Harbor 4: the panel is a stack. The root names the section; an open skill
// is the next level with its sections and the list's other skills.
describe("SkillsExplorer levels (Harbor 4)", () => {
  it("the root is the Skills level and its view icons are neutral", () => {
    renderExplorer()
    expect(screen.getByRole("heading", { level: 2, name: "Skills" })).toBeInTheDocument()
    expect(document.querySelector('[data-testid="skills-view-attention"] svg')).not.toHaveClass("text-warn")
    expect(screen.queryByRole("button", { name: /^Back to/ })).not.toBeInTheDocument()
  })

  it("an open skill is a level: back to its list, its sections, then the list's other skills", () => {
    const onTab = vi.fn(), onBack = vi.fn(), onOpen = vi.fn()
    render(
      <SkillsExplorer
        skills={skills}
        agents={agents}
        crews={crews}
        proposedCount={0}
        canReview
        filters={EMPTY_SKILL_FILTERS}
        onChange={vi.fn()}
        skillOpen
        level={{ skill: skills[0], listLabel: "Coding", siblings: skills, tab: "overview", onTab, onBack, onOpen }}
      />,
    )
    expect(screen.getByRole("heading", { level: 2, name: "s1" })).toBeInTheDocument()
    // Rule 5: the source mark is a neutral tile, not the coloured icon tile.
    expect(document.querySelector("[data-skills-level=skill] [data-source-kind]")).not.toHaveClass("icon-tile")
    expect(screen.queryByRole("navigation", { name: "Skill views" })).not.toBeInTheDocument()
    const sections = screen.getByRole("group", { name: "s1 sections" })
    expect(sections.textContent).toContain("Overview")
    expect(screen.getByTestId("skills-level-used").textContent).toContain("2")
    fireEvent.click(screen.getByTestId("skills-level-md"))
    expect(onTab).toHaveBeenCalledWith("md")
    const list = screen.getByRole("navigation", { name: "Skills in Coding" })
    expect(list.querySelector("[aria-current=page]")?.textContent).toContain("s1")
    fireEvent.click(screen.getByText("s3"))
    expect(onOpen).toHaveBeenCalledWith("s3")
    fireEvent.click(screen.getByRole("button", { name: "Back to Coding" }))
    expect(onBack).toHaveBeenCalled()
  })
})
