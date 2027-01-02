import { describe, it, expect, vi, beforeEach } from "vitest"
import { render as renderUI, screen, fireEvent, waitFor, act, cleanup, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { toast } from "sonner"
import { apiFetch } from "@/lib/api-fetch"
import { RoutinesDetailPanel } from "../routines-detail-panel"
import { Workflow } from "lucide-react"
import { SubBar } from "@/components/layout/sub-bar"
import type { PipelineRunRecord } from "@/hooks/use-pipeline-run-records"


// The detail card includes Share and uses the same query provider as the app.
function render(ui: Parameters<typeof renderUI>[0]) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return renderUI(ui, { wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider> })
}

// Hoisted holder so vi.mock factories can read per-test state.
const h = vi.hoisted(() => ({
  access: { role: "OWNER", capabilities: [] as string[] },
  records: [] as unknown[],
  refreshRecords: vi.fn(),
  serverRun: null as null | "conditional" | "denied",
}))

vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "planner" } } }) }))
vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() },
}))

vi.mock("@/lib/api-fetch", () => ({
  apiFetch: vi.fn(),
}))

vi.mock("@/hooks/use-realtime", () => ({
  useRealtimeEvent: () => {},
  useRealtimeEventSafe: () => {},
}))

vi.mock("@/hooks/use-access-mode", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/use-access-mode")>()),
  useAccessMode: () => "trusted",
}))

vi.mock("@/hooks/use-abilities", () => ({
  useAbilities: () => ({ abilities: {}, ...h.access, loading: false }),
}))

// The toolbar now consumes the server's access verdict. Keep these existing
// toolbar tests focused on run/form behavior; the real fetch lifecycle has
// its own useAccessMe tests.
vi.mock("@/hooks/use-access-me", () => ({
  useAccessMe: () => ({
    access: { actions: { run: {
      state: h.serverRun ?? (["OWNER", "ADMIN", "MANAGER"].includes(h.access.role) || h.access.capabilities.includes("routine.run") ? "conditional" : "denied"),
      reason: "missing_role_or_capability",
    } } },
    loading: false,
    error: false,
    refresh: vi.fn(),
  }),
}))

vi.mock("@/hooks/use-pending-approval", () => ({
  usePendingApproval: () => ({
    waitpoint: null,
    loading: false,
    error: null,
    deciding: false,
    decide: vi.fn(),
    refresh: vi.fn(),
  }),
}))

vi.mock("@/hooks/use-pipeline-run-records", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/use-pipeline-run-records")>()),
  usePipelineRunRecords: () => ({
    records: h.records,
    legacy: false,
    loading: false,
    error: null,
    refresh: h.refreshRecords,
  }),
}))

// Stub the heavy sub-tabs so this test stays about the header toolbar.
vi.mock("@/components/features/routines/routine-runs-tab", () => ({
  RoutineRunsTab: () => <div data-testid="runs-tab" />,
}))
vi.mock("@/components/features/routines/routine-versions-tab", () => ({
  RoutineVersionsTab: () => <div data-testid="versions-tab" />,
}))
vi.mock("@/components/features/routines/routine-schedules-tab", () => ({
  RoutineSchedulesTab: () => <div data-testid="schedules-tab" />,
}))
vi.mock("@/components/features/routines/routine-webhooks-tab", () => ({
  RoutineWebhooksTab: () => <div data-testid="webhooks-tab" />,
}))
vi.mock("@/components/features/routines/routine-flow-diagram", () => ({
  RoutineFlowDiagram: () => <div data-testid="flow-diagram" />,
}))
vi.mock("@/components/features/routines/routine-dry-run-report", () => ({
  RoutineDryRunReport: () => <div data-testid="dry-run-report" />,
}))
vi.mock("@/components/features/routines/routine-approval-banner", () => ({
  RoutineApprovalBanner: () => <div data-testid="approval-banner" />,
}))
vi.mock("@/components/features/activity/pipeline-run-activity", () => ({
  PipelineRunActivity: () => <div data-testid="run-activity" />,
}))

const NOW = new Date().toISOString()

const ROUTINE = {
  id: "pipe-1",
  slug: "daily-report",
  name: "Daily report",
  dsl_version: "1",
  definition: {},
  definition_hash: "h",
  ephemeral: false,
  workspace_visible: true,
  invocation_count: 3,
  authored_via: "ui",
  created_at: NOW,
  updated_at: NOW,
  status: "active",
}

function activeRecord(id: string): PipelineRunRecord {
  return {
    id,
    pipeline_id: "pipe-1",
    pipeline_slug: "daily-report",
    status: "running",
    mode: "run",
    started_at: NOW,
    cost_usd: 0,
    duration_ms: 0,
    triggered_via: "manual",
  }
}

beforeEach(() => { h.access.role = "OWNER"; h.access.capabilities = []; h.serverRun = null })

const okJSON = (body: unknown) =>
  ({
    ok: true,
    status: 200,
    json: async () => body,
    text: async () => JSON.stringify(body),
  }) as unknown as Response

const defaultProps = {
  workspaceId: "ws-1",
  slug: "daily-report",
  onClose: vi.fn(),
  onChanged: vi.fn(),
}

