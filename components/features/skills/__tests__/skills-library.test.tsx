import { describe, expect, it, vi } from "vitest"
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react"
import { SkillsLibrary, type SkillsLibraryProps } from "@/components/features/skills/skills-library"
import type { SkillRow } from "@/components/features/skills/skills-model"

vi.mock("@/components/ui/agent-avatar", () => ({ AgentAvatar: () => <span /> }))

const skill = (i: number): SkillRow => ({
  id: `s${i}`, name: `skill-${String(i).padStart(3, "0")}`, slug: `skill-${i}`, display_name: null, description: `does ${i}`, version: null,
  author: null, category: i % 2 ? "CODING" : "DATA", source: "BUNDLED", icon: null, scan_status: "CLEAN", verification: "VERIFIED",
  usage: { uses_7d: i, errors_7d: 0, uses_total: i, last_used_at: null },
})
const rows = Array.from({ length: 120 }, (_, i) => skill(i))

function renderLib(over: Partial<SkillsLibraryProps> = {}) {
  const props: SkillsLibraryProps = {
    rows, sort: "used", group: "none", onSort: vi.fn(), onGroup: vi.fn(), onOpen: vi.fn(), onShowGroup: vi.fn(),
    canGive: true, onGiveToCrew: vi.fn(), phone: false, ...over,
  }
  render(<SkillsLibrary {...props} />)
  return props
}

const items = () => document.querySelectorAll("[data-slot=quiet-row]")

describe("SkillsLibrary", () => {
  it("sort and group keep URL; 50 rows then more on scroll", () => {
    const p = renderLib()
    expect(items()).toHaveLength(50)
    expect(screen.getByText("Showing 50 of 120")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Load 50 more" }))
    expect(items()).toHaveLength(100)
    fireEvent.click(screen.getByRole("radio", { name: "Name" }))
    expect(p.onSort).toHaveBeenCalledWith("name")
    fireEvent.click(screen.getByRole("radio", { name: "Domain" }))
    expect(p.onGroup).toHaveBeenCalledWith("domain")
  })

  it("counts the list only while something narrows it; the panel counts the view", () => {
    renderLib({ showCount: false })
    expect(screen.queryByText("120 skills")).not.toBeInTheDocument()
    cleanup()
    renderLib({ showCount: true })
    expect(screen.getByText("120 skills")).toBeInTheDocument()
  })

  it("is a list of quiet rows, not a table: name · when to use it · who has it · uses", () => {
    renderLib()
    expect(screen.queryByRole("table")).not.toBeInTheDocument()
    const row = screen.getByRole("button", { name: /skill-119/ })
    expect(row).toHaveAttribute("aria-expanded", "false")
    expect(row.textContent).toContain("does 119")
    expect(row.textContent).toContain("Not on any agent")
    expect(row.textContent).toContain("119 uses")
  })

  it("opens the detail under the row, one at a time, with Open and Give to agents", () => {
    const p = renderLib()
    fireEvent.click(screen.getByRole("button", { name: /skill-119/ }))
    const detail = screen.getByRole("region", { name: "skill-119" })
    expect(detail.textContent).toContain("Crewship built-in · Coding · Verified")
    fireEvent.click(within(detail).getByRole("button", { name: "Open" }))
    expect(p.onOpen).toHaveBeenCalledWith("s119")
    fireEvent.click(within(detail).getByRole("button", { name: "Give to agents" }))
    expect(p.onGiveToCrew).toHaveBeenCalledWith([expect.objectContaining({ id: "s119" })])
    fireEvent.click(screen.getByRole("button", { name: /skill-118/ }))
    expect(screen.queryByRole("region", { name: "skill-119" })).not.toBeInTheDocument()
    expect(screen.getByRole("region", { name: "skill-118" })).toBeInTheDocument()
  })

  it("a flagged skill wears the problem dot and says why under the row; members get no Give", () => {
    const flagged = { ...skill(7), scan_status: "FLAGGED", description_quality: "Asks to send files out" }
    renderLib({ rows: [flagged], canGive: false })
    const row = screen.getByRole("button", { name: /skill-007/ })
    expect(row.textContent).toContain("Problem")
    fireEvent.click(row)
    const detail = screen.getByRole("region", { name: "skill-007" })
    expect(detail.textContent).toContain("Flagged by the scan")
    expect(within(detail).queryByRole("button", { name: "Give to agents" })).not.toBeInTheDocument()
  })

  it("groups under a quiet heading with a count and Show all", () => {
    const p = renderLib({ group: "domain" })
    expect(screen.getByRole("region", { name: "Coding · 60" })).toBeInTheDocument()
    fireEvent.click(screen.getAllByRole("button", { name: /Show all 60 in/ })[0])
    expect(p.onShowGroup).toHaveBeenCalledWith("domain", expect.any(String))
  })

  it("bulk bar offers Give to crew only", () => {
    const p = renderLib()
    fireEvent.click(screen.getByRole("checkbox", { name: "Select skill-119" }))
    const bar = screen.getByRole("toolbar", { name: "Selected skills" })
    expect(bar.textContent).toContain("1 selected")
    expect(bar.querySelectorAll("button")).toHaveLength(2) // Give to crew and Clear; Archive only when the page can archive
    fireEvent.click(screen.getByRole("button", { name: "Give to crew" }))
    expect(p.onGiveToCrew).toHaveBeenCalledWith([expect.objectContaining({ id: "s119" })])
  })

  it("managers can archive the selection; in the Archived view the bar restores (ODCH-SK-07)", () => {
    const onLifecycle = vi.fn()
    renderLib({ onLifecycle })
    fireEvent.click(screen.getByRole("checkbox", { name: "Select skill-119" }))
    expect(screen.queryByRole("button", { name: "Restore" })).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Archive" }))
    expect(onLifecycle).toHaveBeenCalledWith([expect.objectContaining({ id: "s119" })], "archive")
    cleanup()
    const archived = rows.map((r) => ({ ...r, lifecycle_state: "archived" }))
    const again = vi.fn()
    renderLib({ rows: archived, onLifecycle: again })
    fireEvent.click(screen.getByRole("checkbox", { name: "Select skill-119" }))
    expect(screen.queryByRole("button", { name: "Archive" })).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Restore" }))
    expect(again).toHaveBeenCalledWith([expect.objectContaining({ id: "s119" })], "restore")
  })

  it("members see no checkboxes; a phone sees the same quiet rows without them", () => {
    renderLib({ canGive: false })
    expect(screen.queryByRole("checkbox")).not.toBeInTheDocument()
    cleanup()
    renderLib({ phone: true })
    expect(screen.queryByRole("table")).not.toBeInTheDocument()
    expect(screen.queryByRole("checkbox")).not.toBeInTheDocument()
    expect(items()).toHaveLength(50)
  })
})
