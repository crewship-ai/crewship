import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { act, render, screen, cleanup, fireEvent } from "@testing-library/react"
import type { ProvisioningCrewState } from "@/hooks/use-provisioning-status"

let detail: ProvisioningCrewState[] = []
let role: string | null = "OWNER"
const apiFetch = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-1", role }) }))
vi.mock("@/hooks/use-provisioning-status", () => ({
  useProvisioningStatus: () => ({ detail, acknowledge: vi.fn() }),
}))
vi.mock("@/components/layout/app-toolbar-provisioning", () => ({
  ProvisioningChecklist: () => <div data-testid="checklist" />,
  ProvisioningEventSteps: () => <div data-testid="event-steps" />,
  ProvisioningFailure: () => <div data-testid="failure" />,
  ProvisioningBuildLog: () => <div data-testid="build-log" />,
  RecentBuildSummary: () => <div data-testid="recent" />,
  formatProvisionAgo: () => "34s ago",
}))

import { CrewProvisioningCard } from "../crew-provisioning-card"

const crew = (over: Partial<ProvisioningCrewState>): ProvisioningCrewState => ({
  id: "crew-1", slug: "operations", name: "Operations", status: "running", featureIds: [], ...over,
})

// The server keeps a message sent while the workspace is built and runs it
// itself when the build is done (chatbridge.HandleChatMessage →
// AttachPendingMessage, api.ProvisioningHandler.resumePending), so the card
// never asks the person to send it again.
describe("crew provisioning card", () => {
  beforeEach(() => {
    cleanup()
    detail = []
    role = "OWNER"
    apiFetch.mockReset().mockResolvedValue(new Response("{}", { status: 202 }))
  })

  it("before the first progress event it says the workspace is being prepared, calmly", () => {
    const { container } = render(<CrewProvisioningCard crewId="crew-1" crewSlug="operations" />)
    expect(screen.getByText("Preparing the workspace…")).toBeTruthy()
    expect(container.querySelector("[data-testid='working-mark'][data-active='true']")).not.toBeNull()
    expect(container.querySelector(".animate-spin")).toBeNull()
  })

  it("shows why the first build is waiting before any progress events arrive", () => {
    detail = [crew({ status: "running", message: "Waiting for a build slot." })]
    render(<CrewProvisioningCard crewId="crew-1" enqueueStatus="pending" />)
    expect(screen.getByText("Waiting for a build slot.")).toBeTruthy()
    expect(screen.queryByText("Pulling base image…")).toBeNull()
  })

  it("while the build runs it says the same, with the calm graphic and no spinner", () => {
    detail = [crew({ status: "running", activeFeature: "python" })]
    const { container } = render(<CrewProvisioningCard crewId="crew-1" />)
    expect(screen.getByText("Preparing the workspace…")).toBeTruthy()
    expect(container.querySelector("[data-testid='working-mark'][data-active='true']")).not.toBeNull()
    expect(container.querySelector(".animate-spin")).toBeNull()
  })

  it.each([
    ["just completed", crew({ status: "completed" })],
    ["completed with a lingering summary", crew({ status: "completed", recent: { outcome: "completed", at: Date.now(), stepCount: 3, features: [] } })],
  ])("when the build %s it never asks to re-send: the message goes by itself", (_name, state) => {
    detail = [state]
    const { container } = render(<CrewProvisioningCard crewId="crew-1" />)
    expect(container.textContent).not.toMatch(/re-?send/i)
    expect(container.textContent).toContain("Workspace ready")
  })

  it("a failed build still says so", () => {
    detail = [crew({ status: "failed" })]
    render(<CrewProvisioningCard crewId="crew-1" />)
    expect(screen.getByText("Build failed for Operations")).toBeTruthy()
  })

  // The server refused to start a build. The database still names the crew's
  // image, so the crew list reports "completed" (use-provisioning-status.ts).
  describe("a refused build", () => {
    const refused = { crewId: "crew-1", crewSlug: "operations", enqueueStatus: "failed", refusedAt: 1_000 }
    const missing = { ...refused, enqueueReason: "environment_missing", message: "This crew's environment is missing" }
    const rebuildButton = () => screen.queryByRole("button", { name: "Rebuild environment" })

    it.each([["before", false], ["after", true]])("still says so %s the crew list arrives", (_when, listed) => {
      if (listed) detail = [crew({ status: "completed", recent: { outcome: "completed", at: 500, stepCount: 1, features: [] } })]
      const { container } = render(<CrewProvisioningCard {...refused} message="rate limited" />)
      expect(screen.getByText("Could not start build for operations")).toBeTruthy()
      expect(container.textContent).not.toContain("Workspace ready")
      expect(rebuildButton()).toBeNull()
    })

    it.each(["OWNER", "ADMIN", "MANAGER"])("offers the rebuild of a missing environment to %s", async (as) => {
      role = as
      detail = [crew({ status: "completed" })]
      render(<CrewProvisioningCard {...missing} />)
      fireEvent.click(rebuildButton()!)
      await screen.findByText(/The rebuild has started/)
      expect(apiFetch).toHaveBeenCalledExactlyOnceWith("/api/v1/crews/crew-1/rebuild?workspace_id=ws-1", { method: "POST" })
      expect(rebuildButton()).toBeNull()
    })

    it.each(["MEMBER", "VIEWER", null])("tells %s whom to ask instead", (as) => {
      role = as
      detail = [crew({ status: "completed" })]
      render(<CrewProvisioningCard {...missing} />)
      expect(screen.getByText(/Ask a workspace owner, admin or manager to rebuild it/)).toBeTruthy()
      expect(rebuildButton()).toBeNull()
    })

    it("keeps the button and says why when the rebuild is refused", async () => {
      apiFetch.mockResolvedValue(new Response(JSON.stringify({ detail: "Too many builds" }), { status: 429 }))
      render(<CrewProvisioningCard {...missing} />)
      fireEvent.click(rebuildButton()!)
      expect((await screen.findByRole("alert")).textContent).toBe("Too many builds")
      expect(rebuildButton()).not.toBeNull()
    })

    it("follows the new build and then asks to send the message, which the server did not keep in line", () => {
      detail = [crew({ status: "running" })]
      const view = render(<CrewProvisioningCard {...missing} />)
      expect(screen.getByText("Preparing the workspace…")).toBeTruthy()
      detail = [crew({ status: "completed" })]
      view.rerender(<CrewProvisioningCard {...missing} />)
      expect(screen.getByText("Workspace ready — send your message again")).toBeTruthy()
    })

    // The card stays mounted: a note written by Send again keeps its id.
    it.each([["with live events", true], ["from polling only", false]])("offers the rebuild again after a failed build, %s", async (_name, live) => {
      const failure = crew({ status: "failed", recent: live ? { outcome: "failed", at: Date.now(), stepCount: 1, features: [] } : undefined })
      detail = [crew({ status: "completed" })]
      const view = render(<CrewProvisioningCard {...missing} />)
      const show = (next: ProvisioningCrewState, refusedAt = missing.refusedAt) => {
        detail = [next]
        view.rerender(<CrewProvisioningCard {...missing} refusedAt={refusedAt} />)
      }
      fireEvent.click(rebuildButton()!)
      await screen.findByText(/The rebuild has started/)
      show(crew({ status: "running" }))
      expect(rebuildButton()).toBeNull()
      show(failure)
      expect(screen.getByText("Build failed for Operations")).toBeTruthy()
      expect(rebuildButton()).not.toBeNull()

      show(failure, Date.now() + 1_000) // Send again, refused again
      expect(rebuildButton()).not.toBeNull()
      fireEvent.click(rebuildButton()!)
      await screen.findByText(/The rebuild has started/)
      expect(apiFetch).toHaveBeenCalledTimes(2)
      show(crew({ status: "running" }))
      show(crew({ status: "completed" }))
      expect(screen.getByText("Workspace ready — send your message again")).toBeTruthy()
      expect(rebuildButton()).toBeNull()
    })

    it("does not call the workspace ready once the server forgets the failed build", () => {
      const recent = { outcome: "failed" as const, at: Date.now(), stepCount: 1, features: [] }
      detail = [crew({ status: "running" })]
      const view = render(<CrewProvisioningCard {...missing} />)
      detail = [crew({ status: "failed", recent })]
      view.rerender(<CrewProvisioningCard {...missing} />)
      for (const lingering of [recent, undefined]) {
        detail = [crew({ status: "completed", recent: lingering })]
        view.rerender(<CrewProvisioningCard {...missing} />)
        expect(view.container.textContent).not.toContain("Workspace ready")
        expect(rebuildButton()).not.toBeNull()
      }
    })

    describe("without live events", () => {
      beforeEach(() => { vi.useFakeTimers() })
      afterEach(() => { vi.useRealTimers() })
      const rebuild = async () => {
        await act(async () => { fireEvent.click(rebuildButton()!); await vi.advanceTimersByTimeAsync(0) })
        expect(screen.getByText(/The rebuild has started/)).toBeTruthy()
        expect(rebuildButton()).toBeNull()
      }

      it("says so when a build started and failed between two reads", async () => {
        detail = [crew({ status: "completed" })]
        const view = render(<CrewProvisioningCard {...missing} />)
        await rebuild()
        detail = [crew({ status: "failed" })]
        view.rerender(<CrewProvisioningCard {...missing} />)
        expect(screen.getByText("Build failed for Operations")).toBeTruthy()
        expect(rebuildButton()).not.toBeNull()
      })

      it("offers the rebuild again when a second one failed the same way, or was never seen", async () => {
        detail = [crew({ status: "running" })]
        const view = render(<CrewProvisioningCard {...missing} />)
        detail = [crew({ status: "failed" })]
        view.rerender(<CrewProvisioningCard {...missing} />)
        await rebuild()
        await act(async () => { await vi.advanceTimersByTimeAsync(31_000) })
        expect(rebuildButton()).toBeNull()
        await act(async () => { await vi.advanceTimersByTimeAsync(15_000) })
        expect(screen.queryByText(/The rebuild has started/)).toBeNull()
        expect(rebuildButton()).not.toBeNull()
      })
    })

    it("a second refusal after a finished rebuild offers the rebuild, not a ready workspace", () => {
      detail = [crew({ status: "running", cachedImage: "sha256:one" })]
      const view = render(<CrewProvisioningCard {...missing} missingImage="sha256:one" />)
      const recent = { outcome: "completed" as const, at: 2_000, stepCount: 1, features: [] }
      detail = [crew({ status: "completed", cachedImage: "sha256:two", recent })]
      view.rerender(<CrewProvisioningCard {...missing} missingImage="sha256:one" />)
      expect(view.container.textContent).toContain("Workspace ready")
      view.rerender(<CrewProvisioningCard {...missing} refusedAt={3_000} missingImage="sha256:two" />)
      expect(view.container.textContent).not.toContain("Workspace ready")
      expect(screen.getByText("The environment of Operations is missing")).toBeTruthy()
      expect(rebuildButton()).not.toBeNull()
    })

    it("a later failed build does not ask for a rebuild while the crew has its new environment", () => {
      detail = [crew({ status: "failed", cachedImage: "sha256:two", recent: { outcome: "failed", at: Date.now(), stepCount: 1, features: [] } })]
      render(<CrewProvisioningCard {...missing} missingImage="sha256:one" />)
      expect(screen.getByText("Build failed for Operations")).toBeTruthy()
      expect(screen.getByText(/Send your message again/)).toBeTruthy()
      expect(rebuildButton()).toBeNull()
    })

    it("tells a member whom to ask after a failed build", () => {
      role = "MEMBER"
      detail = [crew({ status: "running" })]
      const view = render(<CrewProvisioningCard {...missing} />)
      detail = [crew({ status: "failed" })]
      view.rerender(<CrewProvisioningCard {...missing} />)
      expect(screen.getByText(/Ask a workspace owner, admin or manager to rebuild it/)).toBeTruthy()
      expect(rebuildButton()).toBeNull()
    })
  })
})
