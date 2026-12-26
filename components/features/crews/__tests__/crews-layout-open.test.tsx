import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, cleanup, waitFor, fireEvent, screen } from "@testing-library/react"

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
vi.mock("@/components/features/crews/crew-canvas", () => ({ CrewCanvas: ({ crewSlug }: { crewSlug: string }) => <p data-testid="crew-canvas">{crewSlug}</p> }))
vi.mock("@/components/features/crews/agent-canvas", () => ({ AgentCanvas: () => <p>agent</p> }))
vi.mock("@/components/features/crews/bottom-panel", () => ({ BottomPanel: () => null }))
// Stands in for the wizard's submit: the crew exists on the server and the
// dialog hands its slug to the host. (It used to router.replace() there; the
// selection reads the URL once at mount, so the canvas kept the crew that
// /crews had auto-opened, and CI's slow submit left the URL on it too.)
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
  h.search = ""
  window.history.replaceState(null, "", "/crews")
})
afterEach(() => { cleanup(); access.value = { canCreateCrew: true, canCreateAgent: true, loading: false } })

describe("/crews without a selection (Harbor 4: the first list, no crew opened for you)", () => {
  it("shows All crews as quiet rows on a desktop and opens a crew from the row's detail", async () => {
    setWidth(1440)
    renderLayout()
    expect(new URLSearchParams(window.location.search).has("crew")).toBe(false)
    expect(screen.getByTestId("crews-root-list")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: /Ops/, expanded: false }))
    fireEvent.click(screen.getByRole("button", { name: "Open Ops" }))
    await waitFor(() => expect(screen.getByTestId("crew-canvas").textContent).toBe("ops"))
    expect(new URLSearchParams(window.location.search).get("crew")).toBe("ops")
  })

  it("shows the list on a phone too, without opening a crew", async () => {
    setWidth(390)
    const view = renderLayout()
    await waitFor(() => expect(view.container.querySelector("[data-crew-row=ops]")).not.toBeNull())
    expect(new URLSearchParams(window.location.search).has("crew")).toBe(false)
  })
})

describe("/crews after New crew", () => {
  it("opens the crew just created while the list does not have it yet", async () => {
    setWidth(1440)
    const onRefresh = vi.fn()
    const view = render(<CrewsLayout crews={crews} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={onRefresh} />)

    fireEvent.click(screen.getByRole("button", { name: "submit-new-crew" }))
    view.rerender(<CrewsLayout crews={crews} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={onRefresh} />)

    await waitFor(() => expect(screen.getByTestId("crew-canvas").textContent).toBe("h2-new"))
    expect(new URLSearchParams(window.location.search).get("crew")).toBe("h2-new")
    expect(onRefresh).toHaveBeenCalled()
  })
})

describe("/crews without a crew", () => {
  const empty = () => render(<CrewsLayout crews={[]} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={vi.fn()} />)

  it("offers New crew to a person who may create one", () => {
    setWidth(1440)
    empty()
    expect(screen.getByRole("button", { name: /New crew/ })).toBeInTheDocument()
    expect(screen.getByText(/crewship crew create/)).toBeInTheDocument()
  })

  it("tells everybody else who creates the first one", () => {
    setWidth(1440)
    access.value = { canCreateCrew: false, canCreateAgent: false, loading: false }
    empty()
    expect(screen.getByText(/A workspace owner, admin or manager creates the first one/)).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /New/ })).toBeNull()
    expect(screen.queryByText(/crewship crew create/)).toBeNull()
  })
})
