import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from "vitest"
import { render, screen, fireEvent, waitFor, cleanup, act, within } from "@testing-library/react"

const api = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => api(...a) }))
let role = "OWNER"
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws", role, loading: false }) }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))

import { AuditLogPage } from "../audit-log-page"

/** The panel's Filter button, then one facet by its header. */
function openFacet(name: string) {
  const facetBlock = document.querySelector("[data-slot=facet-block]")
  if (!facetBlock) fireEvent.click(screen.getByRole("button", { name: /^Filter/ }))
  const block = document.querySelector<HTMLElement>("[data-slot=facet-block]")!
  const header = within(block).getByRole("button", { name: new RegExp(`^${name}`) })
  if (header.getAttribute("aria-expanded") !== "true") fireEvent.click(header)
  return block
}

const ok = (b: unknown) => ({ ok: true, status: 200, json: async () => b })
const auditCalls = () => api.mock.calls.map(([u]) => String(u)).filter((u) => u.startsWith("/api/v1/audit"))

// Radix Select reads pointer capture and scrolls its list into view; happy-dom
// has neither.
beforeAll(() => {
  Element.prototype.scrollIntoView = vi.fn()
  Element.prototype.hasPointerCapture = vi.fn(() => false)
  Element.prototype.setPointerCapture = vi.fn()
  Element.prototype.releasePointerCapture = vi.fn()
})

beforeEach(() => {
  api.mockReset()
  api.mockImplementation(async (u: string) => (u.includes("/members") ? ok([]) : ok({ data: [], pagination: { page: 1, limit: 50, total: 0, total_pages: 1 } })))
  role = "OWNER"
  window.history.replaceState(null, "", "/settings/audit")
})
afterEach(() => { cleanup(); vi.useRealTimers() })

// The Audit log as a nested page: the side panel picks the trail, the time
// range is Activity's picker on the sub-bar (‹ range ›, presets, a calendar
// with From / To), the table is full width, and all of it lives in the URL.
/** Open the range picker on the top bar. */
function openRange() {
  const group = screen.getByRole("group", { name: "Time range" })
  fireEvent.click(within(group).getByRole("button", { name: /Last|Today|Yesterday|This week|All time|Custom/ }))
}
/** Pick a preset in the range picker. */
async function pickRange(label: string) {
  openRange()
  const presets = await screen.findByRole("listbox", { name: "Presets" })
  fireEvent.click(within(presets).getByRole("option", { name: new RegExp(`^${label}`) }))
}

