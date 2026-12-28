import { toast } from "sonner"
import * as React from "react"
import { describe, it, expect, vi, beforeEach } from "vitest"
import { act, render, screen, fireEvent, waitFor, within } from "@testing-library/react"
import { createdUnseen, savedUnseen } from "@/lib/uncertain-write"
import { RoutineTriggersTab } from "../routine-triggers-tab"
import { routineTriggerRows } from "@/lib/routine-page"
import type { RoutineDetail } from "../routines-detail-panel"

const h = vi.hoisted(() => ({
  fetcher: vi.fn(),
  create: vi.fn(async () => ({})),
  remove: vi.fn(async () => {}),
  preview: vi.fn(async () => ({ cron_expr: "0 9 * * *", timezone: "Europe/Prague", occurrences: ["2026-10-18T07:00:00Z", "2026-10-19T07:00:00Z", "2026-10-20T07:00:00Z", "2026-10-21T07:00:00Z", "2026-10-22T07:00:00Z"] })),
  update: vi.fn(async (..._: unknown[]) => ({})),
  updateWebhook: vi.fn(async (..._: unknown[]): Promise<Record<string, unknown>> => ({})),
  createWebhook: vi.fn(async (body: Record<string, unknown>) => ({ id: "w9", token: "tok_9", signing_secret: "sec_9", ...body })),
  starts: [] as Record<string, unknown>[],
  refreshStarts: vi.fn(async () => {}),
  schedules: [] as Record<string, unknown>[],
  webhooks: [] as Record<string, unknown>[],
  role: "ADMIN",
}))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "planner" } } }) }))
vi.mock("@/hooks/use-pending-starts", () => ({ usePendingStarts: () => ({ starts: h.starts, loading: false, error: null, refresh: h.refreshStarts }) }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.fetcher, broadcastSessionExpired: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {}, useRealtimeEventSafe: () => {} }))
vi.mock("@/hooks/use-abilities", () => ({ useAbilities: () => ({ role: h.role, capabilities: [] }) }))
vi.mock("@/hooks/use-pipeline-schedules", () => ({
  usePipelineSchedules: () => ({ schedules: h.schedules, loading: false, error: null, refresh: vi.fn(), create: h.create, update: h.update, remove: h.remove, preview: h.preview }),
}))
vi.mock("@/hooks/use-pipeline-webhooks", () => ({
  usePipelineWebhooks: () => ({ webhooks: h.webhooks, loading: false, error: null, create: h.createWebhook, update: h.updateWebhook, remove: vi.fn() }),
}))
vi.mock("@/hooks/use-automations", () => ({ useAutomations: () => ({ automations: [], loading: false, error: null }) }))
// The preset form reads the routine's inputs; this routine has none.
vi.mock("../routine-preset-form", () => ({
  RoutinePresetForm: ({ formId, onSave, onReadyChange }: { formId?: string; onSave: (i: Record<string, unknown>) => void; onReadyChange?: (r: boolean) => void }) => {
    React.useEffect(() => onReadyChange?.(true), [onReadyChange])
    return <form id={formId} onSubmit={(e) => { e.preventDefault(); onSave({}) }} />
  },
}))
vi.mock("../routine-once-schedule", () => ({ RoutineOnceSchedule: () => <section aria-label="One-time starts" /> }))

const routine = { id: "pipe-1", slug: "weekly", name: "Weekly", definition: { steps: [] }, head_version: 2 } as unknown as RoutineDetail
const json = (body: unknown) => ({ ok: true, status: 200, json: async () => body })
const schedule = { id: "s1", name: "Mornings", target_pipeline_slug: "weekly", target_pipeline_id: "pipe-1", cron_expr: "0 9 * * *", timezone: "UTC", enabled: true, inputs: {}, consecutive_failures: 0, max_consecutive_failures: 5 }
const webhook = { id: "w1", name: "competitor-change", target_pipeline_id: "pipe-1", target_pipeline_slug: "weekly", enabled: true, rate_limit_per_min: 60, fire_count: 1, token: "t", signing_secret_set: true, inputs_template: {} }
function openRowMenu(label: string) {
  fireEvent.pointerDown(screen.getByRole("button", { name: `Options for ${label}` }), { button: 0, ctrlKey: false })
}

