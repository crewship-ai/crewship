import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import { ScheduleStartDialog, weeklyCronFor } from "../schedule-start-dialog"
import type { Pipeline } from "@/hooks/use-pipelines"

const { fetcher } = vi.hoisted(() => ({ fetcher: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: fetcher }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const routines = [{ slug: "recipe", name: "Daily recipe", status: "active" }] as Pipeline[]
const recipe = { definition: { inputs: [{ name: "count", label: "Item count", type: "number", required: true }] } }
const posts = () => fetcher.mock.calls.filter(([, o]) => o?.method === "POST")

beforeEach(() => fetcher.mockReset())

describe("schedule a start · one time", () => {
  it("saves the slot's local instant and typed inputs into the pending queue", async () => {
    fetcher.mockImplementation(async (_url: string, options?: RequestInit) => ({ ok: true, json: async () => (options?.method === "POST" ? { pending_id: "pending-1" } : recipe) }))
    const saved = vi.fn()
    const date = new Date(2030, 8, 10, 14, 0)
    render(<ScheduleStartDialog workspaceId="ws" routines={routines} date={date} canRepeat={false} onClose={vi.fn()} onScheduled={saved} />)
    // One eligible routine is chosen for you.
    expect(screen.getByLabelText("Routine")).toHaveValue("recipe")
    expect(screen.getByLabelText("Start time")).toHaveValue("14:00")
    fireEvent.change(await screen.findByLabelText(/Item count/), { target: { value: "7" } })
    fireEvent.click(screen.getByRole("button", { name: "Schedule" }))
    await waitFor(() => expect(saved).toHaveBeenCalledOnce())
    const [url, options] = posts()[0]
    expect(url).toBe("/api/v1/workspaces/ws/pipelines/recipe/run")
    expect(JSON.parse(options.body)).toEqual({ fire_at: date.toISOString(), inputs: { count: 7 } })
  })

  it("rejects a past time without submitting", async () => {
    fetcher.mockResolvedValue({ ok: true, json: async () => ({ definition: { inputs: [] } }) })
    render(<ScheduleStartDialog workspaceId="ws" routines={routines} date={new Date(2020, 0, 1, 9)} canRepeat={false} onClose={vi.fn()} onScheduled={vi.fn()} />)
    fireEvent.click(await screen.findByRole("button", { name: "Schedule" }))
    expect(await screen.findByRole("alert")).toHaveTextContent("future")
    expect(posts()).toHaveLength(0)
  })

  it("keeps a refused start open and does not report it as saved", async () => {
    fetcher.mockImplementation(async (_url: string, options?: RequestInit) => ({ ok: options?.method !== "POST", json: async () => (options?.method === "POST" ? { error: "Missing required credential" } : { definition: { inputs: [] } }) }))
    const saved = vi.fn()
    render(<ScheduleStartDialog workspaceId="ws" routines={routines} date={new Date(2030, 0, 1, 9)} canRepeat={false} onClose={vi.fn()} onScheduled={saved} />)
    fireEvent.click(await screen.findByRole("button", { name: "Schedule" }))
    expect(await screen.findByRole("alert")).toHaveTextContent("Missing required credential")
    expect(saved).not.toHaveBeenCalled()
    expect(screen.getByRole("dialog")).toBeInTheDocument()
  })
})

describe("schedule a start · repeating", () => {
  // CAL-02 (#3495, calendar.md CAL-07): without the right, Repeating is a
  // disabled segment of the kit Segmented with its reason — on hover and in a
  // note under the choice — instead of a choice that opens a form with no
  // button.
  it("Repeating disabled with reason without routine.create", async () => {
    fetcher.mockResolvedValue({ ok: true, json: async () => ({ definition: { inputs: [] } }) })
    render(<ScheduleStartDialog workspaceId="ws" routines={routines} date={new Date(2030, 0, 4, 9)} canRepeat={false} onClose={vi.fn()} onScheduled={vi.fn()} />)
    await screen.findByRole("button", { name: "Schedule" })
    const group = screen.getByRole("radiogroup", { name: "How often" })
    expect(group).toHaveAttribute("data-slot", "segmented")
    const repeat = screen.getByRole("radio", { name: "Repeating" })
    expect(repeat).toBeDisabled()
    expect(repeat).toHaveAttribute("title", expect.stringContaining("Managers and above"))
    // The reason is on screen before anyone tries, not only after a click.
    expect(screen.getByTestId("repeat-blocked")).toHaveTextContent("Managers and above")
    fireEvent.click(repeat)
    expect(screen.getByRole("radio", { name: "One time" })).toHaveAttribute("aria-checked", "true")
    // One time stays fully usable.
    expect(screen.getByRole("button", { name: "Schedule" })).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Add schedule" })).toBeNull()
    expect(fetcher.mock.calls.some(([u]) => String(u).includes("/pipeline-schedules"))).toBe(false)
  })

  it("Repeating is an enabled segment with the right, and shows no reason", async () => {
    fetcher.mockResolvedValue({ ok: true, json: async () => ({ definition: { inputs: [] } }) })
    render(<ScheduleStartDialog workspaceId="ws" routines={routines} date={new Date(2030, 0, 4, 9)} canRepeat onClose={vi.fn()} onScheduled={vi.fn()} />)
    await screen.findByRole("button", { name: "Schedule" })
    expect(screen.getByRole("radio", { name: "Repeating" })).toBeEnabled()
    expect(screen.queryByTestId("repeat-blocked")).toBeNull()
  })

  it("previews the next three starts on the server and adds the schedule", async () => {
    fetcher.mockImplementation(async (url: string, options?: RequestInit) => ({
      ok: true,
      json: async () =>
        String(url).includes("/preview")
          ? { occurrences: ["2030-01-04T13:00:00Z", "2030-01-11T13:00:00Z", "2030-01-18T13:00:00Z"] }
          : options?.method === "POST"
            ? { id: "sched-1" }
            : { definition: { inputs: [] } },
    }))
    const saved = vi.fn()
    const date = new Date(2030, 0, 4, 14) // a Friday
    render(<ScheduleStartDialog workspaceId="ws" routines={routines} date={date} canRepeat onClose={vi.fn()} onScheduled={saved} />)
    await screen.findByRole("button", { name: "Schedule" })
    fireEvent.click(screen.getByRole("radio", { name: "Repeating" }))
    expect(await screen.findByRole("list", { name: "Next 3 starts" }, { timeout: 2000 })).toBeInTheDocument()
    const preview = fetcher.mock.calls.find(([u]) => String(u).includes("/preview"))![0] as string
    const params = new URL(preview, "https://x.test").searchParams
    expect(params.get("cron_expr")).toBe("0 14 * * 5")
    expect(params.get("count")).toBe("3")
    fireEvent.click(screen.getByRole("button", { name: "Add schedule" }))
    await waitFor(() => expect(saved).toHaveBeenCalledOnce())
    const [url, options] = posts()[0]
    expect(url).toBe("/api/v1/workspaces/ws/pipeline-schedules")
    expect(JSON.parse(options.body)).toMatchObject({ target_pipeline_slug: "recipe", cron_expr: "0 14 * * 5", enabled: true, inputs: {} })
  })

  it("marks the start that comes after a clock change in the schedule's zone", async () => {
    // Two weeks of weekly starts in the zone the dialog opens with: Prague's
    // spring change (31 Mar 2030) lies between the first and second.
    vi.useFakeTimers({ toFake: ["Date"] })
    vi.setSystemTime(new Date("2030-03-22T00:00:00Z"))
    const zone = vi.spyOn(Intl.DateTimeFormat.prototype, "resolvedOptions").mockReturnValue({ timeZone: "Europe/Prague" } as Intl.ResolvedDateTimeFormatOptions)
    fetcher.mockImplementation(async (url: string) => ({
      ok: true,
      json: async () =>
        String(url).includes("/preview")
          ? { occurrences: ["2030-03-29T07:00:00Z", "2030-04-05T06:00:00Z", "2030-04-12T06:00:00Z"] }
          : { definition: { inputs: [] } },
    }))
    render(<ScheduleStartDialog workspaceId="ws" routines={routines} date={new Date(2030, 0, 4, 14)} canRepeat onClose={vi.fn()} onScheduled={vi.fn()} />)
    await screen.findByRole("button", { name: "Schedule" })
    fireEvent.click(screen.getByRole("radio", { name: "Repeating" }))
    const list = await screen.findByRole("list", { name: "Next 3 starts" }, { timeout: 2000 })
    const items = within(list).getAllByRole("listitem")
    expect(items[0]).not.toHaveTextContent("clock change")
    expect(items[1]).toHaveTextContent("after the clock change")
    expect(items[2]).not.toHaveTextContent("clock change")
    zone.mockRestore()
    vi.useRealTimers()
  })

  it("suggests the clicked slot's weekday and time", () => {
    expect(weeklyCronFor(new Date(2030, 0, 6, 8, 30))).toBe("30 8 * * 0")
  })
})

it("reuses the one-time start key until a receipt arrives", async () => {
  const saved = vi.fn()
  fetcher.mockImplementation(async (_url: string, options?: RequestInit) => {
    if (options?.method !== "POST") return Response.json(recipe)
    if (posts().length === 1) throw new TypeError("offline")
    return Response.json({ pending_id: "one" })
  })
  render(<ScheduleStartDialog workspaceId="ws" routines={routines} date={new Date(2030, 8, 10, 14)} canRepeat={false} onClose={vi.fn()} onScheduled={saved} />)
  fireEvent.change(await screen.findByLabelText(/Item count/), { target: { value: "7" } })
  fireEvent.click(screen.getByRole("button", { name: "Schedule" }))
  await screen.findByText(/couldn’t confirm/i)
  expect(saved).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole("button", { name: "Schedule" }))
  await waitFor(() => expect(saved).toHaveBeenCalledOnce())
  const keys = posts().map(([, options]) => options.headers["Idempotency-Key"])
  expect(keys[0]).toBeTruthy()
  expect(keys).toEqual([keys[0], keys[0]])
})

// The suite-wide localStorage mock discards writes. Use the DOM storage
// implementation here to exercise persistence across component mounts.
vi.stubGlobal("localStorage", window.sessionStorage)