function mockApi({
  cancel = okJSON({ run_id: "run-live-1", cancel_requested: true }),
  run = okJSON({ run_id: "run-new-1", status: "running" }),
}: { cancel?: Response; run?: Response } = {}) {
  vi.mocked(apiFetch).mockImplementation(async (url, init) => {
    const u = String(url)
    if (
      init?.method === "POST" &&
      u.includes("/pipelines/runs/") &&
      u.endsWith("/cancel")
    ) {
      return cancel
    }
    if (init?.method === "POST" && u.endsWith("/run")) {
      return run
    }
    return okJSON(ROUTINE)
  })
}

async function renderPanel() {
  // The heading can paint before the banner's initial effect clears its
  // selection. Flush that effect before a Stop click selects a run.
  await act(async () => { render(<RoutinesDetailPanel {...defaultProps} />) })
  await waitFor(() => expect(screen.getByText("Daily report")).toBeInTheDocument())
}

/** Stop lives in the live-run banner and asks first. */
async function stopFromBanner() {
  const banner = screen.getByTestId("routine-live-run-banner")
  fireEvent.click(within(banner).getByRole("button", { name: "Stop" }))
  const dialog = await screen.findByRole("alertdialog", { name: "Stop this run?" })
  expect(within(dialog).getByText("Stop this run?")).toBeInTheDocument()
  fireEvent.click(within(dialog).getByRole("button", { name: "Stop run" }))
}

describe("<RoutinesDetailPanel> — a start that waits", () => {
  const start = async (answer: unknown) => {
    vi.mocked(toast.success).mockClear()
    vi.mocked(toast.error).mockClear()
    mockApi({ run: okJSON(answer) })
    await renderPanel()
    fireEvent.click(screen.getByRole("button", { name: /^Run$/ }))
    const dialog = await screen.findByRole("dialog")
    fireEvent.click(within(dialog).getByRole("button", { name: "Run now" }))
  }

  it("says that a queued start waits, not that it failed", async () => {
    await start({ pending_id: "pnd_1", status: "SCHEDULED", queued: true, reason: "concurrency_limit" })
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Waiting to start", expect.objectContaining({ description: expect.stringContaining("Another run is in progress") })))
    expect(toast.error).not.toHaveBeenCalled()
  })

  it("still says so when the server cannot tell what became of the start", async () => {
    await start({ pending_id: "pnd_1", status: "UNKNOWN" })
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Run failed", expect.anything()))
    expect(toast.success).not.toHaveBeenCalled()
  })
})

describe("<RoutinesDetailPanel> — live-run banner and Stop", () => {
  beforeEach(() => {
    h.records = []
    mockApi()
  })

  it("shows no banner and no Stop when no run is active", async () => {
    await renderPanel()
    expect(screen.queryByTestId("routine-live-run-banner")).toBeNull()
    expect(screen.queryByRole("button", { name: "Stop" })).toBeNull()
    expect(screen.queryByRole("button", { name: "Cancel" })).toBeNull()
  })

  it("names a waiting run and offers Decide, which opens the run", async () => {
    h.records = [{ ...activeRecord("run-wait-1"), status: "waiting" }]
    const onRunStarted = vi.fn()
    render(<RoutinesDetailPanel {...defaultProps} onRunStarted={onRunStarted} />)
    await waitFor(() => expect(screen.getByText("Daily report")).toBeInTheDocument())
    const banner = screen.getByTestId("routine-live-run-banner")
    expect(banner).toHaveTextContent("A run is waiting for your decision")
    fireEvent.click(screen.getByRole("button", { name: "Decide" }))
    expect(onRunStarted).toHaveBeenCalledWith("run-wait-1")
  })

  it("stops the active run after confirming and toasts Stop requested", async () => {
    h.records = [activeRecord("run-live-1")]
    await renderPanel()
    expect(screen.getByTestId("routine-live-run-banner")).toHaveTextContent("A run is in progress")
    expect(screen.getByRole("button", { name: "Watch" })).toBeInTheDocument()
    await stopFromBanner()
    await waitFor(() => {
      expect(apiFetch).toHaveBeenCalledWith(
        "/api/v1/workspaces/ws-1/pipelines/runs/run-live-1/cancel",
        expect.objectContaining({ method: "POST" }),
      )
      expect(toast.success).toHaveBeenCalledWith("Stop requested", expect.anything())
      expect(h.refreshRecords).toHaveBeenCalled()
    })
  })

  it("surfaces 403 as a permission toast", async () => {
    h.records = [activeRecord("run-live-1")]
    mockApi({
      cancel: {
        ok: false,
        status: 403,
        statusText: "Forbidden",
        json: async () => ({}),
        text: async () => "Forbidden",
      } as unknown as Response,
    })
    await renderPanel()
    await stopFromBanner()
    await waitFor(() => {
      expect(apiFetch).toHaveBeenCalledWith(
        "/api/v1/workspaces/ws-1/pipelines/runs/run-live-1/cancel",
        expect.objectContaining({ method: "POST" }),
      )
      expect(toast.error).toHaveBeenCalledWith(
        "Stop failed",
        expect.objectContaining({
          description: expect.stringMatching(/Owner or Admin/),
        }),
      )
    })
  })
})

