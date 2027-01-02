// COM-14: the routine page's save bar says what its Save does. Edits that
// become a draft say "Save as draft"; a name or a purpose alone goes live at
// once, so there it says "Save".

import * as React from "react"
import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, fireEvent, waitFor, within } from "@testing-library/react"
import { RoutinePage } from "../routine-page"
import type { RoutineDetail } from "../routines-detail-panel"

const h = vi.hoisted(() => ({ fetcher: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.fetcher, broadcastSessionExpired: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  useSearchParams: () => new URLSearchParams("tab=settings"),
}))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {}, useRealtimeEventSafe: () => {} }))
vi.mock("@/hooks/use-workspace-agent-directory", () => ({ useWorkspaceAgentDirectory: () => ({ agents: [], error: false }) }))
vi.mock("@/components/features/settings/resource-share-dialog", () => ({ ResourceShareDialog: () => <button type="button">Share</button> }))
vi.mock("../routine-budget-card", () => ({ RoutineBudgetCard: () => <div /> }))
vi.mock("@/components/features/access/your-access", () => ({ YourAccess: () => null }))
vi.mock("../routine-reach-card", () => ({ RoutineReachCard: () => null }))

const routine = {
  id: "pipe-1", slug: "weekly", name: "Weekly", description: "Reads.", definition: { display_name: "Weekly", description: "Reads.", steps: [] },
  definition_hash: "h", dsl_version: "1.0", ephemeral: false, workspace_visible: true, invocation_count: 0, authored_via: "user_api",
  created_at: "", updated_at: "", head_version: 3, author_crew_id: "crew",
} as unknown as RoutineDetail

const json = (body: unknown) => ({ ok: true, status: 200, json: async () => body, clone() { return this }, text: async () => JSON.stringify(body) })

beforeEach(() => {
  h.fetcher.mockReset()
  h.fetcher.mockImplementation(async (url: string) => (url.endsWith("/weekly/draft") ? json({ slug: "weekly", revision: 0, base_pipeline_id: "pipe-1", document: {} }) : json([])))
})

async function open(over: Partial<RoutineDetail> = {}) {
  render(
    <RoutinePage
      routine={{ ...routine, ...over }} workspaceId="ws" records={[]} lifecycle="active" canEdit canManage canRun
      onChanged={vi.fn()} onRun={vi.fn()} onOpenRun={vi.fn()} onGovernance={vi.fn()} onDelete={vi.fn()}
    />,
  )
  await waitFor(() => expect(screen.queryByText(/Loading the current draft/)).toBeNull())
}
const rename = () => fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "Weekly digest" } })
const primary = () => within(screen.getByRole("region", { name: "Unsaved changes" })).getByRole("button", { name: /^Save/ })

describe("RoutinePage save bar", () => {
  it("says Save when only the name changes, and saves it to the live routine", async () => {
    await open()
    rename()
    expect(primary()).toHaveTextContent(/^Save$/)
    fireEvent.click(primary())
    await waitFor(() => expect(h.fetcher.mock.calls.some(([url]) => String(url).endsWith("/pipelines/save"))).toBe(true))
    expect(h.fetcher.mock.calls.some(([url]) => String(url).endsWith("/pipelines/drafts"))).toBe(false)
  })

  it("says Save as draft once the definition changes too", async () => {
    await open()
    rename()
    fireEvent.change(screen.getByLabelText(/^Cost cap per run/), { target: { value: "5" } })
    expect(primary()).toHaveTextContent(/^Save as draft$/)
  })

  it("says Save as draft when the routine has no published version", async () => {
    await open({ head_version: 0, draft_only: true })
    rename()
    expect(primary()).toHaveTextContent(/^Save as draft$/)
  })
})
