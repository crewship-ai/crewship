import type { ReactNode } from "react"
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { RoutinesLayout } from "../routines-layout"

const routine = {
  id: "pipe-1", slug: "weekly", name: "Weekly", description: "Reads.", definition: { display_name: "Weekly", description: "Reads.", steps: [] },
  definition_hash: "h", dsl_version: "1.0", ephemeral: false, workspace_visible: true, invocation_count: 0, authored_via: "user_api",
  created_at: "", updated_at: "", head_version: 3, author_crew_id: "crew",
}
vi.mock("next/navigation", () => ({
  useSearchParams: () => new URLSearchParams(window.location.search),
  usePathname: () => "/routines",
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
}))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))
vi.mock("@/hooks/use-abilities", () => ({ useAbilities: () => ({ role: "OWNER", capabilities: [] }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {}, useRealtimeEventSafe: () => {} }))
vi.mock("@/lib/api-fetch", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api-fetch")>()),
  apiFetch: vi.fn(async (url: string) => {
    const missing = url.endsWith("/draft")
    const body = url.endsWith("/pipelines/weekly") ? routine : url.includes("/me/preferences") ? {} : []
    return { ok: !missing, status: missing ? 404 : 200, json: async () => body, text: async () => JSON.stringify(body), clone() { return this } }
  }),
}))
vi.mock("@/hooks/use-pipelines", () => ({ usePipelines: () => ({ pipelines: [routine], loading: false, error: null, refresh: vi.fn() }) }))
vi.mock("@/hooks/use-routine-panel-index", async () => { const m = await import("@/lib/routine-panel-index"); return { useRoutinePanelIndex: () => m.EMPTY_PANEL_INDEX } })
vi.mock("@/hooks/use-pipeline-run-records", () => ({ usePipelineRunRecords: () => ({ records: [], loading: false, error: null, refresh: vi.fn() }) }))
vi.mock("@/hooks/use-pipeline-runs", () => ({ usePipelineRuns: () => ({ runs: [], loading: false, error: null }) }))
vi.mock("@/hooks/use-routine-budget", () => ({ useBudgetSummary: () => ({ summary: null, loading: false, error: null, refresh: vi.fn() }) }))
vi.mock("@/hooks/use-workspace-waitpoints", () => ({ useWorkspaceWaitpoints: () => ({ waitpoints: [], decide: vi.fn(), refresh: vi.fn() }) }))
vi.mock("motion/react", () => ({ AnimatePresence: ({ children }: { children: ReactNode }) => <>{children}</>, motion: { div: ({ children }: { children: ReactNode }) => <div>{children}</div> } }))
vi.mock("../routine-overview-tab", async (importOriginal) => ({ ...(await importOriginal<typeof import("../routine-overview-tab")>()), RoutineOverviewTab: () => null }))

beforeEach(() => {
  window.localStorage.clear()
  window.history.replaceState(null, "", "/routines?slug=weekly")
  window.matchMedia = ((query: string) => ({ matches: false, media: query, addEventListener: () => {}, removeEventListener: () => {} })) as unknown as typeof window.matchMedia
})
afterEach(cleanup)

it("adds Versions to the panel as soon as Full detail is chosen, and takes it away in Simple", async () => {
  render(<RoutinesLayout workspaceId="ws" />)
  const full = await screen.findByRole("radio", { name: "Full detail" })
  const sections = within(screen.getByRole("group", { name: "Routine" }))
  expect(sections.queryByText("Versions")).toBeNull()
  fireEvent.click(full)
  await waitFor(() => expect(sections.getByText("Versions")).toBeInTheDocument())
  expect(full).toHaveAttribute("aria-checked", "true")
  fireEvent.click(screen.getByRole("radio", { name: "Simple" }))
  await waitFor(() => expect(sections.queryByText("Versions")).toBeNull())
})
