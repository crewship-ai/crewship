import type { ReactNode } from "react"
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { RoutinesLayout } from "../routines-layout"

const answers = vi.hoisted(() => ({ fail: true, shapeless: false, folders: 200, wait: null as Promise<void> | null }))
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
    if (answers.fail && /\/(pipeline-runs|run-records)\?/.test(url)) return { ok: false, status: 500, json: async () => ({}), text: async () => "", clone() { return this } }
    if (answers.folders !== 200 && /\/pipeline-folders$/.test(url)) return { ok: false, status: answers.folders, json: async () => ({}), text: async () => "", clone() { return this } }
    if (answers.wait && /\/pipeline-runs\?/.test(url)) await answers.wait
    const missing = url.endsWith("/draft")
    const body = url.endsWith("/pipelines/weekly") ? routine : url.includes("/me/preferences") || (answers.shapeless && /\/(pipeline-runs|run-records)\?/.test(url)) ? {} : /\/pipeline-runs\?/.test(url) ? { rows: [], count: 0 } : []
    return { ok: !missing, status: missing ? 404 : 200, json: async () => body, text: async () => JSON.stringify(body), clone() { return this } }
  }),
}))
vi.mock("@/hooks/use-pipelines", () => ({ usePipelines: () => ({ pipelines: [routine], loading: false, error: null, refresh: vi.fn() }) }))
vi.mock("@/hooks/use-routine-panel-index", async () => { const m = await import("@/lib/routine-panel-index"); return { useRoutinePanelIndex: () => m.EMPTY_PANEL_INDEX } })
vi.mock("@/hooks/use-routine-budget", () => ({ useBudgetSummary: () => ({ summary: null, loading: false, error: null, refresh: vi.fn() }) }))
vi.mock("@/hooks/use-workspace-waitpoints", () => ({ useWorkspaceWaitpoints: () => ({ waitpoints: [], decide: vi.fn(), refresh: vi.fn() }) }))
vi.mock("motion/react", () => ({ AnimatePresence: ({ children }: { children: ReactNode }) => <>{children}</>, motion: { div: ({ children }: { children: ReactNode }) => <div>{children}</div> } }))

beforeEach(() => {
  window.localStorage.clear()
  Object.assign(answers, { fail: true, shapeless: false, folders: 200, wait: null })
  window.matchMedia = ((query: string) => ({ matches: false, media: query, addEventListener: () => {}, removeEventListener: () => {} })) as unknown as typeof window.matchMedia
})
afterEach(cleanup)

const open = (query: string) => {
  window.history.replaceState(null, "", `/routines${query}`)
  render(<RoutinesLayout workspaceId="ws" />)
}

it("All runs says the runs could not load, and only an answer says there are none", async () => {
  open("?view=runs")
  expect(screen.queryByText("No runs yet")).toBeNull()
  expect(await screen.findByText("Runs could not load")).toBeInTheDocument()
  expect(screen.queryByText("No runs yet")).toBeNull()
  answers.fail = false
  fireEvent.click(screen.getByRole("button", { name: "Retry" }))
  expect(await screen.findByText("No runs yet")).toBeInTheDocument()
})

it("a routine in the list does not claim it never ran when the runs could not load", async () => {
  open("")
  expect(await screen.findByText("Not loaded")).toBeInTheDocument()
  expect(screen.queryByText("No runs yet")).toBeNull()
})

it("the routine's page says its runs could not load, and Retry reads them again", async () => {
  open("?slug=weekly")
  const runs = within(await screen.findByTestId("routine-runs"))
  expect(await runs.findByRole("alert")).toHaveTextContent("The runs could not load.")
  expect(runs.queryByText("No runs yet.")).toBeNull()
  answers.fail = false
  fireEvent.click(runs.getByRole("button", { name: "Retry" }))
  expect(await runs.findByText("No runs yet.")).toBeInTheDocument()
})

it("an answer without a list of runs is a failed read, not an empty history", async () => {
  Object.assign(answers, { fail: false, shapeless: true })
  open("?view=runs")
  expect(await screen.findByText("Runs could not load")).toBeInTheDocument()
  cleanup()
  open("")
  expect(await screen.findByText("Not loaded")).toBeInTheDocument()
  cleanup()
  open("?slug=weekly")
  const runs = within(await screen.findByTestId("routine-runs"))
  expect(await runs.findByRole("alert")).toHaveTextContent("The runs could not load.")
  expect(screen.queryByText(/No runs yet/)).toBeNull()
})

it("a routine in the list waits for the first answer before it says there were no runs", async () => {
  let answer!: () => void
  Object.assign(answers, { fail: false, wait: new Promise<void>((resolve) => { answer = resolve }) })
  open("")
  const list = within(await screen.findByTestId("routines-quiet-list"))
  expect(list.getByText("Loading…")).toBeInTheDocument()
  expect(list.queryByText("No runs yet")).toBeNull()
  answer()
  expect(await list.findByText("No runs yet")).toBeInTheDocument()
  expect(list.queryByText("Loading…")).toBeNull()
})

it("the panel says that the folders could not be loaded, and Retry reads them again", async () => {
  Object.assign(answers, { fail: false, folders: 500 })
  open("")
  const alert = await screen.findByText(/Folders could not be loaded/)
  answers.folders = 200
  fireEvent.click(within(alert).getByRole("button", { name: "Retry" }))
  await waitFor(() => expect(screen.queryByText(/Folders could not be loaded/)).toBeNull())
})