function renderTab() {
  const rows = routineTriggerRows({
    slug: "weekly",
    lifecycle: "active",
    schedules: h.schedules as never[],
    webhooks: h.webhooks as never[],
    automations: [],
  })
  return render(<RoutineTriggersTab workspaceId="ws" routine={routine} lifecycle="active" depth="simple" rows={rows} onOpenRun={vi.fn()} onSettings={vi.fn()} />)
}

beforeEach(() => {
  h.fetcher.mockReset()
  h.create.mockClear()
  h.remove.mockClear()
  h.schedules = []
  h.webhooks = []
  h.starts = []
  h.update.mockClear()
  h.updateWebhook.mockClear()
  h.createWebhook.mockClear()
  h.role = "ADMIN"
})

describe("<RoutineTriggersTab>", () => {
  it("Add trigger › Schedule previews the next 5 starts and saves cron and time zone", async () => {
    h.create.mockResolvedValueOnce({ replayed: true })
    renderTab()
    fireEvent.click(screen.getByRole("button", { name: "Add trigger" }))
    const dialog = screen.getByRole("dialog")
    fireEvent.change(within(dialog).getByLabelText("Timezone"), { target: { value: "Europe/Prague" } })
    await waitFor(() => expect(within(dialog).getByTestId("add-trigger-next").children).toHaveLength(5))
    expect(h.preview).toHaveBeenLastCalledWith("0 9 * * *", "Europe/Prague", 5)
    fireEvent.click(within(dialog).getByRole("button", { name: "Add schedule" }))
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("This schedule was already created."))
    expect(h.create).toHaveBeenCalledWith({ name: "Every day at 09:00", target_pipeline_slug: "weekly", cron_expr: "0 9 * * *", timezone: "Europe/Prague", inputs: {}, enabled: true })
  })

  it("delete schedule asks the shared ConfirmDialog (no window.confirm)", async () => {
    const confirm = vi.fn(() => true)
    window.confirm = confirm
    h.schedules = [schedule]
    h.fetcher.mockResolvedValue(json([]))
    renderTab()
    openRowMenu("Schedule Every day at 09:00")
    fireEvent.click(await screen.findByRole("menuitem", { name: "Delete…" }))
    const dialog = await screen.findByTestId("confirm-dialog")
    expect(confirm).not.toHaveBeenCalled()
    expect(dialog).toHaveTextContent("Runs already queued may still start. Runs in progress will continue.")
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete schedule" }))
    await waitFor(() => expect(h.remove).toHaveBeenCalledWith("s1"))
  })

  it("webhook deliveries table reads routine-webhook-receipts", async () => {
    h.webhooks = [{ id: "w1", name: "competitor-change", target_pipeline_id: "pipe-1", target_pipeline_slug: "weekly", enabled: true, rate_limit_per_min: 60, fire_count: 1, token: "t", signing_secret_set: true, inputs_template: {} }]
    h.fetcher.mockImplementation(async (url: string) =>
      url.includes("/routine-webhook-receipts?webhook_id=w1")
        ? json({ items: [{ id: "r1", webhook_id: "w1", run_id: "run_abcdef12", run_status: "completed", received_at: "2026-10-15T08:00:00Z" }], next_cursor: null })
        : json([]),
    )
    renderTab()
    const table = await screen.findByTestId("routine-webhook-deliveries")
    expect(table).toHaveTextContent("competitor-change")
    expect(table).toHaveTextContent("run_abcd")
    expect(table.querySelector('[data-slot="status-pill"]')).not.toBeNull()
  })

  it("one list and nothing below it repeats the triggers (RT-08)", () => {
    h.schedules = [schedule]
    h.webhooks = [webhook]
    h.fetcher.mockResolvedValue(json({ items: [], next_cursor: null }))
    renderTab()
    const list = screen.getByTestId("routine-trigger-list")
    expect(within(list).getByText("Every day at 09:00")).toBeInTheDocument()
    expect(within(list).getByText("competitor-change")).toBeInTheDocument()
    // Each trigger once: no managing cards for schedules, webhooks or one-time starts.
    expect(screen.getAllByText("Every day at 09:00")).toHaveLength(1)
    expect(screen.getAllByText("competitor-change")).toHaveLength(1)
    expect(screen.queryByRole("region", { name: "Schedules" })).not.toBeInTheDocument()
    expect(screen.queryByRole("region", { name: "One-time starts" })).not.toBeInTheDocument()
    expect(screen.queryByLabelText("Manage triggers")).not.toBeInTheDocument()
  })

  it("Edit on a schedule row opens the schedule editor; Turn off sits in the row menu", async () => {
    h.schedules = [schedule]
    h.fetcher.mockResolvedValue(json([]))
    renderTab()
    fireEvent.click(screen.getByRole("button", { name: "Edit schedule Every day at 09:00" }))
    expect(await screen.findByRole("dialog", { name: /Repeating schedule/ })).toBeInTheDocument()
    fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" })
    openRowMenu("Schedule Every day at 09:00")
    fireEvent.click(await screen.findByRole("menuitem", { name: "Turn off" }))
    await waitFor(() => expect(h.update).toHaveBeenCalledWith("s1", { cron_expr: "0 9 * * *", enabled: false }))
  })

  it("Edit on a webhook row opens the webhook editor", async () => {
    h.webhooks = [webhook]
    h.fetcher.mockResolvedValue(json({ items: [], next_cursor: null }))
    renderTab()
    fireEvent.click(screen.getByRole("button", { name: "Edit webhook competitor-change" }))
    expect(await screen.findByRole("dialog", { name: /Edit webhook/ })).toBeInTheDocument()
  })

  it("a planned one-time start is a row of the list and can be cancelled there", async () => {
    h.starts = [{ id: "ps1", pipeline_slug: "weekly", fire_at: "2030-01-02T09:00:00Z", status: "pending", can_cancel: true }]
    h.fetcher.mockResolvedValue(json({}))
    renderTab()
    const row = within(screen.getByTestId("routine-trigger-list")).getByText("One-time").closest("li")!
    expect(row).toHaveAttribute("data-kind", "once")
    fireEvent.click(within(row as HTMLElement).getByRole("button", { name: /Cancel this start/ }))
    await waitFor(() => expect(h.fetcher).toHaveBeenCalledWith("/api/v1/workspaces/ws/pipelines/pending/ps1/cancel", { method: "POST" }))
  })

  it("Add trigger › Webhook creates it in the dialog and shows the URL and secret once", async () => {
    h.fetcher.mockResolvedValue(json({ items: [], next_cursor: null }))
    renderTab()
    fireEvent.click(screen.getByRole("button", { name: "Add trigger" }))
    const dialog = screen.getByRole("dialog")
    fireEvent.click(within(dialog).getByRole("radio", { name: "Webhook" }))
    fireEvent.change(within(dialog).getByLabelText("Webhook name"), { target: { value: "github-push" } })
    fireEvent.click(within(dialog).getByRole("button", { name: "Create webhook" }))
    await waitFor(() => expect(h.createWebhook).toHaveBeenCalledWith(expect.objectContaining({ name: "github-push", target_pipeline_slug: "weekly", ingress_profile: "crewship", enabled: true })))
    expect(await screen.findByText(/copy values now/i)).toBeInTheDocument()
  })

  it("Add trigger › Webhook creates no second one when nobody knows how the first ended", async () => {
    h.fetcher.mockResolvedValue(json({ items: [], next_cursor: null }))
    h.createWebhook.mockRejectedValueOnce(createdUnseen("webhook", "the list of triggers"))
    renderTab()
    fireEvent.click(screen.getByRole("button", { name: "Add trigger" }))
    const dialog = within(screen.getByRole("dialog"))
    fireEvent.click(dialog.getByRole("radio", { name: "Webhook" }))
    fireEvent.change(dialog.getByLabelText("Webhook name"), { target: { value: "github-push" } })
    fireEvent.click(dialog.getByRole("button", { name: "Create webhook" }))
    expect(await dialog.findByText(/Check the list of triggers before creating it again/)).toBeInTheDocument()
    fireEvent.change(dialog.getByLabelText("Webhook name"), { target: { value: "another" } })
    expect(dialog.getByRole("button", { name: "Create webhook" })).toBeDisabled()
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Enter", metaKey: true })
    expect(dialog.getByLabelText("Webhook name")).toHaveValue("another")
    expect(h.createWebhook).toHaveBeenCalledTimes(1)
  })

  it("Turn off is not called failed when its answer broke off", async () => {
    h.schedules = [schedule]
    h.fetcher.mockResolvedValue(json([]))
    h.update.mockRejectedValueOnce(savedUnseen())
    vi.mocked(toast.error).mockClear()
    renderTab()
    openRowMenu("Schedule Every day at 09:00")
    fireEvent.click(await screen.findByRole("menuitem", { name: "Turn off" }))
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Save not confirmed", expect.anything()))
    expect(toast.error).toHaveBeenCalledTimes(1)
  })

  it("saving a schedule's answers is not called failed when its answer broke off", async () => {
    h.schedules = [schedule]
    h.fetcher.mockResolvedValue(json([]))
    h.update.mockRejectedValueOnce(savedUnseen())
    vi.mocked(toast.error).mockClear()
    renderTab()
    openRowMenu("Schedule Every day at 09:00")
    fireEvent.click(await screen.findByRole("menuitem", { name: "Answers…" }))
    fireEvent.click(await screen.findByRole("button", { name: "Save inputs" }))
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Save not confirmed", expect.anything()))
    expect(screen.getByRole("dialog")).toBeInTheDocument()
  })

  it("each schedule and webhook row carries its #schedule-/#webhook- anchor, and the URL hash focuses it", async () => {
    // ⌘K schedule hits and the calendar link to /routines?slug=…&view=plan#schedule-<id>;
    // the row is the deep-link target, as it was on the Plan tab.
    h.schedules = [schedule]
    h.webhooks = [webhook]
    h.fetcher.mockResolvedValue(json({ items: [], next_cursor: null }))
    const scrollIntoView = vi.fn()
    Element.prototype.scrollIntoView = scrollIntoView
    window.history.replaceState(null, "", "/routines?slug=weekly&view=plan#schedule-s1")
    try {
      renderTab()
      const list = screen.getByTestId("routine-trigger-list")
      const row = list.querySelector("li#schedule-s1")
      expect(row).not.toBeNull()
      expect(row).toHaveAttribute("data-kind", "schedule")
      expect(list.querySelector("li#webhook-w1")).toHaveAttribute("data-kind", "webhook")
      await waitFor(() => expect(document.activeElement).toBe(row))
      expect(scrollIntoView).toHaveBeenCalledWith({ block: "center" })
    } finally {
      window.history.replaceState(null, "", "/")
    }
  })

  it("an edited schedule shows its new recurrence without a reload", async () => {
    // The page computes the rows once from its own schedules list; the tab
    // saves through its own. After Save the row must follow the tab's list.
    h.schedules = [schedule]
    h.fetcher.mockResolvedValue(json({ items: [], next_cursor: null }))
    const staleRows = routineTriggerRows({ slug: "weekly", lifecycle: "active", schedules: [schedule] as never[], webhooks: [], automations: [] })
    const view = render(<RoutineTriggersTab workspaceId="ws" routine={routine} lifecycle="active" depth="simple" rows={staleRows} onOpenRun={vi.fn()} onSettings={vi.fn()} />)
    expect(within(screen.getByTestId("routine-trigger-list")).getByText("Every day at 09:00")).toBeInTheDocument()
    h.schedules = [{ ...schedule, cron_expr: "15 3 * * *", timezone: "Europe/Prague" }]
    view.rerender(<RoutineTriggersTab workspaceId="ws" routine={routine} lifecycle="active" depth="simple" rows={staleRows} onOpenRun={vi.fn()} onSettings={vi.fn()} />)
    const list = screen.getByTestId("routine-trigger-list")
    expect(within(list).getByText("Every day at 03:15")).toBeInTheDocument()
    expect(within(list).queryByText("Every day at 09:00")).toBeNull()
    expect(list.querySelector("li#schedule-s1")).toHaveTextContent(/Europe\/Prague/)
  })

  it("a draft-only routine has nothing to start yet", () => {
    render(<RoutineTriggersTab workspaceId="ws" routine={{ ...routine, head_version: 0, draft_only: true }} lifecycle="active" depth="simple" rows={[]} onOpenRun={vi.fn()} onSettings={vi.fn()} />)
    expect(screen.getByText(/Not live yet/)).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Add trigger" })).toBeNull()
  })
})