describe("<RoutinesDetailPanel> — 422 missing-integration toast", () => {
  beforeEach(() => {
    h.records = []
    mockApi({
      run: {
        ok: false,
        status: 422,
        statusText: "Unprocessable Entity",
        json: async () => ({}),
        text: async () =>
          JSON.stringify({
            missing_integrations: ["slack"],
            detail: "Slack is not connected for crew Ops",
          }),
      } as unknown as Response,
    })
  })

  it("explains the missing integration in English with a Manage integrations action", async () => {
    await renderPanel()
    fireEvent.click(screen.getByRole("button", { name: "Run" }))
    fireEvent.click(screen.getByRole("dialog").querySelector("button[type=submit]")!)
    await waitFor(() => expect(toast.error).toHaveBeenCalled())
    const [message, opts] = vi.mocked(toast.error).mock.calls[0] as [
      string,
      { description?: string; action?: { label: string } },
    ]
    // English copy — the Czech string is the regression.
    expect(message).not.toMatch(/Tahle|potřebuje|připojená/)
    expect(message).toMatch(/Slack/)
    expect(message).toMatch(/integration/i)
    expect(opts.description).toBe("Slack is not connected for crew Ops")
    expect(opts.action?.label).toBe("Manage integrations")
  })
})

// ── The open input form belongs to the routine that opened it ────────────
//
// This panel is a detail view over a list. Picking another row changes the
// `slug` prop under a dialog that is already open, and the submit posts to
// whatever `slug` is at that moment — so a form built from routine A's
// declared inputs could start routine B with values B never declared. Not a
// theoretical ordering: clicking a second row while the form is up is the
// obvious thing to do when you realise you opened the wrong one.
describe("<RoutinesDetailPanel> — the input form and the selected routine", () => {
  const WITH_INPUTS = {
    ...ROUTINE,
    slug: "routine-a",
    name: "Routine A",
    definition: {
      inputs: [{ name: "obdobi", type: "string", default: "2026-01" }],
    },
  }
  const OTHER = {
    ...ROUTINE,
    slug: "routine-b",
    name: "Routine B",
    definition: { inputs: [{ name: "quarter", type: "string" }] },
  }

  function mockFor(routine: typeof ROUTINE) {
    vi.mocked(apiFetch).mockImplementation(async (url, init) => {
      const u = String(url)
      if (init?.method === "POST" && u.endsWith("/run")) {
        return okJSON({ run_id: "run-x", status: "running" })
      }
      return okJSON(u.includes("routine-b") ? OTHER : routine)
    })
  }

  it("closes the form when the selection moves to another routine", async () => {
    mockFor(WITH_INPUTS)
    const { rerender } = render(
      <RoutinesDetailPanel {...defaultProps} slug="routine-a" />,
    )
    await waitFor(() => expect(screen.getByText("Routine A")).toBeInTheDocument())

    fireEvent.click(screen.getByRole("button", { name: /^Run$/ }))
    await waitFor(() => expect(screen.getByRole("dialog")).toBeInTheDocument())
    expect(screen.getByLabelText(/obdobi/i)).toBeInTheDocument()

    rerender(<RoutinesDetailPanel {...defaultProps} slug="routine-b" />)

    // Gone, rather than left showing A's fields above B's name.
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  })

  it("never posts a run for a routine the form was not built from", async () => {
    mockFor(WITH_INPUTS)
    const { rerender } = render(
      <RoutinesDetailPanel {...defaultProps} slug="routine-a" />,
    )
    await waitFor(() => expect(screen.getByText("Routine A")).toBeInTheDocument())
    fireEvent.click(screen.getByRole("button", { name: /^Run$/ }))
    await waitFor(() => expect(screen.getByRole("dialog")).toBeInTheDocument())

    vi.mocked(apiFetch).mockClear()
    rerender(<RoutinesDetailPanel {...defaultProps} slug="routine-b" />)
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())

    // Whatever else happened, no run was started — and in particular not
    // one addressed to routine-b carrying routine-a's obdobi.
    const runPosts = vi
      .mocked(apiFetch)
      .mock.calls.filter(
        ([u, init]) => init?.method === "POST" && String(u).endsWith("/run"),
      )
    expect(runPosts).toEqual([])
  })

  it("refuses to open a form while the loaded routine is not the selected one", async () => {
    // fetchRoutine sets `loading` but leaves `routine` on the previous one
    // until the response lands, and the toolbar renders under
    // `{routine && …}` — so for the width of that fetch the Run button is
    // live while the panel still shows the last routine's definition.
    // Opening there builds the form from A's inputs and posts it to B.
    let release: () => void = () => {}
    vi.mocked(apiFetch).mockImplementation(async (url, init) => {
      const u = String(url)
      if (init?.method === "POST" && u.endsWith("/run")) {
        return okJSON({ run_id: "run-x", status: "running" })
      }
      if (u.includes("routine-b")) {
        // Hold routine B's fetch open: `slug` is already B, `routine` is
        // still A. That window is the bug.
        await new Promise<void>((r) => {
          release = r
        })
        return okJSON(OTHER)
      }
      return okJSON(WITH_INPUTS)
    })

    const { rerender } = render(
      <RoutinesDetailPanel {...defaultProps} slug="routine-a" />,
    )
    await waitFor(() => expect(screen.getByText("Routine A")).toBeInTheDocument())

    rerender(<RoutinesDetailPanel {...defaultProps} slug="routine-b" />)
    // A's toolbar is still on screen, under B's slug.
    await waitFor(() =>
      expect(screen.getByRole("button", { name: /^Run$/ })).toBeInTheDocument(),
    )
    fireEvent.click(screen.getByRole("button", { name: /^Run$/ }))

    // No form, and nothing started. Opening one here could only be wrong.
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
    const runPosts = vi
      .mocked(apiFetch)
      .mock.calls.filter(
        ([u, init]) => init?.method === "POST" && String(u).endsWith("/run"),
      )
    expect(runPosts).toEqual([])

    release()
  })

  it("still runs the selected routine with its own inputs", async () => {
    // The guard must not cost the ordinary path.
    mockFor(WITH_INPUTS)
    render(<RoutinesDetailPanel {...defaultProps} slug="routine-a" />)
    await waitFor(() => expect(screen.getByText("Routine A")).toBeInTheDocument())

    fireEvent.click(screen.getByRole("button", { name: /^Run$/ }))
    await waitFor(() => expect(screen.getByRole("dialog")).toBeInTheDocument())
    fireEvent.change(screen.getByLabelText(/obdobi/i), {
      target: { value: "2026-07" },
    })
    fireEvent.click(screen.getByRole("dialog").querySelector("button[type=submit]")!)

    await waitFor(() => {
      const post = vi
        .mocked(apiFetch)
        .mock.calls.find(
          ([u, init]) => init?.method === "POST" && String(u).endsWith("/run"),
        )
      expect(post).toBeTruthy()
      expect(String(post![0])).toContain("/pipelines/routine-a/run")
      expect(new Headers(post![1]?.headers).get("Prefer")).toBe("respond-async")
      expect(new Headers(post![1]?.headers).get("Idempotency-Key")).toBeTruthy()
      expect(JSON.parse((post![1] as RequestInit).body as string)).toEqual({
        inputs: { obdobi: "2026-07" },
      })
    })
  })

  it("keeps a planned start and its key when the server response is lost", async () => {
    const keys: (string | null)[] = []
    vi.mocked(apiFetch).mockImplementation(async (_, init) => {
      if (init?.method !== "POST") return okJSON(WITH_INPUTS)
      keys.push(new Headers(init.headers).get("Idempotency-Key"))
      if (keys.length === 1) throw new TypeError("response lost")
      return Response.json({ pending_id: "pending-1" }, { headers: { "Idempotency-Replayed": "true" } })
    })
    render(<RoutinesDetailPanel {...defaultProps} slug="routine-a" />)
    await screen.findByText("Routine A")
    fireEvent.click(screen.getByRole("button", { name: /^Run$/ }))
    const dialog = await screen.findByRole("dialog")
    fireEvent.click(within(dialog).getByRole("radio", { name: "Later" }))
    fireEvent.change(within(dialog).getByLabelText(/obdobi/i), { target: { value: "2026-07" } })
    fireEvent.change(within(dialog).getByLabelText("Start at"), { target: { value: "2030-01-02T09:00" } })
    fireEvent.click(within(dialog).getByRole("button", { name: "Plan run" }))
    await waitFor(() => expect(keys).toHaveLength(1))
    expect(keys[0]).toBeTruthy()
    const retry = screen.getByRole("button", { name: "Plan run" })
    await waitFor(() => expect(retry).toBeEnabled())
    fireEvent.click(retry)
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
    expect(keys).toEqual([keys[0], keys[0]])
    expect(toast.success).toHaveBeenCalledWith("This start was already planned.")
  })

  it("Later in the run dialog sends fire_at to …/run, a one-time start (R14)", async () => {
    mockFor(WITH_INPUTS)
    render(<RoutinesDetailPanel {...defaultProps} slug="routine-a" />)
    await waitFor(() => expect(screen.getByText("Routine A")).toBeInTheDocument())
    fireEvent.click(screen.getByRole("button", { name: /^Run$/ }))
    const dialog = await screen.findByRole("dialog")
    fireEvent.click(within(dialog).getByRole("radio", { name: "Later" }))
    fireEvent.change(within(dialog).getByLabelText(/obdobi/i), { target: { value: "2026-07" } })
    fireEvent.change(within(dialog).getByLabelText("Start at"), { target: { value: "2030-01-02T09:00" } })
    fireEvent.click(within(dialog).getByRole("button", { name: "Plan run" }))
    await waitFor(() => {
      const post = vi.mocked(apiFetch).mock.calls.find(([u, init]) => init?.method === "POST" && String(u).endsWith("/run"))
      expect(post).toBeTruthy()
      expect(JSON.parse((post![1] as RequestInit).body as string)).toEqual({
        inputs: { obdobi: "2026-07" },
        fire_at: new Date("2030-01-02T09:00").toISOString(),
      })
    })
  })

  it("Test run in the run dialog posts …/dry_run with the inputs (R14)", async () => {
    // Test run tests the live version, so the routine must be published.
    mockFor({ ...WITH_INPUTS, head_version: 2 } as typeof ROUTINE)
    render(<RoutinesDetailPanel {...defaultProps} slug="routine-a" />)
    await waitFor(() => expect(screen.getByText("Routine A")).toBeInTheDocument())
    fireEvent.click(screen.getByRole("button", { name: /^Run$/ }))
    const dialog = await screen.findByRole("dialog")
    fireEvent.click(within(dialog).getByRole("radio", { name: "Test run" }))
    expect(within(dialog).getByText("No side effects")).toBeInTheDocument()
    fireEvent.change(within(dialog).getByLabelText(/obdobi/i), { target: { value: "2026-07" } })
    fireEvent.click(within(dialog).getByRole("button", { name: "Start test run" }))
    await waitFor(() => {
      const post = vi.mocked(apiFetch).mock.calls.find(([u, init]) => init?.method === "POST" && String(u).endsWith("/dry_run"))
      expect(post).toBeTruthy()
      expect(JSON.parse((post![1] as RequestInit).body as string)).toEqual({ inputs: { obdobi: "2026-07" } })
    })
  })
})

