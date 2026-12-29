import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"

vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

import { apiFetch } from "@/lib/api-fetch"
import { EMPTY_CALENDAR_FILTERS, type CalendarFilters } from "@/lib/calendar/model"
import { CalendarSavedViews, decodeCalendarFilters, encodeCalendarFilters } from "../calendar-saved-views"

const ok = (body: unknown, status = 200) => ({ ok: status < 400, status, json: async () => body }) as unknown as Response
const row = (id: string, name: string, filters: string, extra: Record<string, unknown> = {}) => ({
  id, name, filters_json: filters, sort_json: null, view_type: "list", is_default: false, shared: false, created_at: "2026-10-01T00:00:00Z", ...extra,
})
const research: CalendarFilters = { ...EMPTY_CALENDAR_FILTERS, scope: "workspace", crewId: "research", statuses: ["risk"] }

beforeEach(() => vi.mocked(apiFetch).mockReset())

describe("calendar filters in a saved view", () => {
  it("round-trips, and carries only the filter, never access", () => {
    const json = encodeCalendarFilters(research)
    expect(JSON.parse(json)).toEqual({
      surface: "calendar",
      params: { scope: "workspace", crew: "research", status: "risk" },
    })
    expect(decodeCalendarFilters(json)).toEqual({ ...EMPTY_CALENDAR_FILTERS, scope: "workspace", crewId: "research", statuses: ["risk"] })
  })

  it("ignores values it does not know instead of breaking", () => {
    expect(decodeCalendarFilters(JSON.stringify({ surface: "calendar", params: { scope: "galaxy", status: "risk,nope", agent_facet: "none,x" } }))).toEqual({
      ...EMPTY_CALENDAR_FILTERS,
      statuses: ["risk"],
      agentFacets: ["none"],
    })
    expect(decodeCalendarFilters("not json")).toBeNull()
  })
})

