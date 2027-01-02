import { describe, it, expect, vi, afterEach } from "vitest"
import { render, cleanup, waitFor, fireEvent, screen } from "@testing-library/react"

// The real dock in the real page: a link to a crew's files (?tab=files) opened
// the crew on a phone without them.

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
vi.mock("@/components/features/crews/crew-canvas", () => ({
  CrewCanvas: ({ onOpenTerminal, onOpenFiles }: { onOpenTerminal: () => void; onOpenFiles?: () => void }) => (
    <div data-testid="crew-canvas">
      <button type="button" onClick={onOpenTerminal}>Open terminal</button>
      <button type="button" onClick={onOpenFiles}>Open files</button>
    </div>
  ),
}))
vi.mock("@/components/features/crews/agent-canvas", () => ({ AgentCanvas: () => <p>agent</p> }))
vi.mock("@/components/features/crews/bottom-panel-terminal", () => ({ BottomPanelTerminal: () => <p>terminal</p> }))
vi.mock("@/components/features/crew-files/crew-files", () => ({ CrewFiles: ({ layout }: { layout: string }) => <p data-testid="files">{layout}</p> }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws", role: "OWNER" }) }))
vi.mock("../create-crew-dialog", () => ({ CreateCrewDialog: () => null }))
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

function openFilesLink(width: number) {
  setWidth(width)
  h.search = "crew=ops&tab=files"
  window.history.replaceState(null, "", "/crews?crew=ops&tab=files")
  render(<CrewsLayout crews={crews} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={vi.fn()} />)
}

afterEach(cleanup)

describe("a link to a crew's files", () => {
  it.each([[390, "narrow"], [1440, "wide"]])("opens them at %i px, %s", async (width, layout) => {
    openFilesLink(width)
    await waitFor(() => expect(screen.getByTestId("files").textContent).toBe(layout))
    // And they stay: nothing takes the dock away once the width is known.
    await new Promise((r) => setTimeout(r, 50))
    expect(screen.getByTestId("files")).toBeTruthy()
  })

  it("on a phone, collapsing the dock takes it away", async () => {
    openFilesLink(390)
    await screen.findByTestId("files")
    fireEvent.click(screen.getByRole("button", { name: "Collapse bottom panel" }))
    await waitFor(() => expect(screen.queryByRole("tab", { name: "Files" })).toBeNull())
  })
})