describe("routine start delivery", () => {
  it("reuses the start key after a lost response and renews it after confirmation", async () => {
    vi.clearAllMocks()
    h.records = []
    const post = vi
      .fn()
      .mockRejectedValueOnce(new TypeError("Response lost"))
      .mockResolvedValue(okJSON({ run_id: "recovered-run", status: "running" }))
    vi.mocked(apiFetch).mockImplementation(async (url, init) => {
      if (init?.method === "POST" && String(url).endsWith("/run")) return post(url, init)
      return okJSON(ROUTINE)
    })
    await renderPanel()
    fireEvent.click(screen.getByRole("button", { name: "Run" }))
    fireEvent.click(screen.getByRole("dialog").querySelector("button[type=submit]")!)
    await waitFor(() => expect(toast.error).toHaveBeenCalled())
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Run" })).not.toBeDisabled(),
    )
    fireEvent.click(screen.getByRole("button", { name: "Run" }))
    fireEvent.click(screen.getByRole("dialog").querySelector("button[type=submit]")!)
    await waitFor(() => expect(toast.success).toHaveBeenCalled())
    const key = (i: number) =>
      new Headers(post.mock.calls[i][1].headers).get("Idempotency-Key")
    expect(key(0)).toBeTruthy()
    expect(key(1)).toBe(key(0))
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Run" })).not.toBeDisabled(),
    )
    fireEvent.click(screen.getByRole("button", { name: "Run" }))
    fireEvent.click(screen.getByRole("dialog").querySelector("button[type=submit]")!)
    await waitFor(() => expect(post).toHaveBeenCalledTimes(3))
    expect(key(2)).not.toBe(key(0))
  })

  it("sends one request for two submissions before React rerenders", async () => {
    vi.clearAllMocks()
    h.records = []
    let finish!: (r: Response) => void
    const post = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          finish = resolve
        }),
    )
    vi.mocked(apiFetch).mockImplementation(async (url, init) => {
      if (init?.method === "POST" && String(url).endsWith("/run")) return post()
      return okJSON(ROUTINE)
    })
    await renderPanel()
    fireEvent.click(screen.getByRole("button", { name: "Run" }))
    const run = screen
      .getByRole("dialog")
      .querySelector<HTMLButtonElement>("button[type=submit]")!
    act(() => {
      run.click()
      run.click()
    })
    expect(post).toHaveBeenCalledTimes(1)
    await act(async () => {
      finish(okJSON({ run_id: "one-run" }))
    })
  })
})