it.each([
  ["capacity", "skipped: capacity"],
  ["catchup", "skipped: catch-up"],
  ["inactive", "skipped: routine inactive"],
  ["busy", "skipped: previous run busy"],
  [undefined, "skipped: reason unavailable"],
  ["future_reason", "skipped: reason unavailable"],
])("keeps recorded %s history in the mounted trigger row", (last_skip_reason, label) => {
  h.schedules = [{ ...schedule, last_run_at: "2026-11-16T10:00:00Z", last_status: "SKIPPED", last_skip_reason, last_missed_count: 4 }]
  const rows = routineTriggerRows({ slug: routine.slug, lifecycle: "disabled", schedules: h.schedules as never[], webhooks: [], automations: [] })
  render(<RoutineTriggersTab workspaceId="ws" routine={routine} lifecycle="disabled" depth="simple" rows={rows} onOpenRun={vi.fn()} onSettings={vi.fn()} />)
  expect(screen.getByTestId("routine-trigger-list")).toHaveTextContent(label)
})

it("One-time keeps the same start after losing the receipt", async () => {
  h.fetcher.mockRejectedValueOnce(new TypeError("response lost")).mockResolvedValueOnce(json({ pending_id: "start-1" }))
  renderTab()
  fireEvent.click(screen.getByRole("button", { name: "Add trigger" }))
  fireEvent.click(screen.getByText("One-time"))
  fireEvent.click(screen.getByRole("button", { name: "Choose the time" }))
  fireEvent.change(await screen.findByLabelText("Start at"), { target: { value: "2030-01-03T08:00" } })
  fireEvent.click(screen.getByRole("button", { name: "Plan run" }))
  await waitFor(() => expect(h.fetcher).toHaveBeenCalledTimes(1))
  fireEvent.click(await screen.findByRole("button", { name: "Plan run" }))
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  const keys = h.fetcher.mock.calls.map(([,init]) => new Headers(init.headers).get("Idempotency-Key"))
  expect(keys[0]).toBeTruthy()
  expect(keys).toEqual([keys[0], keys[0]])
})

