import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { RoutineReachCard } from "../routine-reach-card"

const h = vi.hoisted(() => ({ error: null as string | null, channels: [] as unknown[], refresh: vi.fn() }))
vi.mock("@/hooks/use-workspace-agent-directory", () => ({ useWorkspaceAgentDirectory: () => ({ agents: [{ id: "a1", slug: "riley", name: "Riley" }], error: false }) }))
vi.mock("@/hooks/use-agent-reach", () => ({ useAgentReach: () => ({ toolkits: [], channels: h.channels, loading: false, error: h.error, refresh: h.refresh }) }))
vi.mock("../routine-agent-link", () => ({ RoutineAgentLink: ({ slug }: { slug: string }) => <span>{slug}</span> }))

beforeEach(() => { h.error = null; h.channels = []; h.refresh.mockReset() })
afterEach(cleanup)
const show = () => render(<RoutineReachCard workspaceId="ws" agentSlugs={["riley"]} />)

it("does not say the agent reaches nothing when that could not be read", () => {
  h.error = "Some tools or channels could not be loaded."
  show()
  expect(screen.getByRole("alert")).toHaveTextContent("Some tools or channels could not be loaded.")
  expect(screen.queryByText(/reaches nothing/)).not.toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Retry" }))
  expect(h.refresh).toHaveBeenCalledOnce()
})

it("keeps what it knows next to the error", () => {
  h.error = "Some tools or channels could not be loaded."
  h.channels = [{ id: "c1", type: "email", enabled: true }]
  show()
  expect(screen.getByText("email")).toBeInTheDocument()
  expect(screen.getByRole("alert")).toBeInTheDocument()
})

it("says it reaches nothing when the server said so", () => {
  show()
  expect(screen.getByText(/reaches nothing outside Crewship/)).toBeInTheDocument()
})