it.each(["missing run ID", "unreadable JSON"])(
  "does not confirm a start with %s",
  async (failure) => {
    vi.clearAllMocks()
    h.records = []
    const invalid =
      failure === "missing run ID"
        ? okJSON({})
        : ({
            ok: true,
            json: async () => {
              throw new SyntaxError("Unreadable response")
            },
          } as unknown as Response)
    const post = vi
      .fn()
      .mockResolvedValueOnce(invalid)
      .mockResolvedValue(okJSON({ run_id: "recovered" }))
    vi.mocked(apiFetch).mockImplementation(async (url, init) => {
      if (init?.method === "POST" && String(url).endsWith("/run")) return post(url, init)
      return okJSON(ROUTINE)
    })
    await renderPanel()
    fireEvent.click(screen.getByRole("button", { name: "Run" }))
    fireEvent.click(screen.getByRole("dialog").querySelector("button[type=submit]")!)
    await waitFor(() => expect(toast.error).toHaveBeenCalled())
    expect(toast.success).not.toHaveBeenCalled()
    expect(defaultProps.onChanged).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: "Run" }))
    fireEvent.click(screen.getByRole("dialog").querySelector("button[type=submit]")!)
    await waitFor(() => expect(toast.success).toHaveBeenCalled())
    const key = (i: number) =>
      new Headers(post.mock.calls[i][1].headers).get("Idempotency-Key")
    expect(key(1)).toBe(key(0))
  },
)

