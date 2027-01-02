import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from "vitest"
import { render, screen, fireEvent, waitFor, cleanup, act, within } from "@testing-library/react"

const api = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => api(...a) }))
let role = "OWNER"
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws", role, loading: false }) }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))

import { AuditLogPage, auditToTimeRange, timeRangeToAudit } from "../audit-log-page"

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
// range is the Crew Journal's picker on the sub-bar (a calendar behind
// "Custom…"), the table is full width, and all of it lives in the URL.
/** Pick a range on the top bar: a preset segment, or "Custom…" — the
 *  calendar button beside them. */
// Harbor 4 v76: Activity's time picker (‹ Last 7 days · dates ›, presets).
async function pickRange(label: string) {
  const group = screen.getByRole("group", { name: "Time range" })
  fireEvent.click(within(group).getByRole("button", { name: /Last|Today|Yesterday|This week|Custom/ }))
  fireEvent.click(await screen.findByRole("option", { name: new RegExp(`^${label}`) }))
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

  // A range the audit presets do not have (Today, a calendar range) is sent
  // as whole UTC days; the presets both know stay presets.
  it("translates between Activity's time range and the audit filters", () => {
    const now = Date.parse("2026-09-15T12:00:00Z")
    expect(timeRangeToAudit({ key: "30d" }, now)).toMatchObject({ range: "30d", from: "", to: "" })
    expect(timeRangeToAudit({ key: "custom", from: Date.parse("2026-09-01T08:00:00Z"), to: Date.parse("2026-09-03T08:00:00Z") }, now)).toMatchObject({ range: "custom", from: "2026-09-01", to: "2026-09-03" })
    expect(auditToTimeRange({ range: "7d", from: "", to: "" }, now)).toEqual({ key: "7d" })
    const custom = auditToTimeRange({ range: "custom", from: "2026-09-01", to: "2026-09-03" }, now)
    expect(custom.key).toBe("custom")
    expect(new Date(custom.from!).toISOString()).toBe("2026-09-01T00:00:00.000Z")
    // 90 days and All time stay presets (and say so), not "Custom, last 365 days".
    expect(auditToTimeRange({ range: "90d", from: "", to: "" }, now)).toEqual({ key: "90d" })
    expect(auditToTimeRange({ range: "all", from: "", to: "" }, now)).toEqual({ key: "all" })
    expect(timeRangeToAudit({ key: "all" }, now)).toMatchObject({ range: "all", from: "", to: "" })
    expect(timeRangeToAudit({ key: "90d" }, now)).toMatchObject({ range: "90d" })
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

  it("puts the integrity check and Check now in the summary line, with no section head and no chain banner", async () => {
    render(<AuditLogPage />)
    // Harbor 4 rule 1: no head repeating the "Settings / Audit log" path.
    expect(screen.queryByRole("heading", { level: 2, name: "Audit log" })).toBeNull()
    const head = await waitFor(() => {
      const el = document.querySelector<HTMLElement>("[data-slot=audit-events-head]")
      expect(el).not.toBeNull()
      return el!
    })
    expect(head.querySelector("[data-slot=journal-integrity]")).not.toBeNull()
    expect(document.querySelector("[data-slot=journal-verify]")).toBeNull()
    expect(screen.getByRole("button", { name: "Check now" })).toBeInTheDocument()
    expect(screen.queryByText(/Journal chain/)).toBeNull()
  })
})

// Harbor 2 (#3487 SET-03): v67 S-AUDIT — the range is ONE control on the top
// bar (1 h · 24 h · 7 d · 30 d · 90 d · All, and a calendar for a custom
// range), the display switches sit above the table, each row opens its
// detail, and the events page.
describe("Audit log — range, display, detail and paging", () => {
  const page = (rows: unknown[], p = 1, total = rows.length, pages = 1) =>
    ok({ data: rows, pagination: { page: p, limit: 50, total, total_pages: pages } })
  const event = (id: string, extra: Record<string, unknown> = {}) => ({
    id, action: "crew.update", entity_type: "CREW", entity_id: `crew-${id}`, entity_name: `Crew ${id}`,
    metadata: { field: "name" }, ip_address: "10.0.0.7", user_agent: "Mozilla/5.0 test",
    user: { id: "u1", email: "ada@x.io", full_name: "Ada Admin" }, created_at: new Date().toISOString(), ...extra,
  })

  it("uses Activity's time picker on the top bar: presets, shorter and longer", async () => {
    render(<AuditLogPage />)
    const group = screen.getByRole("group", { name: "Time range" })
    expect(group).toHaveTextContent("Last 7 days")
    fireEvent.click(within(group).getByRole("button", { name: "Shorter range" }))
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("audit_range")).toBe("custom"))
    await pickRange("Last 24 hours")
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("audit_range")).toBe("24h"))
    expect(screen.queryByRole("radiogroup", { name: "Time range" })).toBeNull()
  })

  it("always groups repeats and marks access changes: no display switches", async () => {
    render(<AuditLogPage />)
    const head = await waitFor(() => {
      const el = document.querySelector<HTMLElement>("[data-slot=audit-events-head]")
      expect(el).not.toBeNull()
      return el!
    })
    expect(within(head).queryByRole("button", { name: "Group repeats" })).toBeNull()
    expect(within(head).queryByRole("button", { name: "Mark access changes" })).toBeNull()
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
  it("has no section head repeating the path", () => {
    render(<AuditLogPage />)
    expect(document.querySelector("[data-slot=drill-head]")).toBeNull()
  })
})
