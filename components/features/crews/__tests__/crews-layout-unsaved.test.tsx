import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { cleanup, render, waitFor, fireEvent, screen } from "@testing-library/react"
import { registerNavigationGuard } from "@/hooks/use-navigation-guard"

const h = vi.hoisted(() => ({ search: "" }))
vi.mock("next/navigation", () => ({
  useRouter: () => ({ replace: vi.fn(), push: vi.fn(), prefetch: vi.fn(), back: vi.fn(), refresh: vi.fn() }),
  useSearchParams: () => new URLSearchParams(h.search),
  usePathname: () => "/crews",
}))
const access = vi.hoisted(() => ({ value: { canCreateCrew: true, canCreateAgent: true, loading: false } }))
vi.mock("@/hooks/use-crew-creation-access", () => ({ useCrewCreationAccess: () => access.value }))
vi.mock("@/hooks/use-provisioning-status", () => ({ useProvisioningStatus: () => ({ detail: [] }) }))
vi.mock("@/hooks/use-credential-readiness", () => ({ useCredentialReadiness: () => ({ gapsByCredential: new Map() }) }))
vi.mock("@/hooks/use-user-preference", () => ({ useUserPreference: (_k: string, d: unknown) => [d, vi.fn(), { ready: true }] }))
vi.mock("@/components/features/crews/crew-canvas", async () => {
  const { useState } = await import("react")
  const { PageSaveBar, PageSaveProvider, usePageSave } = await import("@/components/ui/page-save-bar")
  function Edited() {
    const [text, setText] = useState("")
    usePageSave({ label: "Environment", count: text ? 1 : 0, save: async () => {}, discard: () => setText("") })
    return <input aria-label="Package" value={text} onChange={(e) => setText(e.target.value)} />
  }
  return {
    CrewCanvas: ({ crewSlug, onSelectAgent }: { crewSlug: string; onSelectAgent: (slug: string) => void }) => (
      <PageSaveProvider>
        <p data-testid="crew-canvas">{crewSlug}</p>
        <Edited />
        <button type="button" onClick={() => onSelectAgent("ana")}>agent from the page</button>
        <PageSaveBar />
      </PageSaveProvider>
    ),
  }
})
vi.mock("@/components/features/crews/agent-canvas", () => ({ AgentCanvas: () => <p>agent</p> }))
vi.mock("@/components/features/crews/crews-panel", async (original) => ({
  ...(await original<object>()),
  CrewsPanel: (p: { onBack: () => void; onCrewSelect: (slug: string) => void; onAgentSelect: (a: { slug: string; crewSlug: string | null }) => void }) => (
    <>
      <button type="button" onClick={() => p.onBack()}>back to the list</button>
      <button type="button" onClick={() => p.onCrewSelect("dev")}>crew from the panel</button>
      <button type="button" onClick={() => p.onAgentSelect({ slug: "ana", crewSlug: "dev" })}>agent from the panel</button>
    </>
  ),
}))
vi.mock("@/components/features/crews/bottom-panel", () => ({ BottomPanel: () => null }))
vi.mock("../create-crew-dialog", () => ({
  CreateCrewDialog: ({ onCreated }: { onCreated: (slug: string) => void }) => (
    <button type="button" onClick={() => onCreated("h2-new")}>submit-new-crew</button>
  ),
}))
vi.mock("../create-agent", () => ({ CreateAgentDialog: () => null }))

import { CrewsLayout } from "@/components/features/crews/crews-layout"

const crews = [{ id: "c1", name: "Ops", slug: "ops", description: null, color: null, icon: null, created_at: "", _count: { agents: 0, members: 0 } }]

function setWidth(w: number) {
  Object.defineProperty(window, "innerWidth", { configurable: true, value: w })
  window.matchMedia = ((q: string) => ({
    matches: /max-width: (\d+)px/.test(q) ? w <= Number(/max-width: (\d+)px/.exec(q)![1]) : false,
    media: q, addEventListener: () => {}, removeEventListener: () => {}, addListener: () => {}, removeListener: () => {}, onchange: null, dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia
}

function renderLayout() {
  return render(<CrewsLayout crews={crews} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={vi.fn()} />)
}

beforeEach(() => {
  h.search = "crew=ops&tab=environment"
  window.history.replaceState(null, "", "/crews?crew=ops&tab=environment")
})
afterEach(cleanup)

describe("leaving a crew with unsaved edits", () => {
  it.each([
    ["crew from the panel", "crew", "dev"],
    ["agent from the panel", "agent", "ana"],
    ["agent from the page", "agent", "ana"],
    ["submit-new-crew", "crew", "h2-new"],
    ["back to the list", "crew", null],
  ])("%s asks; Stay keeps the text, Discard goes", async (button, key, value) => {
    setWidth(1440)
    renderLayout()
    const field = await screen.findByLabelText("Package")
    fireEvent.change(field, { target: { value: "typed" } })
    fireEvent.click(screen.getByRole("button", { name: button }))
    expect(screen.getByRole("alertdialog")).toHaveTextContent("Leave with 1 unsaved change?")
    fireEvent.click(screen.getByRole("button", { name: "Stay" }))
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())
    expect(screen.getByLabelText("Package")).toHaveValue("typed")
    expect(new URLSearchParams(window.location.search).get("crew")).toBe("ops")
    fireEvent.click(screen.getByRole("button", { name: button }))
    fireEvent.click(screen.getByRole("button", { name: "Discard" }))
    await waitFor(() => expect(new URLSearchParams(window.location.search).get(key)).toBe(value))
    expect(screen.queryByRole("alertdialog")).toBeNull()
  })

  it("back to the list waits for an open file with unsaved text", async () => {
    setWidth(1440)
    renderLayout()
    await screen.findByTestId("crew-canvas")
    let leave = () => {}
    const unregister = registerNavigationGuard((retry) => { leave = retry; return false })
    fireEvent.click(screen.getByRole("button", { name: "back to the list" }))
    expect(new URLSearchParams(window.location.search).get("crew")).toBe("ops")
    leave()
    await waitFor(() => expect(new URLSearchParams(window.location.search).get("crew")).toBeNull())
    unregister()
  })
})