describe("<RoutinesDetailPanel> — a slug with a draft and no published routine", () => {
  // A copy, a draft the lead saved, or one saved from the CLI: the routine
  // does not exist yet (404), but its draft does. The page is built from the
  // draft so it can be read and published; Run waits for the first version.
  const notFound = () =>
    ({ ok: false, status: 404, json: async () => ({ error: "not found" }), text: async () => "not found" }) as unknown as Response
  const DRAFT = {
    id: "drf_copy",
    slug: "daily-report-copy",
    revision: 1,
    base_pipeline_id: "",
    base_revision: 0,
    updated_at: "2026-09-15T10:00:00Z",
    document: {
      slug: "daily-report-copy",
      name: "Daily report (copy)",
      description: "Copied from Daily report.",
      definition: { name: "daily-report-copy", display_name: "Daily report (copy)", steps: [{ id: "a", type: "transform", transform: { input: "x", expression: "." } }] },
      author_crew_id: "crew-1",
    },
  }

  beforeEach(() => {
    h.records = []
    vi.mocked(apiFetch).mockImplementation(async (url) => {
      const u = String(url)
      if (u.endsWith("/pipelines/daily-report-copy/draft")) return okJSON(DRAFT)
      if (u.endsWith("/pipelines/daily-report-copy")) return notFound()
      return okJSON([])
    })
  })

  it("draft-only routine shows Not live yet, Test draft and Publish instead of Run", async () => {
    render(<RoutinesDetailPanel {...defaultProps} slug="daily-report-copy" />)
    expect(await screen.findByRole("heading", { name: "Daily report (copy)" })).toBeInTheDocument()
    expect(screen.queryByText(/fetch routine: 404/)).toBeNull()
    expect(screen.getByTestId("routine-state-line")).toHaveTextContent("Not live yet")
    expect(screen.queryByRole("button", { name: /^Run$/ })).toBeNull()
    const actions = within(screen.getByTestId("routine-page-actions"))
    expect(actions.getByRole("button", { name: "Test draft" })).toBeInTheDocument()
    expect(actions.getByRole("button", { name: "Publish" })).toBeInTheDocument()
    // The draft bar says what it is, in words.
    expect(screen.getByTestId("routine-draft-bar")).toHaveTextContent("This routine is not live yet")
  })

  it("ODCH-RT-13: the draft bar says Not tested yet, then what the last test of exactly this content said", async () => {
    const { unmount } = render(<RoutinesDetailPanel {...defaultProps} slug="daily-report-copy" />)
    await screen.findByRole("heading", { name: "Daily report (copy)" })
    expect(screen.getByTestId("routine-draft-test")).toHaveTextContent("Not tested yet")
    unmount()

    for (const [passed, text] of [[true, "Test run passed"], [false, "Test run failed"]] as const) {
      vi.mocked(apiFetch).mockImplementation(async (url) => {
        const u = String(url)
        if (u.endsWith("/pipelines/daily-report-copy/draft")) return okJSON({ ...DRAFT, test_result: { passed, status: passed ? "DRY_RUN_OK" : "FAILED", tested_at: new Date().toISOString() } })
        if (u.endsWith("/pipelines/daily-report-copy")) return notFound()
        return okJSON([])
      })
      const view = render(<RoutinesDetailPanel {...defaultProps} slug="daily-report-copy" />)
      await screen.findByRole("heading", { name: "Daily report (copy)" })
      expect(await screen.findByTestId("routine-draft-test")).toHaveTextContent(text)
      view.unmount()
    }
  })

  it("COM-12: with actionsInBar the page actions land in the SubBar's own slot, not in the page", async () => {
    render(
      <>
        <SubBar icon={Workflow} title="Routines" ariaLabel="Routines" />
        <RoutinesDetailPanel {...defaultProps} slug="daily-report-copy" actionsInBar />
      </>,
    )
    // Harbor 4 (v82): inside Routines the path names the routine, so the page has no name heading.
    expect(await screen.findByTestId("routine-page-header")).toBeInTheDocument()
    expect(screen.queryByRole("heading", { name: "Daily report (copy)" })).toBeNull()
    const slot = document.querySelector("[data-slot=sub-bar-actions]") as HTMLElement
    expect(within(slot).getByRole("button", { name: "Test draft" })).toBeInTheDocument()
    expect(within(slot).getByRole("button", { name: "Publish" })).toBeInTheDocument()
    expect(screen.queryByTestId("routine-page-actions")).toBeNull()
  })

  it("Test draft runs the test without side effects on the draft's definition", async () => {
    render(<RoutinesDetailPanel {...defaultProps} slug="daily-report-copy" />)
    const actions = within(await screen.findByTestId("routine-page-actions"))
    vi.mocked(apiFetch).mockImplementation(async (url) => {
      const u = String(url)
      if (u.endsWith("/pipelines/daily-report-copy/draft")) return okJSON(DRAFT)
      if (u.endsWith("/pipelines/test_run")) return okJSON({ status: "DRY_RUN_OK", save_token: "t" })
      if (u.endsWith("/pipelines/daily-report-copy")) return notFound()
      return okJSON([])
    })
    fireEvent.click(actions.getByRole("button", { name: "Test draft" }))
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Draft r1 passed the test", expect.anything()))
    const call = vi.mocked(apiFetch).mock.calls.find(([u]) => String(u).endsWith("/pipelines/test_run"))!
    expect(JSON.parse(String(call[1]?.body))).toMatchObject({ definition: DRAFT.document.definition, author_crew_id: "crew-1" })
    expect(vi.mocked(apiFetch).mock.calls.some(([u]) => /\/(run|publish)$/.test(String(u)))).toBe(false)
  })

  it("404 shows that the routine no longer exists, with a way back", async () => {
    vi.mocked(apiFetch).mockImplementation(async (url) => {
      const u = String(url)
      if (u.endsWith("/draft")) return okJSON({ id: "", slug: "gone", revision: 0, base_pipeline_id: "", base_revision: 0, document: {} })
      if (u.endsWith("/pipelines/gone")) return notFound()
      return okJSON([])
    })
    const onClose = vi.fn()
    render(<RoutinesDetailPanel {...defaultProps} slug="gone" onClose={onClose} />)
    expect(await screen.findByText("This routine doesn’t exist")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Back to routines" }))
    expect(onClose).toHaveBeenCalled()
  })

  it.each([403, 500, "network"])("preserves a draft lookup failure (%s) instead of reporting not found", async (status) => {
    vi.mocked(apiFetch).mockImplementation(async (url) => {
      if (String(url).endsWith("/draft")) {
        if (status === "network") throw new Error("Draft network unavailable")
        return { ok: false, status, json: async () => ({ error: `Draft request failed: ${status}` }) } as Response
      }
      if (String(url).endsWith("/pipelines/gone")) return notFound()
      return okJSON([])
    })
    render(<RoutinesDetailPanel {...defaultProps} slug="gone" />)
    expect(await screen.findByText(status === "network" ? "Draft network unavailable" : `Draft request failed: ${status}`)).toBeInTheDocument()
    expect(screen.queryByText(/fetch routine: 404/)).toBeNull()
  })
})


describe("routine Run permission", () => {
  it("uses the server verdict even when the local role suggests otherwise", async () => {
    h.access.role = "OWNER"
    h.serverRun = "denied"
    mockApi(); await renderPanel()
    expect(screen.getByText("Ask a workspace admin for permission to run routines.")).toBeVisible()
    expect(screen.getByRole("button", { name: "Run" })).toBeDisabled()
    cleanup()
    h.access.role = "VIEWER"
    h.serverRun = "conditional"
    mockApi(); await renderPanel()
    expect(screen.getByRole("button", { name: "Run" })).toBeEnabled()
  })
  it.each([
    ["MEMBER", [], false],
    ["VIEWER", [], false],
    ["VIEWER", ["routine.run"], true],
    ["MEMBER", ["routine.create"], false],
    ["MANAGER", [], true],
  ] as const)("%s with %j", async (role, caps, allowed) => {
    h.access.role = role; h.access.capabilities = [...caps]; h.records = []
    mockApi(); await renderPanel()
    const run = screen.getByRole("button", { name: "Run" })
    expect(run).toHaveProperty("disabled", !allowed)
    if (!allowed) {
      expect(run.parentElement).toHaveAttribute("title", expect.stringContaining("permission"))
      fireEvent.click(run)
      expect(vi.mocked(apiFetch).mock.calls.some(([, init]) => init?.method === "POST")).toBe(false)
    }
  })
})

describe("active recipe sample testing", () => {
  beforeEach(() => { h.records = [] })
  function sampleRoutine() {
    vi.mocked(apiFetch).mockResolvedValue(okJSON({ ...ROUTINE, definition: {
      dsl_version: "1.0", name: "daily-report", agentless: true,
      steps: [{ id: "value", name: "Prepare value", type: "transform", transform: { input: "1", expression: "." } }],
    } }))
  }
  async function openSampleStep() {
    sampleRoutine()
    // Flush the initial URL selection effect before changing tabs. The heading
    // can already be visible while that effect still has Overview to apply.
    await act(async () => { render(<RoutinesDetailPanel {...defaultProps} />) })
    expect(await screen.findByText("Daily report")).toBeInTheDocument()
    const tab = screen.getByRole("tab", { name: "Steps" })
    fireEvent.click(tab)
    const details = await waitFor(() => {
      expect(tab).toHaveAttribute("aria-selected", "true")
      const step = document.querySelector<HTMLDetailsElement>('details[data-step-id="value"]')
      expect(step).toHaveTextContent("Prepare value")
      return step!
    })
    details.open = true
    fireEvent(details, new Event("toggle"))
    expect(details).toBeInTheDocument()
    expect(details).toHaveAttribute("open")
    return details
  }
  it("opens captured-data testing from the actual recipe step without starting a run", async () => {
    const details = await openSampleStep()
    fireEvent.click(screen.getByRole("button", { name: "Test step" }))
    expect(details).toHaveAttribute("open")
    expect(screen.getByLabelText("Use captured run data")).toBeInTheDocument()
    expect(screen.getByText("Sample data · no external actions")).toBeInTheDocument()
    expect(apiFetch).not.toHaveBeenCalledWith(expect.stringMatching(/\/run$/), expect.anything())
    vi.mocked(apiFetch).mockResolvedValueOnce(okJSON({ status: "DRY_RUN_OK" }))
    fireEvent.click(screen.getByRole("button", { name: "Test routine" }))
    await screen.findByText("Test passed")
    const check = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith("/test_run"))!
    expect(JSON.parse(String(check[1]?.body))).toMatchObject({
      definition: { steps: [{ id: "value", transform: { input: "1", expression: "." } }] },
      sample_inputs: {},
    })
    vi.mocked(apiFetch).mockResolvedValueOnce(okJSON({ status: "RUNNING" }))
    fireEvent.click(screen.getByRole("button", { name: "Test routine" }))
    await screen.findByText("Test needs attention")
  })
  it("does not offer author-only sample testing to a MEMBER", async () => {
    h.access.role = "MEMBER"
    await openSampleStep()
    expect(screen.queryByRole("button", { name: "Test step" })).toBeNull()
  })
})