describe("typing while a trigger is being saved", () => {
  // A save that waits for `land`, so the test can type in between.
  const slowSave = () => {
    let land!: () => void
    const gate = new Promise<void>((resolve) => { land = resolve })
    h.update.mockImplementationOnce(async () => { await gate; return {} })
    return async () => { await act(async () => land()) }
  }
  const openSchedule = async () => {
    h.schedules = [schedule]
    h.fetcher.mockResolvedValue(json({ items: [], next_cursor: null }))
    renderTab()
    fireEvent.click(screen.getByRole("button", { name: "Edit schedule Every day at 09:00" }))
    return within(await screen.findByRole("dialog"))
  }

  it.each([
    ["a newer name", "Later"],
    ["the old name put back", "Mornings"],
  ])("a schedule stays open with %s, and the next Save sends it", async (_, later) => {
    const land = slowSave()
    const dialog = await openSchedule()
    fireEvent.change(dialog.getByLabelText("Name"), { target: { value: "First" } })
    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    fireEvent.change(dialog.getByLabelText("Name"), { target: { value: later } })
    await land()

    expect(h.update).toHaveBeenLastCalledWith("s1", expect.objectContaining({ name: "First" }))
    expect(dialog.getByLabelText("Name")).toHaveValue(later)
    expect(dialog.getByText("Saved. What you changed meanwhile is not saved yet.")).toBeInTheDocument()

    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument())
    expect(h.update).toHaveBeenLastCalledWith("s1", expect.objectContaining({ name: later }))
    expect(h.update).toHaveBeenCalledTimes(2)
  })

  it("a schedule left alone closes once it is saved, and a refused one stays", async () => {
    h.update.mockRejectedValueOnce(new Error("no"))
    const dialog = await openSchedule()
    fireEvent.change(dialog.getByLabelText("Name"), { target: { value: "First" } })
    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Update failed", expect.objectContaining({ description: "no" })))
    expect(dialog.getByLabelText("Name")).toHaveValue("First")
    await waitFor(() => expect(dialog.getByRole("button", { name: "Save" })).toBeEnabled())
    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument())
  })

  it("a save nobody confirmed is not called failed, and the old name put back is sent again", async () => {
    h.update.mockRejectedValueOnce(savedUnseen())
    const dialog = await openSchedule()
    fireEvent.change(dialog.getByLabelText("Name"), { target: { value: "First" } })
    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Save not confirmed", expect.objectContaining({ description: expect.stringContaining("Save again") })))
    fireEvent.change(dialog.getByLabelText("Name"), { target: { value: "Mornings" } })
    await waitFor(() => expect(dialog.getByRole("button", { name: "Save" })).toBeEnabled())
    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(h.update).toHaveBeenLastCalledWith("s1", expect.objectContaining({ name: "Mornings" })))
  })

  it("a save that lands late does not close another schedule opened since", async () => {
    const land = slowSave()
    const dialog = await openSchedule()
    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" })
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument())
    fireEvent.click(screen.getByRole("button", { name: "Edit schedule Every day at 09:00" }))
    await land()
    expect(screen.getByRole("dialog")).toBeInTheDocument()
  })

  const openWebhook = async () => {
    h.webhooks = [webhook]
    h.fetcher.mockResolvedValue(json({ items: [], next_cursor: null }))
    renderTab()
    fireEvent.click(screen.getByRole("button", { name: "Edit webhook competitor-change" }))
    return within(await screen.findByRole("dialog"))
  }
  const slowWebhookSave = (answer: Record<string, unknown> = {}) => {
    let land!: () => void
    const gate = new Promise<void>((resolve) => { land = resolve })
    h.updateWebhook.mockImplementationOnce(async () => { await gate; return answer })
    return async () => { await act(async () => land()) }
  }

  it.each([
    ["a newer name", "Later"],
    ["the old name put back", "competitor-change"],
  ])("a webhook stays open with %s, and the next Save sends it", async (_, later) => {
    const land = slowWebhookSave()
    const dialog = await openWebhook()
    fireEvent.change(dialog.getByLabelText("Name"), { target: { value: "First" } })
    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    fireEvent.change(dialog.getByLabelText("Name"), { target: { value: later } })
    await land()

    expect(h.updateWebhook).toHaveBeenLastCalledWith("w1", expect.objectContaining({ name: "First" }))
    expect(dialog.getByLabelText("Name")).toHaveValue(later)

    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument())
    expect(h.updateWebhook).toHaveBeenLastCalledWith("w1", expect.objectContaining({ name: later }))
    expect(h.updateWebhook).toHaveBeenCalledTimes(2)
  })

  it.each([
    ["schedule", "a newer name", "Later"],
    ["schedule", "the old name put back", "Mornings"],
    ["webhook", "a newer name", "Later"],
    ["webhook", "the old name put back", "competitor-change"],
  ])("closing a %s during the save asks before it drops %s", async (kind, _, later) => {
    const land = kind === "webhook" ? slowWebhookSave() : slowSave()
    const dialog = await (kind === "webhook" ? openWebhook() : openSchedule())
    const field = dialog.getByLabelText("Name")
    fireEvent.change(field, { target: { value: "First" } })
    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    fireEvent.change(field, { target: { value: later } })
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" })
    expect(await screen.findByText("Discard the changes that are not saved yet?")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
    await land()
    expect(field).toBeInTheDocument()
    expect(field).toHaveValue(later)
  })

  it("saving the rest of a webhook does not rotate its secret a second time", async () => {
    const land = slowWebhookSave({ ...webhook, signing_secret: "sec_new" })
    const dialog = await openWebhook()
    fireEvent.click(dialog.getByRole("switch", { name: "Rotate signing secret" }))
    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    fireEvent.click(await screen.findByRole("button", { name: "Rotate and save" }))
    await waitFor(() => expect(h.updateWebhook).toHaveBeenCalledWith("w1", expect.objectContaining({ rotate_secret: true })))
    fireEvent.change(dialog.getByLabelText("Name"), { target: { value: "Later" } })
    await land()

    expect(dialog.getByLabelText("Name")).toHaveValue("Later")
    expect(dialog.getByRole("switch", { name: "Rotate signing secret" })).not.toBeChecked()
    fireEvent.click(dialog.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument())
    expect(h.updateWebhook.mock.calls[1][1]).not.toHaveProperty("rotate_secret")
    expect(screen.getByText("Signing secret rotated — copy it now")).toBeInTheDocument()
  })
})