describe("Audit log page", () => {
  it("picks the range on the sub-bar, then a trail that keeps it", async () => {
    render(<AuditLogPage />)
    await waitFor(() => expect(auditCalls().length).toBeGreaterThan(0))
    await pickRange("Last 30 days")
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("audit_range")).toBe("30d"))
    fireEvent.click(screen.getByRole("tab", { name: /^Keeper/ }))
    await waitFor(() => expect(auditCalls().at(-1)).toContain("source=keeper"))
    expect(auditCalls().at(-1)).toContain("date_from=")
    const q = new URLSearchParams(window.location.search)
    expect(q.get("audit_source")).toBe("keeper")
    expect(q.get("audit_range")).toBe("30d")
  })

  it("filters failed runs on the server and shows the chip", async () => {
    render(<AuditLogPage />)
    const block = openFacet("Run result")
    fireEvent.click(within(block).getByRole("button", { name: /^Failed/ }))
    await waitFor(() => expect(auditCalls().at(-1)).toContain("action=agent.run.failed"))
    expect(screen.getByRole("button", { name: "Remove filter Runs: failed" })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }))
    await waitFor(() => expect(auditCalls().at(-1)).not.toContain("action="))
  })

  // From / To in the picker is a custom range, sent as the two instants.
  it("applies a custom From / To from the shared picker", async () => {
    vi.useFakeTimers({ toFake: ["Date"] })
    vi.setSystemTime(new Date("2026-09-15T12:00:00Z"))
    render(<AuditLogPage />)
    openRange()
    fireEvent.change(await screen.findByLabelText("From"), { target: { value: "2026-09-10T08:00" } })
    fireEvent.change(screen.getByLabelText("To"), { target: { value: "2026-09-11T18:30" } })
    fireEvent.click(screen.getByRole("button", { name: "Apply" }))
    const from = new Date("2026-09-10T08:00").toISOString()
    const to = new Date("2026-09-11T18:30").toISOString()
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("audit_range")).toBe("custom"))
    const q = new URLSearchParams(window.location.search)
    expect(q.get("audit_from")).toBe(from)
    expect(q.get("audit_to")).toBe(to)
    await waitFor(() => expect(auditCalls().at(-1)).toContain(`date_from=${encodeURIComponent(from)}`))
    expect(auditCalls().at(-1)).toContain(`date_to=${encodeURIComponent(to)}`)
  })

  // Links from before the shared picker named whole UTC days; they still land.
  it("reads an older day-only custom range from the URL", async () => {
    window.history.replaceState(null, "", "/settings/audit?audit_range=custom&audit_from=2026-09-01&audit_to=2026-09-03")
    render(<AuditLogPage />)
    const table = () => auditCalls().find((u) => u.includes("date_from=2026-09-01T00%3A00%3A00.000Z"))
    await waitFor(() => expect(table()).toBeDefined())
    expect(table()).toContain("date_to=2026-09-04T00%3A00%3A00.000Z")
  })

  // The Crew Journal's chart, as is: a bar picked on it narrows the table to
  // that slice of the range, the range itself stays, and the same bar again
  // clears it.
  it("narrows the table to a bar picked on the Journal's chart", async () => {
    vi.useFakeTimers({ toFake: ["Date"] })
    vi.setSystemTime(new Date("2026-10-14T12:00:00Z"))
    let finishActivity!: (response: ReturnType<typeof ok>) => void
    const activity = new Promise<ReturnType<typeof ok>>(resolve => { finishActivity = resolve })
    api.mockImplementation(async (url: string) => url.includes("/members") ? ok([])
      : url.includes("limit=100") ? activity
      : ok({ data: [], pagination: { page: 1, limit: 50, total: 0, total_pages: 1 } }))
    render(<AuditLogPage />)
    const chart = await screen.findByRole("application", { name: /Event volume histogram/ })
    await waitFor(() => expect(auditCalls().length).toBeGreaterThan(0))
    fireEvent.keyDown(chart, { key: "End" })
    fireEvent.keyDown(chart, { key: "Enter" })
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("audit_at")).toMatch(/^\d{4}-\d{2}-\d{2}T/))
    const q = new URLSearchParams(window.location.search)
    expect(q.get("audit_range")).toBeNull()
    expect(auditCalls().at(-1)).toContain(`date_from=${encodeURIComponent(q.get("audit_at")!)}`)
    expect(screen.getByRole("button", { name: /^Remove filter .* – / })).toBeInTheDocument()
    // The activity sample arrives after selection, at a later wall-clock time.
    // New entries must not move the selected relative-window bucket.
    vi.setSystemTime(new Date("2026-10-14T12:00:01Z"))
    await act(async () => { finishActivity(ok({ data: [], pagination: { page: 1, limit: 100, total: 0, total_pages: 1 } })) })
    fireEvent.keyDown(chart, { key: "Enter" })
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("audit_at")).toBeNull())
  })

  it("lays the chart over the picked range", async () => {
    window.history.replaceState(null, "", "/settings/audit?audit_range=24h")
    render(<AuditLogPage />)
    // v67's chart: solid bars, the axis captioned under them (PAR-112).
    expect(await screen.findByText("Drag to pick a slice of time")).toBeInTheDocument()
    expect(document.querySelectorAll("[data-slot=audit-histogram] [data-bar]").length).toBeGreaterThan(10)
  })

  // The numbers next to each value are what picking it would show, read from
  // the recent activity the calendar already loaded.
  it("counts each facet value with the other filters applied", async () => {
    const at = new Date().toISOString()
    const rows = [
      { id: "1", action: "agent.run.failed", entity_type: "agent_run", user_id: null, created_at: at },
      { id: "2", action: "agent.run.failed", entity_type: "agent_run", user_id: null, created_at: at },
      { id: "3", action: "agent.run.completed", entity_type: "agent_run", user_id: null, created_at: at },
      { id: "4", action: "crew.update", entity_type: "CREW", user_id: "u1", created_at: at },
    ]
    api.mockImplementation(async (u: string) => (u.includes("/members") ? ok([]) : ok({ data: rows, pagination: { page: 1, limit: 100, total: 4, total_pages: 1 } })))
    render(<AuditLogPage />)
    const block = await waitFor(() => {
      const b = openFacet("Run result")
      expect(within(b).getByRole("button", { name: /^Failed/ }).textContent).toContain("2")
      return b
    })
    expect(screen.getByRole("button", { name: /^Runs/ }).textContent).toContain("3")
    // "Crews" is also a trail; the category row is the one with a count.
    const crews = screen.getByRole("button", { name: /^Crews\s*1$/ })
    // Picking Crews leaves no failed runs to show.
    fireEvent.click(crews)
    await waitFor(() => expect(within(block).getByRole("button", { name: /^Failed/ }).textContent).toContain("0"))
  })

  it("has a back link to Settings", () => {
    render(<AuditLogPage />)
    expect(screen.getByRole("link", { name: /settings/i }).getAttribute("href")).toBe("/settings")
  })

  it("says who can read it instead of loading a 403", () => {
    role = "MANAGER"
    render(<AuditLogPage />)
    // The shared no-access state: which role is needed, and the way back.
    expect(document.querySelector("[data-state=no-access]")).not.toBeNull()
    expect(screen.getByText(/You can’t open Audit log/)).toBeInTheDocument()
    expect(screen.getByText(/Audit log needs Admin or above/)).toBeInTheDocument()
    expect(auditCalls()).toHaveLength(0)
  })

  it("opens with the section head, the integrity line and Check now, and no chain banner", () => {
    render(<AuditLogPage />)
    expect(screen.getByRole("heading", { level: 2, name: "Audit log" })).toBeInTheDocument()
    expect(document.querySelector("[data-slot=journal-integrity]")).not.toBeNull()
    expect(document.querySelector("[data-slot=journal-verify]")).toBeNull()
    expect(screen.getByRole("button", { name: "Check now" })).toBeInTheDocument()
    expect(screen.queryByText(/Journal chain/)).toBeNull()
  })
})