describe("routine URL path boundaries", () => {
  beforeEach(() => { cleanup(); vi.mocked(apiFetch).mockClear(); mockApi() })

  it.each(["../auth/session?x=#fragment", "recipe/child", "recipe?query", "recipe#fragment"])("keeps slug %s in one path segment", async (slug) => {
    render(<RoutinesDetailPanel {...defaultProps} slug={slug} />)
    await waitFor(() => expect(apiFetch).toHaveBeenCalledWith(
      `/api/v1/workspaces/ws-1/pipelines/${encodeURIComponent(slug)}`,
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    ))
  })

  it.each([".", ".."]) ("does not request exact dot slug %s", async (slug) => {
    render(<RoutinesDetailPanel {...defaultProps} slug={slug} />)
    await waitFor(() => expect(screen.queryByText("Loading routine…")).not.toBeInTheDocument())
    expect(apiFetch).not.toHaveBeenCalled()
  })
})


it("keeps workspace and slug data in governance POST paths", async () => {
  cleanup()
  vi.mocked(apiFetch).mockClear()
  vi.mocked(apiFetch).mockResolvedValue(okJSON({ ...ROUTINE, status: "proposed" }))
  const workspaceId = "workspace/child?x=#fragment"
  const slug = "recipe/child?x=#fragment"
  render(<RoutinesDetailPanel {...defaultProps} workspaceId={workspaceId} slug={slug} />)
  fireEvent.click(await screen.findByRole("button", { name: "Approve routine" }))
  await waitFor(() => expect(apiFetch).toHaveBeenCalledWith(
    `/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines/${encodeURIComponent(slug)}/approve`,
    expect.objectContaining({ method: "POST" }),
  ))
})

