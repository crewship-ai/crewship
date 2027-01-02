import { useState } from "react"
import { describe, it, expect, vi, afterEach } from "vitest"
import { act, render, cleanup, waitFor, fireEvent, screen } from "@testing-library/react"

// Turning a phone takes its width over the phone breakpoint and back. The dock
// closed, or left the page, and took the text typed into a crew file with it.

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
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws", role: "OWNER" }) }))
vi.mock("@/components/features/crews/bottom-panel-terminal", () => ({ BottomPanelTerminal: () => <p>terminal</p> }))
vi.mock("@/components/features/crew-files/crew-files", () => ({
  CrewFiles: function Files({ onDirtyChange }: { onDirtyChange?: (dirty: boolean) => void }) {
    const [text, setText] = useState("")
    return <textarea aria-label="file" value={text} onChange={(e) => { setText(e.target.value); onDirtyChange?.(true) }} />
  },
}))
vi.mock("../create-crew-dialog", () => ({ CreateCrewDialog: () => null }))
vi.mock("../create-agent", () => ({ CreateAgentDialog: () => null }))

import { CrewsLayout } from "@/components/features/crews/crews-layout"

const crews = [{ id: "c1", name: "Ops", slug: "ops", description: null, color: null, icon: null, created_at: "", _count: { agents: 0, members: 0 } }]

const turned = new Set<() => void>()
function setWidth(w: number) {
  Object.defineProperty(window, "innerWidth", { configurable: true, value: w })
  window.matchMedia = ((q: string) => ({
    matches: /max-width: (\d+)px/.test(q) ? w <= Number(/max-width: (\d+)px/.exec(q)![1]) : false,
    media: q, addEventListener: (_: string, f: () => void) => turned.add(f), removeEventListener: (_: string, f: () => void) => turned.delete(f),
    addListener: () => {}, removeListener: () => {}, onchange: null, dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia
}
function turn(w: number) {
  setWidth(w)
  act(() => { for (const f of [...turned]) f() })
}

async function typeIntoFile(width: number) {
  setWidth(width)
  h.search = "crew=ops"
  window.history.replaceState(null, "", "/crews?crew=ops")
  render(<CrewsLayout crews={crews} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={vi.fn()} />)
  fireEvent.click(await screen.findByText("Open files"))
  fireEvent.change(await screen.findByLabelText("file"), { target: { value: "not saved" } })
}

afterEach(() => { cleanup(); turned.clear() })

describe("a turned phone", () => {
  it.each([["on its side", 390, 844], ["upright", 844, 390]])("%s keeps the text typed into a file", async (_, from, to) => {
    await typeIntoFile(from)
    turn(to)
    expect(screen.getByLabelText("file")).toHaveValue("not saved")
    turn(from)
    expect(screen.getByLabelText("file")).toHaveValue("not saved")
  })

  it("upright keeps the text in a file opened from the dock's own tab", async () => {
    setWidth(844)
    h.search = "crew=ops"
    window.history.replaceState(null, "", "/crews?crew=ops")
    render(<CrewsLayout crews={crews} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={vi.fn()} />)
    fireEvent.click(await screen.findByRole("tab", { name: "Files" }))
    fireEvent.change(await screen.findByLabelText("file"), { target: { value: "not saved" } })
    turn(390)
    expect(screen.getByLabelText("file")).toHaveValue("not saved")
  })

  it("has no dock when none was open", async () => {
    setWidth(844)
    h.search = "crew=ops"
    render(<CrewsLayout crews={crews} agents={[]} missions={[]} workspaceId="ws" loaded onRefresh={vi.fn()} />)
    await screen.findByText("Open files")
    turn(390)
    await waitFor(() => expect(screen.queryByRole("tab", { name: "Files" })).toBeNull())
  })
})