describe("CalendarSavedViews", () => {
  it("lists only calendar views, applies one and saves the current filters", async () => {
    const calls: { url: string; body?: string }[] = []
    vi.mocked(apiFetch).mockImplementation(async (url, init) => {
      calls.push({ url: String(url), body: (init as RequestInit | undefined)?.body as string | undefined })
      if ((init as RequestInit | undefined)?.method === "POST") return ok({ id: "new" }, 201)
      return ok([
        row("c1", "Research crew", encodeCalendarFilters(research)),
        row("j1", "Failed digests", JSON.stringify({ surface: "journal", params: {} })),
        row("i1", "Board", '{"project_id":"p"}'),
      ])
    })
    const onApply = vi.fn()
    render(<CalendarSavedViews workspaceId="ws" filters={{ ...EMPTY_CALENDAR_FILTERS, scope: "workspace", agentId: "ag" }} onApply={onApply} />)
    const list = await screen.findByRole("button", { name: /^Research crew/ })
    expect(screen.queryByText("Failed digests")).toBeNull()
    expect(screen.queryByText("Board")).toBeNull()
    fireEvent.click(list)
    expect(onApply).toHaveBeenCalledWith(expect.objectContaining({ scope: "workspace", crewId: "research", statuses: ["risk"] }))

    fireEvent.click(screen.getByRole("button", { name: "Save this view" }))
    const dialog = await screen.findByRole("dialog")
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "Scout week" } })
    fireEvent.click(within(dialog).getByRole("checkbox", { name: "Share with the workspace" }))
    fireEvent.click(within(dialog).getByRole("button", { name: "Save view" }))
    await waitFor(() => expect(calls.some((c) => c.body)).toBe(true))
    const post = JSON.parse(calls.find((c) => c.body)!.body!)
    expect(post).toMatchObject({ name: "Scout week", view_type: "list", shared: true })
    expect(JSON.parse(post.filters_json)).toEqual({ surface: "calendar", params: { scope: "workspace", agent: "ag" } })
  })

  /** Opens the dialog, saves "Scout" and goes on typing before the answer comes. */
  async function typeWhileSaving(answer: () => Response | Promise<Response>) {
    let respond: () => void = () => {}
    const writes: { url: string; method: string; body: Record<string, unknown> }[] = []
    vi.mocked(apiFetch).mockImplementation(async (url, init) => {
      const { method, body } = (init ?? {}) as RequestInit
      if (!method) return ok([])
      writes.push({ url: String(url), method, body: JSON.parse(String(body)) })
      if (writes.length > 1) return ok({ id: "v1" })
      await new Promise<void>((resolve) => { respond = resolve })
      return answer()
    })
    render(<CalendarSavedViews workspaceId="ws" filters={EMPTY_CALENDAR_FILTERS} onApply={vi.fn()} />)
    fireEvent.click(screen.getByRole("button", { name: "Save this view" }))
    const dialog = await screen.findByRole("dialog")
    const name = within(dialog).getByLabelText("Name")
    fireEvent.change(name, { target: { value: "Scout" } })
    fireEvent.click(within(dialog).getByRole("button", { name: "Save view" }))
    await waitFor(() => expect(writes).toHaveLength(1))
    fireEvent.change(name, { target: { value: "Scout week" } })
    respond()
    return { dialog, name, writes }
  }

  it("keeps a name typed while saving, and saves it to the same view", async () => {
    const { dialog, name, writes } = await typeWhileSaving(() => ok({ id: "v1" }, 201))
    expect(await within(dialog).findByText("Saved. What you changed meanwhile is not saved yet.")).toBeInTheDocument()
    expect(name).toHaveValue("Scout week")
    fireEvent.click(within(dialog).getByRole("button", { name: "Save view" }))
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1]).toEqual({ url: "/api/v1/saved-views/v1?workspace_id=ws", method: "PATCH", body: { name: "Scout week" } })
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  })

  it("saves only what was changed, so a rename by somebody else stays, and repeats a change whose answer was lost", async () => {
    const view = { id: "v1", name: "First", shared: false }
    const bodies: Record<string, unknown>[] = []
    let respond: (lost?: boolean) => void = () => {}
    vi.mocked(apiFetch).mockImplementation(async (_url, init) => {
      const { method, body } = (init ?? {}) as RequestInit
      if (!method) return ok([])
      const sent = JSON.parse(String(body))
      bodies.push(method === "POST" ? { name: sent.name, shared: sent.shared } : sent)
      Object.assign(view, method === "POST" ? { name: sent.name, shared: sent.shared } : sent)
      const lost = await new Promise<boolean | undefined>((resolve) => { respond = resolve })
      if (lost) throw new TypeError("Failed to fetch")
      return ok({ ...view }, method === "POST" ? 201 : 200)
    })
    render(<CalendarSavedViews workspaceId="ws" filters={EMPTY_CALENDAR_FILTERS} onApply={vi.fn()} />)
    fireEvent.click(screen.getByRole("button", { name: "Save this view" }))
    const dialog = await screen.findByRole("dialog")
    const name = within(dialog).getByLabelText("Name")
    const share = within(dialog).getByRole("checkbox")
    const save = async (count: number) => {
      await waitFor(() => expect(within(dialog).getByRole("button", { name: "Save view" })).toBeEnabled())
      fireEvent.click(within(dialog).getByRole("button", { name: "Save view" }))
      await waitFor(() => expect(bodies).toHaveLength(count))
    }
    fireEvent.change(name, { target: { value: "First" } })
    await save(1)
    fireEvent.click(share)
    respond()
    await within(dialog).findByText("Saved. What you changed meanwhile is not saved yet.")

    view.name = "Remote"
    await save(2)
    expect(bodies[1]).toEqual({ shared: true })
    respond(true)
    await within(dialog).findByText(/couldn’t confirm the save/)
    // The old value put back: the server may hold the new one.
    fireEvent.click(share)
    await save(3)
    expect(bodies[2]).toEqual({ shared: false })
    fireEvent.click(share)
    respond()
    await waitFor(() => expect(name).toHaveValue("Remote"))
    await save(4)
    expect(bodies[3]).toEqual({ shared: true })
    respond()
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
    expect(view).toEqual({ id: "v1", name: "Remote", shared: true })
  })

  it.each([
    ["the answer to it broke off", () => ({ ok: true, status: 201, json: async () => { throw new SyntaxError("cut off") } }) as unknown as Response],
    ["the connection was lost", () => Promise.reject(new TypeError("Failed to fetch"))],
  ])("keeps a name typed while saving and makes no second view when %s", async (_name, answer) => {
    const { dialog, name, writes } = await typeWhileSaving(answer)
    expect(await within(dialog).findByText(/We don’t know how creating the view ended/)).toBeInTheDocument()
    expect(name).toHaveValue("Scout week")
    expect(within(dialog).getByRole("button", { name: "Save view" })).toBeDisabled()
    expect(writes).toHaveLength(1)
  })
})