// Harbor 2 (#3487 SET-03): the range is ONE control on the top bar — the same
// one Activity has (‹ range ›, presets up to 90 days and All time, a calendar
// for a custom range) — the display switches sit above the table, each row
// opens its detail, and the events page.
describe("Audit log — range, display, detail and paging", () => {
  const page = (rows: unknown[], p = 1, total = rows.length, pages = 1) =>
    ok({ data: rows, pagination: { page: p, limit: 50, total, total_pages: pages } })
  const event = (id: string, extra: Record<string, unknown> = {}) => ({
    id, action: "crew.update", entity_type: "CREW", entity_id: `crew-${id}`, entity_name: `Crew ${id}`,
    metadata: { field: "name" }, ip_address: "10.0.0.7", user_agent: "Mozilla/5.0 test",
    user: { id: "u1", email: "ada@x.io", full_name: "Ada Admin" }, created_at: new Date().toISOString(), ...extra,
  })

  it("is Activity's range control on the top bar, with 90 days and All time", async () => {
    render(<AuditLogPage />)
    const group = screen.getByRole("group", { name: "Time range" })
    expect(within(group).getByRole("button", { name: /Last 7 days/ })).toBeInTheDocument()
    openRange()
    const presets = await screen.findByRole("listbox", { name: "Presets" })
    expect(within(presets).getAllByRole("option").map((o) => o.childNodes[0]?.textContent)).toEqual([
      "Last hour", "Last 24 hours", "Today", "Yesterday", "Last 7 days", "This week", "Last 30 days", "Last 90 days", "All time",
    ])
    expect(within(presets).getByRole("option", { name: /^Last 7 days/ })).toHaveAttribute("aria-selected", "true")
    expect(document.querySelector("[data-slot=activity-range-picker]")).not.toBeNull()
    fireEvent.click(within(presets).getByRole("option", { name: /^Yesterday/ }))
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("audit_range")).toBe("yday"))
    // Yesterday ends at today's midnight: the query sends both ends.
    await waitFor(() => expect(auditCalls().at(-1)).toContain("date_to="))
  })

  it("steps the range with the arrows up to All time", async () => {
    window.history.replaceState(null, "", "/settings/audit?audit_range=30d")
    render(<AuditLogPage />)
    const longer = screen.getByRole("button", { name: "Longer range" })
    fireEvent.click(longer)
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("audit_range")).toBe("90d"))
    fireEvent.click(screen.getByRole("button", { name: "Longer range" }))
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("audit_range")).toBe("all"))
    expect(screen.getByRole("button", { name: "Longer range" })).toBeDisabled()
    expect(auditCalls().at(-1)).not.toContain("date_from=")
  })

  it("keeps Group repeats and Mark access changes as chips in the Events card header, not in the panel", async () => {
    render(<AuditLogPage />)
    const head = document.querySelector<HTMLElement>("[data-slot=audit-events-head]")!
    expect(head).not.toBeNull()
    const group = within(head).getByRole("button", { name: "Group repeats" })
    expect(group).toHaveAttribute("aria-pressed", "true")
    expect(within(head).getByRole("button", { name: "Mark access changes" })).toHaveAttribute("aria-pressed", "true")
    expect(screen.queryByRole("switch")).toBeNull()
    expect(within(screen.getByRole("complementary", { name: "Audit log navigation" })).queryByText("Group repeats")).toBeNull()
    fireEvent.click(group)
    expect(group).toHaveAttribute("aria-pressed", "false")
  })

  it("opens a row's detail: action, entity, IP, user agent, details, immutable", async () => {
    api.mockImplementation(async (u: string) => (u.includes("/members") ? ok([]) : page([event("e1")])))
    render(<AuditLogPage />)
    const row = await screen.findByRole("button", { name: /Crew e1/ })
    expect(row).toHaveAttribute("aria-expanded", "false")
    fireEvent.click(row)
    expect(row).toHaveAttribute("aria-expanded", "true")
    const detail = document.getElementById(row.getAttribute("aria-controls")!)!
    expect(detail).toHaveTextContent("crew.update")
    expect(detail).toHaveTextContent("CREW · crew-e1")
    expect(detail).toHaveTextContent("10.0.0.7")
    expect(detail).toHaveTextContent("Mozilla/5.0 test")
    expect(detail).toHaveTextContent(/"field": "name"/)
    expect(detail).toHaveTextContent("This record is immutable.")
  })

  it("pages through the events and starts again at page one when a panel filter changes", async () => {
    api.mockImplementation(async (u: string) => {
      if (u.includes("/members")) return ok([])
      if (u.includes("limit=100")) return page([], 1, 0)
      const p = Number(new URLSearchParams(u.split("?")[1]).get("page"))
      return page([event(`p${p}`)], p, 120, 3)
    })
    render(<AuditLogPage />)
    expect(await screen.findByText(/1–50 of 120 events/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: /Next/ }))
    await waitFor(() => expect(auditCalls().filter((u) => u.includes("limit=50")).at(-1)).toContain("page=2"))
    expect(await screen.findByText(/51–100 of 120 events/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole("tab", { name: /^Keeper/ }))
    await waitFor(() => expect(auditCalls().filter((u) => u.includes("limit=50")).at(-1)).toContain("source=keeper"))
    expect(auditCalls().filter((u) => u.includes("limit=50")).at(-1)).toContain("page=1")
  })

  // SET-07: one section head, drawn by the Settings drill frame.
  it("says what the page is once, in the section head", () => {
    render(<AuditLogPage />)
    expect(screen.getAllByText(/Every change in this workspace, kept exactly as it happened/)).toHaveLength(1)
    const head = document.querySelector<HTMLElement>("[data-slot=drill-head]")!
    expect(head).toHaveTextContent("Admins and the owner")
  })
})