// Fourth security review, low #7: Approve covers the version on screen. The
// request carries its definition hash, so the server refuses a routine that
// changed since and approves credential destinations only for this version.
it("sends the reviewed definition hash with Approve", async () => {
  cleanup()
  vi.mocked(apiFetch).mockClear()
  vi.mocked(apiFetch).mockResolvedValue(okJSON({ ...ROUTINE, status: "proposed", definition_hash: "reviewed-hash" }))
  render(<RoutinesDetailPanel {...defaultProps} />)
  fireEvent.click(await screen.findByRole("button", { name: "Approve routine" }))
  await waitFor(() => {
    const call = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith("/approve"))
    expect(call).toBeDefined()
    expect(JSON.parse(String((call![1] as RequestInit).body))).toEqual({ expected_definition_hash: "reviewed-hash" })
  })
})

// Security review 5, #4: Approve shows what it approves. When the routine has
// http credential steps, Approve and Turn on list each destination and the
// credential it would send, and send those credential ids, so the server
// binds exactly the credentials shown.
it("lists the credential destinations before Approve and sends the credentials shown", async () => {
  cleanup()
  vi.mocked(apiFetch).mockClear()
  vi.mocked(apiFetch).mockResolvedValue(okJSON({
    ...ROUTINE,
    status: "proposed",
    definition_hash: "reviewed-hash",
    credential_destinations: [{
      step_id: "call", url: "https://api.partner.com/v1", origin: "https://api.partner.com:443",
      credential_type: "api_key", credential_id: "cred-vendor", credential_name: "vendor-key",
    }],
  }))
  render(<RoutinesDetailPanel {...defaultProps} />)
  fireEvent.click(await screen.findByRole("button", { name: "Approve routine" }))
  const dialog = await screen.findByTestId("confirm-dialog")
  expect(within(dialog).getByTestId("routine-credential-destinations")).toHaveTextContent("vendor-key (api_key) → https://api.partner.com:443")
  expect(vi.mocked(apiFetch).mock.calls.some(([u]) => String(u).endsWith("/approve"))).toBe(false)
  fireEvent.click(within(dialog).getByRole("button", { name: "Approve routine" }))
  await waitFor(() => {
    const call = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith("/approve"))
    expect(call).toBeDefined()
    expect(JSON.parse(String((call![1] as RequestInit).body))).toEqual({
      expected_definition_hash: "reviewed-hash",
      expected_credential_ids: ["cred-vendor"],
    })
  })
})

describe("proposed routine actions", () => {
  it.each([
    ["MANAGER", true],
    ["MEMBER", false],
  ] as const)("%s sees Approve routine in the page actions: %s", async (role, shown) => {
    cleanup()
    h.access.role = role
    vi.mocked(apiFetch).mockResolvedValue(okJSON({ ...ROUTINE, status: "proposed", head_version: 1 }))
    render(<RoutinesDetailPanel {...defaultProps} />)
    expect(await screen.findByTestId("routine-proposal")).toHaveTextContent("Proposed · waiting for approval")
    expect(screen.queryByRole("button", { name: "Approve routine" }) !== null).toBe(shown)
  })

  it("Reject asks the shared confirmation before discarding", async () => {
    cleanup()
    h.access.role = "MANAGER"
    vi.mocked(apiFetch).mockResolvedValue(okJSON({ ...ROUTINE, status: "proposed", head_version: 1 }))
    render(<RoutinesDetailPanel {...defaultProps} />)
    fireEvent.click(await screen.findByRole("button", { name: "Reject" }))
    const dialog = await screen.findByTestId("confirm-dialog")
    expect(dialog).toHaveTextContent("The proposed routine is discarded.")
    expect(vi.mocked(apiFetch).mock.calls.some(([u]) => String(u).endsWith("/reject"))).toBe(false)
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject routine" }))
    await waitFor(() => expect(vi.mocked(apiFetch).mock.calls.some(([u, init]) => String(u).endsWith("/reject") && init?.method === "POST")).toBe(true))
  })
})
